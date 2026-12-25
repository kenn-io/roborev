package daemon

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"
	"uuid"

	"go.kenn.io/roborev/internal/prompt"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/tokens"
)

type routeKey struct {
	method string
	path   string
}

type routePolicy int

const (
	publicRoute routePolicy = iota
	authenticatedRoute
	mutationRoute
)

var browserAPIRoutes = map[routeKey]routePolicy{
	{http.MethodGet, "/api/ping"}:                    publicRoute,
	{http.MethodGet, "/api/status"}:                  authenticatedRoute,
	{http.MethodGet, "/api/jobs"}:                    authenticatedRoute,
	{http.MethodGet, "/api/review"}:                  authenticatedRoute,
	{http.MethodGet, "/api/comments"}:                authenticatedRoute,
	{http.MethodGet, "/api/repos"}:                   authenticatedRoute,
	{http.MethodGet, "/api/branches"}:                authenticatedRoute,
	{http.MethodGet, "/api/job/output"}:              authenticatedRoute,
	{http.MethodGet, "/api/stream/events"}:           authenticatedRoute,
	{http.MethodGet, "/api/ui/review-projection"}:    authenticatedRoute,
	{http.MethodGet, "/api/ui/analytics"}:            authenticatedRoute,
	{http.MethodGet, "/api/ui/repositories"}:         authenticatedRoute,
	{http.MethodPost, "/api/ui/agents/recheck"}:      mutationRoute,
	{http.MethodPost, "/api/ui/repositories"}:        mutationRoute,
	{http.MethodPost, "/api/ui/repositories/paused"}: mutationRoute,
	{http.MethodPost, "/api/ui/repositories/remove"}: mutationRoute,
	{http.MethodPost, "/api/ui/repositories/review"}: mutationRoute,
	{http.MethodGet, "/api/ui/settings"}:             authenticatedRoute,
	{http.MethodPut, "/api/ui/settings"}:             mutationRoute,
	{http.MethodPost, "/api/job/cancel"}:             mutationRoute,
	{http.MethodPost, "/api/job/rerun"}:              mutationRoute,
	{http.MethodPost, "/api/review/close"}:           mutationRoute,
	{http.MethodPost, "/api/comment"}:                mutationRoute,
	{http.MethodPost, "/api/telemetry/events"}:       mutationRoute,
}

type browserPrincipalContextKey struct{}

func BrowserPrincipalFromContext(ctx context.Context) (BrowserPrincipal, bool) {
	principal, found := ctx.Value(browserPrincipalContextKey{}).(BrowserPrincipal)
	return principal, found
}

func (s *Server) newBrowserHandler(
	core http.Handler,
	static http.Handler,
	policy BrowserPolicy,
	sessions *BrowserSessionManager,
	basePath string,
) (http.Handler, error) {
	var sessionHandler http.Handler = http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		handleBrowserSession(w, request, policy, sessions)
	})
	if policy.authentication == "proxy" {
		// Forwarding headers are not proof of proxy identity on a shared host.
		sessionHandler = withAuthentication(sessionHandler, s.authKey)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if err := policy.ValidateHost(request); err != nil {
			writeBrowserError(w, http.StatusBadRequest, "invalid_host")
			return
		}
		normalizedPath, redirect, err := normalizeBrowserPath(request.URL.Path, basePath)
		if err != nil {
			http.NotFound(w, request)
			return
		}
		if redirect {
			location := joinBrowserPath(basePath, "/")
			if request.URL.RawQuery != "" {
				location += "?" + request.URL.RawQuery
			}
			w.Header().Set("Location", location)
			w.WriteHeader(http.StatusPermanentRedirect)
			return
		}
		if normalizedPath != request.URL.Path {
			request = request.Clone(request.Context())
			request.URL.Path = normalizedPath
			request.URL.RawPath = ""
		}
		if strings.HasPrefix(request.URL.Path, "/api/ui/session") {
			sessionHandler.ServeHTTP(w, request)
			return
		}
		if strings.HasPrefix(request.URL.Path, "/api/") || strings.HasPrefix(request.URL.Path, "/debug/") || isBrowserOpenAPIPath(request.URL.Path) {
			route, found := browserAPIRoutes[routeKey{request.Method, request.URL.Path}]
			if !found {
				http.NotFound(w, request)
				return
			}
			// A keyed daemon also accepts verified browser sessions for ping.
			if route == publicRoute && s.authKey != "" {
				if _, _, _, err := authenticateBrowserRequest(request, sessions); err == nil {
					route = authenticatedRoute
				}
			}
			if route == publicRoute {
				core.ServeHTTP(w, request)
				return
			}
			principal, ambient, tab, err := authenticateBrowserRequest(request, sessions)
			if err != nil {
				writeBrowserError(w, http.StatusUnauthorized, "web_session_required")
				return
			}
			if route == mutationRoute {
				if err := policy.ValidateOrigin(request); err != nil {
					writeBrowserError(w, http.StatusForbidden, "invalid_origin")
					return
				}
				if err := sessions.CheckCSRF(tab, request.Header.Get(WebCSRFHeader)); err != nil {
					writeBrowserError(w, http.StatusForbidden, "csrf_invalid")
					return
				}
			}
			requestContext := request.Context()
			if isAuthenticatedBrowserStream(request) {
				streamContext, cancel, lifetimeErr := browserStreamContext(
					requestContext, sessions, ambient, tab,
				)
				if lifetimeErr != nil {
					writeBrowserError(w, http.StatusUnauthorized, "web_session_required")
					return
				}
				defer cancel()
				requestContext = streamContext
			}
			w.Header().Set("Cache-Control", "private, no-store")
			w.Header().Add("Vary", "Cookie")
			w.Header().Add("Vary", WebSessionHeader)
			authenticated := request.WithContext(context.WithValue(
				requestContext, browserPrincipalContextKey{}, principal,
			))
			switch request.URL.Path {
			case "/api/jobs":
				serveBrowserJobs(w, authenticated, core)
			case "/api/review":
				serveBrowserReview(w, authenticated, core)
			default:
				core.ServeHTTP(w, authenticated)
			}
			return
		}
		static.ServeHTTP(w, request)
	}), nil
}

