package tui

import (
	"encoding/json"
	"net/http"
	"strconv"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/listing"
)

func TestTUIFilterNavigation(t *testing.T) {
	t.Parallel()
	cases := []struct {
		startIdx    int
		key         rune
		expectedIdx int
		description string
	}{
		{0, tea.KeyDown, 1, "Navigate down from 0"},
		{1, tea.KeyDown, 2, "Navigate down from 1"},
		{2, tea.KeyDown, 2, "Navigate down at boundary"},
		{2, tea.KeyUp, 1, "Navigate up from 2"},
	}

	for _, tc := range cases {
		t.Run(tc.description, func(t *testing.T) {
			m := initFilterModel([]treeFilterNode{
				makeNode("repo-a", 5),
				makeNode("repo-b", 3),
			})
			m.filterSelectedIdx = tc.startIdx

			m2, _ := pressSpecial(m, tc.key)
			assert.Equal(t, tc.expectedIdx, m2.filterSelectedIdx)
		})
	}
}

func TestTUIFilterToZeroVisibleJobs(t *testing.T) {
	t.Parallel()
	m := initFilterModel([]treeFilterNode{
		makeNode("repo-a", 2),
		makeNode("repo-b", 0),
	})

	m.jobs = []storage.ReviewJob{
		makeJob(1, withRepoName("repo-a"), withRepoPath("/path/to/repo-a")),
		makeJob(2, withRepoName("repo-a"), withRepoPath("/path/to/repo-a")),
	}
	m.selectedIdx = 0
	m.selectedJobID = 1

	m.filterSelectedIdx = 2

	m2, cmd := pressSpecial(m, tea.KeyEnter)

	assert.False(t, len(m2.activeRepoFilter) != 1 || m2.activeRepoFilter[0] != "/path/to/repo-b")
	assert.NotNil(t, cmd)

	assert.Equal(t, -1, m2.selectedIdx)
	assert.EqualValues(t, 0, m2.selectedJobID)

	m3, _ := updateModel(t, m2, jobsMsg{jobs: []storage.ReviewJob{}})

	assert.Equal(t, -1, m3.selectedIdx)
	assert.EqualValues(t, 0, m3.selectedJobID)
}

func TestTUIFilterChangeFetchesFirstPageOnly(t *testing.T) {
	t.Parallel()
	var gotLimit string
	var gotRepo string
	_, m := mockServerModel(t, func(w http.ResponseWriter, r *http.Request) {
		gotLimit = r.URL.Query().Get("limit")
		gotRepo = r.URL.Query().Get("repo")
		assert.NoError(t, json.NewEncoder(w).Encode(jobsPageResult{}))
	})
	m.currentView = viewFilter
	m.heightDetected = true
	m.height = 40
	setupFilterTree(&m, []treeFilterNode{
		{
			name:      "kata",
			rootPaths: []string{"/workspace/kata"},
			count:     1429,
		},
	})
	m.filterSelectedIdx = 1
	m.jobs = make([]storage.ReviewJob, 1429)
	m.loadingJobs = false

	m2, cmd := pressSpecial(m, tea.KeyEnter)
	_, ok := jobsMsgFromBatch(t, cmd).(jobsMsg)
	require.True(t, ok)

	assert.Empty(t, m2.jobs)
	assert.Equal(t, "/workspace/kata", gotRepo)
	assert.Equal(t, strconv.Itoa(m2.queueVisibleRows()+queuePrefetchBuffer), gotLimit)
}

func TestTUIMultiPathFilterStatusCounts(t *testing.T) {
	t.Parallel()
	// A display name spanning multiple repos is scoped server-side via an IN
	// clause and paginated, so the status counts come from the server
	// aggregate (jobStats), not from counting the loaded page. The loaded
	// page below is deliberately smaller and would yield different counts if
	// the line still tallied client-side.
	m := newModel(localhostEndpoint, withExternalIODisabled())
	m.height = 20
	m.daemonVersion = "test"

	addrTrue := true
	addrFalse := false

	m.jobs = []storage.ReviewJob{
		{ID: 1, RepoPath: "/path/to/backend-dev", Status: storage.JobStatusDone, Closed: &addrTrue},
		{ID: 2, RepoPath: "/path/to/backend-prod", Status: storage.JobStatusDone, Closed: &addrFalse},
	}
	m.jobStats = listing.JobStats{Done: 3, Closed: 1, Open: 2}
	m.activeRepoFilter = []string{"/path/to/backend-dev", "/path/to/backend-prod"}

	output := m.renderQueueView()

	assert.Contains(t, output, "Completed: 3")
	assert.Contains(t, output, "Closed: 1")
	assert.Contains(t, output, "Open: 2")
}

