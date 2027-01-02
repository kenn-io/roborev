package github

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	googlegithub "github.com/google/go-github/v93/github"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestListOpenPullRequests_Pagination(t *testing.T) {
	for _, tt := range []struct {
		name       string
		pageStatus int
	}{
		{name: "all pages", pageStatus: http.StatusOK},
		{name: "later page fails", pageStatus: http.StatusBadGateway},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				assert := assert.New(t)
				httpClient := handlerTransport(func(w http.ResponseWriter, r *http.Request) {
					assert.Equal(http.MethodGet, r.Method)
					assert.Equal("/api/v3/repos/acme/api/pulls", r.URL.Path)
					assert.Equal("open", r.URL.Query().Get("state"))
					assert.Equal("100", r.URL.Query().Get("per_page"))
					w.Header().Set("Content-Type", "application/json")
					switch r.URL.Query().Get("page") {
					case "":
						w.Header().Set("Link", fmt.Sprintf("<http://%s%s?page=2>; rel=\"next\"", r.Host, r.URL.Path))
						var prs []map[string]int
						for number := 101; number > 1; number-- {
							prs = append(prs, map[string]int{"number": number})
						}
						assert.NoError(json.NewEncoder(w).Encode(prs))
					case "2":
						w.WriteHeader(tt.pageStatus)
						if tt.pageStatus == http.StatusOK {
							fmt.Fprint(w, `[{"number":1}]`)
						} else {
							fmt.Fprint(w, `{"message":"upstream unavailable"}`)
						}
					default:
						http.NotFound(w, r)
					}
				})

				client, err := NewClient("", WithBaseURL("https://github.example.com/"), WithHTTPClient(httpClient))
				require.NoError(t, err)
				prs, err := client.ListOpenPullRequests(t.Context(), "acme/api")
				if tt.pageStatus != http.StatusOK {
					var responseError *googlegithub.ErrorResponse
					require.ErrorAs(t, err, &responseError)
					assert.Equal(http.StatusBadGateway, responseError.Response.StatusCode)
					assert.Nil(prs, "a failed page must not return an incomplete PR list")
					return
				}
				require.NoError(t, err)
				require.Len(t, prs, 101)
				assert.Equal(101, prs[0].Number)
				assert.Equal(1, prs[100].Number)
			})
		})
	}
}

type repoAPIServer struct {
	t *testing.T

	orgRepos   []*googlegithub.Repository
	userRepos  []*googlegithub.Repository
	authRepos  []*googlegithub.Repository
	authStatus int
	// installRepos answers /installation/repositories, which only a GitHub
	// App installation token may call; nil refuses it.
	installRepos []*googlegithub.Repository
	// installFailure, when set, is the status of the installation listing's
	// second page.
	installFailure int
}

func (s *repoAPIServer) handler(w http.ResponseWriter, r *http.Request) {
	s.t.Helper()
	w.Header().Set("Content-Type", "application/json")
	path := strings.TrimPrefix(r.URL.Path, "/api/v3")

	switch {
	case r.Method == http.MethodGet && path == "/orgs/acme/repos":
		assert.NoError(s.t, json.NewEncoder(w).Encode(s.orgRepos))
	case r.Method == http.MethodGet && path == "/orgs/jane/repos":
		w.WriteHeader(http.StatusNotFound)
		assert.NoError(s.t, json.NewEncoder(w).Encode(map[string]any{"message": "not found"}))
	case r.Method == http.MethodGet && path == "/users/acme/repos":
		assert.NoError(s.t, json.NewEncoder(w).Encode(s.orgRepos))
	case r.Method == http.MethodGet && path == "/users/jane/repos":
		assert.NoError(s.t, json.NewEncoder(w).Encode(s.userRepos))
	case r.Method == http.MethodGet && path == "/installation/repositories":
		if s.installRepos == nil {
			w.WriteHeader(http.StatusForbidden)
			assert.NoError(s.t, json.NewEncoder(w).Encode(map[string]any{"message": "requires an installation token"}))
			return
		}
		if s.installFailure != 0 {
			if r.URL.Query().Get("page") == "2" {
				w.Header().Set("Retry-After", "0")
				w.WriteHeader(s.installFailure)
				assert.NoError(s.t, json.NewEncoder(w).Encode(map[string]any{"message": "unavailable"}))
				return
			}
			w.Header().Set("Link", fmt.Sprintf("<http://%s%s?page=2>; rel=\"next\"", r.Host, r.URL.Path))
		}
		assert.NoError(s.t, json.NewEncoder(w).Encode(map[string]any{"total_count": len(s.installRepos), "repositories": s.installRepos}))
	case r.Method == http.MethodGet && path == "/user/repos":
		if s.authStatus != 0 {
			w.WriteHeader(s.authStatus)
			assert.NoError(s.t, json.NewEncoder(w).Encode(map[string]any{"message": "auth failed"}))
			return
		}
		assert.NoError(s.t, json.NewEncoder(w).Encode(s.authRepos))
	default:
		http.NotFound(w, r)
	}
}