func isAuthenticatedBrowserStream(request *http.Request) bool {
	return request.URL.Path == "/api/stream/events" ||
		(request.URL.Path == "/api/job/output" && request.URL.Query().Get("stream") == "1")
}

func browserStreamContext(
	parent context.Context,
	sessions *BrowserSessionManager,
	ambient, tab string,
) (context.Context, context.CancelFunc, error) {
	revoked, remaining, err := sessions.sessionLifetime(ambient, tab)
	if err != nil {
		return nil, nil, err
	}
	ctx, cancel := context.WithCancel(parent)
	timer := time.AfterFunc(remaining, cancel)
	go func() {
		select {
		case <-revoked:
			cancel()
		case <-ctx.Done():
		}
		timer.Stop()
	}()
	return ctx, cancel, nil
}

// browserReviewJob is an explicit presentation allowlist. Storage jobs carry
// execution metadata such as reusable session IDs,
// resolved panel configuration, worker ownership, and checkout paths. Those
// fields are useful to the loopback CLI API but must never cross the browser
// listener boundary merely because a field was added to storage.ReviewJob.
// CommandLine is included only for owner-local sessions because arbitrary agent
// arguments can contain credentials. Error is populated only for failed jobs
// so the Review tab can explain missing output.
type browserReviewJob struct {
	Readable         bool                   `json:"readable"`
	ID               int64                  `json:"id"`
	RepoID           int64                  `json:"repo_id"`
	CommitID         *int64                 `json:"commit_id,omitempty"`
	GitRef           string                 `json:"git_ref"`
	Branch           string                 `json:"branch,omitempty"`
	Agent            string                 `json:"agent"`
	Model            string                 `json:"model,omitempty"`
	Provider         string                 `json:"provider,omitempty"`
	Reasoning        string                 `json:"reasoning,omitempty"`
	CommandLine      string                 `json:"command_line,omitempty"`
	JobType          string                 `json:"job_type"`
	Status           storage.JobStatus      `json:"status"`
	Error            string                 `json:"error,omitempty"`
	EnqueuedAt       time.Time              `json:"enqueued_at"`
	StartedAt        *time.Time             `json:"started_at,omitempty"`
	FinishedAt       *time.Time             `json:"finished_at,omitempty"`
	Prompt           string                 `json:"prompt,omitempty"`
	RetryCount       int                    `json:"retry_count"`
	Agentic          bool                   `json:"agentic"`
	AgentInvoked     bool                   `json:"agent_invoked,omitempty"`
	PromptPrebuilt   bool                   `json:"prompt_prebuilt"`
	ReviewType       string                 `json:"review_type,omitempty"`
	PatchID          string                 `json:"patch_id,omitempty"`
	OutputPrefix     string                 `json:"output_prefix,omitempty"`
	SkipReason       string                 `json:"skip_reason,omitempty"`
	Source           string                 `json:"source,omitempty"`
	ParentJobID      *int64                 `json:"parent_job_id,omitempty"`
	MinSeverity      string                 `json:"min_severity,omitempty"`
	PanelRunUUID     *uuid.UUID             `json:"panel_run_uuid,omitempty"`
	PanelRole        string                 `json:"panel_role,omitempty"`
	PanelName        string                 `json:"panel_name,omitempty"`
	PanelMemberName  string                 `json:"panel_member_name,omitempty"`
	PanelMemberIndex int                    `json:"panel_member_index,omitempty"`
	NonVoting        bool                   `json:"non_voting,omitempty"`
	TokenUsage       string                 `json:"token_usage,omitempty"`
	UUID             *uuid.UUID             `json:"uuid,omitempty"`
	RepoPath         string                 `json:"repo_path,omitempty"`
	RepoName         string                 `json:"repo_name,omitempty"`
	CommitSubject    string                 `json:"commit_subject,omitempty"`
	Closed           *bool                  `json:"closed,omitempty"`
	Verdict          *string                `json:"verdict,omitempty"`
	PanelSummary     *storage.PanelSummary  `json:"panel_summary,omitempty"`
	FindingCounts    *storage.FindingCounts `json:"finding_counts,omitempty"`
}

