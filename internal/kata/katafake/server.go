// Package katafake is an in-memory Kata server for tests. It answers with the
// response types generated from the pinned Kata dependency, so fixtures that
// stop matching Kata's OpenAPI shapes fail to compile. It imports nothing
// from roborev, so tests in any
// package can use it. It captures requests and supplies wire/fault responses;
// retry semantics are tested against the real daemon, not modeled here.
package katafake

import (
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	gen "go.kenn.io/kata/pkg/client/generated"
)

// Server is a small in-memory Kata server.
type Server struct {
	t   *testing.T
	srv *httptest.Server

	// Override, when set, sees every request after the credential check; it
	// returns true when it has answered the request itself.
	Override func(w http.ResponseWriter, r *http.Request) bool

	mu       sync.Mutex
	requests []Request

	// APISchema is reported by /api/v1/health.
	APISchema string
	// Token, when set, is the bearer credential every request must carry.
	Token string
	// Principal models an authenticated credential: Kata attributes writes to
	// it whatever actor the request names. Empty models a static token, which
	// needs the request to name an actor.
	Principal string

	Projects []gen.ProjectOut
	// aliases maps a registered workspace alias identity to its project.
	aliases     map[string]int64
	issues      map[int64][]*Issue
	issueKeys   map[string]*Issue
	commentKeys map[string]gen.CommentOut
	nextID      int64
	nextComment int64
	// ListPages, when set, replaces the issue list with canned pages keyed by
	// the cursor query value ("" is the first page).
	ListPages map[string]gen.ListIssuesResponseBody
}

// Issue is a stored issue; tests edit Out, Comments, and Links directly.
type Issue struct {
	Out               gen.IssueOut
	Comments          []gen.CommentOut
	Links             []gen.LinkOut
	CommentsTruncated bool
	Deleted           bool
}

// Request is a recorded request.
type Request struct {
	Method string
	Path   string
	Query  url.Values
	Header http.Header
	Body   []byte
}

// JSON decodes the request body as a JSON object.
func (r Request) JSON(t *testing.T) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(r.Body, &out); err != nil {
		t.Fatalf("request body is not a JSON object: %q", r.Body)
	}
	return out
}

// New starts a server with projects "reviews" (7) and "other" (8). It stops when
// the test ends.
func New(t *testing.T) *Server {
	t.Helper()
	f := &Server{
		t:           t,
		APISchema:   "0.28.0",
		aliases:     map[string]int64{},
		issues:      map[int64][]*Issue{},
		issueKeys:   map[string]*Issue{},
		commentKeys: map[string]gen.CommentOut{},
		nextID:      1,
		nextComment: 1,
	}
	f.AddProject(7, "reviews")
	f.AddProject(8, "other")
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/health", f.Health)
	mux.HandleFunc("GET /api/v1/projects", f.ListProjects)
	mux.HandleFunc("GET /api/v1/projects/{pid}", f.showProject)
	mux.HandleFunc("POST /api/v1/projects/resolve", f.resolveProject)
	mux.HandleFunc("GET /api/v1/issues", f.listAllIssues)
	mux.HandleFunc("GET /api/v1/issues/{uid}", f.showIssueByUID)
	mux.HandleFunc("GET /api/v1/projects/{pid}/issues", f.listIssues)
	mux.HandleFunc("POST /api/v1/projects/{pid}/issues", f.createIssue)
	mux.HandleFunc("GET /api/v1/projects/{pid}/issues/{ref}", f.showIssue)
	mux.HandleFunc("POST /api/v1/projects/{pid}/issues/{ref}/comments", f.createComment)
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(strings.NewReader(string(body)))
		f.mu.Lock()
		f.requests = append(f.requests, Request{r.Method, r.URL.Path, r.URL.Query(), r.Header.Clone(), body})
		token := f.Token
		f.mu.Unlock()
		if token != "" && r.Header.Get("Authorization") != "Bearer "+token {
			f.Fail(w, http.StatusUnauthorized, "unauthorized", "bad credential")
			return
		}
		f.mu.Lock()
		override := f.Override
		f.mu.Unlock()
		if override != nil && override(w, r) {
			return
		}
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

// URL is the server's base URL.
func (f *Server) URL() string { return f.srv.URL }

// Requests returns the requests received so far, excluding health probes.
func (f *Server) Requests() []Request {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []Request
	for _, r := range f.requests {
		if r.Path != "/api/v1/health" {
			out = append(out, r)
		}
	}
	return out
}

// AllRequests returns every request received so far.
func (f *Server) AllRequests() []Request {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Request(nil), f.requests...)
}