func TestListOwnerRepos_FiltersArchivedAndPRDisabled(t *testing.T) {
	api := &repoAPIServer{
		t: t,
		orgRepos: []*googlegithub.Repository{
			{FullName: ptr("acme/api"), HasPullRequests: ptr(true)},
			{FullName: ptr("acme/unknown")},
			{FullName: ptr("acme/old"), Archived: ptr(true)},
			{FullName: ptr("acme/disabled"), HasPullRequests: ptr(false)},
		},
		userRepos: []*googlegithub.Repository{
			{
				FullName: ptr("jane/app"),
				Archived: ptr(false),
				Owner:    &googlegithub.User{Login: ptr("jane")},
			},
			{FullName: ptr("jane/enabled"), HasPullRequests: ptr(true)},
			{FullName: ptr("jane/disabled-public"), HasPullRequests: ptr(false)},
		},
		authRepos: []*googlegithub.Repository{
			{
				FullName:        ptr("jane/private"),
				HasPullRequests: ptr(true),
				Owner:           &googlegithub.User{Login: ptr("jane")},
			},
			{
				FullName: ptr("jane/unknown"),
				Owner:    &googlegithub.User{Login: ptr("jane")},
			},
			{
				FullName:        ptr("jane/disabled-private"),
				HasPullRequests: ptr(false),
				Owner:           &googlegithub.User{Login: ptr("jane")},
			},
			{
				FullName: ptr("other/nope"),
				Archived: ptr(false),
				Owner:    &googlegithub.User{Login: ptr("other")},
			},
		},
	}
	srv := httptest.NewServer(http.HandlerFunc(api.handler))
	defer srv.Close()

	client, err := NewClient("", WithBaseURL(srv.URL+"/"))
	require.NoError(t, err)

	orgRepos, err := client.ListOwnerRepos(t.Context(), "acme", 1000)
	require.NoError(t, err)
	assert.Equal(t, []string{"acme/api", "acme/unknown"}, orgRepos)

	userRepos, err := client.ListOwnerRepos(t.Context(), "jane", 1000)
	require.NoError(t, err)
	assert.Equal(t, []string{"jane/app", "jane/enabled", "jane/private", "jane/unknown"}, userRepos)
}

func TestListOwnerRepos_KeepsPublicReposWhenAuthenticatedListingFails(t *testing.T) {
	api := &repoAPIServer{
		t: t,
		userRepos: []*googlegithub.Repository{
			{
				FullName: ptr("jane/app"),
				Archived: ptr(false),
				Owner:    &googlegithub.User{Login: ptr("jane")},
			},
		},
		authStatus: http.StatusUnauthorized,
	}
	srv := httptest.NewServer(http.HandlerFunc(api.handler))
	defer srv.Close()

	client, err := NewClient("", WithBaseURL(srv.URL+"/"))
	require.NoError(t, err)

	repos, err := client.ListOwnerRepos(t.Context(), "jane", 1000)
	require.NoError(t, err)
	assert.Equal(t, []string{"jane/app"}, repos)
}