// browserTokenUsage is the numeric presentation subset of persisted token
// usage. The storage envelope also carries resumable agent identifiers and
// collection cursors, which must remain confined to the loopback API.
type browserTokenUsage struct {
	InputTokens         *int64   `json:"input_tokens,omitempty"`
	CachedInputTokens   *int64   `json:"cached_input_tokens,omitempty"`
	CacheCreationTokens *int64   `json:"cache_creation_tokens,omitempty"`
	OutputTokens        *int64   `json:"total_output_tokens,omitempty"`
	PeakContextTokens   *int64   `json:"peak_context_tokens,omitempty"`
	CostUSD             *float64 `json:"cost_usd,omitempty"`
	HasCost             bool     `json:"has_cost,omitempty"`
	// CostPartial is set when CostUSD misses a provider session.
	CostPartial bool `json:"cost_partial,omitzero"`
}

type browserJobsResponse struct {
	Jobs          []browserReviewJob `json:"jobs"`
	HasMore       bool               `json:"has_more"`
	NextCursor    *string            `json:"next_cursor"`
	Stats         *storage.JobStats  `json:"stats,omitempty"`
	FilteredStats *storage.JobStats  `json:"filtered_stats,omitempty"`
}

type browserReviewResponse struct {
	ID          int64             `json:"id"`
	JobID       int64             `json:"job_id"`
	Agent       string            `json:"agent"`
	Prompt      string            `json:"prompt"`
	Output      string            `json:"output"`
	CreatedAt   time.Time         `json:"created_at"`
	Closed      bool              `json:"closed"`
	VerdictBool *int              `json:"verdict_bool,omitempty"`
	Job         *browserReviewJob `json:"job,omitempty"`
}

func projectBrowserReviewJob(job storage.ReviewJob, principal BrowserPrincipal) browserReviewJob {
	commandLine := ""
	if principal.Local {
		commandLine = job.CommandLine
	}
	errorMessage := ""
	if job.Status == storage.JobStatusFailed {
		errorMessage = job.Error
	}
	displayPrompt := job.Prompt
	if job.IsFixJob() {
		displayPrompt = prompt.DisplayFixPlanPrompt(displayPrompt)
	}
	return browserReviewJob{
		Readable: job.IsReadableReview(),
		ID:       job.ID, RepoID: job.RepoID, CommitID: job.CommitID,
		GitRef: job.GitRef, Branch: job.Branch, Agent: job.Agent,
		Model: job.Model, Provider: job.Provider, Reasoning: job.Reasoning,
		CommandLine: commandLine,
		JobType:     job.JobType, Status: job.Status, Error: errorMessage,
		EnqueuedAt: job.EnqueuedAt, StartedAt: job.StartedAt,
		FinishedAt: job.FinishedAt, Prompt: displayPrompt,
		RetryCount: job.RetryCount, Agentic: job.Agentic,
		PromptPrebuilt: job.PromptPrebuilt, ReviewType: job.ReviewType,
		PatchID: job.PatchID, OutputPrefix: job.OutputPrefix,
		SkipReason: job.SkipReason, Source: job.Source, ParentJobID: job.ParentJobID,
		MinSeverity: job.MinSeverity, PanelRunUUID: job.PanelRunUUID,
		PanelRole: job.PanelRole, PanelName: job.PanelName,
		PanelMemberName: job.PanelMemberName, PanelMemberIndex: job.PanelMemberIndex,
		NonVoting: job.NonVoting, AgentInvoked: job.AgentInvoked,
		TokenUsage: projectBrowserTokenUsage(job.TokenUsage), UUID: job.UUID,
		RepoPath: job.RepoPath,
		RepoName: job.RepoName, CommitSubject: job.CommitSubject, Closed: job.Closed,
		Verdict: job.Verdict, PanelSummary: job.PanelSummary,
		FindingCounts: job.FindingCounts,
	}
}

