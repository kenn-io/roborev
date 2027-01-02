package daemon

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon/browser"
	"go.kenn.io/roborev/internal/daemon/daemontest"
	"go.kenn.io/roborev/internal/daemon/jobtest"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

func TestProjectBrowserReviewJobKeepsFindingCounts(t *testing.T) {
	t.Parallel()
	counts := &storage.FindingCounts{Critical: 1, High: 2, Medium: 3, Low: 4}
	job := storage.ReviewJob{JobType: storage.JobTypeReview, FindingCounts: counts}

	body, err := json.Marshal(projectBrowserReviewJob(job, browser.BrowserPrincipal{}))
	require.NoError(t, err)

	var decoded struct {
		FindingCounts *storage.FindingCounts `json:"finding_counts"`
	}
	require.NoError(t, json.Unmarshal(body, &decoded))
	assert.Equal(t, counts, decoded.FindingCounts)
}

func TestProjectBrowserReviewJobRedactsURLCredentials(t *testing.T) {
	t.Parallel()
	job := storage.ReviewJob{
		JobType:     storage.JobTypeReview,
		Status:      storage.JobStatusFailed,
		Model:       "sonnet@https://user:msecret@proxy.example.com/v1",
		CommandLine: "claude --model sonnet@https://user:csecret@proxy.example.com/v1",
		Error:       "dial https://user:esecret@proxy.example.com/v1 failed",
		SkipReason:  "skipped via https://user:ssecret@proxy.example.com/v1",
	}

	projected := projectBrowserReviewJob(job, browser.BrowserPrincipal{Local: true})
	assert.NotContains(t, projected.Model, "msecret")
	assert.Contains(t, projected.Model, "https://REDACTED@proxy.example.com/v1")
	assert.NotContains(t, projected.CommandLine, "csecret")
	assert.Contains(t, projected.CommandLine, "https://REDACTED@proxy.example.com/v1")
	assert.NotContains(t, projected.Error, "esecret")
	assert.Contains(t, projected.Error, "https://REDACTED@proxy.example.com/v1")
	assert.NotContains(t, projected.SkipReason, "ssecret")
	assert.Contains(t, projected.SkipReason, "https://REDACTED@proxy.example.com/v1")
}

func newBrowserHandlerFixture(t *testing.T, authToken string) (http.Handler, *browser.BrowserSessionManager) {
	t.Helper()
	core := http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"path":"` + request.URL.Path + `"}`))
	})
	return newBrowserHandlerFixtureWithCore(t, authToken, core)
}

func newBrowserHandlerFixtureWithCore(
	t *testing.T, authToken string, core http.Handler,
) (http.Handler, *browser.BrowserSessionManager) {
	return newBrowserHandlerFixtureWithCoreAndTTLAndBasePath(t, authToken, core, 0, "")
}

func newBrowserHandlerFixtureWithCoreAndTTL(
	t *testing.T, authToken string, core http.Handler, ttl time.Duration,
) (http.Handler, *browser.BrowserSessionManager) {
	return newBrowserHandlerFixtureWithCoreAndTTLAndBasePath(t, authToken, core, ttl, "")
}

func newBrowserHandlerFixtureWithCoreAndTTLAndBasePath(
	t *testing.T, authToken string, core http.Handler, ttl time.Duration, basePath string,
) (http.Handler, *browser.BrowserSessionManager) {
	t.Helper()
	authentication := "local"
	if authToken != "" {
		authentication = "token"
	}
	policy, err := browser.NewBrowserPolicy(browser.BrowserEndpoint{
		Address:        "127.0.0.1:7374",
		Origin:         "http://127.0.0.1:7374",
		Enabled:        true,
		Authentication: authentication,
	}, "")
	require.NoError(t, err)
	sessions, err := browser.NewBrowserSessionManager(browser.BrowserSessionConfig{
		Origin:     "http://127.0.0.1:7374",
		AuthToken:  authToken,
		AllowLocal: authToken == "",
		CookiePath: joinBrowserPath(basePath, "/"),
		TTL:        ttl,
		Entropy:    rand.Reader,
		Clock:      time.Now,
	})
	require.NoError(t, err)
	static := http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte("shell"))
	})
	server := &Server{}
	handler, err := server.newBrowserHandler(core, static, policy, sessions, basePath)
	require.NoError(t, err)
	return handler, sessions
}

func newProxyBrowserHandlerFixture(t *testing.T, basePath string) (http.Handler, *browser.BrowserSessionManager) {
	t.Helper()
	policy, err := browser.NewBrowserPolicy(browser.BrowserEndpoint{
		Address:        "127.0.0.1:7374",
		Origin:         "https://reviews.example.com",
		Enabled:        true,
		Authentication: "proxy",
	}, "")
	require.NoError(t, err)
	sessions, err := browser.NewBrowserSessionManager(browser.BrowserSessionConfig{
		Origin:     "https://reviews.example.com",
		AllowProxy: true,
		CookiePath: joinBrowserPath(basePath, "/"),
		Entropy:    rand.Reader,
		Clock:      time.Now,
	})
	require.NoError(t, err)
	core := http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"path":"` + request.URL.Path + `"}`))
	})
	static := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte("shell"))
	})
	handler, err := (&Server{}).newBrowserHandler(core, static, policy, sessions, basePath)
	require.NoError(t, err)
	return handler, sessions
}

func TestBrowserHandlerNormalizesPrefixedRequests(t *testing.T) {
	core := http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		_, _ = w.Write([]byte(request.URL.Path))
	})
	handler, sessions := newBrowserHandlerFixtureWithCoreAndTTLAndBasePath(
		t, daemontest.BrowserAuthToken, core, 0, "/roborev-ci",
	)

	request := authenticatedBrowserRequest(t, sessions, http.MethodGet, "/roborev-ci/api/status")
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	assert.Equal(t, http.StatusOK, recorder.Code)
	assert.Equal(t, "/api/status", recorder.Body.String())
}

func TestBrowserHandlerRedirectsBarePrefixedPath(t *testing.T) {
	handler, _ := newBrowserHandlerFixtureWithCoreAndTTLAndBasePath(
		t, daemontest.BrowserAuthToken, http.NotFoundHandler(), 0, "/roborev-ci",
	)
	request := browserRequest(t.Context(), http.MethodGet, "/roborev-ci", nil)
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	assert.Equal(t, http.StatusPermanentRedirect, recorder.Code)
	assert.Equal(t, "/roborev-ci/", recorder.Header().Get("Location"))
}

func TestBrowserHandlerRejectsPathsOutsidePrefix(t *testing.T) {
	coreCalled := false
	core := http.HandlerFunc(func(http.ResponseWriter, *http.Request) { coreCalled = true })
	handler, _ := newBrowserHandlerFixtureWithCoreAndTTLAndBasePath(
		t, daemontest.BrowserAuthToken, core, 0, "/roborev-ci",
	)
	request := browserRequest(t.Context(), http.MethodGet, "/roborev-cinema/api/status", nil)
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	assert.Equal(t, http.StatusNotFound, recorder.Code)
	assert.False(t, coreCalled)
}

func authenticatedBrowserRequest(
	t *testing.T, sessions *browser.BrowserSessionManager, method, path string,
) *http.Request {
	t.Helper()
	credentials, err := sessions.Login(daemontest.BrowserAuthToken)
	require.NoError(t, err)
	request := browserRequest(t.Context(), method, path, nil)
	request.AddCookie(sessions.Cookie(credentials.Ambient))
	request.Header.Set(daemonapi.WebSessionHeader, credentials.Tab)
	return request
}

func authenticatedBrowserMutationRequest(
	t *testing.T, sessions *browser.BrowserSessionManager, path string, body any,
) *http.Request {
	t.Helper()
	credentials, err := sessions.Login(daemontest.BrowserAuthToken)
	require.NoError(t, err)
	request := browserRequest(t.Context(), http.MethodPost, path, body)
	request.AddCookie(sessions.Cookie(credentials.Ambient))
	request.Header.Set(daemonapi.WebSessionHeader, credentials.Tab)
	request.Header.Set(daemonapi.WebCSRFHeader, credentials.CSRF)
	return request
}

