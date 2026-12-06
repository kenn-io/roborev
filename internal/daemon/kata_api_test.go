package daemon

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	katagen "go.kenn.io/kata/pkg/client/generated"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/kata/katafake"
)

const kataTestCredential = "synthetic-kata-credential"

// kataAPIServer is a daemon whose Kata connection points at a fake Kata.
func kataAPIServer(t *testing.T) (*Server, *katafake.Server) {
	t.Helper()
	fake := katafake.New(t)
	server, _, _ := newTestServer(t)
	enableKataConnection(server, fake)
	return server, fake
}

func kataGet(t *testing.T, server *Server, path string, query url.Values) *httptest.ResponseRecorder {
	t.Helper()
	target := path
	if len(query) > 0 {
		target += "?" + query.Encode()
	}
	w := httptest.NewRecorder()
	server.httpServer.Handler.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, target, nil))
	return w
}

func decodeKata[T any](t *testing.T, w *httptest.ResponseRecorder) T {
	t.Helper()
	var out T
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out), w.Body.String())
	return out
}

func TestKataStatusWithoutConnectionRequests(t *testing.T) {
	t.Run("KataStatusDisabledMakesNoRequest", func(t *testing.T) {
		fake := katafake.New(t)
		server, _, _ := newTestServer(t)
		server.configWatcher.Config().Integrations.Kata = config.KataIntegrationConfig{Endpoint: fake.URL(), DefaultProject: "reviews"}

		w := kataGet(t, server, "/api/kata/status", nil)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		status := decodeKata[KataStatusBody](t, w)
		assert.False(t, status.Enabled)
		assert.Equal(t, "disabled", status.State)
		assert.Empty(t, fake.AllRequests())
	})
	t.Run("KataStatusConnectionOnlyDoesNotContactKata", func(t *testing.T) {
		server, fake := kataAPIServer(t)
		w := kataGet(t, server, "/api/kata/status", url.Values{"connection_only": {"true"}})
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		status := decodeKata[KataStatusBody](t, w)
		assert.True(t, status.Enabled)
		assert.Empty(t, fake.AllRequests())
	})
}

func TestKataStatusReportsTheConnection(t *testing.T) {
	server, fake := kataAPIServer(t)
	w := kataGet(t, server, "/api/kata/status", url.Values{"project": {"other"}})
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	status := decodeKata[KataStatusBody](t, w)
	assert.True(t, status.Enabled)
	assert.Equal(t, "ready", status.State, status.Message)
	assert.Equal(t, "other", status.Project, "the requested project is in effect")
	assert.Equal(t, "reviews", status.DefaultProject)
	assert.Equal(t, "v0.19.0", status.ServerVersion)
	assert.Equal(t, "0.28.0", status.APISchemaVersion)
	assert.NotContains(t, w.Body.String(), kataTestCredential)
	assert.NotContains(t, w.Body.String(), fake.URL(), "the endpoint stays on the daemon")

	w = kataGet(t, server, "/api/kata/status", nil)
	assert.Equal(t, "reviews", decodeKata[KataStatusBody](t, w).Project, "an unbound repository uses default_project")

	w = kataGet(t, server, "/api/kata/status", url.Values{"project": {"ghost"}})
	status = decodeKata[KataStatusBody](t, w)
	assert.Equal(t, "project_not_found", status.State)
	assert.Equal(t, "ghost", status.Project)
}

func TestKataStatusResolvesWorkspaceAlias(t *testing.T) {
	server, fake := kataAPIServer(t)
	const identity = "code.example/Team/Review-Repo"
	fake.Override = func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/api/v1/projects/resolve" {
			return false
		}
		fake.Reply(w, katagen.ProjectResolveBody{
			Project: fake.Projects[1],
			Alias: katagen.ProjectAlias{
				AliasIdentity: identity, AliasKind: "git", ID: 1, ProjectID: fake.Projects[1].ID,
				CreatedAt: time.Unix(0, 0).UTC(),
			},
		})
		return true
	}

	query := url.Values{
		"workspace_alias_identity": {identity},
		"workspace_alias_kind":     {"git"},
	}
	w := kataGet(t, server, "/api/kata/status", query)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	status := decodeKata[KataStatusBody](t, w)
	assert.Equal(t, "ready", status.State, status.Message)
	assert.Equal(t, "other", status.Project, "the alias resolves to the canonical project name")

	requests := fake.Requests()
	require.Len(t, requests, 1)
	assert.Equal(t, http.MethodPost, requests[0].Method)
	assert.Equal(t, "/api/v1/projects/resolve", requests[0].Path)
}