func projectBrowserTokenUsage(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	usage, err := decodeBrowserTokenUsage(raw)
	if err != nil {
		return ""
	}
	if usage.InputTokens == nil && usage.CachedInputTokens == nil &&
		usage.CacheCreationTokens == nil && usage.OutputTokens == nil &&
		usage.PeakContextTokens == nil && usage.CostUSD == nil && !usage.HasCost {
		return ""
	}
	projected, err := json.Marshal(usage)
	if err != nil {
		return ""
	}
	return string(projected)
}

// decodeBrowserTokenUsage judges cost completeness from the stored usage,
// because the projection drops the session identifiers it depends on.
func decodeBrowserTokenUsage(raw string) (browserTokenUsage, error) {
	var usage browserTokenUsage
	if err := json.Unmarshal([]byte(raw), &usage); err != nil {
		return usage, err
	}
	stored := tokens.ParseJSON(raw)
	usage.CostPartial = usage.HasCost && stored != nil && !stored.CostComplete()
	return usage, nil
}

func serveBrowserJobs(w http.ResponseWriter, request *http.Request, core http.Handler) {
	principal, _ := BrowserPrincipalFromContext(request.Context())
	serveProjectedBrowserJSON(w, request, core, func(data []byte) (any, error) {
		var source struct {
			Jobs          []storage.ReviewJob `json:"jobs"`
			HasMore       bool                `json:"has_more"`
			NextCursor    *string             `json:"next_cursor"`
			Stats         *storage.JobStats   `json:"stats,omitempty"`
			FilteredStats *storage.JobStats   `json:"filtered_stats,omitempty"`
		}
		if err := json.Unmarshal(data, &source); err != nil {
			return nil, err
		}
		jobs := make([]browserReviewJob, len(source.Jobs))
		for i := range source.Jobs {
			jobs[i] = projectBrowserReviewJob(source.Jobs[i], principal)
		}
		return browserJobsResponse{
			Jobs: jobs, HasMore: source.HasMore, NextCursor: source.NextCursor,
			Stats: source.Stats, FilteredStats: source.FilteredStats,
		}, nil
	})
}

func serveBrowserReview(w http.ResponseWriter, request *http.Request, core http.Handler) {
	principal, _ := BrowserPrincipalFromContext(request.Context())
	serveProjectedBrowserJSON(w, request, core, func(data []byte) (any, error) {
		var source *storage.Review
		if err := json.Unmarshal(data, &source); err != nil {
			return nil, err
		}
		if source == nil {
			return nil, nil
		}
		projected := browserReviewResponse{
			ID: source.ID, JobID: source.JobID, Agent: source.Agent,
			Prompt: source.Prompt, Output: source.Output, CreatedAt: source.CreatedAt,
			Closed: source.Closed, VerdictBool: source.VerdictBool,
		}
		if source.Job != nil {
			job := projectBrowserReviewJob(*source.Job, principal)
			projected.Job = &job
		}
		return projected, nil
	})
}

type browserResponseCapture struct {
	header http.Header
	body   bytes.Buffer
	status int
}

func newBrowserResponseCapture() *browserResponseCapture {
	return &browserResponseCapture{header: make(http.Header)}
}

func (capture *browserResponseCapture) Header() http.Header { return capture.header }

func (capture *browserResponseCapture) WriteHeader(status int) {
	if capture.status == 0 {
		capture.status = status
	}
}

func (capture *browserResponseCapture) Write(data []byte) (int, error) {
	if capture.status == 0 {
		capture.status = http.StatusOK
	}
	return capture.body.Write(data)
}