// AddProject registers an active project.
func (f *Server) AddProject(id int64, name string) {
	f.Projects = append(f.Projects, gen.ProjectOut{ID: id, Name: name, UID: fmt.Sprintf("P%025d", id), Active: true})
}

// RegisterAlias binds a workspace alias to a project, as `kata init` does.
func (f *Server) RegisterAlias(identity string, projectID int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.aliases[identity] = projectID
}

// AliasProject returns the project an alias is registered to.
func (f *Server) AliasProject(identity string) (int64, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	id, ok := f.aliases[identity]
	return id, ok
}

// resolveProject answers like POST /api/v1/projects/resolve for the path-free
// forms (Kata v0.25.0 internal/daemon/handlers_projects.go, resolveProject and
// resolveByAliasInput). A registered alias selects its project. An unknown
// alias sent with a project name selects that project and attaches the alias
// to it. An unknown alias or name, or an alias whose project is archived, is
// 404 project_not_initialized.
func (f *Server) resolveProject(w http.ResponseWriter, r *http.Request) {
	var req gen.ResolveProjectRequestBody
	if err := json.UnmarshalRead(r.Body, &req); err != nil {
		f.Fail(w, http.StatusBadRequest, "validation", err.Error())
		return
	}
	name := strings.TrimSpace(deref(req.Name))
	f.mu.Lock()
	defer f.mu.Unlock()
	byID := func(id int64) *gen.ProjectOut {
		for i := range f.Projects {
			if f.Projects[i].ID == id {
				return &f.Projects[i]
			}
		}
		return nil
	}
	if req.Alias != nil {
		if id, ok := f.aliases[req.Alias.Identity]; ok {
			if project := byID(id); project != nil {
				if project.DeletedAt != nil {
					f.Fail(w, http.StatusNotFound, "project_not_initialized", "alias "+req.Alias.Identity+" points at an archived project")
					return
				}
				f.Reply(w, gen.ProjectResolveBody{Project: *project, Alias: gen.ProjectAlias{
					AliasIdentity: req.Alias.Identity, AliasKind: req.Alias.Kind, ProjectID: id, CreatedAt: time.Unix(0, 0).UTC(),
				}})
				return
			}
		}
		if name == "" {
			f.Fail(w, http.StatusNotFound, "project_not_initialized", "alias "+req.Alias.Identity+" is not registered")
			return
		}
	}
	if name == "" {
		f.Fail(w, http.StatusBadRequest, "validation", "one of alias, name, or start_path is required")
		return
	}
	for i := range f.Projects {
		if f.Projects[i].Name == name && f.Projects[i].DeletedAt == nil {
			body := gen.ProjectResolveBody{Project: f.Projects[i]}
			if req.Alias != nil {
				f.aliases[req.Alias.Identity] = f.Projects[i].ID
				body.Alias = gen.ProjectAlias{
					AliasIdentity: req.Alias.Identity, AliasKind: req.Alias.Kind, ProjectID: f.Projects[i].ID, CreatedAt: time.Unix(0, 0).UTC(),
				}
			}
			f.Reply(w, body)
			return
		}
	}
	f.Fail(w, http.StatusNotFound, "project_not_initialized", "project "+name+" is not registered")
}

// AddIssue stores an open issue and returns it for further edits.
func (f *Server) AddIssue(projectID int64, short, title, body string, labels ...string) *Issue {
	f.mu.Lock()
	defer f.mu.Unlock()
	project := ""
	for _, p := range f.Projects {
		if p.ID == projectID {
			project = p.Name
		}
	}
	issue := &Issue{Out: gen.IssueOut{
		ID: f.nextID, ProjectID: projectID, ShortID: short, QualifiedID: project + "#" + short,
		UID: fmt.Sprintf("I%025d", f.nextID), Title: title, Body: body, Status: "open", Labels: labels,
		Metadata: map[string]any{}, Revision: 1, Author: "someone",
	}}
	f.nextID++
	f.issues[projectID] = append(f.issues[projectID], issue)
	return issue
}