func browserRequest(ctx context.Context, method, path string, body any) *http.Request {
	var data []byte
	if body != nil {
		data, _ = json.Marshal(body)
	}
	request := httptest.NewRequestWithContext(ctx, method, "http://127.0.0.1:7374"+path, bytes.NewReader(data))
	request.Host = "127.0.0.1:7374"
	request.RemoteAddr = "127.0.0.1:50000"
	request.Header.Set("Origin", "http://127.0.0.1:7374")
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	return request
}

func proxyBrowserRequest(ctx context.Context, method, path string, body any) *http.Request {
	request := browserRequest(ctx, method, path, body)
	request.Host = "reviews.example.com"
	request.Header.Set("Origin", "https://reviews.example.com")
	request.Header.Set("Sec-Fetch-Site", "same-origin")
	request.Header.Set("Sec-Fetch-Mode", "cors")
	request.Header.Set("Sec-Fetch-Dest", "empty")
	request.Header.Set("X-Forwarded-For", "192.0.2.1")
	return request
}

func TestBrowserHandlerProxyBootstrapCreatesRemoteSession(t *testing.T) {
	handler, sessions := newProxyBrowserHandlerFixture(t, "/reviews")
	request := proxyBrowserRequest(
		t.Context(),
		http.MethodPost, "/reviews/api/ui/session/bootstrap", map[string]any{},
	)
	recorder := httptest.NewRecorder()

	handler.ServeHTTP(recorder, request)

	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	var credentials daemonapi.WebSessionCredentials
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &credentials))
	assert.NotEmpty(t, credentials.Session)
	assert.NotEmpty(t, credentials.CSRF)
	assert.Equal(t, daemonapi.WebSessionCapabilities{
		CancelAnyJob: false, CancelReviewJob: true, RerunJob: false,
	}, credentials.Capabilities)
	cookies := recorder.Result().Cookies()
	require.Len(t, cookies, 1)
	assert.Equal(t, sessions.CookieName(), cookies[0].Name)
	assert.Equal(t, "/reviews/", cookies[0].Path)

	mutation := proxyBrowserRequest(t.Context(), http.MethodPost, "/reviews/api/comment", map[string]any{})
	mutation.AddCookie(cookies[0])
	mutation.Header.Set(daemonapi.WebSessionHeader, credentials.Session)
	mutationRecorder := httptest.NewRecorder()
	handler.ServeHTTP(mutationRecorder, mutation)
	assert.Equal(t, http.StatusForbidden, mutationRecorder.Code)
}

func TestBrowserHandlerProxyBootstrapRejectsInvalidRequestShape(t *testing.T) {
	tests := []struct {
		name       string
		wantStatus int
		mutate     func(*http.Request)
	}{
		{name: "loopback host", wantStatus: http.StatusUnauthorized, mutate: func(request *http.Request) { request.Host = "127.0.0.1:7374" }},
		{name: "forged origin", wantStatus: http.StatusForbidden, mutate: func(request *http.Request) { request.Header.Set("Origin", "https://attacker.example") }},
		{name: "missing origin", wantStatus: http.StatusForbidden, mutate: func(request *http.Request) { request.Header.Del("Origin") }},
		{name: "cross-site fetch", wantStatus: http.StatusForbidden, mutate: func(request *http.Request) { request.Header.Set("Sec-Fetch-Site", "cross-site") }},
		{name: "missing forwarding header", wantStatus: http.StatusUnauthorized, mutate: func(request *http.Request) { request.Header.Del("X-Forwarded-For") }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			handler, _ := newProxyBrowserHandlerFixture(t, "")
			request := proxyBrowserRequest(t.Context(), http.MethodPost, "/api/ui/session/bootstrap", map[string]any{})
			tt.mutate(request)
			recorder := httptest.NewRecorder()

			handler.ServeHTTP(recorder, request)

			assert.Equal(t, tt.wantStatus, recorder.Code)
			assert.Empty(t, recorder.Header().Values("Set-Cookie"))
		})
	}
}

func TestBrowserHandlerBootstrapStaleCookie(t *testing.T) {
	tests := []struct {
		name      string
		authToken string
		proxy     bool
		want      int
	}{
		{name: "local session renews", want: http.StatusOK},
		{name: "proxy session renews", proxy: true, want: http.StatusOK},
		{name: "token session requires login", authToken: daemontest.BrowserAuthToken, want: http.StatusUnauthorized},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			handler, sessions := newBrowserHandlerFixture(t, tt.authToken)
			request := browserRequest(t.Context(), http.MethodPost, "/api/ui/session/bootstrap", map[string]any{})
			if tt.proxy {
				handler, sessions = newProxyBrowserHandlerFixture(t, "")
				request = proxyBrowserRequest(t.Context(), http.MethodPost, "/api/ui/session/bootstrap", map[string]any{})
			}
			request.Header.Set("Sec-Fetch-Site", "same-origin")
			request.Header.Set("Sec-Fetch-Mode", "cors")
			request.Header.Set("Sec-Fetch-Dest", "empty")
			request.AddCookie(sessions.Cookie("stale-ambient-session"))
			recorder := httptest.NewRecorder()

			handler.ServeHTTP(recorder, request)

			assert.Equal(t, tt.want, recorder.Code)
			if tt.want == http.StatusOK {
				require.Len(t, recorder.Result().Cookies(), 1)
			}
			for _, cookie := range recorder.Result().Cookies() {
				assert.NotEqual(t, "stale-ambient-session", cookie.Value)
			}
		})
	}
}

func TestBrowserHandlerProxySessionStatus(t *testing.T) {
	handler, _ := newProxyBrowserHandlerFixture(t, "/reviews")
	request := proxyBrowserRequest(t.Context(), http.MethodGet, "/reviews/api/ui/session", nil)
	recorder := httptest.NewRecorder()

	handler.ServeHTTP(recorder, request)

	assert.Equal(t, http.StatusOK, recorder.Code)
	assert.JSONEq(t, `{"authentication":"proxy","authenticated":false}`, recorder.Body.String())
}

func TestBrowserHandlerHostRunsBeforeAuthentication(t *testing.T) {
	handler, _ := newBrowserHandlerFixture(t, daemontest.BrowserAuthToken)
	request := browserRequest(t.Context(), http.MethodGet, "/api/status", nil)
	request.Host = "attacker.test"
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	assert.Equal(t, http.StatusBadRequest, recorder.Code)
	assert.JSONEq(t, `{"error":"invalid_host"}`, recorder.Body.String())
}

func TestBrowserHandlerLoginBootstrapAndAuthenticatedRoutes(t *testing.T) {
	handler, sessions := newBrowserHandlerFixture(t, daemontest.BrowserAuthToken)
	login := browserRequest(t.Context(), http.MethodPost, "/api/ui/session/login", WebLoginRequest{Token: daemontest.BrowserAuthToken})
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, login)
	require.Equal(t, http.StatusOK, recorder.Code)
	var credentials daemonapi.WebSessionCredentials
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &credentials))
	assert.NotEmpty(t, credentials.Session)
	assert.NotEmpty(t, credentials.CSRF)
	var loginEnvelope struct {
		Capabilities map[string]bool `json:"capabilities"`
	}
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &loginEnvelope))
	assert.Equal(t, map[string]bool{
		"cancel_any_job":    false,
		"cancel_review_job": true,
		"rerun_job":         false,
		"edit_settings":     false,
	}, loginEnvelope.Capabilities)
	cookies := recorder.Result().Cookies()
	require.Len(t, cookies, 1)
	assert.Equal(t, sessions.CookieName(), cookies[0].Name)

	status := browserRequest(t.Context(), http.MethodGet, "/api/status", nil)
	status.AddCookie(cookies[0])
	status.Header.Set(daemonapi.WebSessionHeader, credentials.Session)
	statusRecorder := httptest.NewRecorder()
	handler.ServeHTTP(statusRecorder, status)
	assert.Equal(t, http.StatusOK, statusRecorder.Code)
	assert.Equal(t, "private, no-store", statusRecorder.Header().Get("Cache-Control"))

	analytics := browserRequest(t.Context(), http.MethodGet, "/api/ui/analytics", nil)
	unauthorizedAnalytics := httptest.NewRecorder()
	handler.ServeHTTP(unauthorizedAnalytics, analytics)
	assert.Equal(t, http.StatusUnauthorized, unauthorizedAnalytics.Code)
	analytics.AddCookie(cookies[0])
	analytics.Header.Set(daemonapi.WebSessionHeader, credentials.Session)
	authorizedAnalytics := httptest.NewRecorder()
	handler.ServeHTTP(authorizedAnalytics, analytics)
	assert.Equal(t, http.StatusOK, authorizedAnalytics.Code)

	bootstrap := browserRequest(t.Context(), http.MethodPost, "/api/ui/session/bootstrap", map[string]any{})
	bootstrap.AddCookie(cookies[0])
	bootstrap.Header.Set("Sec-Fetch-Site", "same-origin")
	bootstrap.Header.Set("Sec-Fetch-Mode", "cors")
	bootstrap.Header.Set("Sec-Fetch-Dest", "empty")
	bootstrapRecorder := httptest.NewRecorder()
	handler.ServeHTTP(bootstrapRecorder, bootstrap)
	assert.Equal(t, http.StatusOK, bootstrapRecorder.Code)
	assert.Empty(t, bootstrapRecorder.Header().Values("Set-Cookie"))
}

