package tui

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	neturl "net/url"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
	"go.kenn.io/roborev/internal/version"
)

func TestListJobsParamsRepeatedRepo(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)

	values := neturl.Values{}
	values.Add("repo", "/path/to/backend-dev")
	values.Add("repo", "/path/to/backend-prod")

	query := listJobsQuery(values)

	require.NotNil(t, query)
	require.NotNil(t, query.Repo, "repeated repo values produce a slice filter")
	assert.Equal(
		[]string{"/path/to/backend-dev", "/path/to/backend-prod"},
		query.Repo,
	)

	query = listJobsQuery(neturl.Values{})
	require.NotNil(t, query)
	assert.Nil(query.Repo, "absent repo means no filter")
}

// A display name spanning multiple repos must scope the jobs query
// server-side (one ?repo= per path) and keep pagination, rather than
// falling back to limit=0 and loading every job — the regression that
// crashed the daemon on large databases.
func TestFetchJobsMultiRepoUsesRepeatedRepoAndPaginates(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)

	var jobsQuery neturl.Values
	ts := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/jobs" {
				jobsQuery = r.URL.Query()
			}
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{
				"jobs": []any{}, "has_more": false,
			})
		},
	))
	defer ts.Close()

	m := newModel(testEndpointFromURL(ts.URL), withExternalIODisabled())
	m.activeRepoFilter = []string{
		"/path/to/backend-dev", "/path/to/backend-prod",
	}

	_, ok := fetchJobsMessage(t, m).(jobsMsg)
	require.True(t, ok)

	require.NotNil(t, jobsQuery, "jobs endpoint should have been called")
	assert.ElementsMatch(
		[]string{"/path/to/backend-dev", "/path/to/backend-prod"},
		jobsQuery["repo"],
		"both repo paths sent as repeated params",
	)
	assert.NotEqual("0", jobsQuery.Get("limit"),
		"multi-repo paginates instead of loading every job")
}

func TestFetchJobsNoneBranchFilterPaginates(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	var queries []neturl.Values
	_, m := mockServerModel(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/jobs" {
			queries = append(queries, r.URL.Query())
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"jobs": []any{}, "has_more": true})
	})
	m.activeBranchFilter = branchNone
	m.hideClosed = true
	m.heightDetected = true
	_, ok := fetchJobsMessage(t, m).(jobsMsg)
	require.True(t, ok)
	m.jobs = []storage.ReviewJob{{ID: 1}}
	more, ok := m.fetchMoreJobs()().(jobsMsg)
	require.True(t, ok)
	assert.True(more.append)
	require.Len(t, queries, 2)
	assert.Equal("1", queries[1].Get("offset"))
	assert.Equal(strconv.Itoa(m.queueVisibleRows()+queuePrefetchBuffer), queries[0].Get("limit"))
	for _, query := range queries {
		assert.Equal("true", query.Get("branch_empty"))
		assert.Equal("false", query.Get("closed"))
		assert.NotContains(query, "branch")
	}
}

