package kata

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	gen "go.kenn.io/kata/pkg/client/generated"
	gitcmd "go.kenn.io/kit/git/cmd"
	gitremote "go.kenn.io/kit/git/remote"
	gitrepo "go.kenn.io/kit/git/repo"
	"golang.org/x/mod/semver"
	"golang.org/x/net/http/httpguts"

	"go.kenn.io/roborev/internal/config"
)

const (
	// MinAPISchemaVersion is the oldest Kata API schema the connection accepts.
	MinAPISchemaVersion = "0.21.0"
	// MaxAPISchemaVersion is the newest producer contract reviewed for the connection.
	// Kata v0.24.0 internal/daemon/openapi.go reports 0.71.0; its
	// docs/reference/http-api.md records the 0.53.0 content_revision addition.
	MaxAPISchemaVersion = "0.71.0"
	// PaginationAPISchemaVersion is the first schema that honors a list cursor
	// (Kata v0.19.0's cmd/kata/api_compat.go, apiVersionDiscoveryPagination).
	// An older server ignores the cursor and would repeat the first page.
	PaginationAPISchemaVersion = "0.27.0"
	// WriteActor is the actor roborev names on every write. An authenticated
	// credential's own actor overrides it, and a static token needs it.
	WriteActor = "roborev"

	// apiDefaultListLimit matches Kata v0.19.0's `kata list` default
	// (cmd/kata/list.go:306).
	apiDefaultListLimit = 200
)

// ServerInfo is what the server reports about itself.
type ServerInfo struct {
	Version          string
	APISchemaVersion string
}

// APIOption adjusts an APIClient.
type APIOption func(*apiSettings)

type apiSettings struct {
	timeout        time.Duration
	httpClient     *http.Client
	noWorkspace    bool
	workspaceAlias *ProjectAlias
}

// WithTimeout sets the per-request deadline.
func WithTimeout(d time.Duration) APIOption { return func(s *apiSettings) { s.timeout = d } }

// WithHTTPClient supplies the underlying HTTP client (for TLS trust in tests).
// Its timeout and redirect policy are overridden.
func WithHTTPClient(c *http.Client) APIOption { return func(s *apiSettings) { s.httpClient = c } }

// WithProxyWorkspace ignores the daemon's working directory and selects the
// caller's registered workspace alias, if any, before the configured default.
func WithProxyWorkspace(alias *ProjectAlias) APIOption {
	return func(s *apiSettings) {
		s.noWorkspace = true
		if alias != nil {
			selection := *alias
			s.workspaceAlias = &selection
		}
	}
}

// APIClient implements Client over Kata's HTTP API, using the configured
// connection. Only the daemon builds one: it holds the credential. It resolves
// a committed workspace alias without registering it; an unbound workspace
// can use the configured default project.
type APIClient struct {
	tr             *transport
	workdir        string
	noWorkspace    bool
	workspaceAlias *ProjectAlias
	defaultProject string
	endpoint       string
}

var _ Client = (*APIClient)(nil)

// NewAPIClient builds a client for cfg. It reads the credential and checks the
// endpoint but does not contact Kata, so construction is cheap and a
// misconfiguration surfaces here, never as a silent fall back to the CLI.
func NewAPIClient(workdir string, cfg config.KataIntegrationConfig, opts ...APIOption) (*APIClient, error) {
	if !cfg.Enabled {
		return nil, errors.New("kata: the API connection is not enabled")
	}
	endpoint, err := cfg.ParsedEndpoint()
	if err != nil {
		return nil, err
	}
	key, err := cfg.ResolveAPIKey()
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrAuthenticationRequired, err)
	}
	var settings apiSettings
	for _, opt := range opts {
		opt(&settings)
	}
	tr, err := newTransport(transportOptions{
		Endpoint: endpoint, APIKey: key, Timeout: settings.timeout, HTTPClient: settings.httpClient,
	})
	if err != nil {
		return nil, err
	}
	return &APIClient{
		tr: tr, workdir: workdir, noWorkspace: settings.noWorkspace, workspaceAlias: settings.workspaceAlias,
		defaultProject: strings.TrimSpace(cfg.DefaultProject), endpoint: normalizedPublicationEndpoint(endpoint),
	}, nil
}