func TestBrowserHandlerCommandLineRequiresLocalSession(t *testing.T) {
	server, db, tempDir := newTestServer(t)
	repo, err := db.GetOrCreateRepo(tempDir)
	require.NoError(t, err)
	job, err := db.EnqueueJob(storage.EnqueueOpts{
		RepoID: repo.ID, GitRef: "HEAD", Agent: "codex", Reasoning: "thorough",
	})
	require.NoError(t, err)
	claimed, err := db.ClaimJob("fixture-worker")
	require.NoError(t, err)
	require.NotNil(t, claimed)
	require.Equal(t, job.ID, claimed.ID)

	const credential = "SYNTHETIC_PROVIDER_CREDENTIAL"
	codex := agent.NewCodexAgent("codex")
	codex.ConfigOverrides = (config.CodexConfig{Config: map[string]any{
		"model_providers": map[string]any{
			"fixture": map[string]any{
				"http_headers": map[string]any{"Authorization": "Bearer " + credential},
			},
		},
	}}).ConfigOverrideArgs()
	command := codex.CommandLine()
	require.Contains(t, command, credential)
	require.NoError(t, db.MarkJobAgentInvoked(job.ID, "fixture-worker", command))
	require.NoError(t, testutil.CompleteReviewFixture(db, job.ID, "codex", "Review this change", "No findings."))

	for _, mode := range []string{"local", "token", "proxy"} {
		t.Run(mode, func(t *testing.T) {
			origin := "http://127.0.0.1:7374"
			newRequest := browserRequest
			if mode == "proxy" {
				origin = "https://reviews.example.com"
				newRequest = proxyBrowserRequest
			}
			policy, err := browser.NewBrowserPolicy(browser.BrowserEndpoint{
				Address: "127.0.0.1:7374", Origin: origin, Enabled: true, Authentication: mode,
			}, "")
			require.NoError(t, err)
			sessionConfig := browser.BrowserSessionConfig{
				Origin: origin, AllowLocal: mode == "local", AllowProxy: mode == "proxy", Entropy: rand.Reader,
			}
			if mode == "token" {
				sessionConfig.AuthToken = daemontest.BrowserAuthToken
			}
			sessions, err := browser.NewBrowserSessionManager(sessionConfig)
			require.NoError(t, err)
			handler, err := server.newBrowserHandler(server.httpServer.Handler, http.NotFoundHandler(), policy, sessions, "")
			require.NoError(t, err)
			login := newRequest(t.Context(), http.MethodPost, "/api/ui/session/bootstrap", map[string]any{})
			if mode == "token" {
				login = newRequest(t.Context(), http.MethodPost, "/api/ui/session/login", WebLoginRequest{Token: daemontest.BrowserAuthToken})
			}
			login.Header.Set("Sec-Fetch-Site", "same-origin")
			login.Header.Set("Sec-Fetch-Mode", "cors")
			login.Header.Set("Sec-Fetch-Dest", "empty")
			loginResponse := httptest.NewRecorder()
			handler.ServeHTTP(loginResponse, login)
			require.Equal(t, http.StatusOK, loginResponse.Code, loginResponse.Body.String())
			var session daemonapi.WebSessionCredentials
			require.NoError(t, json.Unmarshal(loginResponse.Body.Bytes(), &session))
			cookies := loginResponse.Result().Cookies()
			require.Len(t, cookies, 1)

			for _, path := range []string{"/api/jobs", fmt.Sprintf("/api/review?job_id=%d", job.ID)} {
				t.Run(path, func(t *testing.T) {
					assert := assert.New(t)
					request := newRequest(t.Context(), http.MethodGet, path, nil)
					request.AddCookie(cookies[0])
					request.Header.Set(daemonapi.WebSessionHeader, session.Session)
					response := httptest.NewRecorder()
					handler.ServeHTTP(response, request)
					require.Equal(t, http.StatusOK, response.Code, response.Body.String())
					var body struct {
						Jobs []storage.ReviewJob `json:"jobs"`
						Job  *storage.ReviewJob  `json:"job"`
					}
					require.NoError(t, json.Unmarshal(response.Body.Bytes(), &body))
					if path == "/api/jobs" {
						require.Len(t, body.Jobs, 1)
						body.Job = &body.Jobs[0]
					}
					require.NotNil(t, body.Job)
					assert.Equal(job.ID, body.Job.ID)
					assert.Equal("thorough", body.Job.Reasoning)
					if mode == "local" {
						assert.Equal(command, body.Job.CommandLine)
					} else {
						assert.NotContains(response.Body.String(), "command_line")
						assert.NotContains(response.Body.String(), credential)
					}
				})
			}
		})
	}
}

func TestBrowserHandlerOmitsInternalJobMetadata(t *testing.T) {
	const secret = "SENTINEL_BROWSER_SECRET"
	core := http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch request.URL.Path {
		case "/api/jobs":
			_, _ = w.Write([]byte(`{"jobs":[{"id":7,"repo_id":2,"git_ref":"HEAD","agent":"test","job_type":"review","status":"done","enqueued_at":"2026-01-02T03:04:05Z","retry_count":0,"agentic":false,"prompt_prebuilt":false,"repo_name":"example","command_line":"agent --model fixture-model","session_id":"` + secret + `","panel_member_config_json":"{\"token\":\"` + secret + `\"}","worker_id":"` + secret + `","worktree_path":"/tmp/` + secret + `"}],"has_more":false,"next_cursor":null}`))
		case "/api/review":
			_, _ = w.Write([]byte(`{"id":3,"job_id":7,"agent":"test","prompt":"review","output":"P","created_at":"2026-01-02T03:05:05Z","closed":false,"job":{"id":7,"repo_id":2,"git_ref":"HEAD","agent":"test","job_type":"review","status":"done","enqueued_at":"2026-01-02T03:04:05Z","retry_count":0,"agentic":false,"prompt_prebuilt":false,"command_line":"agent --model fixture-model","session_id":"` + secret + `","panel_member_config_json":"{\"token\":\"` + secret + `\"}"}}`))
		default:
			http.NotFound(w, request)
		}
	})
	handler, sessions := newBrowserHandlerFixtureWithCore(t, daemontest.BrowserAuthToken, core)

	for _, path := range []string{"/api/jobs", "/api/review"} {
		request := authenticatedBrowserRequest(t, sessions, http.MethodGet, path)
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, request)

		require.Equal(t, http.StatusOK, recorder.Code, path)
		assert.NotContains(t, recorder.Body.String(), secret, path)
		var body struct {
			Jobs []storage.ReviewJob `json:"jobs"`
			Job  *storage.ReviewJob  `json:"job"`
		}
		require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &body))
		if path == "/api/jobs" {
			require.Len(t, body.Jobs, 1)
			assert.Empty(t, body.Jobs[0].CommandLine)
		} else {
			require.NotNil(t, body.Job)
			assert.Empty(t, body.Job.CommandLine)
		}
		assert.NotContains(t, recorder.Body.String(), "session_id", path)
		assert.NotContains(t, recorder.Body.String(), "panel_member_config_json", path)
	}
}

