package kata

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gen "go.kenn.io/kata/pkg/client/generated"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/kata/katafake"
	"go.kenn.io/roborev/internal/testenv"
	"go.kenn.io/roborev/internal/testutil"
)

func TestMain(m *testing.M) {
	// TestRealRunErrorTransport runs this binary as a fake kata that exits 1.
	// Exit before RunIsolatedMain creates a temp home the exit would skip.
	if os.Getenv("ROBOREV_KATA_TRANSPORT_CHILD") == "1" {
		fmt.Fprint(os.Stdout, os.Getenv("ROBOREV_KATA_TRANSPORT_STDOUT"))
		fmt.Fprint(os.Stderr, os.Getenv("ROBOREV_KATA_TRANSPORT_STDERR"))
		os.Exit(1)
	}
	os.Exit(testenv.RunIsolatedMain(m))
}

const testAPIKey = "synthetic-kata-credential"

func apiClientFor(t *testing.T, f *katafake.Server, workdir string, mutate ...func(*config.KataIntegrationConfig)) *APIClient {
	t.Helper()
	cfg := config.KataIntegrationConfig{
		Enabled: true, Endpoint: f.URL(), APIKey: testAPIKey, DefaultProject: "reviews", Teammate: "roborev",
	}
	for _, m := range mutate {
		m(&cfg)
	}
	c, err := NewAPIClient(workdir, cfg)
	require.NoError(t, err)
	return c
}

// boundWorkspace is a workspace committed to project "reviews" whose alias is
// registered on f, as `kata init` leaves it.
func boundWorkspace(t *testing.T, f *katafake.Server) string {
	t.Helper()
	dir := namedWorkspace(t, "reviews")
	f.RegisterAlias("local://"+dir, 7)
	return dir
}

func TestNewAPIClientFailsExplicitlyOnABadConfiguration(t *testing.T) {
	_, err := NewAPIClient(t.TempDir(), config.KataIntegrationConfig{Enabled: true, Endpoint: "ftp://x"})
	require.ErrorIs(t, err, ErrInsecureEndpoint)

	_, err = NewAPIClient(t.TempDir(), config.KataIntegrationConfig{
		Enabled: true, Endpoint: "https://kata.example.com", APIKeyFile: filepath.Join(t.TempDir(), "missing"),
	})
	require.ErrorIs(t, err, ErrAuthenticationRequired, "an unreadable key file is a credential failure, never a silent anonymous client")

	_, err = NewAPIClient(t.TempDir(), config.KataIntegrationConfig{Endpoint: "https://kata.example.com"})
	require.Error(t, err, "a disabled configuration does not build an API client")
}

func TestAPIClientBinding(t *testing.T) {
	f := katafake.New(t)
	ctx := t.Context()

	t.Run("no binding and no default", func(t *testing.T) {
		c := apiClientFor(t, f, t.TempDir(), func(c *config.KataIntegrationConfig) { c.DefaultProject = "" })
		_, err := c.Binding(ctx)
		require.ErrorIs(t, err, ErrNoBinding)
		assert.Empty(t, f.AllRequests(), "an unbound workspace does not need to contact Kata")
	})
}

// default_project receives issues a review hook files from a repository with
// no binding. It must not give that repository another project's issues as
// review context or goal-review requirements.
func TestAPIClientDefaultProjectOnlyReceivesHookIssues(t *testing.T) {
	f := katafake.New(t)
	f.AddIssue(7, "abc4", "A task in the default project", "")
	c := apiClientFor(t, f, t.TempDir())
	ctx := t.Context()

	_, err := c.Binding(ctx)
	require.ErrorIs(t, err, ErrNoBinding)
	_, err = c.List(ctx, ListOpts{})
	require.ErrorIs(t, err, ErrNoBinding)
	_, err = c.Show(ctx, "abc4")
	require.ErrorIs(t, err, ErrNoBinding)
	assert.Empty(t, f.AllRequests(), "an unbound workspace reads nothing from Kata")

	_, err = c.Create(ctx, CreateReq{Title: "Review failed", IdempotencyKey: "review:1"})
	require.NoError(t, err)
	assert.Equal(t, "/api/v1/projects/7/issues", lastPost(t, f).Path)
}