func TestListOwnerRepos_ListsPrivateReposThroughAppInstallation(t *testing.T) {
	api := &repoAPIServer{
		t: t,
		userRepos: []*googlegithub.Repository{
			{FullName: ptr("jane/app"), Owner: &googlegithub.User{Login: ptr("jane")}},
		},
		authStatus: http.StatusForbidden,
		installRepos: []*googlegithub.Repository{
			{FullName: ptr("jane/app"), Owner: &googlegithub.User{Login: ptr("jane")}},
			{FullName: ptr("jane/private"), Private: ptr(true), Owner: &googlegithub.User{Login: ptr("jane")}},
			{FullName: ptr("jane/old"), Private: ptr(true), Archived: ptr(true), Owner: &googlegithub.User{Login: ptr("jane")}},
			{FullName: ptr("jane/disabled"), Private: ptr(true), HasPullRequests: ptr(false), Owner: &googlegithub.User{Login: ptr("jane")}},
			{FullName: ptr("other/shared"), Private: ptr(true), Owner: &googlegithub.User{Login: ptr("other")}},
		},
	}
	srv := httptest.NewServer(http.HandlerFunc(api.handler))
	defer srv.Close()

	client, err := NewClient("", WithBaseURL(srv.URL+"/"))
	require.NoError(t, err)

	repos, err := client.ListOwnerRepos(t.Context(), "jane", 1000)
	require.NoError(t, err)
	assert.Equal(t, []string{"jane/app", "jane/private"}, repos)
}

func TestListOwnerRepos_FailsWhenAppInstallationListingFails(t *testing.T) {
	api := &repoAPIServer{
		t: t,
		userRepos: []*googlegithub.Repository{
			{FullName: ptr("jane/app"), Owner: &googlegithub.User{Login: ptr("jane")}},
		},
		authStatus: http.StatusForbidden,
		installRepos: []*googlegithub.Repository{
			{FullName: ptr("jane/private"), Private: ptr(true), Owner: &googlegithub.User{Login: ptr("jane")}},
		},
		installFailure: http.StatusServiceUnavailable,
	}
	srv := httptest.NewServer(http.HandlerFunc(api.handler))
	defer srv.Close()

	client, err := NewClient("", WithBaseURL(srv.URL+"/"))
	require.NoError(t, err)

	repos, err := client.ListOwnerRepos(t.Context(), "jane", 1000)
	var responseError *googlegithub.ErrorResponse
	require.ErrorAs(t, err, &responseError)
	assert.Equal(t, http.StatusServiceUnavailable, responseError.Response.StatusCode)
	assert.Nil(t, repos, "a failed page must not return an incomplete repository list")
}

func TestListOwnerRepos_FailsWhenAuthenticatedListingFails(t *testing.T) {
	api := &repoAPIServer{
		t: t,
		userRepos: []*googlegithub.Repository{
			{FullName: ptr("jane/app"), Owner: &googlegithub.User{Login: ptr("jane")}},
		},
		authStatus: http.StatusUnprocessableEntity,
	}
	srv := httptest.NewServer(http.HandlerFunc(api.handler))
	defer srv.Close()

	client, err := NewClient("", WithBaseURL(srv.URL+"/"))
	require.NoError(t, err)

	repos, err := client.ListOwnerRepos(t.Context(), "jane", 1000)
	require.Error(t, err)
	assert.Nil(t, repos)
}

func TestEnsureSkippedCheckRunCreatesSkippedConclusionOnce(t *testing.T) {
	var created []googlegithub.CreateCheckRunOptions
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v3/repos/acme/api/commits/head-sha/check-runs":
			assert.Equal(t, "roborev", r.URL.Query().Get("check_name"))
			assert.Empty(t, r.URL.Query().Get("status"))
			assert.Equal(t, "all", r.URL.Query().Get("filter"))
			assert.Equal(t, "42", r.URL.Query().Get("app_id"))
			if len(created) == 0 {
				assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{
					"total_count": 0,
					"check_runs":  []any{},
				}))
				return
			}
			assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{
				"total_count": 1,
				"check_runs": []any{map[string]any{
					"id":         1,
					"name":       "roborev",
					"status":     "completed",
					"conclusion": "skipped",
					"app":        map[string]any{"id": 42},
					"output": map[string]any{
						"summary": "Review skipped: label do-not-review",
					},
				}},
			}))
		case r.Method == http.MethodPost && r.URL.Path == "/api/v3/repos/acme/api/check-runs":
			var opts googlegithub.CreateCheckRunOptions
			assert.NoError(t, json.NewDecoder(r.Body).Decode(&opts))
			created = append(created, opts)
			w.WriteHeader(http.StatusCreated)
			assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{"id": 1}))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client, err := NewClient("token", WithBaseURL(server.URL+"/"))
	require.NoError(t, err)
	for range 2 {
		require.NoError(t, client.EnsureSkippedCheckRun(
			t.Context(), "acme/api", "head-sha", 42,
			"Review skipped: label do-not-review",
		))
	}

	require.Len(t, created, 1)
	assert.Equal(t, "roborev", created[0].Name)
	assert.Equal(t, "head-sha", created[0].HeadSHA)
	assert.Equal(t, "completed", created[0].GetStatus())
	assert.Equal(t, "skipped", created[0].GetConclusion())
	require.NotNil(t, created[0].CompletedAt)
	assert.Equal(t, "Review skipped", created[0].Output.GetTitle())
	assert.Equal(t, "Review skipped: label do-not-review", created[0].Output.GetSummary())
}