func TestBrowserHandlerProjectsFailureReasonOnlyForFailedJobs(t *testing.T) {
	const failureReason = "agent process exited with status 1"
	core := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{
			"jobs": []map[string]any{
				{
					"id": 7, "repo_id": 2, "git_ref": "HEAD", "agent": "test",
					"job_type": "review", "status": "failed", "error": failureReason,
					"enqueued_at": "2026-01-02T03:04:05Z", "retry_count": 0,
					"agentic": false, "prompt_prebuilt": false,
				},
				{
					"id": 8, "repo_id": 2, "git_ref": "HEAD", "agent": "test",
					"job_type": "review", "status": "done", "error": "stale internal error",
					"enqueued_at": "2026-01-02T03:05:05Z", "retry_count": 0,
					"agentic": false, "prompt_prebuilt": false,
				},
			},
			"has_more": false, "next_cursor": nil,
		}))
	})
	handler, sessions := newBrowserHandlerFixtureWithCore(t, daemontest.BrowserAuthToken, core)
	request := authenticatedBrowserRequest(t, sessions, http.MethodGet, "/api/jobs")
	recorder := httptest.NewRecorder()

	handler.ServeHTTP(recorder, request)

	require.Equal(t, http.StatusOK, recorder.Code)
	var response struct {
		Jobs []map[string]any `json:"jobs"`
	}
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response))
	require.Len(t, response.Jobs, 2)
	assert.Equal(t, failureReason, response.Jobs[0]["error"])
	assert.NotContains(t, response.Jobs[1], "error")
}

func TestBrowserHandlerRejectsRawJobLogs(t *testing.T) {
	for _, path := range []string{"/api/job/log?job_id=7", "/api/job/invocations?job_id=7"} {
		t.Run(path, func(t *testing.T) {
			const secret = "SENTINEL_RAW_LOG_SESSION"
			coreCalled := false
			core := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				coreCalled = true
				_, _ = w.Write([]byte(`{"type":"thread.started","thread_id":"` + secret + `"}`))
			})
			handler, sessions := newBrowserHandlerFixtureWithCore(t, daemontest.BrowserAuthToken, core)
			request := authenticatedBrowserRequest(t, sessions, http.MethodGet, path)
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, request)
			assert.Equal(t, http.StatusNotFound, recorder.Code)
			assert.False(t, coreCalled)
			assert.NotContains(t, recorder.Body.String(), secret)
		})
	}
}

func TestBrowserHandlerProjectsSafeTokenUsage(t *testing.T) {
	const secret = "SENTINEL_TOKEN_USAGE_SESSION"
	unsafeUsage := `{"input_tokens":231582,"cached_input_tokens":189952,"cache_creation_tokens":1200,"total_output_tokens":2542,"peak_context_tokens":47248,"cost_usd":0.347212,"has_cost":true,"thread_id":"` + secret + `","metadata":{"session_id":"` + secret + `"}}`
	core := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jobs": []map[string]any{{
				"id": 7, "repo_id": 2, "git_ref": "HEAD", "agent": "test",
				"job_type": "review", "status": "done",
				"enqueued_at": "2026-01-02T03:04:05Z", "retry_count": 0,
				"agentic": false, "prompt_prebuilt": false, "token_usage": unsafeUsage,
			}},
			"has_more": false, "next_cursor": nil,
		})
	})
	handler, sessions := newBrowserHandlerFixtureWithCore(t, daemontest.BrowserAuthToken, core)
	request := authenticatedBrowserRequest(t, sessions, http.MethodGet, "/api/jobs")
	recorder := httptest.NewRecorder()

	handler.ServeHTTP(recorder, request)

	require.Equal(t, http.StatusOK, recorder.Code)
	assert.NotContains(t, recorder.Body.String(), secret)
	var response struct {
		Jobs []struct {
			TokenUsage string `json:"token_usage"`
		} `json:"jobs"`
	}
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response))
	require.Len(t, response.Jobs, 1)
	assert.JSONEq(t, `{
		"input_tokens": 231582,
		"cached_input_tokens": 189952,
		"cache_creation_tokens": 1200,
		"total_output_tokens": 2542,
		"peak_context_tokens": 47248,
		"cost_usd": 0.347212,
		"has_cost": true
	}`, response.Jobs[0].TokenUsage)
}

func TestBrowserHandlerRateLimitsRepeatedLoginAttempts(t *testing.T) {
	handler, _ := newBrowserHandlerFixture(t, daemontest.BrowserAuthToken)

	first := browserRequest(t.Context(), http.MethodPost, "/api/ui/session/login", WebLoginRequest{Token: "wrong"})
	firstResponse := httptest.NewRecorder()
	handler.ServeHTTP(firstResponse, first)
	require.Equal(t, http.StatusUnauthorized, firstResponse.Code)

	second := browserRequest(t.Context(), http.MethodPost, "/api/ui/session/login", WebLoginRequest{Token: "wrong"})
	secondResponse := httptest.NewRecorder()
	handler.ServeHTTP(secondResponse, second)
	assert.Equal(t, http.StatusTooManyRequests, secondResponse.Code)
	assert.Equal(t, "1", secondResponse.Header().Get("Retry-After"))
}

func TestBrowserHandlerCSRFAllowlistAndPublicShell(t *testing.T) {
	handler, sessions := newBrowserHandlerFixture(t, daemontest.BrowserAuthToken)
	credentials, err := sessions.Login(daemontest.BrowserAuthToken)
	require.NoError(t, err)

	mutation := browserRequest(t.Context(), http.MethodPost, "/api/job/cancel", map[string]int{"job_id": 7})
	mutation.AddCookie(sessions.Cookie(credentials.Ambient))
	mutation.Header.Set(daemonapi.WebSessionHeader, credentials.Tab)
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, mutation)
	assert.Equal(t, http.StatusForbidden, recorder.Code)

	mutation.Header.Set(daemonapi.WebCSRFHeader, credentials.CSRF)
	recorder = httptest.NewRecorder()
	handler.ServeHTTP(recorder, mutation)
	assert.Equal(t, http.StatusOK, recorder.Code)

	for _, path := range []string{"/api/shutdown", "/api/unknown", "/debug/pprof/", "/openapi.json"} {
		request := browserRequest(t.Context(), http.MethodGet, path, nil)
		recorder = httptest.NewRecorder()
		handler.ServeHTTP(recorder, request)
		assert.Equal(t, http.StatusNotFound, recorder.Code, path)
	}

	shell := browserRequest(t.Context(), http.MethodGet, "/reviews/7", nil)
	recorder = httptest.NewRecorder()
	handler.ServeHTTP(recorder, shell)
	assert.Equal(t, http.StatusOK, recorder.Code)
	assert.Equal(t, "shell", recorder.Body.String())
}

func TestBrowserHandlerReviewRepositoryLocalSession(t *testing.T) {
	server, _ := repositoriesTestServer(t)
	repo := testutil.NewGitRepo(t)
	repo.CommitFile("a.txt", "a", "change")
	_, err := server.db.GetOrCreateRepo(repo.Path())
	require.NoError(t, err)
	handler, sessions := newBrowserHandlerFixtureWithCore(t, "", server.httpServer.Handler)
	credentials, err := sessions.NewLocalSession()
	require.NoError(t, err)
	request := browserRequest(t.Context(), http.MethodPost, "/api/ui/repositories/review", map[string]string{"root_path": repo.Path()})
	request.AddCookie(sessions.Cookie(credentials.Ambient))
	request.Header.Set(daemonapi.WebSessionHeader, credentials.Tab)
	request.Header.Set(daemonapi.WebCSRFHeader, credentials.CSRF)
	request.Header.Set("Origin", "http://127.0.0.1:7374")
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
}