// Queue/task/panel listings never render completed jobs' prompts, so every
// list fetch must request metadata-only rows: full prompts are ~91% of the
// payload and repeated polls were the daemon's main allocation driver.
// Detail views (single job, /api/review) still fetch the full record.
// Findings ride along on rendered lists, and stats only on the first page.
func TestListFetchRequestOptions(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)

	var mu sync.Mutex
	queries := make(map[string]neturl.Values)
	ts := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/jobs" {
				mu.Lock()
				key := "list"
				switch {
				case r.URL.Query().Get("panel_run") != "":
					key = "panel"
				case r.URL.Query().Get("job_type") == "fix":
					key = "fix"
				case r.URL.Query().Get("offset") != "":
					key = "more"
				}
				queries[key] = r.URL.Query()
				mu.Unlock()
			}
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{
				"jobs": []any{}, "has_more": false,
			})
		},
	))
	defer ts.Close()

	m := newModel(testEndpointFromURL(ts.URL), withExternalIODisabled())

	_, ok := fetchJobsMessage(t, m).(jobsMsg)
	require.True(t, ok)
	m.jobs = []storage.ReviewJob{{ID: 1}}
	_, ok = m.fetchMoreJobs()().(jobsMsg)
	require.True(t, ok)
	_, ok = m.fetchFixJobs()().(fixJobsMsg)
	require.True(t, ok)
	_, ok = m.fetchPanelMembers(testUUID("panel-run-uuid"))().(panelMembersMsg)
	require.True(t, ok)

	mu.Lock()
	defer mu.Unlock()
	for _, key := range []string{"list", "more", "fix", "panel"} {
		require.Contains(t, queries, key, "%s fetch should have hit /api/jobs", key)
		assert.Equal("true", queries[key].Get("omit_prompt"),
			"%s fetch must request metadata-only rows", key)
	}
	assert.Equal("true", queries["list"].Get("include_findings"))
	assert.Equal("true", queries["more"].Get("include_findings"))
	assert.Equal("true", queries["panel"].Get("include_findings"))
	assert.Empty(queries["fix"].Get("include_findings"))
	assert.Equal("true", queries["more"].Get("omit_stats"))
	assert.Equal("true", queries["fix"].Get("omit_stats"))
	assert.Empty(queries["list"].Get("omit_stats"))
}

//nolint:paralleltest // sets the package-level version.Distribution
func TestCheckForUpdateOnlyForSelfUpdatingBuilds(t *testing.T) {
	original := version.Distribution
	t.Cleanup(func() { version.Distribution = original })

	version.Distribution = "homebrew"
	assert.Nil(t, model{}.checkForUpdate(), "package-managed builds skip the update check")

	// Official direct downloads ("kenn") update themselves, so they keep
	// the update check and notification.
	for _, distribution := range []string{"", "kenn"} {
		version.Distribution = distribution
		assert.NotNil(t, model{}.checkForUpdate(), "distribution %q", distribution)
	}
}

func TestFetchJobsSharedCheckout(t *testing.T) {
	t.Parallel()
	var queries []neturl.Values
	_, m := mockServerModel(t, func(w http.ResponseWriter, r *http.Request) {
		queries = append(queries, r.URL.Query())
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/cost" {
			json.NewEncoder(w).Encode(storage.CostAggregate{JobsTotal: 1})
			return
		}
		json.NewEncoder(w).Encode(jobsPageResult{Jobs: []storage.ReviewJob{{ID: 1, RepoPath: "/synced/app", Status: storage.JobStatusDone}}})
	})
	m.cwdRepoRoot = "/checkout/app"
	m.activeRepoFilter = []string{m.cwdRepoRoot}
	m.autoRepoFilter = true
	page, ok := fetchJobsMessage(t, m).(jobsMsg)
	require.True(t, ok)
	require.Len(t, page.jobs, 1)
	assert.True(t, m.isJobVisible(page.jobs[0]))
	m.jobs = page.jobs
	m.fetchMoreJobs()()
	m.fetchCost()()
	require.Len(t, queries, 3)
	for _, q := range queries {
		assert.Equal(t, m.cwdRepoRoot, q.Get("repo"))
		assert.Equal(t, "true", q.Get("shared_history"))
	}

	m.autoRepoFilter = false
	assert.True(t, m.isJobVisible(page.jobs[0]))
	fetchJobsMessage(t, m)
	assert.Equal(t, "true", queries[3].Get("shared_history"))

	m.lockedRepoFilter = true
	assert.False(t, m.isJobVisible(page.jobs[0]))
	fetchJobsMessage(t, m)
	assert.NotContains(t, queries[4], "shared_history")
}