func TestSyncExistingCheckRunTransitionsSkippedCheckThroughReview(t *testing.T) {
	type checkRunState struct {
		ID         int64  `json:"id"`
		Name       string `json:"name"`
		Status     string `json:"status"`
		Conclusion string `json:"conclusion,omitempty"`
		App        struct {
			ID int64 `json:"id"`
		} `json:"app"`
		Output struct {
			Title   string `json:"title"`
			Summary string `json:"summary"`
		} `json:"output"`
	}

	var (
		runs    []*checkRunState
		nextID  int64 = 10
		created []googlegithub.CreateCheckRunOptions
		updated []struct {
			id   string
			opts googlegithub.UpdateCheckRunOptions
		}
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v3/repos/acme/api/commits/head-sha/check-runs":
			assert.Equal(t, "roborev", r.URL.Query().Get("check_name"))
			assert.Equal(t, "all", r.URL.Query().Get("filter"))
			assert.Equal(t, "99", r.URL.Query().Get("app_id"))
			// Return check runs oldest-first (matching GitHub's order when an
			// older completed run precedes a newer in_progress/queued run).
			assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{
				"total_count": len(runs),
				"check_runs":  runs,
			}))
		case r.Method == http.MethodPost && r.URL.Path == "/api/v3/repos/acme/api/check-runs":
			var opts googlegithub.CreateCheckRunOptions
			assert.NoError(t, json.NewDecoder(r.Body).Decode(&opts))
			created = append(created, opts)
			nextID++
			cr := &checkRunState{
				ID:         nextID,
				Name:       opts.Name,
				Status:     opts.GetStatus(),
				Conclusion: opts.GetConclusion(),
			}
			cr.App.ID = 99
			if opts.Output != nil {
				cr.Output.Title = opts.Output.GetTitle()
				cr.Output.Summary = opts.Output.GetSummary()
			}
			runs = append(runs, cr)
			w.WriteHeader(http.StatusCreated)
			assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{"id": nextID}))
		case r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, "/api/v3/repos/acme/api/check-runs/"):
			var opts googlegithub.UpdateCheckRunOptions
			assert.NoError(t, json.NewDecoder(r.Body).Decode(&opts))
			id := strings.TrimPrefix(r.URL.Path, "/api/v3/repos/acme/api/check-runs/")
			updated = append(updated, struct {
				id   string
				opts googlegithub.UpdateCheckRunOptions
			}{id: id, opts: opts})
			for _, cr := range runs {
				if fmt.Sprintf("%d", cr.ID) == id {
					cr.Status = opts.GetStatus()
					cr.Conclusion = opts.GetConclusion()
					if opts.Output != nil {
						cr.Output.Title = opts.Output.GetTitle()
						cr.Output.Summary = opts.Output.GetSummary()
					}
				}
			}
			assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{"id": nextID}))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client, err := NewClient("token", WithBaseURL(server.URL+"/"))
	require.NoError(t, err)

	// 1. No existing check run on this commit: SyncExistingCheckRun is a no-op.
	require.NoError(t, client.SyncExistingCheckRun(t.Context(), "acme/api", "head-sha", 99, "pending", "Review in progress"))
	assert.Empty(t, created)
	assert.Empty(t, updated)

	// 2. Draft PR skipped: creates a skipped check run (id 11).
	require.NoError(t, client.EnsureSkippedCheckRun(t.Context(), "acme/api", "head-sha", 99, "Review skipped: draft"))
	require.Len(t, created, 1)
	assert.Equal(t, "skipped", runs[len(runs)-1].Conclusion)

	// 3. Draft marked ready -> deferred creates a queued check run (id 12).
	require.NoError(t, client.SyncExistingCheckRun(t.Context(), "acme/api", "head-sha", 99, "pending", "Review deferred — next eligible at 12:00 UTC"))
	require.Len(t, created, 2)
	assert.Equal(t, "queued", created[1].GetStatus())
	assert.Nil(t, created[1].StartedAt)

	// 4. Review starts -> updates the queued check run (id 12) to in_progress.
	require.NoError(t, client.SyncExistingCheckRun(t.Context(), "acme/api", "head-sha", 99, "pending", "Review in progress"))
	require.Len(t, updated, 1)
	assert.Equal(t, "12", updated[0].id)
	assert.Equal(t, "in_progress", updated[0].opts.GetStatus())

	// 5. Review finishes -> updates the in_progress check run (id 12) to completed/success.
	require.NoError(t, client.SyncExistingCheckRun(t.Context(), "acme/api", "head-sha", 99, "success", "Review complete"))
	require.Len(t, updated, 2)
	assert.Equal(t, "12", updated[1].id)
	assert.Equal(t, "completed", updated[1].opts.GetStatus())
	assert.Equal(t, "success", updated[1].opts.GetConclusion())
	assert.Equal(t, "Review complete", updated[1].opts.Output.GetSummary())

	// 6. Repeat of identical final state is an idempotent no-op.
	require.NoError(t, client.SyncExistingCheckRun(t.Context(), "acme/api", "head-sha", 99, "success", "Review complete"))
	assert.Len(t, updated, 2)

	// 7. Direct cancel ("error" + "Review canceled") maps to GitHub's cancelled conclusion.
	require.NoError(t, client.SyncExistingCheckRun(t.Context(), "acme/api", "head-sha", 99, "error", "Review canceled"))
	require.Len(t, updated, 3)
	assert.Equal(t, "completed", updated[2].opts.GetStatus())
	assert.Equal(t, "cancelled", updated[2].opts.GetConclusion())
	assert.Equal(t, "Review canceled", updated[2].opts.Output.GetTitle())

	// 8. Error status maps to GitHub's failure conclusion.
	require.NoError(t, client.SyncExistingCheckRun(t.Context(), "acme/api", "head-sha", 99, "error", "Review failed"))
	require.Len(t, updated, 4)
	assert.Equal(t, "completed", updated[3].opts.GetStatus())
	assert.Equal(t, "failure", updated[3].opts.GetConclusion())

	// 9. Re-skipping while in_progress updates the newest running check (id 13) to skipped.
	require.NoError(t, client.SyncExistingCheckRun(t.Context(), "acme/api", "head-sha", 99, "pending", "Review in progress"))
	require.Len(t, created, 3)
	require.NoError(t, client.EnsureSkippedCheckRun(t.Context(), "acme/api", "head-sha", 99, "Review skipped: draft"))
	require.Len(t, updated, 5)
	assert.Equal(t, "13", updated[4].id)
	assert.Equal(t, "completed", updated[4].opts.GetStatus())
	assert.Equal(t, "skipped", updated[4].opts.GetConclusion())
}