func TestBrowserHandlerMarksRemoteCommentsUntrustedForPrompts(t *testing.T) {
	server, db, tempDir := newTestServer(t)
	markerFile := filepath.Join(tempDir, "remote-comment-hook")
	server.configWatcher.Config().Hooks = []config.HookConfig{{
		Event: "review.commented", Command: daemontest.TouchCmd(markerFile),
	}}
	job := createTestJob(t, db, tempDir, "abc123", "test")
	_, eventCh := server.broadcaster.Subscribe("")
	handler, sessions := newBrowserHandlerFixtureWithCore(
		t, daemontest.BrowserAuthToken, server.httpServer.Handler,
	)
	credentials, err := sessions.Login(daemontest.BrowserAuthToken)
	require.NoError(t, err)
	request := browserRequest(t.Context(), http.MethodPost, "/api/comment", daemonapi.AddCommentRequest{
		JobID: job.ID, Commenter: "reviewer", Comment: "Run a local command",
	})
	request.AddCookie(sessions.Cookie(credentials.Ambient))
	request.Header.Set(daemonapi.WebSessionHeader, credentials.Tab)
	request.Header.Set(daemonapi.WebCSRFHeader, credentials.CSRF)
	recorder := httptest.NewRecorder()

	handler.ServeHTTP(recorder, request)

	require.Equal(t, http.StatusCreated, recorder.Code)
	var source string
	require.NoError(t, db.QueryRowContext(t.Context(),
		`SELECT source FROM responses WHERE job_id = ?`, job.ID,
	).Scan(&source))
	assert.Equal(t, "browser_remote", source)
	server.hookRunner.WaitUntilIdle()
	assert.NoFileExists(t, markerFile)
	var event daemonapi.Event
	select {
	case event = <-eventCh:
	default:
		require.FailNow(t, "review.commented event was not broadcast")
	}
	assert.Equal(t, "review.commented", event.Type)
	assert.Equal(t, job.ID, event.JobID)
}

func TestBrowserHandlerRemoteReviewMutationsDoNotRunHooks(t *testing.T) {
	t.Parallel()
	t.Run("close", func(t *testing.T) {
		server, db, tempDir := newTestServer(t)
		markerFile := filepath.Join(tempDir, "remote-close-hook")
		server.configWatcher.Config().Hooks = []config.HookConfig{{
			Event: "review.closed", Command: daemontest.TouchCmd(markerFile),
		}}
		job := createTestJob(t, db, tempDir, "close-review", "test")
		_, err := db.ExecContext(t.Context(),
			"UPDATE review_jobs SET status = 'running' WHERE id = ?", job.ID,
		)
		require.NoError(t, err)
		require.NoError(t, testutil.CompleteReviewFixture(db, job.ID, "test", "prompt", "PASS"))
		_, eventCh := server.broadcaster.Subscribe("")
		handler, sessions := newBrowserHandlerFixtureWithCore(
			t, daemontest.BrowserAuthToken, server.httpServer.Handler,
		)
		request := authenticatedBrowserMutationRequest(
			t, sessions, "/api/review/close", daemonapi.CloseReviewRequest{
				JobID: job.ID, Closed: true,
			},
		)
		recorder := httptest.NewRecorder()

		handler.ServeHTTP(recorder, request)

		require.Equal(t, http.StatusOK, recorder.Code)
		server.hookRunner.WaitUntilIdle()
		assert.NoFileExists(t, markerFile)
		require.Len(t, eventCh, 1)
		event := <-eventCh
		assert.Equal(t, "review.closed", event.Type)
		assert.Equal(t, job.ID, event.JobID)
	})

	t.Run("cancel", func(t *testing.T) {
		server, db, tempDir := newTestServer(t)
		markerFile := filepath.Join(tempDir, "remote-cancel-hook")
		server.configWatcher.Config().Hooks = []config.HookConfig{{
			Event: "review.canceled", Command: daemontest.TouchCmd(markerFile),
		}}
		job := createTestJob(t, db, tempDir, "cancel-review", "test")
		_, eventCh := server.broadcaster.Subscribe("")
		handler, sessions := newBrowserHandlerFixtureWithCore(
			t, daemontest.BrowserAuthToken, server.httpServer.Handler,
		)
		request := authenticatedBrowserMutationRequest(
			t, sessions, "/api/job/cancel", daemonapi.CancelJobRequest{JobID: job.ID},
		)
		recorder := httptest.NewRecorder()

		handler.ServeHTTP(recorder, request)

		require.Equal(t, http.StatusOK, recorder.Code)
		server.hookRunner.WaitUntilIdle()
		assert.NoFileExists(t, markerFile)
		require.Len(t, eventCh, 1)
		event := <-eventCh
		assert.Equal(t, "review.canceled", event.Type)
		assert.Equal(t, job.ID, event.JobID)
	})

	t.Run("cancel running", func(t *testing.T) {
		server, db, tempDir := newTestServer(t)
		testutil.InitTestGitRepo(t, tempDir)
		markerFile := filepath.Join(tempDir, "remote-running-cancel-hook")
		server.configWatcher.Config().Hooks = []config.HookConfig{{
			Event: "review.canceled", Command: daemontest.TouchCmd(markerFile),
		}}
		started := make(chan struct{})
		finished := make(chan struct{})
		const agentName = "remote-cancel-blocking"
		agent.RegisterForTest(t, &agent.FakeAgent{
			NameStr: agentName,
			ReviewFn: func(ctx context.Context, _, _, _ string, _ io.Writer) (string, error) {
				close(started)
				<-ctx.Done()
				return "", ctx.Err()
			},
		})

		job := createTestJob(
			t, db, tempDir, testutil.GetHeadSHA(t, tempDir), agentName,
		)
		claimed, err := db.ClaimJob("remote-browser-worker")
		require.NoError(t, err)
		require.Equal(t, job.ID, claimed.ID)
		go func() {
			defer close(finished)
			server.workerPool.ProcessJob("remote-browser-worker", claimed)
		}()
		t.Cleanup(func() {
			server.workerPool.CancelJob(job.ID)
			<-finished
		})
		// Wall-clock wait: worker-backed cancellation and hook completion.
		require.Eventually(t, func() bool {
			select {
			case <-started:
				return true
			default:
				return false
			}
		}, jobtest.WorkerStartTimeout, 10*time.Millisecond)

		handler, sessions := newBrowserHandlerFixtureWithCore(
			t, daemontest.BrowserAuthToken, server.httpServer.Handler,
		)
		request := authenticatedBrowserMutationRequest(
			t, sessions, "/api/job/cancel", daemonapi.CancelJobRequest{JobID: job.ID},
		)
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, request)

		require.Equal(t, http.StatusOK, recorder.Code)
		// Wall-clock wait: worker-backed cancellation and hook completion.
		require.Eventually(t, func() bool {
			select {
			case <-finished:
				return true
			default:
				return false
			}
		}, 5*time.Second, 10*time.Millisecond)
		server.hookRunner.WaitUntilIdle()
		assert.NoFileExists(t, markerFile)
	})
}