// Fail writes Kata's error envelope.
func (f *Server) Fail(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.MarshalWrite(w, map[string]any{"status": status, "error": map[string]any{"code": code, "message": message}})
}

// Reply writes value as a JSON response.
func (f *Server) Reply(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json")
	if err := json.MarshalWrite(w, value); err != nil {
		f.t.Errorf("fake kata cannot encode %T: %v", value, err)
	}
}

// Health answers like /api/v1/health.
func (f *Server) Health(w http.ResponseWriter, _ *http.Request) {
	schema := f.APISchema
	h := gen.HealthResponseBody{Ok: true, Version: "v0.19.0", Uptime: "1s", StartedAt: time.Unix(0, 0).UTC(), SchemaVersion: 32}
	if schema != "" {
		h.APISchemaVersion = &schema
	}
	f.Reply(w, h)
}

// ListProjects answers like GET /api/v1/projects.
func (f *Server) ListProjects(w http.ResponseWriter, _ *http.Request) {
	f.Reply(w, gen.ListProjectsResponseBody{Projects: f.Projects})
}

func (f *Server) project(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("pid"), 10, 64)
	for _, p := range f.Projects {
		if err == nil && p.ID == id {
			return id, true
		}
	}
	f.Fail(w, http.StatusNotFound, "project_not_found", "no such project")
	return 0, false
}

// actor models Kata's attribution: an authenticated credential overrides the
// requested actor, and a static token has to name one.
func (f *Server) actor(w http.ResponseWriter, requested *string) (string, bool) {
	if f.Principal != "" {
		return f.Principal, true
	}
	if requested == nil || *requested == "" {
		f.Fail(w, http.StatusBadRequest, "actor_required", "actor is required")
		return "", false
	}
	return *requested, true
}

func (f *Server) listIssues(w http.ResponseWriter, r *http.Request) {
	pid, ok := f.project(w, r)
	if !ok {
		return
	}
	if f.ListPages != nil {
		page, found := f.ListPages[r.URL.Query().Get("cursor")]
		if !found {
			f.Fail(w, http.StatusBadRequest, "bad_cursor", "unknown cursor")
			return
		}
		f.Reply(w, page)
		return
	}
	status := r.URL.Query().Get("status")
	var out []gen.IssueOut
	for _, issue := range f.issues[pid] {
		if status == "" || issue.Out.Status == status {
			out = append(out, issue.Out)
		}
	}
	f.Reply(w, gen.ListIssuesResponseBody{Issues: out, Complete: true})
}

func (f *Server) find(pid int64, ref string) *Issue {
	for _, issue := range f.issues[pid] {
		if issue.Deleted {
			continue
		}
		if strings.EqualFold(issue.Out.ShortID, ref) || strings.EqualFold(issue.Out.UID, ref) {
			return issue
		}
	}
	return nil
}

// FindByUID returns a stored issue across all projects.
func (f *Server) FindByUID(uid string) *Issue {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, list := range f.issues {
		for _, issue := range list {
			if !issue.Deleted && strings.EqualFold(issue.Out.UID, uid) {
				return issue
			}
		}
	}
	return nil
}

func (f *Server) showProject(w http.ResponseWriter, r *http.Request) {
	pid, ok := f.project(w, r)
	if !ok {
		return
	}
	for _, p := range f.Projects {
		if p.ID == pid {
			f.Reply(w, gen.ShowProjectResponseBody{Project: p})
			return
		}
	}
	f.Fail(w, http.StatusNotFound, "project_not_found", "no such project")
}

func (f *Server) projectName(pid int64) string {
	for _, p := range f.Projects {
		if p.ID == pid {
			return p.Name
		}
	}
	return ""
}