// SecurityNote describes a reduced guarantee on this platform, or "".
func (c *APIClient) SecurityNote() string { return c.tr.securityNote }

func (c *APIClient) Binding(ctx context.Context) (Binding, error) {
	_, project, _, err := c.selectProject(ctx, "")
	if err != nil {
		return Binding{}, err
	}
	return Binding{Project: project}, nil
}

func workspaceAlias(ctx context.Context, selected workspaceProject) (*gen.AliasInput, error) {
	root := selected.root
	if selected.gitRoot != "" {
		root = selected.gitRoot
		remotes, err := gitrepo.ListRemotes(ctx, root)
		if err != nil {
			return nil, err
		}
		if len(remotes) != 0 {
			target := "origin"
			if !slices.Contains(remotes, target) {
				target = remotes[0]
			}
			out, err := gitcmd.New().Output(ctx, root, "remote", "get-url", target)
			if err != nil {
				return nil, err
			}
			raw := strings.TrimSpace(string(out))
			if raw != "" {
				identity := gitremote.RemoteHost(raw)
				if identity == "" {
					return nil, fmt.Errorf("%w: unrecognized Git remote", ErrIncompatible)
				}
				if path := gitremote.RemoteRepoPath(raw); path != "" {
					identity += "/" + path
				}
				if decoded, err := url.PathUnescape(identity); err == nil {
					identity = decoded
				}
				return &gen.AliasInput{Identity: strings.ReplaceAll(identity, " ", "-"), Kind: "git"}, nil
			}
		}
	}
	return &gen.AliasInput{Identity: "local://" + root, Kind: "local"}, nil
}

func compatibleAPISchema(reported string) bool {
	return schemaAtLeast(reported, MinAPISchemaVersion) && semver.Compare("v"+strings.TrimPrefix(strings.TrimSpace(reported), "v"), "v"+MaxAPISchemaVersion) <= 0
}

// schemaAtLeast compares a reported "MAJOR.MINOR.PATCH" (a leading v is
// allowed) with a minimum. Anything that is not a full semantic version fails.
func schemaAtLeast(reported, minimum string) bool {
	core := strings.TrimPrefix(strings.TrimSpace(reported), "v")
	version := "v" + core
	core, _, _ = strings.Cut(core, "-")
	core, _, _ = strings.Cut(core, "+")
	if !semver.IsValid(version) || strings.Count(core, ".") != 2 {
		return false
	}
	return semver.Compare(version, "v"+minimum) >= 0
}

func (c *APIClient) Info(ctx context.Context) (ServerInfo, error) {
	var health gen.HealthResponseBody
	if _, err := c.tr.do(ctx, http.MethodGet, "/api/v1/health", nil, nil, nil, &health, http.StatusOK); err != nil {
		if errors.Is(err, ErrNotFound) {
			return ServerInfo{}, ErrIncompatible
		}
		return ServerInfo{}, err
	}
	info := ServerInfo{Version: health.Version}
	if health.APISchemaVersion != nil {
		info.APISchemaVersion = *health.APISchemaVersion
	}
	if !compatibleAPISchema(info.APISchemaVersion) {
		return info, ErrIncompatible
	}
	return info, nil
}

func (c *APIClient) projectByName(ctx context.Context, name string) (gen.ProjectOut, error) {
	if name == "" {
		return gen.ProjectOut{}, ErrNoBinding
	}
	var list gen.ListProjectsResponseBody
	if _, err := c.tr.do(ctx, http.MethodGet, "/api/v1/projects", nil, nil, nil, &list, http.StatusOK); err != nil {
		return gen.ProjectOut{}, err
	}
	for _, project := range list.Projects {
		if project.Name == name && project.Active && project.DeletedAt == nil {
			return project, nil
		}
	}
	return gen.ProjectOut{}, fmt.Errorf("%w: %q", ErrProjectNotFound, name)
}