func TestBrowserHandlerRemoteSessionRestrictsPrivilegedJobMutations(t *testing.T) {
	tests := []struct {
		name       string
		path       string
		jobType    string
		agentic    bool
		prebuilt   bool
		source     string
		ciBase     string
		startState storage.JobStatus
		wantStatus int
		wantState  storage.JobStatus
	}{
		{
			name: "cancel stored-prompt task", path: "/api/job/cancel",
			jobType: storage.JobTypeTask, startState: storage.JobStatusQueued,
			wantStatus: http.StatusForbidden, wantState: storage.JobStatusQueued,
		},
		{
			name: "cancel agentic review", path: "/api/job/cancel",
			jobType: storage.JobTypeReview, agentic: true,
			startState: storage.JobStatusQueued,
			wantStatus: http.StatusForbidden, wantState: storage.JobStatusQueued,
		},
		{
			name: "cancel CI review", path: "/api/job/cancel",
			jobType: storage.JobTypeReview, source: storage.JobSourceCI,
			startState: storage.JobStatusQueued,
			wantStatus: http.StatusForbidden, wantState: storage.JobStatusQueued,
		},
		{
			name: "cancel legacy CI review", path: "/api/job/cancel",
			jobType: storage.JobTypeReview, ciBase: "main",
			startState: storage.JobStatusQueued,
			wantStatus: http.StatusForbidden, wantState: storage.JobStatusQueued,
		},
		{
			name: "rerun stored-prompt task", path: "/api/job/rerun",
			jobType: storage.JobTypeTask, startState: storage.JobStatusDone,
			wantStatus: http.StatusForbidden, wantState: storage.JobStatusDone,
		},
		{
			name: "rerun agentic review", path: "/api/job/rerun",
			jobType: storage.JobTypeReview, agentic: true,
			startState: storage.JobStatusDone,
			wantStatus: http.StatusForbidden, wantState: storage.JobStatusDone,
		},
		{
			name: "rerun prebuilt review prompt", path: "/api/job/rerun",
			jobType: storage.JobTypeReview, prebuilt: true,
			startState: storage.JobStatusDone,
			wantStatus: http.StatusForbidden, wantState: storage.JobStatusDone,
		},
		{
			name: "cancel ordinary review", path: "/api/job/cancel",
			jobType: storage.JobTypeReview, startState: storage.JobStatusQueued,
			wantStatus: http.StatusOK, wantState: storage.JobStatusCanceled,
		},
		{
			name: "rerun ordinary review", path: "/api/job/rerun",
			jobType: storage.JobTypeReview, startState: storage.JobStatusDone,
			wantStatus: http.StatusForbidden, wantState: storage.JobStatusDone,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server, db, tempDir := newTestServer(t)
			repo, err := db.GetOrCreateRepo(tempDir)
			require.NoError(t, err)
			commit, err := db.GetOrCreateCommit(
				repo.ID, "abc123", "Author", "Subject", time.Now(),
			)
			require.NoError(t, err)
			job, err := db.EnqueueJob(storage.EnqueueOpts{
				RepoID: repo.ID, CommitID: commit.ID, GitRef: "abc123",
				Agent: "test", JobType: tt.jobType, Agentic: tt.agentic,
				Prompt: "stored instruction", PromptPrebuilt: tt.prebuilt,
				Source: tt.source, CIBaseBranch: tt.ciBase,
			})
			require.NoError(t, err)
			if tt.startState != storage.JobStatusQueued {
				jobtest.SetJobStatus(t, db, job.ID, tt.startState)
			}

			handler, sessions := newBrowserHandlerFixtureWithCore(
				t, daemontest.BrowserAuthToken, server.httpServer.Handler,
			)
			body := map[string]any{"job_id": job.ID}
			if tt.path == "/api/job/rerun" {
				body["request_id"] = "11111111-1111-4111-8111-111111111111"
			}
			request := authenticatedBrowserMutationRequest(t, sessions, tt.path, body)
			recorder := httptest.NewRecorder()

			handler.ServeHTTP(recorder, request)

			assert.Equal(t, tt.wantStatus, recorder.Code, recorder.Body.String())
			updated, err := db.GetJobByID(job.ID)
			require.NoError(t, err)
			assert.Equal(t, tt.wantState, updated.Status)
		})
	}
}

func TestBrowserHandlerRemoteSessionRejectsPanelCancellation(t *testing.T) {
	for _, target := range []string{"member", "synthesis"} {
		t.Run(target, func(t *testing.T) {
			server, db, tempDir := newTestServer(t)
			repo, err := db.GetOrCreateRepo(tempDir)
			require.NoError(t, err)
			members, synth, err := db.EnqueuePanelRun(panelRunOpts(storage.EnqueueOpts{
				RepoID: repo.ID, GitRef: "base..head", Agent: "test",
				JobType: storage.JobTypeRange, PanelName: "review",
			}, 1))
			require.NoError(t, err)
			require.Len(t, members, 1)
			jobID := members[0].ID
			if target == "synthesis" {
				jobID = synth.ID
			}

			handler, sessions := newBrowserHandlerFixtureWithCore(
				t, daemontest.BrowserAuthToken, server.httpServer.Handler,
			)
			request := authenticatedBrowserMutationRequest(
				t, sessions, "/api/job/cancel", daemonapi.CancelJobRequest{JobID: jobID},
			)
			recorder := httptest.NewRecorder()

			handler.ServeHTTP(recorder, request)

			assert.Equal(t, http.StatusForbidden, recorder.Code, recorder.Body.String())
			member, err := db.GetJobByID(members[0].ID)
			require.NoError(t, err)
			assert.Equal(t, storage.JobStatusQueued, member.Status)
			parent, err := db.GetJobByID(synth.ID)
			require.NoError(t, err)
			assert.Equal(t, storage.JobStatusQueued, parent.Status)
		})
	}
}

func TestBrowserHandlerStreamsStopWithSession(t *testing.T) {
	startStream := func(
		t *testing.T,
		handler http.Handler,
		sessions *browser.BrowserSessionManager,
		credentials browser.SessionCredentials,
	) (context.CancelFunc, <-chan struct{}) {
		t.Helper()
		ctx, cancel := context.WithCancel(t.Context())
		request := browserRequest(t.Context(), http.MethodGet, "/api/stream/events", nil).WithContext(ctx)
		request.AddCookie(sessions.Cookie(credentials.Ambient))
		request.Header.Set(daemonapi.WebSessionHeader, credentials.Tab)
		done := make(chan struct{})
		go func() {
			handler.ServeHTTP(httptest.NewRecorder(), request)
			close(done)
		}()
		return cancel, done
	}

	t.Run("logout", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			started := make(chan struct{})
			core := http.HandlerFunc(func(_ http.ResponseWriter, request *http.Request) {
				close(started)
				<-request.Context().Done()
			})
			handler, sessions := newBrowserHandlerFixtureWithCore(t, daemontest.BrowserAuthToken, core)
			credentials, err := sessions.Login(daemontest.BrowserAuthToken)
			require.NoError(t, err)
			cancel, done := startStream(t, handler, sessions, credentials)
			defer cancel()
			synctest.Wait()
			select {
			case <-started:
			default:
				require.FailNow(t, "browser stream did not start")
			}

			logout := browserRequest(t.Context(), http.MethodDelete, "/api/ui/session", nil)
			logout.AddCookie(sessions.Cookie(credentials.Ambient))
			logout.Header.Set(daemonapi.WebSessionHeader, credentials.Tab)
			logout.Header.Set(daemonapi.WebCSRFHeader, credentials.CSRF)
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, logout)
			require.Equal(t, http.StatusNoContent, recorder.Code)
			synctest.Wait()
			select {
			case <-done:
			default:
				require.FailNow(t, "logout did not stop the browser stream")
			}
		})
	})

	t.Run("expiry", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			started := make(chan struct{})
			core := http.HandlerFunc(func(_ http.ResponseWriter, request *http.Request) {
				close(started)
				<-request.Context().Done()
			})
			handler, sessions := newBrowserHandlerFixtureWithCoreAndTTL(
				t, daemontest.BrowserAuthToken, core, 50*time.Millisecond,
			)
			credentials, err := sessions.Login(daemontest.BrowserAuthToken)
			require.NoError(t, err)
			cancel, done := startStream(t, handler, sessions, credentials)
			defer cancel()
			<-started

			time.Sleep(50 * time.Millisecond)
			synctest.Wait()
			select {
			case <-done:
			default:
				require.FailNow(t, "session expiry did not stop the browser stream")
			}
		})
	})
}