func TestFetchJobsFreshCheckout(t *testing.T) {
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	db := testutil.OpenTestDB(t)
	fresh := testutil.NewGitRepo(t)
	const origin = "git@example.com:team/widgets.git"
	fresh.AddRemote("origin", origin)
	sha := fresh.CommitFile("shared.txt", "text", "shared")
	other, err := db.GetOrCreateRepo(t.TempDir(), "https://example.com/team/widgets.git", "remote")
	require.NoError(t, err)
	shared := testutil.CreateCompletedReview(t, db, other.ID, sha, "test", "shared")
	exact, err := db.GetOrCreateRepo(t.TempDir(), origin, "remote")
	require.NoError(t, err)
	testutil.CreateCompletedReview(t, db, exact.ID, "dirty", "test", "other checkout")
	server := daemon.NewServer(db, &config.Config{}, "")
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	srv := httptest.NewServer(server.Handler())
	t.Cleanup(srv.Close)
	m := newModel(testEndpointFromURL(srv.URL), withExternalIODisabled(), withAutoFilterRepo(fresh.Root))
	m, _ = updateModel(t, m, m.fetchRepoNames()())
	check := func(m model, want ...int64) {
		t.Helper()
		_, err := db.ExecContext(t.Context(), "UPDATE review_jobs SET agent_invoked = 1")
		require.NoError(t, err)
		msg := fetchJobsMessage(t, m)
		page, ok := msg.(jobsMsg)
		require.True(t, ok, "%v", msg)
		var ids []int64
		for _, job := range page.jobs {
			if m.isJobVisible(job) {
				ids = append(ids, job.ID)
			}
		}
		assert.ElementsMatch(t, want, ids)
		cost := m.fetchCost()().(costMsg)
		require.NotNil(t, cost.cost)
		assert.Equal(t, len(want), cost.cost.JobsTotal)
	}
	check(m, shared.ID)
	_, err = db.ExecContext(t.Context(), "UPDATE review_jobs SET branch = 'synced' WHERE id = ?", shared.ID)
	require.NoError(t, err)
	clone := testutil.CreateCompletedReview(t, db, exact.ID, sha, "test", "other clone")
	_, err = db.ExecContext(t.Context(), "UPDATE review_jobs SET branch = 'synced' WHERE id = ?", clone.ID)
	require.NoError(t, err)
	unrelated, err := db.GetOrCreateRepo(t.TempDir(), "https://example.com/team/aaa.git", "remote")
	require.NoError(t, err)
	onMain := testutil.CreateCompletedReview(t, db, unrelated.ID, sha, "test", "unrelated")
	_, err = db.ExecContext(t.Context(), "UPDATE review_jobs SET branch = 'main' WHERE id = ?", onMain.ID)
	require.NoError(t, err)
	sameName, err := db.GetOrCreateRepo(t.TempDir(), "https://example.com/else/widgets.git", "remote")
	require.NoError(t, err)
	namesake := testutil.CreateCompletedReview(t, db, sameName.ID, sha, "test", "same name")
	_, err = db.ExecContext(t.Context(), "UPDATE review_jobs SET branch = 'synced' WHERE id = ?", namesake.ID)
	require.NoError(t, err)
	conflict, err := db.GetOrCreateRepo(t.TempDir(), origin, "explicit")
	require.NoError(t, err)
	testutil.CreateCompletedReview(t, db, conflict.ID, sha, "test", "explicit identity")
	picker := m
	require.NoError(t, os.WriteFile(filepath.Join(fresh.Root, ".roborev.toml"), []byte(`display_name = "`+other.Name+`"`), 0o600))
	picker.currentView = viewFilter
	picker, _ = updateModel(t, picker, picker.fetchRepos()())
	assert.Contains(t, picker.renderFilterView(), other.Name+" (current checkout)")
	for _, paths := range picker.repoNames {
		assert.NotContains(t, paths, fresh.Root)
	}
	picker, _ = pressSpecial(picker, tea.KeyEnter)
	check(picker, shared.ID, clone.ID)

	picker = m
	picker.activeRepoFilter = nil
	picker.branchBackfillDone = true
	picker, fetch := pressKey(picker, 'b')
	picker, expand := updateModel(t, picker, fetch())
	picker, _ = updateModel(t, picker, expand())
	picker, _ = pressSpecial(picker, tea.KeyEnter)
	assert.Equal(t, "synced", picker.activeBranchFilter)
	check(picker, shared.ID, clone.ID)

	picker = m
	picker.currentView, picker.filterBranchMode = viewFilter, true
	picker.activeBranchFilter = "main"
	picker, load := updateModel(t, picker, picker.fetchRepos()())
	picker, _ = updateModel(t, picker, load())
	picker, _ = pressSpecial(picker, tea.KeyEnter)
	assert.Equal(t, "synced", picker.activeBranchFilter)
	check(picker, shared.ID, clone.ID)
	local, err := db.GetOrCreateRepo(fresh.Root, origin, "remote")
	require.NoError(t, err)
	dirty := testutil.CreateCompletedReview(t, db, local.ID, "dirty", "test", "this checkout")
	m, _ = updateModel(t, m, m.fetchRepos()())
	check(m, shared.ID, clone.ID, dirty.ID)

	// A checkout on its own row counts what selecting that row shows.
	require.NoError(t, os.WriteFile(filepath.Join(fresh.Root, ".roborev.toml"), []byte(`display_name = "mine"`), 0o600))
	m.currentView = viewFilter
	m, _ = updateModel(t, m, m.fetchRepos()())
	assert.Contains(t, m.renderFilterView(), "mine (3)")
	assert.Contains(t, m.renderFilterView(), "All (7)")
	filtered := m
	filtered.activeBranchFilter = "synced"
	filtered, _ = updateModel(t, filtered, filtered.fetchRepos()())
	assert.Contains(t, filtered.renderFilterView(), "mine (3)")
	filtered.lockedBranchFilter = true
	filtered, _ = updateModel(t, filtered, filtered.fetchRepos()())
	assert.Contains(t, filtered.renderFilterView(), "mine (2)")
	m, _ = pressSpecial(m, tea.KeyEnter)
	check(m, shared.ID, clone.ID, dirty.ID)

	next := fresh.CommitFile("next.txt", "text", "next")
	all := m
	all.activeRepoFilter = nil
	for _, view := range []model{m, all} {
		for _, ref := range []string{sha, sha + ".." + next} {
			synced := *shared
			synced.GitRef, synced.RepoPath = ref, "https://example.com/team/widgets.git"
			msg := view.fetchCommitMsg(&synced)().(commitMsgMsg)
			require.NoError(t, msg.err, "filter %v, ref %s", view.activeRepoFilter, ref)
		}
	}
}