func TestTUIQueueHasMoreScrollHint(t *testing.T) {
	t.Parallel()
	m := newModel(localhostEndpoint, withExternalIODisabled())
	m.height = 20
	m.daemonVersion = "test"
	m.jobs = []storage.ReviewJob{{ID: 1, Status: storage.JobStatusDone}}
	m.hasMore = true
	output := m.renderQueueView()
	assert.Contains(t, output, "scroll down to load more")
}

func TestTUIBranchFilterNoneIgnoresBranchNameCache(t *testing.T) {
	t.Parallel()
	m := newModel(localhostEndpoint, withExternalIODisabled())
	m.jobs = []storage.ReviewJob{{ID: 1}, {ID: 2, Branch: branchNone}, {ID: 3, Branch: "main"}}
	m.branchNames[1] = "main"
	m.activeBranchFilter = branchNone
	assert.Equal(t, m.jobs[:2], m.getVisibleJobs())
	// Named branch filters use the cache, in contrast to (none).
	m.activeBranchFilter = "main"
	assert.Equal(t, []storage.ReviewJob{m.jobs[0], m.jobs[2]}, m.getVisibleJobs())
}

func TestTUIBranchFilterApplied(t *testing.T) {
	t.Parallel()
	m := newModel(localhostEndpoint, withExternalIODisabled())

	m.jobs = []storage.ReviewJob{
		makeJob(1, withRepoName("repo-a"), withBranch("main")),
		makeJob(2, withRepoName("repo-a"), withBranch("feature")),
		makeJob(3, withRepoName("repo-b"), withBranch("main")),
		{ID: 4, RepoName: "repo-b", Branch: ""},
	}
	m.selectedIdx = 0
	m.selectedJobID = 1
	m.currentView = viewQueue

	m.activeBranchFilter = "main"

	visible := m.getVisibleJobs()
	assert.Len(t, visible, 2)
	for _, job := range visible {
		assert.Equal(t, "main", job.Branch)
	}
}

func TestTUIBranchFilterNone(t *testing.T) {
	t.Parallel()
	m := newModel(localhostEndpoint, withExternalIODisabled())

	m.jobs = []storage.ReviewJob{
		makeJob(1, withRepoName("repo-a"), withBranch("main")),
		{ID: 2, RepoName: "repo-a", Branch: ""},
		{ID: 3, RepoName: "repo-b", Branch: ""},
	}
	m.selectedIdx = 0
	m.selectedJobID = 1
	m.currentView = viewQueue

	m.activeBranchFilter = "(none)"

	visible := m.getVisibleJobs()
	assert.Len(t, visible, 2)
	for _, job := range visible {
		assert.Empty(t, job.Branch)
	}
}

func TestTUIBranchFilterCombinedWithRepoFilter(t *testing.T) {
	t.Parallel()
	m := newModel(localhostEndpoint, withExternalIODisabled())

	m.jobs = []storage.ReviewJob{
		makeJob(1, withRepoName("repo-a"), withRepoPath("/path/to/repo-a"), withBranch("main")),
		makeJob(2, withRepoName("repo-a"), withRepoPath("/path/to/repo-a"), withBranch("feature")),
		makeJob(3, withRepoName("repo-b"), withRepoPath("/path/to/repo-b"), withBranch("main")),
		makeJob(4, withRepoName("repo-b"), withRepoPath("/path/to/repo-b"), withBranch("feature")),
	}
	m.selectedIdx = 0
	m.selectedJobID = 1
	m.currentView = viewQueue

	m.activeRepoFilter = []string{"/path/to/repo-a"}
	m.activeBranchFilter = "main"

	visible := m.getVisibleJobs()
	assert.Len(t, visible, 1)
	assert.False(t, len(visible) > 0 && (visible[0].RepoPath != "/path/to/repo-a" || visible[0].Branch != "main"))
}