// The connection needs a minimum API schema and accepts every newer one. Kata
// v0.25.0 reports 0.101.0, and the version rises with each additive change.
func TestAPIClientSchemaGate(t *testing.T) {
	for _, tc := range []struct {
		schema  string
		wantErr bool
	}{
		{"0.21.0", false},
		{"0.21.0-rc.1", true},
		{"0.27.0", false},
		{"v0.28.0", false},
		{"0.28.0+build.1", false},
		{"0.71.0", false},
		{"0.101.0", false},
		{"1.0.0", false},
		{"0.20.9", true},
		{"0.9.0", true},
		{"", true},
		{"banana", true},
		{"0.21", true},
	} {
		t.Run(tc.schema, func(t *testing.T) {
			f := katafake.New(t)
			f.APISchema = tc.schema
			_, err := apiClientFor(t, f, boundWorkspace(t, f)).Binding(t.Context())
			if tc.wantErr {
				require.ErrorIs(t, err, ErrIncompatible)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestAPIClientTreatsAMissingHealthEndpointAsIncompatible(t *testing.T) {
	srv := newStatusServer(t, http.StatusNotFound)
	c := apiClientFromURL(t, srv.URL)
	_, err := c.List(t.Context(), ListOpts{})
	require.ErrorIs(t, err, ErrIncompatible)
}

func TestAPIClientProjectLookupSkipsInactive(t *testing.T) {
	f := katafake.New(t)
	f.Projects = append(f.Projects, gen.ProjectOut{ID: 9, Name: "retired", Active: false, UID: "P9"})
	deleted := time.Unix(1, 0).UTC()
	f.Projects = append(f.Projects, gen.ProjectOut{ID: 10, Name: "gone", Active: true, DeletedAt: &deleted, UID: "P10"})
	c := apiClientFor(t, f, t.TempDir(), func(cfg *config.KataIntegrationConfig) { cfg.DefaultProject = "retired" })
	_, err := c.Create(t.Context(), CreateReq{Title: "t"})
	require.ErrorIs(t, err, ErrProjectNotFound)

	c = apiClientFor(t, f, t.TempDir(), func(cfg *config.KataIntegrationConfig) { cfg.DefaultProject = "gone" })
	_, err = c.Create(t.Context(), CreateReq{Title: "t"})
	require.ErrorIs(t, err, ErrProjectNotFound)
}

func TestAPIClientListMapsIssuesAndSendsFilters(t *testing.T) {
	f := katafake.New(t)
	issue := f.AddIssue(7, "abc4", "Title", "Body", "bug", "p1")
	issue.Out.Parent = &gen.LinkPeer{ShortID: "par1", Project: "reviews", QualifiedID: "reviews#par1", Status: "open"}
	issue.Out.Blocks = []gen.LinkPeer{{ShortID: "b1", Project: "other", QualifiedID: "other#b1", Status: "open"}}
	issue.Out.BlockedBy = []gen.LinkPeer{{ShortID: "b2", Project: "reviews", QualifiedID: "reviews#b2", Status: "closed"}}
	issue.Out.Related = []gen.LinkPeer{{ShortID: "r1", Project: "reviews", QualifiedID: "reviews#r1", Status: "open"}}
	closed := f.AddIssue(7, "def5", "Done", "", "x")
	closed.Out.Status = "closed"
	c := apiClientFor(t, f, boundWorkspace(t, f))

	issues, err := c.List(t.Context(), ListOpts{})
	require.NoError(t, err)
	require.Len(t, issues, 1)
	assert.Equal(t, Issue{
		ShortID: "abc4", QualifiedID: "reviews#abc4", Title: "Title", Body: "Body", Status: "open", Labels: []string{"bug", "p1"},
		Parent:    &LinkPeer{ShortID: "par1", Project: "reviews", QualifiedID: "reviews#par1", Status: "open"},
		Blocks:    []LinkPeer{{ShortID: "b1", Project: "other", QualifiedID: "other#b1", Status: "open"}},
		BlockedBy: []LinkPeer{{ShortID: "b2", Project: "reviews", QualifiedID: "reviews#b2", Status: "closed"}},
		Related:   []LinkPeer{{ShortID: "r1", Project: "reviews", QualifiedID: "reviews#r1", Status: "open"}},
	}, issues[0])
	last := f.Requests()[len(f.Requests())-1]
	assert.Equal(t, "open", last.Query.Get("status"), "the CLI client's default is open issues")
	assert.Equal(t, "200", last.Query.Get("limit"), "the CLI's default row limit")

	all, err := c.List(t.Context(), ListOpts{Status: "all"})
	require.NoError(t, err)
	assert.Len(t, all, 2)
	last = f.Requests()[len(f.Requests())-1]
	assert.True(t, last.Query.Has("status"), "an absent status could default to open")
	assert.Empty(t, last.Query.Get("status"), "all statuses is the empty filter")
}

func TestResolveOpenAcrossPages(t *testing.T) {
	f := katafake.New(t)
	first := make([]gen.IssueOut, 200)
	for i := range first {
		first[i] = gen.IssueOut{ShortID: fmt.Sprintf("a%03d", i), Status: "open", UpdatedAt: time.Unix(int64(i), 0)}
	}
	first[7].UpdatedAt = time.Unix(300, 0)
	last := gen.IssueOut{ShortID: "b001", Status: "open", UpdatedAt: time.Unix(200, 0)}
	f.ListPages = map[string]gen.ListIssuesResponseBody{
		"":     {Issues: first, NextCursor: new("more"), Truncated: true},
		"more": {Issues: []gen.IssueOut{last}, Complete: true},
	}
	c := apiClientFor(t, f, boundWorkspace(t, f))
	res, err := ResolveContext(t.Context(), c, ModeOpen, nil)
	require.NoError(t, err)
	require.Empty(t, res.Errs)
	require.Len(t, res.Issues, 201)
	assert.Equal(t, "a007", res.Issues[0].ShortID)
	assert.Equal(t, "b001", res.Issues[1].ShortID)
}

func TestAPIClientListUnlimitedFollowsCursors(t *testing.T) {
	f := katafake.New(t)
	f.ListPages = map[string]gen.ListIssuesResponseBody{
		"":   {Issues: []gen.IssueOut{{ShortID: "a1", QualifiedID: "reviews#a1", Status: "open"}}, NextCursor: new("c1"), Truncated: true},
		"c1": {Issues: []gen.IssueOut{{ShortID: "a2", QualifiedID: "reviews#a2", Status: "open"}}, NextCursor: new("c2"), Truncated: true},
		"c2": {Issues: []gen.IssueOut{{ShortID: "a3", QualifiedID: "reviews#a3", Status: "open"}}, Complete: true},
	}
	c := apiClientFor(t, f, boundWorkspace(t, f))
	issues, err := c.List(t.Context(), ListOpts{Unlimited: true})
	require.NoError(t, err)
	var ids []string
	for _, issue := range issues {
		ids = append(ids, issue.ShortID)
	}
	assert.Equal(t, []string{"a1", "a2", "a3"}, ids)
	reqs := f.Requests()
	require.Len(t, reqs, 4) // project resolve + three pages
	for _, r := range reqs[1:] {
		assert.Equal(t, "oldest", r.Query.Get("sort"), "cursors need a stable order")
		assert.Equal(t, "200", r.Query.Get("limit"), "without a limit Kata returns no cursor")
	}
	assert.Equal(t, []string{"", "c1", "c2"}, []string{reqs[1].Query.Get("cursor"), reqs[2].Query.Get("cursor"), reqs[3].Query.Get("cursor")})
}

func TestAPIClientListUnlimitedStopsOnARepeatedCursor(t *testing.T) {
	f := katafake.New(t)
	f.ListPages = map[string]gen.ListIssuesResponseBody{
		"":     {Issues: []gen.IssueOut{{ShortID: "a1", Status: "open"}}, NextCursor: new("same"), Truncated: true},
		"same": {Issues: []gen.IssueOut{{ShortID: "a2", Status: "open"}}, NextCursor: new("same"), Truncated: true},
	}
	c := apiClientFor(t, f, boundWorkspace(t, f))
	_, err := c.List(t.Context(), ListOpts{Unlimited: true})
	require.ErrorIs(t, err, ErrInvalidResponse)
}

// Kata honors a list cursor from API schema 0.27.0. An older server ignores it
// and would answer every page request with the first page, so the complete
// graph is read in one request, which is what `kata list --limit 0` does.
func TestAPIClientListUnlimitedOnAServerWithoutCursorPagination(t *testing.T) {
	for _, schema := range []string{"0.21.0", "0.26.9"} {
		f := katafake.New(t)
		f.APISchema = schema
		wantBody := ""
		if schema == "0.26.9" {
			wantBody = strings.Repeat("x", (16<<20)+1)
		}
		f.Override = func(w http.ResponseWriter, r *http.Request) bool {
			if r.URL.Path != "/api/v1/projects/7/issues" {
				return false
			}
			f.Reply(w, map[string]any{"issues": []gen.IssueOut{
				{ShortID: "a1", Status: "open", Body: wantBody}, {ShortID: "a2", Status: "open"}, {ShortID: "a3", Status: "open"},
			}})
			return true
		}
		c := apiClientFor(t, f, boundWorkspace(t, f))
		issues, err := c.List(t.Context(), ListOpts{Unlimited: true})
		require.NoError(t, err, schema)
		require.Len(t, issues, 3, schema)
		assert.Equal(t, wantBody, issues[0].Body, "legacy responses retain the complete body")
		var lists []katafake.Request
		for _, r := range f.Requests() {
			if strings.HasSuffix(r.Path, "/issues") {
				lists = append(lists, r)
			}
		}
		require.Len(t, lists, 1, schema)
		for _, param := range []string{"limit", "cursor", "sort"} {
			assert.False(t, lists[0].Query.Has(param), "%s: %s would be ignored or truncate", schema, param)
		}
	}
}

func TestAPIClientListRejectsInvalidPages(t *testing.T) {
	for _, tc := range []struct {
		name      string
		schema    string
		unlimited bool
		body      string
	}{
		{name: "unfinished final page", schema: "0.28.0", unlimited: true, body: `{"issues":[{"short_id":"a1","status":"open"}],"complete":false,"truncated":true}`},
		{name: "bounded list missing issues", schema: "0.28.0", body: `{}`},
		{name: "legacy list missing issues", schema: "0.26.9", unlimited: true, body: `{}`},
		{name: "paginated list missing issues", schema: "0.28.0", unlimited: true, body: `{"complete":true}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := katafake.New(t)
			f.APISchema = tc.schema
			f.Override = func(w http.ResponseWriter, r *http.Request) bool {
				if r.Method != http.MethodGet || !strings.HasSuffix(r.URL.Path, "/issues") {
					return false
				}
				jsonHandler(tc.body)(w, r)
				return true
			}
			c := apiClientFor(t, f, boundWorkspace(t, f))
			_, err := c.List(t.Context(), ListOpts{Unlimited: tc.unlimited})
			require.ErrorIs(t, err, ErrInvalidResponse)
		})
	}
}

func TestAPIClientShow(t *testing.T) {
	f := katafake.New(t)
	issue := f.AddIssue(7, "abc4", "Task", "Do it", "bug")
	issue.Links = []gen.LinkOut{
		{Type: "blocks", From: gen.LinkPeer{ShortID: "x1", Project: "other", QualifiedID: "other#x1", Status: "open"}, To: gen.LinkPeer{ShortID: "abc4", Project: "reviews", QualifiedID: "reviews#abc4", Status: "open"}},
		{Type: "parent", From: gen.LinkPeer{ShortID: "abc4", Project: "reviews", QualifiedID: "reviews#abc4", Status: "open"}, To: gen.LinkPeer{ShortID: "p1", Project: "reviews", QualifiedID: "reviews#p1", Status: "open"}},
		{Type: "related", From: gen.LinkPeer{ShortID: "abc4", Project: "reviews", QualifiedID: "reviews#abc4", Status: "open"}, To: gen.LinkPeer{ShortID: "r1", Project: "reviews", QualifiedID: "reviews#r1", Status: "closed"}},
	}
	f.AddIssue(8, "zzz9", "Elsewhere", "")
	c := apiClientFor(t, f, boundWorkspace(t, f))

	got, err := c.Show(t.Context(), "abc4")
	require.NoError(t, err)
	assert.Equal(t, "reviews#abc4", got.QualifiedID)
	assert.Equal(t, "Do it", got.Body)
	assert.Equal(t, []string{"bug"}, got.Labels)
	require.NotNil(t, got.Parent)
	assert.Equal(t, "reviews#p1", got.Parent.QualifiedID)
	require.Len(t, got.BlockedBy, 1)
	assert.Equal(t, "other#x1", got.BlockedBy[0].QualifiedID)
	assert.Empty(t, got.Blocks)
	require.Len(t, got.Related, 1)

	qualified, err := c.Show(t.Context(), "other#zzz9")
	require.NoError(t, err)
	assert.Equal(t, "other#zzz9", qualified.QualifiedID, "a qualified ref selects its own project")
}

func TestAPIClientShowFollowsMovedIssue(t *testing.T) {
	for _, canonicalID := range []string{"def5"} {
		t.Run(canonicalID, func(t *testing.T) {
			f := katafake.New(t)
			moved := f.AddIssue(8, canonicalID, "Moved issue", "")
			f.Override = func(w http.ResponseWriter, r *http.Request) bool {
				switch r.URL.Path {
				case "/api/v1/projects/7/issues/abc4":
					f.Reply(w, gen.ShowIssueResponseBody{Issue: gen.ShowIssueOut{
						ProjectID: moved.Out.ProjectID, UID: moved.Out.UID, ShortID: moved.Out.ShortID,
						Title: moved.Out.Title, Status: moved.Out.Status,
					}})
				case "/api/v1/projects/8":
					f.Reply(w, gen.ShowProjectResponseBody{Project: f.Projects[1]})
				default:
					return false
				}
				return true
			}
			c := apiClientFor(t, f, t.TempDir())

			got, err := c.Show(t.Context(), "reviews#abc4")
			require.NoError(t, err)
			assert.Equal(t, canonicalID, got.ShortID)
			assert.Equal(t, "other#"+canonicalID, got.QualifiedID)
		})
	}
}

func TestAPIClientShowRejectsHostileRefsWithoutARequest(t *testing.T) {
	f := katafake.New(t)
	c := apiClientFor(t, f, t.TempDir())
	for _, ref := range []string{"", "a/b", "../x", "a?b", "other#", "#abc4", "x#a/b"} {
		_, err := c.Show(t.Context(), ref)
		require.ErrorIs(t, err, ErrRequestRejected, ref)
	}
	assert.Empty(t, f.AllRequests())
}

func TestAPIClientShowRejectsIncompleteIdentity(t *testing.T) {
	f := katafake.New(t)
	f.AddIssue(7, "abc4", "Task", "")
	// A reply without a project ID cannot identify the resolved issue.
	f.Override = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodGet || !strings.HasPrefix(r.URL.Path, "/api/v1/projects/7/issues/") {
			return false
		}
		f.Reply(w, gen.ShowIssueResponseBody{Issue: gen.ShowIssueOut{ShortID: "zzzz", UID: "U1", Status: "open"}, Labels: []gen.IssueLabel{}, Links: []gen.LinkOut{}, Comments: []gen.CommentOut{}})
		return true
	}
	c := apiClientFor(t, f, boundWorkspace(t, f))
	_, err := c.Show(t.Context(), "abc4")
	require.ErrorIs(t, err, ErrInvalidResponse)
}

func TestAPIClientCreateSendsWireFieldsAndRecordsAttribution(t *testing.T) {
	for _, principal := range []string{"", "service-reviewer"} {
		t.Run("principal="+principal, func(t *testing.T) {
			f := katafake.New(t)
			f.Principal = principal
			c := apiClientFor(t, f, t.TempDir())
			priority := 0
			res, err := c.Create(t.Context(), CreateReq{
				Title: "Review failed", Body: "body", Labels: []string{"roborev", "review-failed"}, Priority: &priority,
				IdempotencyKey: "roborev:job:1:review.failed",
			})
			require.NoError(t, err)
			assert := assert.New(t)
			assert.NotEmpty(res.ShortID)
			assert.False(res.Reused)
			author := principal
			if author == "" {
				author = "roborev"
			}
			assert.Equal(author, res.Attribution.Author, "record Kata's actual author")
			post := lastPost(t, f)
			body := post.JSON(t)
			assert.Equal("roborev", body["actor"], "the requested actor never impersonates the credential's principal")
			assert.Equal("Review failed", body["title"])
			assert.Equal("body", body["body"])
			assert.Equal([]any{"roborev", "review-failed"}, body["labels"])
			assert.InDelta(0, body["priority"], 0, "a zero priority is sent")
			assert.NotContains(body, "force_new", "a look-alike is surfaced, as the CLI does")
		})
	}
}

func TestAPIClientTimesOut(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hung := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			<-r.Context().Done()
			return nil, r.Context().Err()
		})}
		cfg := config.KataIntegrationConfig{Enabled: true, Endpoint: "https://kata.example.com", APIKey: testAPIKey, DefaultProject: "reviews"}
		c, err := NewAPIClient(namedWorkspace(t, "reviews"), cfg, WithHTTPClient(hung), WithTimeout(2*time.Second))
		require.NoError(t, err)
		errc := make(chan error, 1)
		go func() { _, err := c.List(t.Context(), ListOpts{}); errc <- err }()
		synctest.Wait()
		assert.Empty(t, errc, "request returned before the configured deadline")
		require.ErrorIs(t, <-errc, ErrUnreachable)
	})
}

func lastPost(t *testing.T, f *katafake.Server) katafake.Request {
	t.Helper()
	var posts []katafake.Request
	for _, r := range f.Requests() {
		if r.Method == http.MethodPost {
			posts = append(posts, r)
		}
	}
	require.NotEmpty(t, posts, "no POST was sent")
	return posts[len(posts)-1]
}

func newStatusServer(t *testing.T, status int) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }))
	t.Cleanup(srv.Close)
	return srv
}

func apiClientFromURL(t *testing.T, rawURL string) *APIClient {
	t.Helper()
	cfg := config.KataIntegrationConfig{Enabled: true, Endpoint: rawURL, APIKey: testAPIKey, DefaultProject: "reviews"}
	c, err := NewAPIClient(namedWorkspace(t, "reviews"), cfg)
	require.NoError(t, err)
	return c
}

// A reused client must not turn an earlier successful lookup into authority
// for a later request after the server or destination has changed.
func TestAPIClientRechecksCompatibilityAndProject(t *testing.T) {
	list := func(c *APIClient) error { _, err := c.List(t.Context(), ListOpts{}); return err }
	create := func(c *APIClient) error {
		_, err := c.Create(t.Context(), CreateReq{Title: "review findings", IdempotencyKey: "retry"})
		return err
	}
	for _, tc := range []struct {
		name    string
		bound   bool
		run     func(*APIClient) error
		apply   func(*katafake.Server)
		restore func(*katafake.Server)
		want    error
	}{
		{
			name: "list/incompatible health", bound: true, run: list,
			apply: func(f *katafake.Server) { f.APISchema = "0.20.0" }, want: ErrIncompatible,
		},
		{
			name: "create/incompatible health", run: create,
			apply: func(f *katafake.Server) { f.APISchema = "0.20.0" }, want: ErrIncompatible,
		},
		{
			name: "create/renamed default project", run: create,
			apply:   func(f *katafake.Server) { f.Projects[0].Name = "renamed" },
			restore: func(f *katafake.Server) { f.Projects[0].Name = "reviews" }, want: ErrProjectNotFound,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := katafake.New(t)
			f.AddIssue(7, "abc4", "Task", "")
			workdir := t.TempDir()
			if tc.bound {
				workdir = boundWorkspace(t, f)
			}
			c := apiClientFor(t, f, workdir)
			require.NoError(t, tc.run(c))
			before := len(f.AllRequests())
			tc.apply(f)
			require.ErrorIs(t, tc.run(c), tc.want)
			for _, r := range f.AllRequests()[before:] {
				assert.NotContains(t, r.Path, "/issues", "no issue operation can reuse stale authorization")
			}
			if tc.restore != nil {
				tc.restore(f)
				require.NoError(t, tc.run(c))
			}
		})
	}
}

func FuzzAPIClientIdempotencyHeader(f *testing.F) {
	for _, key := range []string{"", "opaque:key/with?punctuation", "tab\tkey", "é", "\xff", "bad\nkey", "bad\x00key", "bad\x7fkey"} {
		f.Add(key)
	}
	f.Fuzz(func(t *testing.T, key string) {
		var posted []string
		client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			body := `{"api_schema_version":"0.28.0"}`
			switch r.URL.Path {
			case "/api/v1/projects":
				body = `{"projects":[{"id":7,"name":"reviews","active":true}]}`
			case "/api/v1/projects/7/issues":
				posted = append(posted, r.Header.Get("Idempotency-Key"))
				body = `{"issue":{"short_id":"abc4"}}`
			}
			return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
		})}
		c, err := NewAPIClient("", config.KataIntegrationConfig{
			Enabled: true, Endpoint: "https://kata.example.com",
		}, WithHTTPClient(client))
		require.NoError(t, err)
		_, err = c.Create(t.Context(), CreateReq{Title: "retry test", Project: "reviews", IdempotencyKey: key})
		valid := true
		for i := range len(key) {
			if key[i] < 0x20 && key[i] != '\t' || key[i] == 0x7f {
				valid = false
			}
		}
		if !valid {
			require.ErrorIs(t, err, ErrRequestRejected)
			require.Empty(t, posted, "invalid headers cause no write")
			return
		}
		require.NoError(t, err)
		require.Equal(t, []string{key}, posted, "valid opaque keys reach the transport unchanged")
	})
}

// Kata's DiscoverPaths stops the .kata.toml search at the nearest .git marker.
// An unbound nested Git workspace should therefore use the configured default.
func TestAPIClientBindingDoesNotEscapeGitWorkspace(t *testing.T) {
	for _, name := range []string{"directory", "file"} {
		t.Run(name, func(t *testing.T) {
			f := katafake.New(t)
			parent := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(parent, ".kata.toml"), []byte("version = 1\n[project]\nname = \"reviews\"\n"), 0o600))
			workspace := filepath.Join(parent, "nested")
			require.NoError(t, os.Mkdir(workspace, 0o700))
			if name == "file" {
				require.NoError(t, os.WriteFile(filepath.Join(workspace, ".git"), []byte("gitdir: ../git-metadata\n"), 0o600))
			} else {
				require.NoError(t, os.Mkdir(filepath.Join(workspace, ".git"), 0o700))
			}
			c := apiClientFor(t, f, workspace, func(cfg *config.KataIntegrationConfig) { cfg.DefaultProject = "other" })
			_, err := c.Create(t.Context(), CreateReq{Title: "Git-bounded workspace selection", IdempotencyKey: "review:git-boundary"})
			require.NoError(t, err)
			assert.Equal(t, "/api/v1/projects/8/issues", lastPost(t, f).Path, "the lexical ancestor cannot select the destination")
		})
	}
}

func TestDiscoverWorkspacePhysicalRepository(t *testing.T) {
	parent := t.TempDir()
	workspace := filepath.Join(parent, "nested")
	require.NoError(t, os.MkdirAll(filepath.Join(workspace, "sub"), 0o700))
	for dir, project := range map[string]string{parent: "reviews", workspace: "other"} {
		require.NoError(t, os.Mkdir(filepath.Join(dir, ".git"), 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(dir, ".kata.toml"), []byte("version = 1\n[project]\nname = \""+project+"\"\n"), 0o600))
	}
	linked := filepath.Join(parent, "linked")
	err := os.Symlink(filepath.Join(workspace, "sub"), linked)
	if runtime.GOOS == "windows" && errors.Is(err, syscall.Errno(1314)) {
		t.Skip("directory symlinks require Windows privileges or developer mode")
	}
	require.NoError(t, err)
	selected, err := discoverWorkspace(linked)
	require.NoError(t, err)
	physical, err := filepath.EvalSymlinks(workspace)
	require.NoError(t, err)
	assert.Equal(t, physical, selected.root)
	assert.Equal(t, "other", selected.name)
}

func TestAPIClientIgnoresNestedLocalBinding(t *testing.T) {
	root := t.TempDir()
	child := filepath.Join(root, "child")
	require.NoError(t, os.Mkdir(child, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(root, ".kata.toml"), []byte("version = 1\n[project]\nname = \"reviews\"\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(child, ".kata.local.toml"), []byte("version = 1\n[project]\nname = \"other\"\n"), 0o600))
	f := katafake.New(t)
	f.Override = func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/api/v1/projects/resolve" {
			return false
		}
		var body map[string]any
		assert.NoError(t, json.UnmarshalRead(r.Body, &body))
		assert.Equal(t, map[string]any{"alias": map[string]any{"identity": "local://" + root, "kind": "local"}}, body)
		f.Reply(w, gen.ProjectResolveBody{Project: f.Projects[0]})
		return true
	}
	b, err := apiClientFor(t, f, child).Binding(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "reviews", b.Project)
}

// Implicit workspace selection follows a registered alias, while explicit
// selection keeps its name. A resolver refusal other than "not registered"
// must never trigger attachment or a fallback request.
func TestAPIClientRegisteredAliasSelection(t *testing.T) {
	const project = "version = 1\n[project]\n"
	const reviews = project + "name = \"reviews\"\n"
	const other = project + "name = \"other\"\n"
	for _, tc := range []struct {
		name, binding, project, schema, override string
		status                                   int
		code                                     string
		wantErr                                  error
		alias                                    bool
	}{
		{name: "implicit canonical", binding: reviews, project: "other", schema: "0.21.0", alias: true},
		{name: "default", project: "other"},
		{name: "named override", binding: other, override: "reviews", project: "reviews"},
		{name: "issue-scoped credential", binding: reviews, status: 403, code: "scoped_operation_forbidden", wantErr: ErrProjectNotFound, alias: true},
		{name: "project hidden from the credential", binding: reviews, status: 404, code: "not_found", wantErr: ErrProjectNotFound, alias: true},
		{name: "bootstrap refused", binding: reviews, status: 403, code: "bootstrap_token_write_forbidden", wantErr: ErrAuthenticationRequired, alias: true},
		{name: "committed legacy identity", binding: project + "identity = \"code.example/team/reviews\"\n", project: "reviews", alias: true},
		{name: "invalid syntax", binding: "not = = toml", wantErr: ErrInvalidBinding},
		{name: "committed version unsupported", binding: "version = 2\n[project]\nname = \"reviews\"\n", wantErr: ErrInvalidBinding},
		{name: "committed empty after trim", binding: project + "name = \"  \"\n", wantErr: ErrInvalidBinding},
		{name: "committed control", binding: project + "name = \"rev\\niews\"\n", wantErr: ErrInvalidBinding},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			f := katafake.New(t)
			if tc.schema != "" {
				f.APISchema = tc.schema
			}
			workspace := t.TempDir()
			if tc.binding != "" {
				require.NoError(t, os.WriteFile(filepath.Join(workspace, ".kata.toml"), []byte(tc.binding), 0o600))
			}
			f.Override = func(w http.ResponseWriter, r *http.Request) bool {
				if r.URL.Path != "/api/v1/projects/resolve" {
					return false
				}
				assert.Equal(http.MethodPost, r.Method)
				var body map[string]any
				assert.NoError(json.UnmarshalRead(r.Body, &body))
				assert.Equal(map[string]any{"alias": map[string]any{"identity": "local://" + workspace, "kind": "local"}}, body,
					"neither name nor start_path may authorize first-seen attachment")
				if tc.status != 0 {
					f.Fail(w, tc.status, tc.code, "synthetic resolver refusal")
				} else {
					canonical := f.Projects[1]
					if tc.project == "reviews" {
						canonical = f.Projects[0]
					}
					f.Reply(w, gen.ProjectResolveBody{Project: canonical, Alias: gen.ProjectAlias{
						AliasIdentity: "local://" + workspace, AliasKind: "local", ID: 1, ProjectID: canonical.ID, CreatedAt: time.Unix(0, 0).UTC(),
					}})
				}
				return true
			}
			c := apiClientFor(t, f, workspace, func(cfg *config.KataIntegrationConfig) { cfg.DefaultProject = "other" })
			_, err := c.Create(t.Context(), CreateReq{Title: "Alias-selected review", Project: tc.override})
			require.ErrorIs(t, err, tc.wantErr)
			assert.Equal(tc.code, ErrorCode(err))
			if tc.code == "scoped_operation_forbidden" {
				require.NotErrorIs(t, err, ErrAuthenticationRequired)
				assert.Equal(StateProjectNotFound, statusForError(err, "").State)
			}
			if errors.Is(tc.wantErr, ErrInvalidBinding) {
				assert.Empty(f.AllRequests(), "invalid local input must not contact the server or select a default")
				return
			}
			var requests []string
			for _, r := range f.AllRequests() {
				requests = append(requests, r.Method+" "+r.Path)
			}
			wantRequests := []string{"GET /api/v1/health", "GET /api/v1/projects"}
			if tc.alias {
				wantRequests[1] = "POST /api/v1/projects/resolve"
			}
			if tc.wantErr == nil {
				path := map[string]string{"reviews": "/api/v1/projects/7/issues", "other": "/api/v1/projects/8/issues"}[tc.project]
				wantRequests = append(wantRequests, "POST "+path)
			}
			assert.Equal(wantRequests, requests, "one fresh selection, no fallback or writes after refusal")
		})
	}
}

// A fork's remote is not the alias Kata registered, but its .kata.toml still
// names the project. The kata CLI selects that project and registers the new
// alias; roborev selects it and registers nothing.
func TestAPIClientUsesTheBindingNameForAnUnregisteredAlias(t *testing.T) {
	f := katafake.New(t)
	f.AddIssue(8, "abc4", "Task in other", "")
	repo := testutil.NewTestRepo(t)
	repo.RunGit("remote", "add", "origin", "https://code.example/fork/repo.git")
	repo.WriteFile(".kata.toml", "version = 1\n[project]\nname = \"other\"\n")
	c := apiClientFor(t, f, repo.Root)
	ctx := t.Context()

	b, err := c.Binding(ctx)
	require.NoError(t, err)
	assert.Equal(t, "other", b.Project)
	issues, err := c.List(ctx, ListOpts{})
	require.NoError(t, err)
	require.Len(t, issues, 1)
	assert.Equal(t, "abc4", issues[0].ShortID)
	_, registered := f.AliasProject("code.example/fork/repo")
	assert.False(t, registered, "reading through the connection must not register the workspace")

	// Once Kata knows the alias, it wins over the name in the file, so a
	// renamed project keeps resolving.
	f.RegisterAlias("code.example/fork/repo", 7)
	b, err = c.Binding(ctx)
	require.NoError(t, err)
	assert.Equal(t, "reviews", b.Project)

	// An alias registered to an archived project is refused by Kata, and the
	// name cannot select the archived project either.
	archivedAt := time.Unix(1, 0).UTC()
	f.Projects = append(f.Projects, gen.ProjectOut{ID: 9, Name: "retired", Active: true, DeletedAt: &archivedAt, UID: "P9"})
	archived := testutil.NewTestRepo(t)
	archived.RunGit("remote", "add", "origin", "https://code.example/team/retired.git")
	archived.WriteFile(".kata.toml", "version = 1\n[project]\nname = \"retired\"\n")
	f.RegisterAlias("code.example/team/retired", 9)
	_, err = apiClientFor(t, f, archived.Root).Binding(ctx)
	require.ErrorIs(t, err, ErrProjectNotFound)

	// A name Kata does not know is still an error.
	stale := testutil.NewTestRepo(t)
	stale.WriteFile(".kata.toml", "version = 1\n[project]\nname = \"ghost\"\n")
	_, err = apiClientFor(t, f, stale.Root).Binding(ctx)
	require.ErrorIs(t, err, ErrProjectNotFound)
}

// After a rename, Kata knows the project by its new name while .kata.toml and
// older commit messages still use the old one. Both names refer to this
// workspace's project, and the issue is read from the registered project.
func TestResolveContextAcceptsBothNamesOfARenamedProject(t *testing.T) {
	f := katafake.New(t)
	f.AddIssue(8, "abc4", "Task in the renamed project", "")
	f.AddIssue(7, "abc4", "Task in a project that reused the old name", "")
	repo := testutil.NewTestRepo(t)
	repo.RunGit("remote", "add", "origin", "https://code.example/team/renamed.git")
	repo.WriteFile(".kata.toml", "version = 1\n[project]\nname = \"reviews\"\n")
	f.RegisterAlias("code.example/team/renamed", 8)
	c := apiClientFor(t, f, repo.Root)

	for _, message := range []string{"fix reviews#abc4", "fix other#abc4", "fix kata#abc4"} {
		res, err := ResolveContext(t.Context(), c, ModeCurrent, []string{message})
		require.NoError(t, err, message)
		require.Empty(t, res.Errs, message)
		require.Len(t, res.Issues, 1, message)
		assert.Equal(t, "Task in the renamed project", res.Issues[0].Title, message)
	}

	res, err := ResolveContext(t.Context(), c, ModeCurrent, []string{"fix elsewhere#abc4"})
	require.NoError(t, err)
	assert.Empty(t, res.Issues, "another project's reference is not this workspace's task")
}

// Git identity follows the producer's origin preference and normalization.
// Selecting by the stale file name, another remote, or an unnormalized URL
// must not direct a request at the old project.
func TestAPIClientRegisteredGitAlias(t *testing.T) {
	repo := testutil.NewTestRepo(t)
	repo.RunGit("remote", "add", "backup", "https://code.example/other/repo.git")
	repo.RunGit("remote", "add", "origin", "git@code.example:Team/Review%20Repo.git")
	repo.WriteFile(".kata.toml", "version = 1\n[project]\nname = \"reviews\"\n")
	f := katafake.New(t)
	f.Override = func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/api/v1/projects/resolve" {
			return false
		}
		var body map[string]any
		assert.NoError(t, json.UnmarshalRead(r.Body, &body))
		assert.Equal(t, map[string]any{"alias": map[string]any{"identity": "code.example/Team/Review-Repo", "kind": "git"}}, body)
		f.Reply(w, gen.ProjectResolveBody{Project: f.Projects[1], Alias: gen.ProjectAlias{
			AliasIdentity: "code.example/Team/Review-Repo", AliasKind: "git", ID: 1, ProjectID: 8, CreatedAt: time.Unix(0, 0).UTC(),
		}})
		return true
	}
	b, err := apiClientFor(t, f, repo.Root).Binding(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "other", b.Project)
	reqs := f.Requests()
	require.Len(t, reqs, 1)
	assert.Equal(t, "/api/v1/projects/resolve", reqs[0].Path)
}

// A client built without a working directory has no workspace. It must not
// read a binding from the directory the process happens to run in.
func TestAPIClientWithoutWorkdirHasNoWorkspace(t *testing.T) {
	f := katafake.New(t)
	t.Chdir(boundWorkspace(t, f))
	c, err := NewAPIClient("", kataConfigFor(f.URL()))
	require.NoError(t, err)
	_, err = c.Binding(t.Context())
	require.ErrorIs(t, err, ErrNoBinding)
	assert.Empty(t, f.AllRequests())
}