func (c *APIClient) selectProject(ctx context.Context, project string) (int64, string, ServerInfo, error) {
	selected, info, err := c.selectProjectObject(ctx, project)
	return selected.ID, selected.Name, info, err
}

func (c *APIClient) selectProjectObject(ctx context.Context, project string) (gen.ProjectOut, ServerInfo, error) {
	var alias *gen.AliasInput
	if project == "" {
		switch {
		case c.workspaceAlias != nil:
			alias = &gen.AliasInput{Identity: c.workspaceAlias.Identity, Kind: c.workspaceAlias.Kind}
		case c.noWorkspace:
			// The daemon's proxy endpoints use this: the daemon's own
			// directory says nothing about the caller's repository. The caller
			// may provide its registered alias with WithProxyWorkspace.
			project = c.defaultProject
		default:
			binding, err := WorkspaceBinding(ctx, c.workdir)
			if err != nil && !errors.Is(err, ErrNoBinding) {
				return gen.ProjectOut{}, ServerInfo{}, fmt.Errorf("%w: %w", ErrInvalidBinding, err)
			}
			if errors.Is(err, ErrNoBinding) {
				project = c.defaultProject
			} else {
				project = binding.Project
				alias = &gen.AliasInput{Identity: binding.Alias.Identity, Kind: binding.Alias.Kind}
			}
		}
	}
	if project == "" && alias == nil {
		return gen.ProjectOut{}, ServerInfo{}, ErrNoBinding
	}
	info, err := c.Info(ctx)
	if err != nil {
		return gen.ProjectOut{}, info, err
	}
	if alias != nil {
		var resolved gen.ProjectResolveBody
		_, err = c.tr.do(ctx, http.MethodPost, "/api/v1/projects/resolve", nil,
			gen.ResolveProjectRequestBody{Alias: alias}, nil, &resolved, http.StatusOK)
		if errors.Is(err, ErrNotFound) {
			err = fmt.Errorf("%w: %w", ErrProjectNotFound, err)
		}
		if err != nil {
			return gen.ProjectOut{}, info, err
		}
		if resolved.Project.ID <= 0 || resolved.Project.Name == "" {
			return gen.ProjectOut{}, info, ErrInvalidResponse
		}
		if !resolved.Project.Active || resolved.Project.DeletedAt != nil {
			return gen.ProjectOut{}, info, ErrProjectNotFound
		}
		return resolved.Project, info, nil
	}
	selected, err := c.projectByName(ctx, project)
	if err != nil {
		return gen.ProjectOut{Name: project}, info, err
	}
	return selected, info, nil
}

func (c *APIClient) issuesPath(ctx context.Context, project string) (string, string, ServerInfo, error) {
	id, project, info, err := c.selectProject(ctx, project)
	if err != nil {
		return "", "", info, err
	}
	return projectPath(id) + "/issues", project, info, nil
}

func projectPath(id int64) string {
	return "/api/v1/projects/" + strconv.FormatInt(id, 10)
}

func (c *APIClient) listPage(ctx context.Context, path string, query url.Values) (gen.ListIssuesResponseBody, error) {
	var page gen.ListIssuesResponseBody
	_, err := c.tr.do(ctx, http.MethodGet, path, query, nil, nil, &page, http.StatusOK)
	if err == nil && page.Issues == nil {
		err = fmt.Errorf("%w: the issue list has no issues array", ErrInvalidResponse)
	}
	return page, err
}

// List returns issues filtered by status (default "open") for the bound
// project. Unlimited reads the complete set, page by page on servers that
// support cursors.
func (c *APIClient) List(ctx context.Context, opts ListOpts) ([]Issue, error) {
	return c.ListProject(ctx, "", opts)
}