func TestKataStatusStates(t *testing.T) {
	t.Run("old server", func(t *testing.T) {
		server, fake := kataAPIServer(t)
		fake.APISchema = "0.27.0"
		status := decodeKata[KataStatusBody](t, kataGet(t, server, "/api/kata/status", nil))
		assert.Equal(t, "ready", status.State)
		fake.APISchema = "0.20.0"
		assert.Equal(t, "incompatible", decodeKata[KataStatusBody](t, kataGet(t, server, "/api/kata/status", nil)).State)
	})
	t.Run("credential rejected", func(t *testing.T) {
		server, fake := kataAPIServer(t)
		fake.Token = "a-different-credential"
		assert.Equal(t, "authentication_required", decodeKata[KataStatusBody](t, kataGet(t, server, "/api/kata/status", nil)).State)
	})
	t.Run("unreachable", func(t *testing.T) {
		server, _ := kataAPIServer(t)
		listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
		require.NoError(t, err)
		addr := listener.Addr().String()
		require.NoError(t, listener.Close())
		server.configWatcher.Config().Integrations.Kata.Endpoint = "http://" + addr
		assert.Equal(t, "unreachable", decodeKata[KataStatusBody](t, kataGet(t, server, "/api/kata/status", nil)).State)
	})
}

func TestKataIssuesListsTheDefaultProjectForTheCaller(t *testing.T) {
	server, fake := kataAPIServer(t)
	fake.AddIssue(7, "aaa1", "In reviews", "body", "bug")
	fake.AddIssue(8, "bbb2", "In other", "")
	closed := fake.AddIssue(7, "ccc3", "Closed", "")
	closed.Out.Status = "closed"
	// The daemon's own directory carries a binding that must not be consulted.
	stray := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(stray, ".kata.toml"), []byte("version = 1\n[project]\nname = \"other\"\n"), 0o600))
	t.Chdir(stray)

	w := kataGet(t, server, "/api/kata/issues", nil)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	out := decodeKata[struct{ Issues []KataIssue }](t, w)
	require.Len(t, out.Issues, 1)
	assert.Equal(t, "aaa1", out.Issues[0].ShortID)
	assert.Equal(t, []string{"bug"}, out.Issues[0].Labels)

	w = kataGet(t, server, "/api/kata/issues", url.Values{"project": {"other"}, "status": {"all"}})
	out = decodeKata[struct{ Issues []KataIssue }](t, w)
	require.Len(t, out.Issues, 1)
	assert.Equal(t, "bbb2", out.Issues[0].ShortID)

	w = kataGet(t, server, "/api/kata/issues", url.Values{"unlimited": {"true"}, "status": {"closed"}})
	out = decodeKata[struct{ Issues []KataIssue }](t, w)
	require.Len(t, out.Issues, 1)
	assert.Equal(t, "ccc3", out.Issues[0].ShortID)
}