func TestTUINavigateLoadsMoreWhenBranchFiltered(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		msg  tea.Msg
	}{
		{"down", keySpecialMsg(tea.KeyDown)},
		{"j", keyPressMsg('j')},
		{"page down", keySpecialMsg(tea.KeyPgDown)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			m := newModel(localhostEndpoint, withExternalIODisabled())
			m.jobs = []storage.ReviewJob{makeJob(1, withBranch("feature"))}
			m.selectedIdx, m.selectedJobID = 0, 1
			m.hasMore = true
			m.loadingJobs = false
			m.activeBranchFilter = "feature"
			m.currentView = viewQueue
			m.height = 20

			m2, cmd := updateModel(t, m, tt.msg)
			assert.True(t, m2.loadingMore)
			assert.NotNil(t, cmd)
		})
	}
}

func TestTUIBranchFilterClearTriggersRefetch(t *testing.T) {
	t.Parallel()
	m := newModel(localhostEndpoint, withExternalIODisabled())

	m.currentView = viewQueue
	m.activeBranchFilter = "feature"
	m.filterStack = []string{"branch"}
	m.jobs = []storage.ReviewJob{makeJob(1, withBranch("feature"))}
	m.loadingJobs = false

	m2, cmd := pressSpecial(m, tea.KeyEscape)

	assert.Empty(t, m2.activeBranchFilter)
	assert.True(t, m2.loadingJobs)
	assert.NotNil(t, cmd)
}

func TestTUIQueueNavigationWithFilter(t *testing.T) {
	t.Parallel()
	m := newModel(localhostEndpoint, withExternalIODisabled())

	m.jobs = []storage.ReviewJob{
		makeJob(1, withRepoName("repo-a"), withRepoPath("/path/to/repo-a")),
		makeJob(2, withRepoName("repo-b"), withRepoPath("/path/to/repo-b")),
		makeJob(3, withRepoName("repo-a"), withRepoPath("/path/to/repo-a")),
		makeJob(4, withRepoName("repo-b"), withRepoPath("/path/to/repo-b")),
		makeJob(5, withRepoName("repo-a"), withRepoPath("/path/to/repo-a")),
	}
	m.selectedIdx = 0
	m.selectedJobID = 1
	m.currentView = viewQueue
	m.activeRepoFilter = []string{"/path/to/repo-a"}

	m2, _ := pressKey(m, 'j')

	assert.Equal(t, 2, m2.selectedIdx)
	assert.EqualValues(t, 3, m2.selectedJobID)

	m3, _ := pressKey(m2, 'j')

	assert.Equal(t, 4, m3.selectedIdx)
	assert.EqualValues(t, 5, m3.selectedJobID)

	m4, _ := pressKey(m3, 'k')

	assert.Equal(t, 2, m4.selectedIdx)
}

func TestTUIJobsRefreshWithFilter(t *testing.T) {
	t.Parallel()
	m := newModel(localhostEndpoint, withExternalIODisabled())

	m.jobs = []storage.ReviewJob{
		makeJob(1, withRepoName("repo-a"), withRepoPath("/path/to/repo-a")),
		makeJob(2, withRepoName("repo-b"), withRepoPath("/path/to/repo-b")),
		makeJob(3, withRepoName("repo-a"), withRepoPath("/path/to/repo-a")),
	}
	m.selectedIdx = 2
	m.selectedJobID = 3
	m.activeRepoFilter = []string{"/path/to/repo-a"}

	newJobs := jobsMsg{jobs: []storage.ReviewJob{
		makeJob(1, withRepoName("repo-a"), withRepoPath("/path/to/repo-a")),
		makeJob(2, withRepoName("repo-b"), withRepoPath("/path/to/repo-b")),
		makeJob(3, withRepoName("repo-a"), withRepoPath("/path/to/repo-a")),
	}}

	m2, _ := updateModel(t, m, newJobs)

	assert.Equal(t, 2, m2.selectedIdx)
	assert.EqualValues(t, 3, m2.selectedJobID)

	newJobs = jobsMsg{jobs: []storage.ReviewJob{
		makeJob(1, withRepoName("repo-a"), withRepoPath("/path/to/repo-a")),
		makeJob(2, withRepoName("repo-b"), withRepoPath("/path/to/repo-b")),
	}}

	m3, _ := updateModel(t, m2, newJobs)

	assert.Equal(t, 0, m3.selectedIdx)
	assert.EqualValues(t, 1, m3.selectedJobID)
}