// ListProject is List for a named project; an empty name selects the bound or
// default project.
func (c *APIClient) ListProject(ctx context.Context, project string, opts ListOpts) ([]Issue, error) {
	path, _, info, err := c.issuesPath(ctx, project)
	if err != nil {
		return nil, err
	}
	status := opts.Status
	switch status {
	case "":
		status = "open"
	case "all":
		status = "" // Kata's filter for both open and closed
	}
	query := url.Values{"status": {status}}
	if !opts.Unlimited {
		query.Set("limit", strconv.Itoa(apiDefaultListLimit))
		page, err := c.listPage(ctx, path, query)
		if err != nil {
			return nil, err
		}
		return issuesFromAPI(page.Issues), nil
	}
	if !schemaAtLeast(info.APISchemaVersion, PaginationAPISchemaVersion) {
		// This server ignores a cursor but returns every issue when the limit
		// is absent, as `kata list --limit 0` relies on.
		page, err := c.listPage(ctx, path, query)
		if err != nil {
			return nil, err
		}
		return issuesFromAPI(page.Issues), nil
	}
	issues, err := c.listAllIssuePages(ctx, path, query, false)
	if err != nil {
		return nil, err
	}
	return issuesFromAPI(issues), nil
}

func (c *APIClient) listAllIssuePages(ctx context.Context, path string, query url.Values, strict bool) ([]gen.IssueOut, error) {
	// Cursors need a stable order and a page size: without a limit Kata returns
	// every issue in one page and no cursor. Every page is read, so the page
	// size never drops an issue.
	query.Set("sort", "oldest")
	query.Set("limit", strconv.Itoa(apiDefaultListLimit))
	var out []gen.IssueOut
	seen := map[string]bool{}
	for {
		page, err := c.listPage(ctx, path, query)
		if err != nil {
			return nil, err
		}
		out = append(out, page.Issues...)
		if page.NextCursor == nil || *page.NextCursor == "" {
			if !page.Complete || (strict && page.Truncated) {
				return nil, fmt.Errorf("%w: the issue list ended without a complete page", ErrInvalidResponse)
			}
			return out, nil
		}
		cursor := *page.NextCursor
		if seen[cursor] {
			return nil, fmt.Errorf("%w: the issue list repeated a cursor", ErrInvalidResponse)
		}
		seen[cursor] = true
		query.Set("cursor", cursor)
	}
}

func issuesFromAPI(issues []gen.IssueOut) []Issue {
	out := make([]Issue, 0, len(issues))
	for _, issue := range issues {
		out = append(out, Issue{
			ShortID: issue.ShortID, QualifiedID: issue.QualifiedID, Title: issue.Title, Body: issue.Body,
			Status: issue.Status, Labels: issue.Labels, Parent: peerFromAPI(issue.Parent),
			Blocks: peersFromAPI(issue.Blocks), BlockedBy: peersFromAPI(issue.BlockedBy), Related: peersFromAPI(issue.Related),
		})
	}
	return out
}

func peerFromAPI(peer *gen.LinkPeer) *LinkPeer {
	if peer == nil {
		return nil
	}
	return &LinkPeer{ShortID: peer.ShortID, Project: peer.Project, QualifiedID: peer.QualifiedID, Status: peer.Status}
}

func peersFromAPI(peers []gen.LinkPeer) []LinkPeer {
	if len(peers) == 0 {
		return nil
	}
	out := make([]LinkPeer, 0, len(peers))
	for i := range peers {
		out = append(out, *peerFromAPI(&peers[i]))
	}
	return out
}

// splitRef separates an optional "project#id" prefix. A bare ref belongs to
// the empty project, which means the bound or default one.
func splitRef(ref string) (project, id string, err error) {
	id = ref
	if p, rest, qualified := strings.Cut(ref, "#"); qualified {
		if p == "" {
			return "", "", fmt.Errorf("%w: empty project in %q", ErrRequestRejected, ref)
		}
		project, id = p, rest
	}
	if err := validatePathSegment(id); err != nil {
		return "", "", err
	}
	return project, id, nil
}

// ShowInProject keeps the selection used to interpret a reference.
func (c *APIClient) ShowInProject(ctx context.Context, project, ref string) (Issue, error) {
	return c.Show(ctx, project+"#"+ref)
}