func TestKataEndpointsRejectInvalidOrUnavailableConnections(t *testing.T) {
	t.Run("KataIssuesRejectsBadInput", func(t *testing.T) {
		server, fake := kataAPIServer(t)
		for name, tc := range map[string]struct {
			query url.Values
			want  int
		}{
			"status":  {url.Values{"status": {"stale"}}, http.StatusBadRequest},
			"project": {url.Values{"project": {"ghost"}}, http.StatusNotFound},
		} {
			w := kataGet(t, server, "/api/kata/issues", tc.query)
			assert.Equal(t, tc.want, w.Code, "%s: %s", name, w.Body.String())
		}
		for _, r := range fake.Requests() {
			assert.NotContains(t, r.Path, "/issues", "a rejected request reads nothing: %s", r.Path)
		}
	})
	t.Run("KataWorkspaceAliasCannotBeCombinedWithProjectName", func(t *testing.T) {
		server, fake := kataAPIServer(t)
		query := url.Values{
			"project":                  {"reviews"},
			"workspace_alias_identity": {"code.example/team/repo"},
			"workspace_alias_kind":     {"git"},
		}
		w := kataGet(t, server, "/api/kata/issues", query)
		assert.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())

		assert.Empty(t, fake.AllRequests(), "ambiguous selection never reaches Kata")
	})
	t.Run("KataEndpointsRefuseWhenTheConnectionIsOffOrBroken", func(t *testing.T) {
		server, _, _ := newTestServer(t)
		for _, call := range []func() *httptest.ResponseRecorder{
			func() *httptest.ResponseRecorder { return kataGet(t, server, "/api/kata/issues", nil) },
			func() *httptest.ResponseRecorder {
				return kataGet(t, server, "/api/kata/issue", url.Values{"ref": {"abc4"}})
			},
		} {
			w := call()
			assert.Equal(t, http.StatusConflict, w.Code, "disabled: %s", w.Body.String())
		}

		credentialPath := filepath.Join(t.TempDir(), "missing")
		server.configWatcher.Config().Integrations.Kata = config.KataIntegrationConfig{Enabled: true, Endpoint: "https://kata.example.com", APIKeyFile: credentialPath}
		for _, call := range []func() *httptest.ResponseRecorder{
			func() *httptest.ResponseRecorder { return kataGet(t, server, "/api/kata/issues", nil) },
			func() *httptest.ResponseRecorder {
				return kataGet(t, server, "/api/kata/issue", url.Values{"ref": {"abc4"}})
			},
		} {
			w := call()
			assert.Equal(t, http.StatusBadGateway, w.Code, "broken: %s", w.Body.String())
			assert.NotContains(t, w.Body.String(), kataTestCredential)
			assert.NotContains(t, w.Body.String(), credentialPath)
		}
	})
	t.Run("KataEndpointsMapKataFailures", func(t *testing.T) {
		server, fake := kataAPIServer(t)
		fake.Token = "another-credential"
		w := kataGet(t, server, "/api/kata/issues", nil)
		assert.Equal(t, http.StatusBadGateway, w.Code, w.Body.String())
		assert.NotContains(t, w.Body.String(), kataTestCredential)
		assert.NotContains(t, w.Body.String(), "another-credential")
	})
}

func TestKataIssueShowsOneIssue(t *testing.T) {
	server, fake := kataAPIServer(t)
	fake.AddIssue(7, "aaa1", "In reviews", "the body", "bug")
	fake.AddIssue(8, "bbb2", "In other", "")

	w := kataGet(t, server, "/api/kata/issue", url.Values{"ref": {"aaa1"}})
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	issue := decodeKata[KataIssue](t, w)
	assert.Equal(t, "reviews#aaa1", issue.QualifiedID)
	assert.Equal(t, "the body", issue.Body)

	issue = decodeKata[KataIssue](t, kataGet(t, server, "/api/kata/issue", url.Values{"ref": {"bbb2"}, "project": {"other"}}))
	assert.Equal(t, "other#bbb2", issue.QualifiedID)

	issue = decodeKata[KataIssue](t, kataGet(t, server, "/api/kata/issue", url.Values{"ref": {"other#bbb2"}}))
	assert.Equal(t, "other#bbb2", issue.QualifiedID, "a qualified ref selects its own project")
	issue = decodeKata[KataIssue](t, kataGet(t, server, "/api/kata/issue", url.Values{"ref": {"other#bbb2"}, "project": {"other"}}))
	assert.Equal(t, "other#bbb2", issue.QualifiedID)
	before := len(fake.AllRequests())
	w = kataGet(t, server, "/api/kata/issue", url.Values{"ref": {"other#bbb2"}, "project": {"reviews"}})
	assert.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
	assert.Len(t, fake.AllRequests(), before)

	assert.Equal(t, http.StatusNotFound, kataGet(t, server, "/api/kata/issue", url.Values{"ref": {"zzzz"}}).Code)
	for _, ref := range []string{"a/b", "../x", "other#", "#abc4"} {
		assert.Equal(t, http.StatusBadRequest, kataGet(t, server, "/api/kata/issue", url.Values{"ref": {ref}}).Code, ref)
	}
	assert.Equal(t, http.StatusUnprocessableEntity, kataGet(t, server, "/api/kata/issue", nil).Code, "ref is required")
}