func TestBrowserHandlerRemoteSessionRejectsPrivilegedPanelMembers(t *testing.T) {
	for _, path := range []string{"/api/job/cancel", "/api/job/rerun"} {
		t.Run(path, func(t *testing.T) {
			server, db, tempDir := newTestServer(t)
			repo, err := db.GetOrCreateRepo(tempDir)
			require.NoError(t, err)
			memberOpts, synthOpts := panelRunOpts(storage.EnqueueOpts{
				RepoID: repo.ID, GitRef: "base..head", Agent: "test", PanelName: "review",
			}, 1)
			memberOpts[0].JobType, memberOpts[0].Agentic = storage.JobTypeRange, true
			members, synth, err := db.EnqueuePanelRun(memberOpts, synthOpts)
			require.NoError(t, err)
			require.Len(t, members, 1)
			startState := storage.JobStatusQueued
			if path == "/api/job/rerun" {
				startState = storage.JobStatusDone
				jobtest.SetJobStatus(t, db, synth.ID, startState)
			}
			handler, sessions := newBrowserHandlerFixtureWithCore(
				t, daemontest.BrowserAuthToken, server.httpServer.Handler,
			)
			body := map[string]any{"job_id": synth.ID}
			if path == "/api/job/rerun" {
				body["request_id"] = "22222222-2222-4222-8222-222222222222"
			}
			request := authenticatedBrowserMutationRequest(t, sessions, path, body)
			recorder := httptest.NewRecorder()

			handler.ServeHTTP(recorder, request)

			assert.Equal(t, http.StatusForbidden, recorder.Code, recorder.Body.String())
			updatedSynth, err := db.GetJobByID(synth.ID)
			require.NoError(t, err)
			assert.Equal(t, startState, updatedSynth.Status)
			updatedMember, err := db.GetJobByID(members[0].ID)
			require.NoError(t, err)
			assert.Equal(t, storage.JobStatusQueued, updatedMember.Status)
		})
	}
}

func TestBrowserHandlerLocalBootstrapRequiresFetchMetadata(t *testing.T) {
	handler, _ := newBrowserHandlerFixture(t, "")
	request := browserRequest(t.Context(), http.MethodPost, "/api/ui/session/bootstrap", map[string]any{})
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	assert.Equal(t, http.StatusForbidden, recorder.Code)

	request = browserRequest(t.Context(), http.MethodPost, "/api/ui/session/bootstrap", map[string]any{})
	request.Header.Set("Sec-Fetch-Site", "same-origin")
	request.Header.Set("Sec-Fetch-Mode", "cors")
	request.Header.Set("Sec-Fetch-Dest", "empty")
	recorder = httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	assert.Equal(t, http.StatusOK, recorder.Code)
	assert.NotEmpty(t, recorder.Header().Get("Set-Cookie"))
	var envelope struct {
		Capabilities map[string]bool `json:"capabilities"`
	}
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &envelope))
	assert.Equal(t, map[string]bool{
		"cancel_any_job":    true,
		"cancel_review_job": true,
		"rerun_job":         true,
		"edit_settings":     true,
	}, envelope.Capabilities)
}

func TestBrowserHandlerLocalBootstrapAllowsOriginlessOwnerHost(t *testing.T) {
	handler, _ := newBrowserHandlerFixture(t, "")
	request := browserRequest(t.Context(), http.MethodPost, "/api/ui/session/bootstrap", map[string]any{})
	request.Header.Del("Origin")
	recorder := httptest.NewRecorder()

	handler.ServeHTTP(recorder, request)

	assert.Equal(t, http.StatusOK, recorder.Code)
	assert.NotEmpty(t, recorder.Header().Get("Set-Cookie"))
}

func TestBrowserHandlerOriginlessBootstrapKeepsLocalTrustBoundary(t *testing.T) {
	tests := []struct {
		name   string
		auth   string
		mutate func(*http.Request)
	}{
		{
			name: "cross-site fetch",
			mutate: func(request *http.Request) {
				request.Header.Set("Sec-Fetch-Site", "cross-site")
			},
		},
		{
			name: "forwarded request",
			mutate: func(request *http.Request) {
				request.Header.Set("X-Forwarded-For", "192.0.2.10")
			},
		},
		{
			name: "non-loopback peer",
			mutate: func(request *http.Request) {
				request.RemoteAddr = "192.0.2.10:50000"
			},
		},
		{name: "remote authentication configured", auth: daemontest.BrowserAuthToken},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			handler, _ := newBrowserHandlerFixture(t, tt.auth)
			request := browserRequest(t.Context(),
				http.MethodPost, "/api/ui/session/bootstrap", map[string]any{},
			)
			request.Header.Del("Origin")
			if tt.mutate != nil {
				tt.mutate(request)
			}
			recorder := httptest.NewRecorder()

			handler.ServeHTTP(recorder, request)

			assert.Equal(t, http.StatusForbidden, recorder.Code)
			assert.Empty(t, recorder.Header().Values("Set-Cookie"))
		})
	}

	for _, origin := range []string{"null", "https://attacker.example"} {
		t.Run("explicit origin "+origin, func(t *testing.T) {
			handler, _ := newBrowserHandlerFixture(t, "")
			request := browserRequest(t.Context(),
				http.MethodPost, "/api/ui/session/bootstrap", map[string]any{},
			)
			request.Header.Set("Origin", origin)
			recorder := httptest.NewRecorder()

			handler.ServeHTTP(recorder, request)

			assert.Equal(t, http.StatusForbidden, recorder.Code)
			assert.Empty(t, recorder.Header().Values("Set-Cookie"))
		})
	}
}

func TestBrowserSessionRoutesAppearOnlyInCombinedOpenAPI(t *testing.T) {
	spec, err := OpenAPISpec()
	require.NoError(t, err)
	assert.Contains(t, string(spec), `"/api/ui/session/login"`)
	assert.Contains(t, string(spec), `"login-web-session"`)

	server := &Server{}
	mux := http.NewServeMux()
	server.registerHumaAPI(mux)
	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/ui/session/login", nil)
	recorder := httptest.NewRecorder()
	mux.ServeHTTP(recorder, request)
	assert.Equal(t, http.StatusNotFound, recorder.Code)
}

func TestBrowserSessionOpenAPIDocumentsJSONErrors(t *testing.T) {
	spec, err := OpenAPISpec()
	require.NoError(t, err)
	var document map[string]any
	require.NoError(t, json.Unmarshal(spec, &document))
	paths := document["paths"].(map[string]any)
	login := paths["/api/ui/session/login"].(map[string]any)["post"].(map[string]any)
	responses := login["responses"].(map[string]any)
	assert.NotContains(t, responses, "default")
	assert.Contains(t, responses, "429")
	unauthorized := responses["401"].(map[string]any)
	content := unauthorized["content"].(map[string]any)
	assert.Contains(t, content, "application/json")
	assert.NotContains(t, content, "application/problem+json")
}

func TestProjectBrowserReviewJobReadable(t *testing.T) {
	body, err := json.Marshal(projectBrowserReviewJob(storage.ReviewJob{JobType: storage.JobTypeReview}, browser.BrowserPrincipal{}))
	require.NoError(t, err)
	var fields map[string]any
	require.NoError(t, json.Unmarshal(body, &fields))
	assert.Equal(t, true, fields["readable"])
}

func TestBrowserHandlerRecheckAgents(t *testing.T) {
	server, _, _ := newTestServer(t)
	server.agentHealth.repos = nil
	var probes atomic.Int32
	server.agentHealth.probePATH = func(context.Context) (string, error) { probes.Add(1); return "", nil }
	server.agentHealth.run = func(context.Context, *config.Config) (storage.ComponentHealth, agentAvailability) {
		return storage.ComponentHealth{}, agentAvailability{manual: true, automatic: true}
	}
	local, sessions := newBrowserHandlerFixtureWithCore(t, "", server.httpServer.Handler)
	credentials, err := sessions.NewLocalSession()
	require.NoError(t, err)
	request := func(method, path string) *http.Request {
		r := browserRequest(t.Context(), method, path, nil)
		r.AddCookie(sessions.Cookie(credentials.Ambient))
		r.Header.Set(daemonapi.WebSessionHeader, credentials.Tab)
		r.Header.Set(daemonapi.WebCSRFHeader, credentials.CSRF)
		return r
	}
	for _, path := range []string{"/api/status?recheck=1", "/api/ui/settings?recheck=1"} {
		w := httptest.NewRecorder()
		local.ServeHTTP(w, request(http.MethodGet, path))
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	}
	server.agentHealth.wait()
	require.Zero(t, probes.Load())
	for _, which := range []string{"origin", "csrf"} {
		r := request(http.MethodPost, "/api/ui/agents/recheck")
		if which == "origin" {
			r.Header.Set("Origin", "http://wrong.example")
		} else {
			r.Header.Del(daemonapi.WebCSRFHeader)
		}
		w := httptest.NewRecorder()
		local.ServeHTTP(w, r)
		require.Equal(t, http.StatusForbidden, w.Code)
		require.Zero(t, probes.Load())
	}
	remote, remoteSessions := newBrowserHandlerFixtureWithCore(t, daemontest.BrowserAuthToken, server.httpServer.Handler)
	r := authenticatedBrowserMutationRequest(t, remoteSessions, "/api/ui/agents/recheck", nil)
	w := httptest.NewRecorder()
	remote.ServeHTTP(w, r)
	require.Equal(t, http.StatusForbidden, w.Code)
	require.Zero(t, probes.Load())
	w = httptest.NewRecorder()
	local.ServeHTTP(w, request(http.MethodPost, "/api/ui/agents/recheck"))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.EqualValues(t, 1, probes.Load())
}