func (f *Server) listAllIssues(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	status := r.URL.Query().Get("status")
	metas := r.URL.Query()["meta"]
	limit := 0
	if raw := r.URL.Query().Get("limit"); raw != "" {
		limit, _ = strconv.Atoi(raw)
	}
	var out []gen.ListGlobalIssueOut
	for pid, list := range f.issues {
		pName := f.projectName(pid)
		for _, issue := range list {
			if issue.Deleted {
				continue
			}
			if status != "" && issue.Out.Status != status {
				continue
			}
			if !matchesMetaFilters(issue.Out.Metadata, metas) {
				continue
			}
			out = append(out, gen.ListGlobalIssueOut{
				Author: issue.Out.Author, Body: issue.Out.Body, ID: issue.Out.ID,
				Labels: issue.Out.Labels, Metadata: issue.Out.Metadata,
				ProjectID: issue.Out.ProjectID, ProjectName: pName,
				QualifiedID: issue.Out.QualifiedID, Revision: issue.Out.Revision,
				ShortID: issue.Out.ShortID, Status: issue.Out.Status,
				Title: issue.Out.Title, UID: issue.Out.UID,
			})
			if limit > 0 && len(out) >= limit {
				f.Reply(w, gen.ListAllIssuesResponseBody{Issues: out, Complete: true})
				return
			}
		}
	}
	if out == nil {
		out = []gen.ListGlobalIssueOut{}
	}
	f.Reply(w, gen.ListAllIssuesResponseBody{Issues: out, Complete: true})
}

func matchesMetaFilters(meta map[string]any, filters []string) bool {
	for _, f := range filters {
		k, v, ok := strings.Cut(f, "=")
		if !ok {
			continue
		}
		got, exists := meta[k].(string)
		if !exists || got != v {
			return false
		}
	}
	return true
}

func (f *Server) replyShowIssue(w http.ResponseWriter, issue *Issue) {
	out := issue.Out
	show := gen.ShowIssueOut{
		Author: out.Author, Body: out.Body, ID: out.ID, Labels: out.Labels, Metadata: out.Metadata,
		ProjectID: out.ProjectID, Revision: out.Revision, ShortID: out.ShortID, Status: out.Status,
		Title: out.Title, UID: out.UID,
	}
	labels := make([]gen.IssueLabel, 0, len(out.Labels))
	for _, l := range out.Labels {
		labels = append(labels, gen.IssueLabel{Label: l})
	}
	resp := gen.ShowIssueResponseBody{
		Issue: show, Labels: labels, Links: append([]gen.LinkOut{}, issue.Links...),
		Comments: append([]gen.CommentOut{}, issue.Comments...),
	}
	if issue.CommentsTruncated {
		resp.CommentsTruncated = new(true)
	}
	f.Reply(w, resp)
}