func TestSyncExistingCheckRunIgnoresOtherApps(t *testing.T) {
	var mutated bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet && r.URL.Path == "/api/v3/repos/acme/api/commits/head-sha/check-runs" {
			assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{
				"total_count": 1,
				"check_runs": []any{map[string]any{
					"id":         77,
					"name":       "roborev",
					"status":     "completed",
					"conclusion": "skipped",
					"app":        map[string]any{"id": 555},
				}},
			}))
			return
		}
		mutated = true
		http.NotFound(w, r)
	}))
	defer server.Close()

	client, err := NewClient("token", WithBaseURL(server.URL+"/"))
	require.NoError(t, err)
	require.NoError(t, client.SyncExistingCheckRun(t.Context(), "acme/api", "head-sha", 99, "pending", "Review in progress"))
	assert.False(t, mutated, "must not update check runs owned by another GitHub App")
}

func TestNewClient_UsesCustomHTTPClient(t *testing.T) {
	customHTTPClient := &http.Client{Timeout: 5 * time.Second}

	client, err := NewClient("", WithHTTPClient(customHTTPClient))
	require.NoError(t, err)
	assert.Equal(t, customHTTPClient.Timeout, client.api.Client().Timeout)
}

func TestCloneURL_DoesNotEmbedToken(t *testing.T) {
	plain, err := CloneURLForBase("owner/repo", "")
	require.NoError(t, err)
	assert.Equal(t, "https://github.com/owner/repo.git", plain)
}