// A branch-filtered repo list omits a clone with no reviews on that branch.
// The picker must not take another repository for it.
func TestRepoPickerCloneWithoutBranchReviews(t *testing.T) {
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	db := testutil.OpenTestDB(t)
	clone := testutil.NewGitRepo(t)
	const origin = "git@example.com:team/widgets.git"
	clone.AddRemote("origin", origin)
	sha := clone.CommitFile("file.txt", "text", "commit")
	review := func(path, identity, source, branch string) {
		t.Helper()
		repo, err := db.GetOrCreateRepo(path, identity, source)
		require.NoError(t, err)
		job := testutil.CreateCompletedReview(t, db, repo.ID, sha, "test", "review")
		_, err = db.ExecContext(t.Context(), "UPDATE review_jobs SET branch = ? WHERE id = ?", branch, job.ID)
		require.NoError(t, err)
	}
	review(clone.Root, origin, "remote", "other")
	unrelated := t.TempDir()
	review(unrelated, origin, "explicit", "main")
	server := daemon.NewServer(db, &config.Config{}, "")
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	srv := httptest.NewServer(server.Handler())
	t.Cleanup(srv.Close)

	m := newModel(testEndpointFromURL(srv.URL), withExternalIODisabled(), withAutoFilterRepo(clone.Root))
	m.currentView, m.activeBranchFilter = viewFilter, "main"
	m, _ = updateModel(t, m, m.fetchRepos()())
	m, _ = pressSpecial(m, tea.KeyEnter)

	assert.NotContains(t, m.activeRepoFilter, filepath.ToSlash(unrelated))
}