func serveProjectedBrowserJSON(
	w http.ResponseWriter,
	request *http.Request,
	core http.Handler,
	project func([]byte) (any, error),
) {
	capture := newBrowserResponseCapture()
	core.ServeHTTP(capture, request)
	status := capture.status
	if status == 0 {
		status = http.StatusOK
	}
	if status < http.StatusOK || status >= http.StatusMultipleChoices {
		copyBrowserResponse(w, capture.header, status, capture.body.Bytes())
		return
	}
	value, err := project(capture.body.Bytes())
	if err != nil {
		writeBrowserError(w, http.StatusInternalServerError, "browser_response_invalid")
		return
	}
	copyBrowserHeaders(w.Header(), capture.header)
	w.Header().Del("Content-Length")
	writeBrowserJSON(w, status, value)
}

func copyBrowserResponse(w http.ResponseWriter, header http.Header, status int, body []byte) {
	copyBrowserHeaders(w.Header(), header)
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

func copyBrowserHeaders(destination, source http.Header) {
	for key, values := range source {
		for _, value := range values {
			destination.Add(key, value)
		}
	}
}

// For a list of origins the validated browser scheme can differ from the
// advertised URL. The connection from the reverse proxy is always plain HTTP.
func (p BrowserPolicy) setCookie(w http.ResponseWriter, request *http.Request, cookie *http.Cookie) {
	if p.matchOriginHost {
		scheme, _, _ := strings.Cut(request.Header.Get("Origin"), "://")
		cookie.Secure = strings.EqualFold(scheme, "https")
	}
	http.SetCookie(w, cookie)
}

func handleBrowserSession(w http.ResponseWriter, request *http.Request, policy BrowserPolicy, sessions *BrowserSessionManager) {
	switch {
	case request.Method == http.MethodPost && request.URL.Path == "/api/ui/session/login":
		if err := policy.ValidateOrigin(request); err != nil {
			writeBrowserError(w, http.StatusForbidden, "invalid_origin")
			return
		}
		var login WebLoginRequest
		if !readBrowserJSON(w, request, &login) {
			return
		}
		principal := BrowserPrincipal{}
		if sessions.authKeyLogin && policy.allowsLocalRequest(request) {
			principal.Local = true
		}
		credentials, err := sessions.login(login.Token, principal)
		if err != nil {
			if limited, ok := errors.AsType[*WebLoginRateLimitError](err); ok {
				seconds := max(1, int((limited.RetryAfter+time.Second-1)/time.Second))
				w.Header().Set("Retry-After", strconv.Itoa(seconds))
				writeBrowserError(w, http.StatusTooManyRequests, "login_rate_limited")
				return
			}
			writeBrowserError(w, http.StatusUnauthorized, "web_session_required")
			return
		}
		policy.setCookie(w, request, sessions.Cookie(credentials.Ambient))
		writeBrowserCredentials(w, credentials)
	case request.Method == http.MethodPost && request.URL.Path == "/api/ui/session/bootstrap":
		if !browserBootstrapOriginAllowed(request, policy) {
			writeBrowserError(w, http.StatusForbidden, "invalid_origin")
			return
		}
		if !strings.HasPrefix(strings.ToLower(request.Header.Get("Content-Type")), "application/json") {
			writeBrowserError(w, http.StatusUnsupportedMediaType, "invalid_request")
			return
		}
		cookie, cookieErr := request.Cookie(sessions.CookieName())
		var credentials SessionCredentials
		err := ErrWebSessionRequired
		if cookieErr == nil {
			credentials, err = sessions.Bootstrap(cookie.Value)
		}
		// A missing or stale cookie gets the same session a fresh request would.
		if errors.Is(err, ErrWebSessionRequired) {
			switch {
			case policy.AllowsLocalSession(request):
				credentials, err = sessions.NewLocalSession()
			case policy.AllowsProxySession(request):
				credentials, err = sessions.NewProxySession()
			default:
				err = ErrWebSessionRequired
			}
			if err == nil {
				http.SetCookie(w, sessions.Cookie(credentials.Ambient))
			}
		}
		if err != nil {
			writeBrowserError(w, http.StatusUnauthorized, "web_session_required")
			return
		}
		writeBrowserCredentials(w, credentials)
	case request.Method == http.MethodDelete && request.URL.Path == "/api/ui/session":
		if err := policy.ValidateOrigin(request); err != nil {
			writeBrowserError(w, http.StatusForbidden, "invalid_origin")
			return
		}
		_, ambient, tab, err := authenticateBrowserRequest(request, sessions)
		if err != nil {
			writeBrowserError(w, http.StatusUnauthorized, "web_session_required")
			return
		}
		if err := sessions.CheckCSRF(tab, request.Header.Get(WebCSRFHeader)); err != nil {
			writeBrowserError(w, http.StatusForbidden, "csrf_invalid")
			return
		}
		sessions.Logout(ambient)
		policy.setCookie(w, request, sessions.ExpiredCookie())
		w.WriteHeader(http.StatusNoContent)
	case request.Method == http.MethodGet && request.URL.Path == "/api/ui/session":
		writeBrowserSessionStatus(w, request, policy, sessions)
	default:
		http.NotFound(w, request)
	}
}

func browserBootstrapOriginAllowed(request *http.Request, policy BrowserPolicy) bool {
	if request.Header.Get("Origin") == "" {
		return policy.AllowsLocalSession(request) &&
			!strings.EqualFold(strings.TrimSpace(request.Header.Get("Sec-Fetch-Site")), "cross-site")
	}
	if policy.ValidateOrigin(request) != nil {
		return false
	}
	_, sitePresent := request.Header["Sec-Fetch-Site"]
	_, modePresent := request.Header["Sec-Fetch-Mode"]
	_, destPresent := request.Header["Sec-Fetch-Dest"]
	if !sitePresent && !modePresent && !destPresent && policy.matchOriginHost && policy.authentication == "token" {
		scheme, authority, _ := strings.Cut(request.Header.Get("Origin"), "://")
		return strings.EqualFold(scheme, "http") && !isLoopbackAuthority(authority)
	}
	return request.Header.Get("Sec-Fetch-Site") == "same-origin" &&
		request.Header.Get("Sec-Fetch-Mode") == "cors" &&
		request.Header.Get("Sec-Fetch-Dest") == "empty"
}

func authenticateBrowserRequest(request *http.Request, sessions *BrowserSessionManager) (BrowserPrincipal, string, string, error) {
	cookie, err := request.Cookie(sessions.CookieName())
	if err != nil {
		return BrowserPrincipal{}, "", "", ErrWebSessionRequired
	}
	tab := request.Header.Get(WebSessionHeader)
	principal, err := sessions.Authenticate(cookie.Value, tab)
	return principal, cookie.Value, tab, err
}

func writeBrowserSessionStatus(w http.ResponseWriter, request *http.Request, policy BrowserPolicy, sessions *BrowserSessionManager) {
	status := WebSessionStatus{Authentication: policy.authentication}
	principal, ambient, tab, err := authenticateBrowserRequest(request, sessions)
	if err == nil {
		status.Authenticated = true
		capabilities := webSessionCapabilities(principal)
		status.Capabilities = &capabilities
		if expiry, expiryErr := sessions.SessionExpiry(ambient, tab); expiryErr == nil {
			status.ExpiresAt = &expiry
		}
	}
	writeBrowserJSON(w, http.StatusOK, status)
}

func writeBrowserCredentials(w http.ResponseWriter, credentials SessionCredentials) {
	writeBrowserJSON(w, http.StatusOK, WebSessionCredentials{
		Session: credentials.Tab, CSRF: credentials.CSRF, ExpiresAt: credentials.Expires,
		Capabilities: webSessionCapabilities(credentials.Principal),
	})
}

func webSessionCapabilities(principal BrowserPrincipal) WebSessionCapabilities {
	return WebSessionCapabilities{
		CancelAnyJob: principal.Local, CancelReviewJob: true, RerunJob: principal.Local, EditSettings: principal.Local,
	}
}

func readBrowserJSON(w http.ResponseWriter, request *http.Request, destination any) bool {
	if !strings.HasPrefix(strings.ToLower(request.Header.Get("Content-Type")), "application/json") {
		writeBrowserError(w, http.StatusUnsupportedMediaType, "invalid_request")
		return false
	}
	decoder := jsontext.NewDecoder(http.MaxBytesReader(w, request.Body, 64<<10))
	if err := json.UnmarshalDecode(decoder, destination, json.RejectUnknownMembers(true)); err != nil {
		writeBrowserError(w, http.StatusBadRequest, "invalid_request")
		return false
	}
	return true
}

func writeBrowserJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "private, no-store")
	w.WriteHeader(status)
	_ = json.MarshalWrite(w, value, responseJSONOptions)
}

func writeBrowserError(w http.ResponseWriter, status int, code string) {
	writeBrowserJSON(w, status, map[string]string{"error": code})
}

func isBrowserOpenAPIPath(path string) bool {
	return path == "/openapi.json" || path == "/openapi.yaml" || strings.HasPrefix(path, "/schemas/")
}