func (f *Server) showIssueByUID(w http.ResponseWriter, r *http.Request) {
	issue := f.FindByUID(r.PathValue("uid"))
	if issue == nil {
		f.Fail(w, http.StatusNotFound, "issue_not_found", "no such issue")
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.replyShowIssue(w, issue)
}

func (f *Server) showIssue(w http.ResponseWriter, r *http.Request) {
	pid, ok := f.project(w, r)
	if !ok {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	issue := f.find(pid, r.PathValue("ref"))
	if issue == nil {
		f.Fail(w, http.StatusNotFound, "issue_not_found", "no such issue")
		return
	}
	f.replyShowIssue(w, issue)
}

func (f *Server) createIssue(w http.ResponseWriter, r *http.Request) {
	pid, ok := f.project(w, r)
	if !ok {
		return
	}
	var req gen.CreateIssueRequestBody
	if err := json.UnmarshalRead(r.Body, &req); err != nil {
		f.Fail(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	author, ok := f.actor(w, req.Actor)
	if !ok {
		return
	}
	key := r.Header.Get("Idempotency-Key")
	if key != "" {
		scoped := fmt.Sprintf("%d:%s", pid, key)
		f.mu.Lock()
		prev := f.issueKeys[scoped]
		f.mu.Unlock()
		if prev != nil {
			f.Reply(w, gen.MutationResponseBody{Changed: false, Issue: asIssue(prev.Out), Reused: new(true)})
			return
		}
	}
	short := fmt.Sprintf("n%03d", f.nextID)
	issue := f.AddIssue(pid, short, req.Title, deref(req.Body), req.Labels...)
	f.mu.Lock()
	issue.Out.Author = author
	issue.Out.Priority = req.Priority
	if req.Metadata != nil {
		issue.Out.Metadata = req.Metadata
	}
	if key != "" {
		f.issueKeys[fmt.Sprintf("%d:%s", pid, key)] = issue
	}
	out := asIssue(issue.Out)
	f.mu.Unlock()
	f.Reply(w, gen.MutationResponseBody{Changed: true, Issue: out, Reused: new(false)})
}

func (f *Server) createComment(w http.ResponseWriter, r *http.Request) {
	pid, ok := f.project(w, r)
	if !ok {
		return
	}
	var req gen.CommentRequestBody
	if err := json.UnmarshalRead(r.Body, &req); err != nil {
		f.Fail(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	author, ok := f.actor(w, req.Actor)
	if !ok {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	issue := f.find(pid, r.PathValue("ref"))
	if issue == nil {
		f.Fail(w, http.StatusNotFound, "issue_not_found", "no such issue")
		return
	}
	key := r.Header.Get("Idempotency-Key")
	if key != "" {
		scoped := fmt.Sprintf("%s:%s", issue.Out.UID, key)
		if prev, exists := f.commentKeys[scoped]; exists {
			f.Reply(w, gen.CommentResponseBody{Changed: false, Comment: commentOutToComment(prev), Issue: asIssue(issue.Out)})
			return
		}
	}
	var replyToUID *string
	var replyKind *string
	if req.ReplyTo != nil && *req.ReplyTo != "" {
		if issue.Out.Status != "open" {
			f.Fail(w, http.StatusConflict, "issue_closed", "cannot reply on a closed issue")
			return
		}
		var foundTarget *gen.CommentOut
		for i := range issue.Comments {
			c := &issue.Comments[i]
			if strings.EqualFold(c.UID, *req.ReplyTo) || (c.Handle != nil && strings.EqualFold(*c.Handle, *req.ReplyTo)) {
				foundTarget = c
				break
			}
		}
		if foundTarget == nil {
			f.Fail(w, http.StatusNotFound, "comment_not_found", "reply target not found")
			return
		}
		uid := foundTarget.UID
		replyToUID = &uid
		k := "reply"
		if req.Kind != nil && *req.Kind != "" {
			k = string(*req.Kind)
		}
		replyKind = &k
		if (k == "confirm" || k == "refute") && len(strings.Join(strings.Fields(req.Body), " ")) < 40 {
			f.Fail(w, http.StatusBadRequest, "validation", k+" requires at least 40 characters of evidence")
			return
		}
		if req.Force == nil || !*req.Force {
			for _, existing := range issue.Comments {
				if existing.ReplyToUID != nil && *existing.ReplyToUID == uid &&
					existing.ReplyKind != nil && *existing.ReplyKind == k &&
					existing.Author == author && deref(existing.Teammate) == deref(req.Teammate) {
					f.Fail(w, http.StatusConflict, "duplicate_reply_kind", "duplicate "+k+" reply already exists ("+deref(existing.Handle)+")")
					return
				}
			}
		}
	}
	id := f.nextComment
	f.nextComment++
	uid := fmt.Sprintf("C%025d", id)
	handle := fmt.Sprintf("c:%06d", id)
	co := gen.CommentOut{
		ID: id, IssueID: issue.Out.ID, UID: uid, Handle: &handle,
		Author: author, Teammate: req.Teammate, Body: req.Body,
		ReplyToUID: replyToUID, ReplyKind: replyKind,
		CreatedAt: time.Unix(id, 0).UTC(),
	}
	issue.Comments = append(issue.Comments, co)
	if key != "" {
		f.commentKeys[fmt.Sprintf("%s:%s", issue.Out.UID, key)] = co
	}
	f.Reply(w, gen.CommentResponseBody{Changed: true, Comment: commentOutToComment(co), Issue: asIssue(issue.Out)})
}

func commentOutToComment(c gen.CommentOut) gen.Comment {
	return gen.Comment{
		ID: c.ID, IssueID: c.IssueID, UID: c.UID, Author: c.Author,
		Teammate: c.Teammate, Body: c.Body, ReplyToUID: c.ReplyToUID,
		ReplyKind: c.ReplyKind, CreatedAt: c.CreatedAt, EditedAt: c.EditedAt,
	}
}

func asIssue(out gen.IssueOut) gen.Issue {
	return gen.Issue{
		Author: out.Author, Body: out.Body, ID: out.ID, Metadata: out.Metadata, ProjectID: out.ProjectID,
		Revision: out.Revision, ShortID: out.ShortID, Status: out.Status, Title: out.Title, UID: out.UID,
		Priority: out.Priority, Owner: out.Owner, CreatedAt: time.Unix(0, 0).UTC(), UpdatedAt: time.Unix(0, 0).UTC(),
	}
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