// Show returns one issue by short ID, UID, or project#short ID.
func (c *APIClient) Show(ctx context.Context, ref string) (Issue, error) {
	project, id, err := splitRef(ref)
	if err != nil {
		return Issue{}, err
	}
	projectID, project, _, err := c.selectProject(ctx, project)
	if err != nil {
		return Issue{}, err
	}
	var shown gen.ShowIssueResponseBody
	if _, err := c.tr.do(ctx, http.MethodGet, projectPath(projectID)+"/issues/"+id, nil, nil, nil, &shown, http.StatusOK); err != nil {
		return Issue{}, err
	}
	if shown.Issue.ProjectID <= 0 || shown.Issue.ShortID == "" || shown.Issue.UID == "" {
		return Issue{}, fmt.Errorf("%w: Kata returned incomplete issue identity", ErrInvalidResponse)
	}
	// Kata resolves historical references and authorizes the destination.
	// A moved issue can have both a new project and a new short ID.
	if shown.Issue.ProjectID != projectID {
		var dest gen.ShowProjectResponseBody
		if _, err := c.tr.do(ctx, http.MethodGet, projectPath(shown.Issue.ProjectID), nil, nil, nil, &dest, http.StatusOK); err != nil {
			return Issue{}, err
		}
		if dest.Project.ID != shown.Issue.ProjectID || dest.Project.Name == "" {
			return Issue{}, fmt.Errorf("%w: Kata returned a different destination project", ErrInvalidResponse)
		}
		project = dest.Project.Name
	}
	return mapShownIssue(project, shown.Issue, shown.Labels, shown.Links)
}

func mapShownIssue(project string, issue gen.ShowIssueOut, labels []gen.IssueLabel, links []gen.LinkOut) (Issue, error) {
	iss := Issue{
		ShortID: issue.ShortID, QualifiedID: project + "#" + issue.ShortID, Title: issue.Title,
		Body: issue.Body, Status: issue.Status,
	}
	edges := make([]linkEdge, 0, len(links))
	for _, link := range links {
		edges = append(edges, linkEdge{Type: link.Type, From: *peerFromAPI(&link.From), To: *peerFromAPI(&link.To)})
	}
	if err := attachLinks(&iss, iss.QualifiedID, edges); err != nil {
		return Issue{}, fmt.Errorf("%w: %w", ErrInvalidResponse, err)
	}
	for _, label := range labels {
		if label.Label != "" {
			iss.Labels = append(iss.Labels, label.Label)
		}
	}
	return iss, nil
}

// Create files an issue with the request's idempotency key.
// The project is the request's, else the workspace binding, else the default.
// A look-alike soft block is surfaced as an error, as with the kata CLI.
func (c *APIClient) Create(ctx context.Context, req CreateReq) (CreateResult, error) {
	if !httpguts.ValidHeaderFieldValue(req.IdempotencyKey) {
		return CreateResult{}, fmt.Errorf("%w: invalid idempotency key", ErrRequestRejected)
	}
	path, _, _, err := c.issuesPath(ctx, req.Project)
	if err != nil {
		return CreateResult{}, err
	}
	body := gen.CreateIssueRequestBody{
		Actor: new(WriteActor), Title: req.Title, Body: &req.Body, Labels: req.Labels,
	}
	if req.Priority != nil {
		body.Priority = new(int64(*req.Priority))
	}
	var header http.Header
	if req.IdempotencyKey != "" {
		header = http.Header{"Idempotency-Key": {req.IdempotencyKey}}
	}
	var created gen.MutationResponseBody
	if _, err := c.tr.do(ctx, http.MethodPost, path, nil, body, header, &created, http.StatusOK, http.StatusCreated); err != nil {
		return CreateResult{}, err
	}
	if created.Issue.ShortID == "" {
		return CreateResult{}, fmt.Errorf("%w: created issue has no short ID", ErrInvalidResponse)
	}
	return CreateResult{
		ShortID:     created.Issue.ShortID,
		Reused:      created.Reused != nil && *created.Reused,
		Attribution: Attribution{Author: created.Issue.Author},
	}, nil
}