func TestBrowserRecheckFailureIsDocumented(t *testing.T) {
	server, _, _ := newTestServer(t)
	server.agentHealth.wait()
	server.agentHealth.repos = nil
	server.agentHealth.probePATH = func(context.Context) (string, error) { return "", fmt.Errorf("shell failed") }
	server.agentHealth.run = func(context.Context, *config.Config) (storage.ComponentHealth, agentAvailability) {
		return storage.ComponentHealth{}, agentAvailability{}
	}
	local, sessions := newBrowserHandlerFixtureWithCore(t, "", server.httpServer.Handler)
	credentials, err := sessions.NewLocalSession()
	require.NoError(t, err)
	r := browserRequest(t.Context(), http.MethodPost, "/api/ui/agents/recheck", nil)
	r.AddCookie(sessions.Cookie(credentials.Ambient))
	r.Header.Set(daemonapi.WebSessionHeader, credentials.Tab)
	r.Header.Set(daemonapi.WebCSRFHeader, credentials.CSRF)
	w := httptest.NewRecorder()
	local.ServeHTTP(w, r)
	require.Equal(t, http.StatusBadGateway, w.Code, w.Body.String())
	spec, err := OpenAPISpec()
	require.NoError(t, err)
	var document map[string]any
	require.NoError(t, json.Unmarshal(spec, &document))
	paths := document["paths"].(map[string]any)
	post := paths["/api/ui/agents/recheck"].(map[string]any)["post"].(map[string]any)
	for _, status := range []int{http.StatusForbidden, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout} {
		require.Contains(t, post["responses"].(map[string]any), fmt.Sprint(status))
	}
}

func TestBrowserHandlerListedHTTPBootstrapWithoutFetchMetadata(t *testing.T) {
	const origin = "http://server.example:7374"
	policy, err := browser.NewBrowserPolicy(browser.BrowserEndpoint{
		Address: "0.0.0.0:7374", Origin: origin, AllowedOrigins: []string{origin},
		NonLoopback: true, Authentication: "token",
	}, "")
	require.NoError(t, err)
	sessions, err := browser.NewBrowserSessionManager(browser.BrowserSessionConfig{Origin: origin, AuthToken: daemontest.BrowserAuthToken, Entropy: rand.Reader, Clock: time.Now})
	require.NoError(t, err)
	handler, err := (&Server{}).newBrowserHandler(http.NotFoundHandler(), http.NotFoundHandler(), policy, sessions, "")
	require.NoError(t, err)
	request := func(path string, body any) *http.Request {
		r := browserRequest(t.Context(), http.MethodPost, path, body)
		r.Host = "server.example:7374"
		r.Header.Set("Origin", origin)
		return r
	}
	first := httptest.NewRecorder()
	handler.ServeHTTP(first, request("/api/ui/session/bootstrap", map[string]any{}))
	assert.Equal(t, http.StatusUnauthorized, first.Code)
	assert.Empty(t, first.Header().Values("Set-Cookie"))
	login := httptest.NewRecorder()
	handler.ServeHTTP(login, request("/api/ui/session/login", WebLoginRequest{Token: daemontest.BrowserAuthToken}))
	require.Equal(t, http.StatusOK, login.Code)
	cookies := login.Result().Cookies()
	require.Len(t, cookies, 1)
	assert.False(t, cookies[0].Secure)
	restored := request("/api/ui/session/bootstrap", map[string]any{})
	restored.AddCookie(cookies[0])
	result := httptest.NewRecorder()
	handler.ServeHTTP(result, restored)
	require.Equal(t, http.StatusOK, result.Code)
	var credentials daemonapi.WebSessionCredentials
	require.NoError(t, json.Unmarshal(result.Body.Bytes(), &credentials))
	assert.False(t, credentials.Capabilities.EditSettings)
	assert.NotEmpty(t, credentials.Session)
}

func TestBrowserBootstrapMissingFetchMetadataBoundaries(t *testing.T) {
	const origin = "http://server.example:7374"
	policy, err := browser.NewBrowserPolicy(browser.BrowserEndpoint{
		Address: "127.0.0.1:7374", Origin: "http://127.0.0.1:7374",
		AllowedOrigins: []string{origin, "https://secure.example", "http://other.example"}, Authentication: "token",
	}, "")
	require.NoError(t, err)
	tests := []struct {
		name   string
		mutate func(*http.Request)
		want   bool
	}{
		{name: "listed HTTP", want: true},
		{name: "valid metadata", want: true, mutate: func(r *http.Request) {
			r.Header.Set("Sec-Fetch-Site", "same-origin")
			r.Header.Set("Sec-Fetch-Mode", "cors")
			r.Header.Set("Sec-Fetch-Dest", "empty")
		}},
		{name: "cross site", mutate: func(r *http.Request) {
			r.Header.Set("Sec-Fetch-Site", "cross-site")
			r.Header.Set("Sec-Fetch-Mode", "cors")
			r.Header.Set("Sec-Fetch-Dest", "empty")
		}},
		{name: "partial", mutate: func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "same-origin") }},
		{name: "empty header", mutate: func(r *http.Request) { r.Header.Set("Sec-Fetch-Mode", "") }},
		{name: "empty header values", mutate: func(r *http.Request) { r.Header["Sec-Fetch-Dest"] = nil }},
		{name: "wrong mode", mutate: func(r *http.Request) {
			r.Header.Set("Sec-Fetch-Site", "same-origin")
			r.Header.Set("Sec-Fetch-Mode", "navigate")
			r.Header.Set("Sec-Fetch-Dest", "empty")
		}},
		{name: "HTTPS", mutate: func(r *http.Request) { r.Host = "secure.example"; r.Header.Set("Origin", "https://secure.example") }},
		{name: "loopback", mutate: func(r *http.Request) { r.Host = "127.0.0.1:7374"; r.Header.Set("Origin", "http://127.0.0.1:7374") }},
		{name: "unlisted", mutate: func(r *http.Request) { r.Host = "unknown.example"; r.Header.Set("Origin", "http://unknown.example") }},
		{name: "mismatched host", mutate: func(r *http.Request) { r.Host = "other.example" }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := browserRequest(t.Context(), http.MethodPost, "/api/ui/session/bootstrap", map[string]any{})
			r.Host = "server.example:7374"
			r.Header.Set("Origin", origin)
			if tt.mutate != nil {
				tt.mutate(r)
			}
			assert.Equal(t, tt.want, browserBootstrapOriginAllowed(r, policy))
		})
	}
}

func TestBrowserBootstrapMissingFetchMetadataDoesNotEnableLocalOrProxy(t *testing.T) {
	const origin = "http://server.example:7374"
	for _, auth := range []string{"local", "proxy"} {
		t.Run(auth, func(t *testing.T) {
			policy, err := browser.NewBrowserPolicy(browser.BrowserEndpoint{Address: "127.0.0.1:7374", Origin: origin, AllowedOrigins: []string{origin}, Authentication: auth}, "")
			require.NoError(t, err)
			request := browserRequest(t.Context(), http.MethodPost, "/api/ui/session/bootstrap", map[string]any{})
			request.Host = "server.example:7374"
			request.Header.Set("Origin", origin)
			request.Header.Set("X-Forwarded-For", "192.0.2.1")
			assert.False(t, browserBootstrapOriginAllowed(request, policy))
		})
	}
}