func TestTUIRefreshWithZeroVisibleJobs(t *testing.T) {
	t.Parallel()
	m := newModel(localhostEndpoint, withExternalIODisabled())

	m.jobs = []storage.ReviewJob{
		makeJob(1, withRepoName("repo-a"), withRepoPath("/path/to/repo-a")),
	}
	m.activeRepoFilter = []string{"/path/to/repo-b"}
	m.selectedIdx = 0
	m.selectedJobID = 1

	newJobs := []storage.ReviewJob{
		makeJob(1, withRepoName("repo-a"), withRepoPath("/path/to/repo-a")),
		makeJob(2, withRepoName("repo-a"), withRepoPath("/path/to/repo-a")),
	}
	m2, _ := updateModel(t, m, jobsMsg{jobs: newJobs})

	assert.Equal(t, -1, m2.selectedIdx)
	assert.EqualValues(t, 0, m2.selectedJobID)
}

func TestTUIActionsNoOpWithZeroVisibleJobs(t *testing.T) {
	t.Parallel()
	m := newModel(localhostEndpoint, withExternalIODisabled())

	m.jobs = []storage.ReviewJob{
		makeJob(1, withRepoName("repo-a"), withRepoPath("/path/to/repo-a")),
	}
	m.activeRepoFilter = []string{"/path/to/repo-b"}
	m.selectedIdx = -1
	m.selectedJobID = 0
	m.currentView = viewQueue

	m2, cmd := pressSpecial(m, tea.KeyEnter)
	assert.Nil(t, cmd)
	assert.Equal(t, viewQueue, m2.currentView)

	_, cmd = pressKey(m, 'x')
	assert.Nil(t, cmd)

	_, cmd = pressKey(m, 'a')
	assert.Nil(t, cmd)
}

func TestTUIBKeyOpensBranchFilter(t *testing.T) {
	t.Parallel()
	m := newModel(localhostEndpoint, withExternalIODisabled())
	m.currentView = viewQueue
	m.jobs = []storage.ReviewJob{makeJob(1, withRepoName("repo-a"))}
	m.selectedIdx = 0

	m2, cmd := pressKey(m, 'b')

	assert.Equal(t, viewFilter, m2.currentView)
	assert.True(t, m2.filterBranchMode)
	assert.NotNil(t, cmd)
}

func TestTUIFilterCwdRepoSortsFirst(t *testing.T) {
	t.Parallel()
	m := newModel(localhostEndpoint, withExternalIODisabled())
	m.currentView = viewFilter
	m.cwdRepoRoot = "/path/to/repo-b"

	repos := []repoFilterItem{
		{name: "repo-a", rootPaths: []string{"/path/to/repo-a"}, count: 3},
		{name: "repo-b", rootPaths: []string{"/path/to/repo-b"}, count: 2},
		{name: "repo-c", rootPaths: []string{"/path/to/repo-c"}, count: 1},
	}
	msg := reposMsg{repos: repos}

	m2, _ := updateModel(t, m, msg)

	assert.Len(t, m2.filterTree, 3)
	assert.Equal(t, "repo-b", m2.filterTree[0].name)
	assert.Equal(t, "repo-a", m2.filterTree[1].name)
	assert.Equal(t, "repo-c", m2.filterTree[2].name)
}

func TestTUIFilterNoCwdNoReorder(t *testing.T) {
	t.Parallel()
	m := newModel(localhostEndpoint, withExternalIODisabled())
	m.currentView = viewFilter

	repos := []repoFilterItem{
		{name: "repo-a", rootPaths: []string{"/path/to/repo-a"}, count: 3},
		{name: "repo-b", rootPaths: []string{"/path/to/repo-b"}, count: 2},
		{name: "repo-c", rootPaths: []string{"/path/to/repo-c"}, count: 1},
	}
	msg := reposMsg{repos: repos}

	m2, _ := updateModel(t, m, msg)

	assert.Equal(t, "repo-a", m2.filterTree[0].name)
	assert.Equal(t, "repo-b", m2.filterTree[1].name)
	assert.Equal(t, "repo-c", m2.filterTree[2].name)
}