func TestCloneURLForBase_UsesEnterpriseHost(t *testing.T) {
	plain, err := CloneURLForBase("owner/repo", "https://ghe.example.com/api/v3/")
	require.NoError(t, err)
	assert.Equal(t, "https://ghe.example.com/owner/repo.git", plain)
}

func TestHostnameFromAPIBaseURL(t *testing.T) {
	t.Setenv("GH_HOST", "")
	tests := []struct {
		name string
		url  string
		want string
	}{
		{"public api", "https://api.github.com/", "github.com"},
		{"enterprise", "https://ghe.example.com/api/v3/", "ghe.example.com"},
		{"enterprise no trailing slash", "https://ghe.corp.net/api/v3", "ghe.corp.net"},
		{"enterprise custom port", "https://ghe.example.com:8443/api/v3/", "ghe.example.com:8443"},
		{"empty falls back to default", "", "github.com"},
		{"invalid falls back to default", "://bad", "github.com"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, HostnameFromAPIBaseURL(tt.url))
		})
	}
}

func TestHostnameFromAPIBaseURL_RespectsGHHost(t *testing.T) {
	t.Setenv("GH_HOST", "ghe.fallback.com")
	assert.Equal(t, "ghe.fallback.com", HostnameFromAPIBaseURL(""))
}

func TestGitAuthEnv_UsesTransientExtraHeader(t *testing.T) {
	baseEnv := []string{"PATH=" + os.Getenv("PATH")}

	env := GitAuthEnvForBase(baseEnv, "abc123", "")
	joined := strings.Join(env, "\n")

	assert.Contains(t, joined, "GIT_CONFIG_COUNT=1")
	assert.Contains(t, joined, "GIT_CONFIG_KEY_0=http.https://github.com/.extraheader")
	assert.Contains(t, joined, "AUTHORIZATION: basic ")
	assert.NotContains(t, joined, "https://x-access-token:abc123@github.com")
	assert.NotContains(t, joined, "abc123@github.com")
}

func TestGitAuthEnvForBase_PreservesExistingGitConfig(t *testing.T) {
	baseEnv := []string{
		"PATH=" + os.Getenv("PATH"),
		"GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=http.sslCAInfo",
		"GIT_CONFIG_VALUE_0=/tmp/custom-ca.pem",
	}

	env := GitAuthEnvForBase(baseEnv, "abc123", "https://ghe.example.com/api/v3/")
	joined := strings.Join(env, "\n")

	assert.Contains(t, joined, "GIT_CONFIG_COUNT=2")
	assert.Contains(t, joined, "GIT_CONFIG_KEY_0=http.sslCAInfo")
	assert.Contains(t, joined, "GIT_CONFIG_VALUE_0=/tmp/custom-ca.pem")
	assert.Contains(t, joined, "GIT_CONFIG_KEY_1=http.https://ghe.example.com/.extraheader")
	assert.Contains(t, joined, "AUTHORIZATION: basic ")
}

func TestPullRequestAuthorAssociationAndMergeState(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		pr := `{"number":7,"state":"open","user":{"login":"alice"},"author_association":"MEMBER"}`
		switch r.URL.Path {
		case "/api/v3/repos/acme/api/pulls":
			fmt.Fprint(w, "["+pr+"]")
		case "/api/v3/repos/acme/api/pulls/7":
			fmt.Fprint(w, `{"number":7,"state":"closed","merged":true,"base":{"sha":"before"},"author_association":"MEMBER"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client, err := NewClient("", WithBaseURL(server.URL+"/"))
	require.NoError(t, err)

	prs, err := client.ListOpenPullRequests(t.Context(), "acme/api")
	require.NoError(t, err)
	require.Len(t, prs, 1)
	assert.Equal(t, "MEMBER", prs[0].AuthorAssociation)

	info, err := client.GetPullRequest(t.Context(), "acme/api", 7)
	require.NoError(t, err)
	assert.Equal(t, "MEMBER", info.AuthorAssociation)
	assert.True(t, info.Merged)
	assert.Equal(t, "before", info.BaseRefOID)
}