func TestTUIAutoRepoFilterMovedCheckout(t *testing.T) {
	t.Parallel()
	paths := []string{"/old/service"}
	for _, msg := range []any{
		repoNamesMsg{names: map[string][]string{"service": paths}},
		reposMsg{repos: []repoFilterItem{{name: "service", rootPaths: paths}}},
	} {
		m := newModel(localhostEndpoint, withExternalIODisabled(), withAutoFilterRepo("/new/service"))
		m, cmd := updateModel(t, m, msg)
		assert.NotNil(t, cmd)
		assert.Equal(t, paths, m.activeRepoFilter)
	}
}

func TestTUIAutoRepoFilterResolvesCwdRepo(t *testing.T) {
	t.Parallel()
	// The configured repo root may have moved; the filter resolves it through
	// the repo's display name, falling back to (and preferring) its remote
	// identity when one is known.
	newRoot := "/workspace/cool-rebrand"
	identity := "https://github.com/test/service.git"
	tests := []struct {
		name       string
		identity   string
		names      map[string][]string
		identities map[string][]string
		want       string
	}{
		{
			name:  "renamed repo display name",
			names: map[string][]string{"cool-rebrand": {"/workspace/old-service"}},
			want:  "/workspace/old-service",
		},
		{
			name:       "falls back to identity",
			identity:   identity,
			names:      map[string][]string{"old-service": {"/workspace/old-service"}},
			identities: map[string][]string{identity: {"/workspace/old-service"}},
			want:       "/workspace/old-service",
		},
		{
			name:       "prefers identity over display name",
			identity:   identity,
			names:      map[string][]string{"cool-rebrand": {"/workspace/team-b/cool-rebrand"}},
			identities: map[string][]string{identity: {"/workspace/team-a/service"}},
			want:       "/workspace/team-a/service",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			opts := []option{withExternalIODisabled(), withAutoFilterRepo(newRoot)}
			if tc.identity != "" {
				opts = append(opts, withCwdRepoIdentity(tc.identity))
			}
			m := newModel(localhostEndpoint, opts...)
			m.currentView = viewQueue
			m.loadingJobs = false

			m2, cmd := updateModel(t, m, repoNamesMsg{names: tc.names, identities: tc.identities})

			assert.Equal(t, []string{tc.want}, m2.activeRepoFilter)
			assert.NotNil(t, cmd)
		})
	}
}

func TestTUIAutoRepoFilterKeepsTrackedCloneWithSharedIdentity(t *testing.T) {
	t.Parallel()
	currentRoot := "/workspace/team-a/service"
	otherRoot := "/workspace/team-b/service"
	identity := "https://github.com/test/service.git"
	m := newModel(
		localhostEndpoint,
		withExternalIODisabled(),
		withAutoFilterRepo(currentRoot),
		withCwdRepoIdentity(identity),
	)
	m.currentView = viewQueue
	m.loadingJobs = false

	m2, cmd := updateModel(t, m, repoNamesMsg{
		names: map[string][]string{
			"service": {currentRoot, otherRoot},
		},
		identities: map[string][]string{
			identity: {currentRoot, otherRoot},
		},
	})

	assert.Equal(t, []string{currentRoot}, m2.activeRepoFilter)
	assert.Nil(t, cmd)
	assert.False(t, m2.loadingJobs)
}

func TestTUIBKeyNoOpOutsideQueue(t *testing.T) {
	t.Parallel()
	m := newModel(localhostEndpoint, withExternalIODisabled())
	job := makeJob(1)
	m.currentView = viewReview
	m.currentReview = &storage.Review{JobID: 1, Job: &job} // viewReview requires a loaded review (normalizeSplitState repairs otherwise)

	m2, cmd := pressKey(m, 'b')

	assert.Equal(t, viewReview, m2.currentView)
	assert.False(t, m2.filterBranchMode)
	assert.Nil(t, cmd)
}

func TestPickerKeepsReposOnBranchFailure(t *testing.T) {
	t.Parallel()
	_, m := mockServerModel(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("repo") != "" {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"repos":[{"name":"docs","root_path":"/docs","count":2}]}`))
	})
	m.cwdRepoRoot = "/workspace/service"
	m.activeRepoFilter = []string{m.cwdRepoRoot}
	m.currentView, m.filterBranchMode = viewFilter, true
	m, expand := updateModel(t, m, m.fetchRepos()())
	assert.Nil(t, expand)
	assert.Zero(t, m.filterSelectedIdx)
	assert.False(t, m.filterBranchMode)
	assert.Contains(t, m.renderFilterView(), "docs (2)")
}

func TestPickerGroupedCheckout(t *testing.T) {
	t.Parallel()
	paths := []string{"/workspace/service", "/other/service"}
	t.Run("empty checkout", func(t *testing.T) {
		_, m := mockServerModel(t, func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, paths[:1], r.URL.Query()["repo"])
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"branches":[],"total_count":0}`))
		})
		m.cwdRepoRoot, m.activeRepoFilter = paths[0], paths[:1]
		m.currentView, m.filterBranchMode = viewFilter, true
		picker, expand := updateModel(t, m, reposMsg{repos: []repoFilterItem{{name: "service", rootPaths: paths, count: 2}}})
		require.NotNil(t, expand)
		picker, _ = updateModel(t, picker, expand())
		assert.Contains(t, picker.renderFilterView(), "service (0)")
	})
	for _, active := range [][]string{nil, paths[:1]} {
		want := paths
		if active != nil {
			want = active
		}
		_, m := mockServerModel(t, func(w http.ResponseWriter, r *http.Request) {
			assert.ElementsMatch(t, want, r.URL.Query()["repo"])
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"branches":[{"name":"main","count":2}]}`))
		})
		m.cwdRepoRoot = paths[0]
		m.currentView, m.filterBranchMode = viewFilter, true
		m.activeRepoFilter = active
		picker, expand := updateModel(t, m, reposMsg{repos: []repoFilterItem{{name: "service", rootPaths: paths, count: 2}}})
		require.NotNil(t, expand)
		picker, _ = updateModel(t, picker, expand())
		picker, _ = pressSpecial(picker, tea.KeyEnter)
		assert.ElementsMatch(t, want, picker.activeRepoFilter)
	}
}

func TestTUIBKeyPreservesSelectedRepoGroup(t *testing.T) {
	t.Parallel()
	paths := []string{"/workspace/service", "/other/service"}
	_, m := mockServerModel(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("repo") == "" {
			repos := []listing.RepoWithCount{{Name: "service", RootPath: paths[0], Count: 1}, {Name: "service", RootPath: paths[1], Count: 1}}
			if !r.URL.Query().Has("branch") {
				repos = append(repos, listing.RepoWithCount{Name: "service", RootPath: "/third/service", Count: 1})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"repos": repos})
			return
		}
		assert.ElementsMatch(t, paths, r.URL.Query()["repo"])
		_, _ = w.Write([]byte(`{"branches":[{"name":"main","count":2}],"total_count":2}`))
	})
	m.cwdRepoRoot = paths[0]
	m.branchBackfillDone = true
	m.currentView = viewFilter
	m.activeBranchFilter = "release"
	repos := reposMsg{repos: []repoFilterItem{{name: "service", rootPaths: paths, count: 2}}}
	m, _ = updateModel(t, m, repos)
	m, _ = pressSpecial(m, tea.KeyDown)
	m, _ = pressSpecial(m, tea.KeyEnter)
	require.ElementsMatch(t, paths, m.activeRepoFilter)

	m.activeBranchFilter = "release"
	m, fetch := pressKey(m, 'b')
	require.NotNil(t, fetch)
	m, expand := updateModel(t, m, fetch())
	require.Len(t, m.filterTree, 1)
	require.Contains(t, m.filterTree[0].rootPaths, "/third/service")
	require.NotNil(t, expand)
	m, _ = updateModel(t, m, expand())
	assert.Contains(t, m.renderFilterView(), "service (2)")
	row, _ := pressSpecial(m, tea.KeyUp)
	row, _ = pressSpecial(row, tea.KeyEnter)
	assert.ElementsMatch(t, paths, row.activeRepoFilter)
	m, _ = pressSpecial(m, tea.KeyEnter)
	assert.Equal(t, "main", m.activeBranchFilter)
	assert.ElementsMatch(t, paths, m.activeRepoFilter)
}
