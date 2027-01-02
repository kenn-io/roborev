package tui

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/tui/helplayout"

	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/listing"
	"go.kenn.io/roborev/internal/testutil"
)

// --- Unit tests for control types ---

func TestViewKindString(t *testing.T) {
	t.Parallel()
	tests := []struct {
		v    viewKind
		want string
	}{
		{viewQueue, "queue"},
		{viewReview, "review"},
		{viewLog, "log"},
		{viewFilter, "filter"},
		{viewRerunAgent, "rerun-agent"},
		{viewKind(999), "unknown"},
	}
	for _, tt := range tests {
		assert.Equal(t, tt.want, tt.v.String(),
			"viewKind(%d).String()", tt.v)
	}
}

func TestParseViewKind(t *testing.T) {
	t.Parallel()
	tests := []struct {
		s    string
		want viewKind
	}{
		{"queue", viewQueue},
		{"tasks", viewKind(-1)},
		{"invalid", viewKind(-1)},
		{"review", viewKind(-1)}, // only queue is settable
	}
	for _, tt := range tests {
		assert.Equal(t, tt.want, parseViewKind(tt.s),
			"parseViewKind(%q)", tt.s)
	}
}

// --- Unit tests for query handlers ---

func TestBuildStateResponse(t *testing.T) {
	t.Parallel()
	m := newModel(testEndpoint, withExternalIODisabled())
	m.jobs = []storage.ReviewJob{
		makeJob(1, withRepoPath("/a")),
		makeJob(2, withRepoPath("/b")),
	}
	m.selectedJobID = 1
	m.hideClosed = true

	resp := m.buildStateResponse()
	require.True(t, resp.OK, "expected OK, got error: %s", resp.Error)

	data, ok := resp.Data.(stateSnapshot)
	require.True(t, ok, "expected stateSnapshot, got %T", resp.Data)
	assert.Equal(t, "queue", data.View)
	assert.Equal(t, 2, data.JobCount)
	assert.True(t, data.HideClosed)
}

func TestBuildFilterResponse(t *testing.T) {
	t.Parallel()
	m := newModel(testEndpoint, withExternalIODisabled())
	m.activeRepoFilter = []string{"/repo"}
	m.activeBranchFilter = "main"
	m.lockedRepoFilter = true
	m.filterStack = []string{"repo", "branch"}

	resp := m.buildFilterResponse()
	require.True(t, resp.OK, "expected OK, got error: %s", resp.Error)

	raw, err := json.Marshal(resp.Data)
	require.NoError(t, err)
	var got struct {
		RepoFilter   []string `json:"repo_filter"`
		BranchFilter string   `json:"branch_filter"`
		LockedRepo   bool     `json:"locked_repo"`
		LockedBranch bool     `json:"locked_branch"`
		FilterStack  []string `json:"filter_stack"`
	}
	require.NoError(t, json.Unmarshal(raw, &got))
	assert.Equal(t, []string{"/repo"}, got.RepoFilter)
	assert.Equal(t, "main", got.BranchFilter)
	assert.True(t, got.LockedRepo)
	assert.False(t, got.LockedBranch)
	assert.Equal(t, []string{"repo", "branch"}, got.FilterStack)
}

func TestBuildJobsResponse(t *testing.T) {
	t.Parallel()
	m := newModel(testEndpoint, withExternalIODisabled())
	m.jobs = []storage.ReviewJob{
		makeJob(1, withAgent("claude-code"), withRepoPath("/r")),
		makeJob(2, withAgent("codex"), withRepoPath("/r")),
	}

	resp := m.buildJobsResponse()
	require.True(t, resp.OK, "expected OK, got error: %s", resp.Error)

	jobs, ok := resp.Data.([]jobSnapshot)
	require.True(t, ok, "expected []jobSnapshot, got %T", resp.Data)
	require.Len(t, jobs, 2)
	assert.Equal(t, "claude-code", jobs[0].Agent)
}

func TestBuildSelectedResponse_NoSelection(t *testing.T) {
	t.Parallel()
	m := newModel(testEndpoint, withExternalIODisabled())
	m.selectedIdx = -1

	resp := m.buildSelectedResponse()
	require.True(t, resp.OK, "expected OK, got error: %s", resp.Error)
	data := resp.Data.(selectedSnapshot)
	assert.Nil(t, data.Job)
}

func TestBuildSelectedResponse_WithSelection(t *testing.T) {
	t.Parallel()
	m := newModel(testEndpoint, withExternalIODisabled())
	m.jobs = []storage.ReviewJob{
		makeJob(42, withAgent("codex"), withClosed(new(false))),
	}
	m.selectedIdx = 0
	m.selectedJobID = 42

	resp := m.buildSelectedResponse()
	data := resp.Data.(selectedSnapshot)
	require.NotNil(t, data.Job)
	assert.EqualValues(t, 42, data.Job.ID)
	assert.True(t, data.HasReview,
		"expected has_review=true for done job with closed field")
}

// --- Unit tests for mutation handlers ---

func TestHandleCtrlSetFilter(t *testing.T) {
	t.Parallel()
	m := newModel(testEndpoint, withExternalIODisabled())
	repo := "/test/repo"
	branch := "feature"

	params, _ := json.Marshal(map[string]string{
		"repo":   repo,
		"branch": branch,
	})
	updated, resp, _ := m.handleCtrlSetFilter(params)
	require.True(t, resp.OK, "expected OK, got error: %s", resp.Error)
	assert.Equal(t, []string{repo}, updated.activeRepoFilter)
	assert.Equal(t, branch, updated.activeBranchFilter)
	assert.Equal(t, -1, updated.selectedIdx)
}

// A repo filter given as a display name resolves through repoNames (from
// /api/repos) to every root path with that name, even when no job on the
// current page belongs to it.
func TestHandleCtrlSetFilter_DisplayName(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		jobs []storage.ReviewJob
		repo string
		want []string
	}{
		{name: "single path", repo: "msgvault", want: []string{"/home/user/projects/msgvault"}},
		{name: "multiple paths", repo: "backend", want: []string{"/home/user/work/backend", "/home/user/oss/backend"}},
		{
			name: "not in current jobs",
			jobs: []storage.ReviewJob{makeJob(1, withRepoPath("/home/user/projects/roborev"))},
			repo: "msgvault",
			want: []string{"/home/user/projects/msgvault"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			m := newModel(testEndpoint, withExternalIODisabled())
			m.jobs = tt.jobs
			m.repoNames = map[string][]string{
				"msgvault": {"/home/user/projects/msgvault"},
				"roborev":  {"/home/user/projects/roborev"},
				"backend":  {"/home/user/work/backend", "/home/user/oss/backend"},
			}

			params, _ := json.Marshal(map[string]string{"repo": tt.repo})
			updated, resp, _ := m.handleCtrlSetFilter(params)
			require.True(t, resp.OK, "expected OK, got error: %s", resp.Error)
			assert.ElementsMatch(t, tt.want, updated.activeRepoFilter)
		})
	}
}

func TestRepoNamesNotClobberedByBranchFilteredModal(t *testing.T) {
	t.Parallel()
	m := newModel(testEndpoint, withExternalIODisabled())
	// Simulate init fetch: repoNames knows both repos.
	m.repoNames = map[string][]string{
		"msgvault": {"/home/user/projects/msgvault"},
		"roborev":  {"/home/user/projects/roborev"},
	}

	// Simulate opening filter modal with branch filter active:
	// the branch-filtered /api/repos only returns "roborev".
	branchFilteredRepos := reposMsg{
		repos: []repoFilterItem{
			{name: "roborev", rootPaths: []string{"/home/user/projects/roborev"}, count: 5},
		},
		branchFiltered: true,
	}
	result, _ := m.handleReposMsg(branchFilteredRepos)
	updated := result.(model)

	// repoNames should still contain both repos (not overwritten
	// by the branch-scoped modal data).
	assert.Len(t, updated.repoNames, 2,
		"repoNames should not be clobbered by branch-filtered modal")
	assert.Contains(t, updated.repoNames, "msgvault",
		"msgvault should survive branch-filtered modal refresh")

	// Verify set-filter still resolves the repo excluded from
	// the branch-filtered list.
	params, _ := json.Marshal(map[string]string{"repo": "msgvault"})
	updated2, resp, _ := updated.handleCtrlSetFilter(params)
	require.True(t, resp.OK, "expected OK, got error: %s", resp.Error)
	assert.Equal(t, []string{"/home/user/projects/msgvault"},
		updated2.activeRepoFilter)
}

func TestFetchRepos_BranchNoneIsUnfiltered(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			// Verify branch key is absent (not just empty).
			_, hasBranch := r.URL.Query()["branch"]
			assert.False(t, hasBranch,
				"branchNone should not send branch param")
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{
				"repos": []map[string]any{
					{"name": "myrepo", "root_path": "/r", "count": 1},
				},
			})
		},
	))
	defer ts.Close()

	m := newModel(testEndpointFromURL(ts.URL), withExternalIODisabled())
	m.activeBranchFilter = branchNone

	cmd := m.fetchRepos()
	msg := cmd()
	rMsg, ok := msg.(reposMsg)
	require.True(t, ok, "expected reposMsg, got %T", msg)
	assert.False(t, rMsg.branchFiltered,
		"branchNone should produce branchFiltered=false")
}

func TestRepoNamesRefreshedByUnfilteredModal(t *testing.T) {
	t.Parallel()
	m := newModel(testEndpoint, withExternalIODisabled())
	m.repoNames = map[string][]string{
		"roborev": {"/home/user/projects/roborev"},
	}

	// Simulate opening filter modal with no branch filter:
	// the unfiltered response includes a newly registered repo.
	unfilteredRepos := reposMsg{
		repos: []repoFilterItem{
			{name: "roborev", rootPaths: []string{"/home/user/projects/roborev"}, count: 5},
			{name: "newrepo", rootPaths: []string{"/home/user/projects/newrepo"}, count: 1},
		},
	}
	result, _ := m.handleReposMsg(unfilteredRepos)
	updated := result.(model)

	assert.Len(t, updated.repoNames, 2,
		"unfiltered modal should refresh repoNames")
	assert.Contains(t, updated.repoNames, "newrepo",
		"newly registered repo should appear in repoNames")
}

func TestSetFilterFallbackWhenRepoNamesEmpty(t *testing.T) {
	t.Parallel()
	m := newModel(testEndpoint, withExternalIODisabled())
	// Simulate startup fetch failure: repoNames is nil.
	m.repoNames = nil

	params, _ := json.Marshal(map[string]string{"repo": "msgvault"})
	updated, resp, _ := m.handleCtrlSetFilter(params)
	require.True(t, resp.OK, "expected OK, got error: %s", resp.Error)
	// Falls through to literal — not ideal, but doesn't crash.
	assert.Equal(t, []string{"msgvault"}, updated.activeRepoFilter,
		"should accept name as-is when repoNames is empty")
}

func TestHandleCtrlSetFilter_LockedRepo(t *testing.T) {
	t.Parallel()
	m := newModel(testEndpoint, withExternalIODisabled())
	m.lockedRepoFilter = true

	params, _ := json.Marshal(map[string]string{"repo": "/test/repo"})
	_, resp, _ := m.handleCtrlSetFilter(params)
	require.False(t, resp.OK, "expected error for locked repo filter")
	assert.NotEmpty(t, resp.Error)
}

func TestHandleCtrlSetFilter_LockedBranchNoRepoMutation(t *testing.T) {
	t.Parallel()
	m := newModel(testEndpoint, withExternalIODisabled())
	m.lockedBranchFilter = true
	m.activeRepoFilter = []string{"/original"}

	// Request both repo + branch; branch is locked so the entire
	// request should fail without mutating repo.
	params, _ := json.Marshal(map[string]string{
		"repo": "/new", "branch": "main",
	})
	updated, resp, _ := m.handleCtrlSetFilter(params)
	require.False(t, resp.OK, "expected error for locked branch")
	assert.Equal(t, []string{"/original"}, updated.activeRepoFilter,
		"repo filter should not be mutated on error")
}

func TestHandleCtrlSetFilter_ClearRepo(t *testing.T) {
	t.Parallel()
	m := newModel(testEndpoint, withExternalIODisabled())
	m.activeRepoFilter = []string{"/old"}
	m.filterStack = []string{"repo"}

	empty := ""
	params, _ := json.Marshal(map[string]*string{"repo": &empty})
	updated, resp, _ := m.handleCtrlSetFilter(params)
	require.True(t, resp.OK, "expected OK, got error: %s", resp.Error)
	assert.Nil(t, updated.activeRepoFilter)
}

func TestHandleCtrlClearFilter(t *testing.T) {
	t.Parallel()
	m := newModel(testEndpoint, withExternalIODisabled())
	m.activeRepoFilter = []string{"/repo"}
	m.activeBranchFilter = "main"
	m.filterStack = []string{"repo", "branch"}

	params, _ := json.Marshal(map[string]bool{
		"repo": true, "branch": true,
	})
	updated, resp, _ := m.handleCtrlClearFilter(params)
	require.True(t, resp.OK, "expected OK, got error: %s", resp.Error)
	assert.Nil(t, updated.activeRepoFilter)
	assert.Empty(t, updated.activeBranchFilter)
}

func TestHandleCtrlClearFilter_Defaults(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, params string
		wantRepo     []string
		wantBranch   string
	}{
		{"omitted", "", nil, ""},
		{"empty", "{}", nil, ""},
		{"null", "null", nil, ""},
		{"unknown selector", `{"reop":true}`, []string{"/repo"}, "main"},
		{"null selector", `{"repo":null}`, []string{"/repo"}, "main"},
		{"extra field", `{"repo":true,"trace":"cli"}`, nil, "main"},
		{"repo only", `{"repo":true}`, nil, "main"},
		{"branch only", `{"branch":true}`, []string{"/repo"}, ""},
		{"explicit false", `{"repo":false}`, []string{"/repo"}, "main"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newModel(testEndpoint, withExternalIODisabled())
			m.activeRepoFilter = []string{"/repo"}
			m.activeBranchFilter = "main"
			updated, resp, _ := m.handleCtrlClearFilter([]byte(tc.params))
			require.True(t, resp.OK, resp.Error)
			assert.Equal(t, tc.wantRepo, updated.activeRepoFilter)
			assert.Equal(t, tc.wantBranch, updated.activeBranchFilter)
		})
	}
}

func TestHandleCtrlClearFilter_InvalidSelector(t *testing.T) {
	t.Parallel()
	for _, params := range []string{`{"repo":"true"}`, `{"branch":1}`} {
		m := newModel(testEndpoint, withExternalIODisabled())
		_, resp, cmd := m.handleCtrlClearFilter([]byte(params))
		assert.False(t, resp.OK)
		assert.Contains(t, resp.Error, "invalid params")
		assert.Nil(t, cmd)
	}
}

func TestHandleCtrlClearFilter_LockedBranchNoRepoMutation(t *testing.T) {
	t.Parallel()
	m := newModel(testEndpoint, withExternalIODisabled())
	m.lockedBranchFilter = true
	m.activeRepoFilter = []string{"/repo"}
	m.activeBranchFilter = "main"
	m.filterStack = []string{"repo", "branch"}

	for _, params := range []string{"", "{}", `{"repo":true,"branch":true}`} {
		updated, resp, cmd := m.handleCtrlClearFilter([]byte(params))
		require.False(t, resp.OK, "expected error for locked branch")
		assert.Contains(t, resp.Error, "branch filter is locked")
		assert.Equal(t, []string{"/repo"}, updated.activeRepoFilter,
			"repo filter should not be mutated on error")
		assert.Equal(t, "main", updated.activeBranchFilter,
			"branch filter should not be mutated on error")
		assert.Equal(t, []string{"repo", "branch"}, updated.filterStack,
			"filter stack should not be mutated on error")
		assert.Nil(t, cmd, "no cmd should be returned on error")
	}
}

func TestHandleCtrlSetHideClosed(t *testing.T) {
	t.Parallel()
	m := newModel(testEndpoint, withExternalIODisabled())
	m.hideClosed = false

	params, _ := json.Marshal(map[string]bool{"hide_closed": true})
	updated, resp, _ := m.handleCtrlSetHideClosed(params)
	require.True(t, resp.OK, "expected OK, got error: %s", resp.Error)
	assert.True(t, updated.hideClosed)
}

func TestHandleCtrlSelectJob(t *testing.T) {
	t.Parallel()
	m := newModel(testEndpoint, withExternalIODisabled())
	m.jobs = []storage.ReviewJob{
		makeJob(10), makeJob(20), makeJob(30),
	}

	params, _ := json.Marshal(map[string]int64{"job_id": 20})
	updated, resp, _ := m.handleCtrlSelectJob(params)
	require.True(t, resp.OK, "expected OK, got error: %s", resp.Error)
	assert.Equal(t, 1, updated.selectedIdx)
	assert.EqualValues(t, 20, updated.selectedJobID)
}

func TestHandleCtrlSelectJob_NotFound(t *testing.T) {
	t.Parallel()
	m := newModel(testEndpoint, withExternalIODisabled())
	m.jobs = []storage.ReviewJob{makeJob(1)}

	params, _ := json.Marshal(map[string]int64{"job_id": 999})
	_, resp, _ := m.handleCtrlSelectJob(params)
	require.False(t, resp.OK, "expected error for missing job")
}

func TestHandleCtrlSelectJob_HiddenByFilter(t *testing.T) {
	t.Parallel()
	m := newModel(testEndpoint, withExternalIODisabled())
	m.jobs = []storage.ReviewJob{
		makeJob(10, withRepoPath("/visible")),
		makeJob(20, withRepoPath("/hidden")),
	}
	m.activeRepoFilter = []string{"/visible"}

	params, _ := json.Marshal(map[string]int64{"job_id": 20})
	_, resp, _ := m.handleCtrlSelectJob(params)
	require.False(t, resp.OK, "expected error for hidden job")
}

func TestHandleCtrlSelectJob_HiddenByClosed(t *testing.T) {
	t.Parallel()
	m := newModel(testEndpoint, withExternalIODisabled())
	m.hideClosed = true
	m.jobs = []storage.ReviewJob{
		makeJob(10, withClosed(new(false))),
		makeJob(20, withClosed(new(true))),
	}

	params, _ := json.Marshal(map[string]int64{"job_id": 20})
	_, resp, _ := m.handleCtrlSelectJob(params)
	require.False(t, resp.OK, "expected error for closed-hidden job")
}

func TestHandleCtrlSetView(t *testing.T) {
	t.Parallel()
	m := newModel(testEndpoint, withExternalIODisabled())
	m.currentView = viewReview

	params, _ := json.Marshal(map[string]string{"view": "queue"})
	updated, resp, _ := m.handleCtrlSetView(params)
	require.True(t, resp.OK, "expected OK, got error: %s", resp.Error)
	assert.Equal(t, viewQueue, updated.currentView)
}

func TestHandleCtrlSetView_Invalid(t *testing.T) {
	t.Parallel()
	m := newModel(testEndpoint, withExternalIODisabled())

	params, _ := json.Marshal(map[string]string{"view": "review"})
	_, resp, _ := m.handleCtrlSetView(params)
	require.False(t, resp.OK, "expected error for unsettable view")
}

func TestHandleCtrlCloseReview(t *testing.T) {
	t.Parallel()
	m := newModel(testEndpoint, withExternalIODisabled())
	closed := false
	m.jobs = []storage.ReviewJob{
		makeJob(5, withClosed(&closed)),
	}

	closedTrue := true
	params, _ := json.Marshal(map[string]any{
		"job_id": int64(5),
		"closed": closedTrue,
	})
	_, resp, cmd := m.handleCtrlCloseReview(params)
	require.True(t, resp.OK, "expected OK, got error: %s", resp.Error)
	assert.NotNil(t, cmd, "expected non-nil cmd for close operation")
}

func TestHandleCtrlCloseReview_NoReview(t *testing.T) {
	t.Parallel()
	m := newModel(testEndpoint, withExternalIODisabled())
	m.jobs = []storage.ReviewJob{
		makeJob(5, withStatus(storage.JobStatusRunning)),
	}

	params, _ := json.Marshal(map[string]any{"job_id": int64(5)})
	_, resp, _ := m.handleCtrlCloseReview(params)
	require.False(t, resp.OK, "expected error for job without review")
}

func TestHandleCtrlCancelJob(t *testing.T) {
	t.Parallel()
	m := newModel(testEndpoint, withExternalIODisabled())
	m.jobs = []storage.ReviewJob{
		makeJob(7, withStatus(storage.JobStatusRunning)),
	}

	params, _ := json.Marshal(map[string]int64{"job_id": 7})
	updated, resp, cmd := m.handleCtrlCancelJob(params)
	require.True(t, resp.OK, "expected OK, got error: %s", resp.Error)
	assert.NotNil(t, cmd, "expected non-nil cmd for cancel")
	assert.Equal(t, storage.JobStatusCanceled, updated.jobs[0].Status)
}

func TestHandleCtrlCancelJob_WrongStatus(t *testing.T) {
	t.Parallel()
	m := newModel(testEndpoint, withExternalIODisabled())
	m.jobs = []storage.ReviewJob{
		makeJob(7, withStatus(storage.JobStatusDone)),
	}

	params, _ := json.Marshal(map[string]int64{"job_id": 7})
	_, resp, _ := m.handleCtrlCancelJob(params)
	require.False(t, resp.OK, "expected error for non-cancellable job")
}

// hideJobActions close or cancel a job, which hides it under hideClosed,
// through the control socket and the cancel key.
var hideJobActions = []struct {
	name string
	job  func(id int64) storage.ReviewJob // a job the action hides
	// act hides jobID; selectedOnly actions act on the selection instead.
	act          func(t *testing.T, m model, jobID int64) (model, tea.Cmd)
	selectedOnly bool
	rollback     func(m model, msg tea.Msg) model
	// wantStatus is the job status after the action, before any rollback.
	wantStatus storage.JobStatus
}{
	{
		name: "control close",
		job:  func(id int64) storage.ReviewJob { return makeJob(id, withClosed(new(false))) },
		act: func(t *testing.T, m model, jobID int64) (model, tea.Cmd) {
			params, err := json.Marshal(map[string]any{"job_id": jobID, "closed": true})
			require.NoError(t, err)
			updated, resp, cmd := m.handleCtrlCloseReview(params)
			require.True(t, resp.OK, "expected OK, got error: %s", resp.Error)
			return updated, cmd
		},
		rollback: func(m model, msg tea.Msg) model {
			result, _ := m.handleClosedResultMsg(msg.(closedResultMsg))
			return result.(model)
		},
	},
	{
		name: "control cancel",
		job:  func(id int64) storage.ReviewJob { return makeJob(id, withStatus(storage.JobStatusRunning)) },
		act: func(t *testing.T, m model, jobID int64) (model, tea.Cmd) {
			params, err := json.Marshal(map[string]int64{"job_id": jobID})
			require.NoError(t, err)
			updated, resp, cmd := m.handleCtrlCancelJob(params)
			require.True(t, resp.OK, "expected OK, got error: %s", resp.Error)
			return updated, cmd
		},
		rollback: func(m model, msg tea.Msg) model {
			result, _ := m.handleCancelResultMsg(msg.(cancelResultMsg))
			return result.(model)
		},
		wantStatus: storage.JobStatusCanceled,
	},
	{
		name: "cancel key",
		job:  func(id int64) storage.ReviewJob { return makeJob(id, withStatus(storage.JobStatusRunning)) },
		act: func(t *testing.T, m model, _ int64) (model, tea.Cmd) {
			m.currentView = viewQueue
			result, cmd := m.handleCancelKey()
			return result.(model), cmd
		},
		selectedOnly: true,
		rollback: func(m model, msg tea.Msg) model {
			result, _ := m.handleCancelResultMsg(msg.(cancelResultMsg))
			return result.(model)
		},
		wantStatus: storage.JobStatusCanceled,
	},
}

func TestHideJobActionNonSelectedNoReflow(t *testing.T) {
	t.Parallel()
	for _, action := range hideJobActions {
		if action.selectedOnly {
			continue
		}
		t.Run(action.name, func(t *testing.T) {
			t.Parallel()
			m := newModel(testEndpoint, withExternalIODisabled())
			m.hideClosed = true
			m.jobs = []storage.ReviewJob{
				makeJob(1, withClosed(new(false))),
				action.job(2),
				makeJob(3, withClosed(new(false))),
			}
			m.selectedIdx, m.selectedJobID = 0, 1

			updated, _ := action.act(t, m, 2)
			assert.EqualValues(t, 1, updated.selectedJobID, "selection should remain on job 1")
			assert.Equal(t, 0, updated.selectedIdx, "selectedIdx should remain 0")
		})
	}
}

func TestHideJobActionClearsSelectionWhenNoneVisible(t *testing.T) {
	t.Parallel()
	for _, action := range hideJobActions {
		t.Run(action.name, func(t *testing.T) {
			t.Parallel()
			m := newModel(testEndpoint, withExternalIODisabled())
			m.hideClosed = true
			// Only one visible job: hiding it leaves no visible jobs.
			m.jobs = []storage.ReviewJob{action.job(1)}
			m.selectedIdx, m.selectedJobID = 0, 1

			updated, cmd := action.act(t, m, 1)
			assert.NotNil(t, cmd)
			if action.wantStatus != "" {
				assert.Equal(t, action.wantStatus, updated.jobs[0].Status)
			}
			assert.Equal(t, -1, updated.selectedIdx,
				"selectedIdx should be cleared when no visible jobs remain")
			assert.EqualValues(t, 0, updated.selectedJobID,
				"selectedJobID should be cleared when no visible jobs remain")
		})
	}
}

func TestHideJobActionRollbackRestoresSelection(t *testing.T) {
	t.Parallel()
	for _, action := range hideJobActions {
		t.Run(action.name, func(t *testing.T) {
			t.Parallel()
			m := newModel(testEndpoint, withExternalIODisabled())
			m.hideClosed = true
			original := action.job(1)
			m.jobs = []storage.ReviewJob{original}
			m.selectedIdx, m.selectedJobID = 0, 1

			updated, cmd := action.act(t, m, 1)
			require.Equal(t, -1, updated.selectedIdx)

			// The daemon is unreachable, so the result handler rolls back
			// the job state and reselects the original job.
			restored := action.rollback(updated, cmd())
			assert.Equal(t, original.Status, restored.jobs[0].Status,
				"status should be rolled back")
			assert.EqualValues(t, 1, restored.selectedJobID,
				"selection should be restored on rollback")
			assert.Equal(t, 0, restored.selectedIdx,
				"selectedIdx should point to the restored job")
		})
	}
}

func TestHandleCtrlRerunJob(t *testing.T) {
	t.Parallel()
	m := newModel(testEndpoint, withExternalIODisabled())
	m.jobs = []storage.ReviewJob{
		makeJob(8, withStatus(storage.JobStatusFailed)),
	}

	params, _ := json.Marshal(map[string]int64{"job_id": 8})
	updated, resp, cmd := m.handleCtrlRerunJob(params)
	require.True(t, resp.OK, "expected OK, got error: %s", resp.Error)
	assert.NotNil(t, cmd, "expected non-nil cmd for rerun")
	assert.Equal(t, storage.JobStatusFailed, updated.jobs[0].Status,
		"source row stays intact while rerun creates a new job")
	assert.True(t, updated.panelRerunInFlight[8])
}

func TestHandleControlMsg_RerunJobReturnsNewJobID(t *testing.T) {
	t.Parallel()
	t.Run("success includes new job_id", func(t *testing.T) {
		t.Parallel()
		_, m := mockServerModel(t, func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "/api/job/rerun", r.URL.Path)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true,
				"job_id":  99,
			})
		})
		m.jobs = []storage.ReviewJob{
			makeJob(8, withStatus(storage.JobStatusDone)),
		}

		params, err := json.Marshal(map[string]int64{"job_id": 8})
		require.NoError(t, err)
		respCh := make(chan controlResponse, 1)
		updated, cmd := m.handleControlMsg(controlMsg{
			req:    controlRequest{Command: "rerun-job", Params: params},
			respCh: respCh,
		})
		require.NotNil(t, cmd)
		select {
		case resp := <-respCh:
			t.Fatalf("expected async reply after daemon responds, got immediate %+v", resp)
		default:
		}

		resultMsg := cmd()
		final, _ := updated.(model).Update(resultMsg)
		_ = final
		resp := <-respCh
		require.True(t, resp.OK, "expected OK, got error: %s", resp.Error)
		data, ok := resp.Data.(map[string]any)
		require.True(t, ok, "expected map data, got %T", resp.Data)
		assert.Equal(t, int64(99), data["job_id"])
	})

	t.Run("daemon error replies with error", func(t *testing.T) {
		t.Parallel()
		_, m := mockServerModel(t, func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "job not rerunnable", http.StatusBadRequest)
		})
		m.jobs = []storage.ReviewJob{
			makeJob(8, withStatus(storage.JobStatusDone)),
		}

		params, err := json.Marshal(map[string]int64{"job_id": 8})
		require.NoError(t, err)
		respCh := make(chan controlResponse, 1)
		updated, cmd := m.handleControlMsg(controlMsg{
			req:    controlRequest{Command: "rerun-job", Params: params},
			respCh: respCh,
		})
		require.NotNil(t, cmd)
		_, _ = updated.(model).Update(cmd())
		resp := <-respCh
		assert.False(t, resp.OK)
		assert.NotEmpty(t, resp.Error)
	})
}

func TestHandleCtrlRerunJob_LeavesClosedAndVerdictIntact(t *testing.T) {
	t.Parallel()
	verdict := "FAIL"
	m := newModel(testEndpoint, withExternalIODisabled())
	m.hideClosed = true
	m.jobs = []storage.ReviewJob{
		makeJob(8,
			withStatus(storage.JobStatusDone),
			withClosed(new(true)),
			func(j *storage.ReviewJob) { j.Verdict = &verdict },
		),
	}
	m.selectedIdx = 0
	m.selectedJobID = 8

	params, _ := json.Marshal(map[string]int64{"job_id": 8})
	updated, resp, cmd := m.handleCtrlRerunJob(params)
	require.True(t, resp.OK, "expected OK, got error: %s", resp.Error)
	require.NotNil(t, cmd)
	assert.Equal(t, storage.JobStatusDone, updated.jobs[0].Status)
	require.NotNil(t, updated.jobs[0].Closed, "Closed should stay intact on the original job")
	assert.True(t, *updated.jobs[0].Closed)
	require.NotNil(t, updated.jobs[0].Verdict, "Verdict should stay intact on the original job")
	assert.Equal(t, "FAIL", *updated.jobs[0].Verdict)
}

func TestHandleCtrlRerunJob_WrongStatus(t *testing.T) {
	t.Parallel()
	m := newModel(testEndpoint, withExternalIODisabled())
	m.jobs = []storage.ReviewJob{
		makeJob(8, withStatus(storage.JobStatusRunning)),
	}

	params, _ := json.Marshal(map[string]int64{"job_id": 8})
	_, resp, _ := m.handleCtrlRerunJob(params)
	require.False(t, resp.OK, "expected error for non-rerunnable job")
}

func TestHandleRerunKey_LeavesClosedAndVerdictIntact(t *testing.T) {
	t.Parallel()
	verdict := "FAIL"
	m := newModel(testEndpoint, withExternalIODisabled())
	m.currentView = viewQueue
	m.hideClosed = true
	m.jobs = []storage.ReviewJob{
		makeJob(10,
			withStatus(storage.JobStatusDone),
			withClosed(new(true)),
			func(j *storage.ReviewJob) { j.Verdict = &verdict },
		),
	}
	m.selectedIdx = 0
	m.selectedJobID = 10

	result, cmd := m.handleRerunKey()
	updated := result.(model)
	require.NotNil(t, cmd)
	assert.Equal(t, storage.JobStatusDone, updated.jobs[0].Status)
	require.NotNil(t, updated.jobs[0].Closed, "Closed should stay intact on the original job")
	assert.True(t, *updated.jobs[0].Closed)
	require.NotNil(t, updated.jobs[0].Verdict, "Verdict should stay intact on the original job")
	assert.Equal(t, "FAIL", *updated.jobs[0].Verdict)
}

// A skipped job had nothing to review. It has no review to close, so the
// hide-closed view hides it, and r reruns it after the exclusions change.
func TestSkippedJobHiddenAndRerunnable(t *testing.T) {
	t.Parallel()
	m := newModel(testEndpoint, withExternalIODisabled())
	m.currentView = viewQueue
	m.hideClosed = true
	m.jobs = []storage.ReviewJob{makeJob(11, withStatus(storage.JobStatusSkipped))}
	m.selectedIdx = 0
	m.selectedJobID = 11
	assert.False(t, m.isJobVisible(m.jobs[0]), "skipped jobs have no review to resolve")

	result, cmd := m.handleRerunKey()
	updated := result.(model)
	require.NotNil(t, cmd, "skipped jobs can be rerun")
	assert.Equal(t, storage.JobStatusSkipped, updated.jobs[0].Status,
		"source row remains skipped while the rerun creates a new job")
	assert.True(t, updated.panelRerunInFlight[11])
}

func TestRerunResultMsg_RestoresClosedOnFailure(t *testing.T) {
	t.Parallel()
	verdict := "FAIL"
	closed := true
	m := newModel(testEndpoint, withExternalIODisabled())
	m.jobs = []storage.ReviewJob{
		makeJob(10, withStatus(storage.JobStatusQueued)),
	}
	// Simulate the optimistic update already applied — job is
	// queued with nil Closed/Verdict. The error path should
	// restore the original values.
	msg := rerunResultMsg{
		jobID:      10,
		oldState:   storage.JobStatusDone,
		oldClosed:  &closed,
		oldVerdict: &verdict,
		err:        fmt.Errorf("server error"),
	}
	result, _ := m.handleRerunResultMsg(msg)
	updated := result.(model)
	assert.Equal(t, storage.JobStatusDone, updated.jobs[0].Status)
	require.NotNil(t, updated.jobs[0].Closed)
	assert.True(t, *updated.jobs[0].Closed,
		"Closed should be restored on failure")
	require.NotNil(t, updated.jobs[0].Verdict)
	assert.Equal(t, "FAIL", *updated.jobs[0].Verdict,
		"Verdict should be restored on failure")
}

func TestHandleCtrlQuit(t *testing.T) {
	t.Parallel()
	m := newModel(testEndpoint, withExternalIODisabled())
	respCh := make(chan controlResponse, 1)

	_, cmd := m.handleControlMsg(controlMsg{
		req: controlRequest{Command: "quit"}, respCh: respCh,
	})
	assert.True(t, (<-respCh).OK, "expected OK response")
	require.NotNil(t, cmd, "expected tea.Quit")
	assert.IsType(t, tea.QuitMsg{}, cmd())
}

func TestNoQuit_QKeyInQueueView(t *testing.T) {
	t.Parallel()
	m := newModel(testEndpoint, withExternalIODisabled(), withNoQuit())
	m.currentView = viewQueue

	result, cmd := m.Update(keyPressMsg('q'))
	updated := result.(model)
	assert.Equal(t, viewQueue, updated.currentView,
		"q should be suppressed in queue view with noQuit")
	assert.Nil(t, cmd, "no cmd expected when q is suppressed")
}

func TestNoQuit_CtrlCStillQuits(t *testing.T) {
	t.Parallel()
	m := newModel(testEndpoint, withExternalIODisabled(), withNoQuit())
	m.currentView = viewQueue

	_, cmd := m.Update(ctrlKeyMsg('c'))
	assert.NotNil(t, cmd,
		"ctrl+c should still produce tea.Quit with noQuit")
}

func TestNoQuit_QStillClosesModal(t *testing.T) {
	t.Parallel()
	m := newModel(testEndpoint, withExternalIODisabled(), withNoQuit())
	m.currentView = viewReview
	m.currentReview = &storage.Review{
		VerdictBool: testutil.ReviewFixtureVerdict("test"), Agent: "test", Output: "test",
	}

	result, _ := m.Update(keyPressMsg('q'))
	updated := result.(model)
	assert.Equal(t, viewQueue, updated.currentView,
		"q in review view should close modal even with noQuit")
}

func TestNoQuit_QueueHelpOmitsQuit(t *testing.T) {
	t.Parallel()
	normal := newModel(testEndpoint, withExternalIODisabled())
	noQuit := newModel(testEndpoint, withExternalIODisabled(), withNoQuit())

	normalRows := normal.queueHelpRows()
	noQuitRows := noQuit.queueHelpRows()

	hasQuit := func(rows [][]helplayout.HelpItem) bool {
		for _, row := range rows {
			for _, item := range row {
				if item.Key == "q" {
					return true
				}
			}
		}
		return false
	}

	assert.True(t, hasQuit(normalRows),
		"normal mode should show q in queue help")
	assert.False(t, hasQuit(noQuitRows),
		"noQuit mode should omit q from queue help")
}

func TestNoQuit_HelpViewOmitsQuit(t *testing.T) {
	t.Parallel()
	normal := helpLines(false)
	noQuit := helpLines(true)

	contains := func(lines []string, substr string) bool {
		for _, line := range lines {
			if strings.Contains(line, substr) {
				return true
			}
		}
		return false
	}

	assert.True(t, contains(normal, "Quit"),
		"normal help should mention Quit")
	assert.False(t, contains(noQuit, "Quit"),
		"noQuit help should omit Quit")
}

// --- Control message routing through Update() ---

func TestUpdateRoutesControlMsg(t *testing.T) {
	t.Parallel()
	params, err := json.Marshal(map[string]int64{"job_id": 2})
	require.NoError(t, err)

	tests := []struct {
		name         string
		req          controlRequest
		wantErr      string
		wantSelected int64
	}{
		{"query", controlRequest{Command: "get-state"}, "", 0},
		{"mutation", controlRequest{Command: "select-job", Params: params}, "", 2},
		{"unknown", controlRequest{Command: "bogus"}, "unknown command: bogus", 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			m := newModel(testEndpoint, withExternalIODisabled())
			m.jobs = []storage.ReviewJob{makeJob(1), makeJob(2)}
			respCh := make(chan controlResponse, 1)

			updated, _ := m.Update(controlMsg{req: tt.req, respCh: respCh})
			um, ok := updated.(model)
			require.True(t, ok, "Update returned %T, want model", updated)
			assert.Equal(t, tt.wantSelected, um.selectedJobID)

			select {
			case resp := <-respCh:
				assert.Equal(t, tt.wantErr, resp.Error)
				assert.Equal(t, tt.wantErr == "", resp.OK)
			default:
				require.Fail(t, "no response received on channel")
			}
		})
	}
}

// --- Integration test with real Unix socket ---

func TestControlSocketRoundtrip(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	socketPath := filepath.Join(tmpDir, "test.sock")

	ts := controlTestServer(t)

	m := newModel(testEndpointFromURL(ts.URL), withExternalIODisabled())

	// Commands arrive through the control socket, so no terminal reader is needed.
	p := tea.NewProgram(m,
		tea.WithoutRenderer(),
		tea.WithInput(nil),
	)
	runDone := make(chan struct{})
	go func() { _, _ = p.Run(); close(runDone) }()
	t.Cleanup(func() {
		p.Kill()
		<-runDone
	})

	// Wait for the first Update, the signal Run uses before it starts
	// the control listener.
	select {
	case <-m.ready:
	case <-runDone:
	}

	cleanup, err := startControlListener(t.Context(), socketPath, p)
	require.NoError(t, err, "startControlListener")
	t.Cleanup(cleanup)

	// Test get-state
	resp := sendControlCommand(t, socketPath,
		`{"command":"get-state"}`)
	require.True(t, resp.OK, "get-state failed: %s", resp.Error)

	// Test get-jobs
	resp = sendControlCommand(t, socketPath,
		`{"command":"get-jobs"}`)
	require.True(t, resp.OK, "get-jobs failed: %s", resp.Error)

	// Test set-hide-closed mutation
	resp = sendControlCommand(t, socketPath,
		`{"command":"set-hide-closed","params":{"hide_closed":true}}`)
	require.True(t, resp.OK,
		"set-hide-closed failed: %s", resp.Error)

	// Verify state via get-state
	resp = sendControlCommand(t, socketPath,
		`{"command":"get-state"}`)
	require.True(t, resp.OK,
		"get-state after mutation: %s", resp.Error)

	// Test unknown command
	resp = sendControlCommand(t, socketPath,
		`{"command":"nope"}`)
	assert.False(t, resp.OK, "expected error for unknown command")
	assert.Equal(t, "unknown command: nope", resp.Error)
}

// controlTestServer returns an httptest.Server that handles all
// TUI Init() API requests with valid empty responses.
func controlTestServer(t *testing.T) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/api/jobs":
				json.NewEncoder(w).Encode(map[string]any{
					"jobs":     []any{},
					"has_more": false,
					"stats":    listing.JobStats{},
				})
			case "/api/status":
				json.NewEncoder(w).Encode(
					storage.DaemonStatus{Version: "test"},
				)
			default:
				json.NewEncoder(w).Encode(map[string]any{
					"ok": true,
				})
			}
		},
	))
	t.Cleanup(ts.Close)
	return ts
}

func TestControlSocketInvalidJSON(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	socketPath := filepath.Join(tmpDir, "test.sock")

	// Invalid JSON is rejected at the socket handler level before
	// Program.Send(), so no real HTTP server needed.
	cleanup, err := startControlListener(t.Context(),
		socketPath, newTestProgram(t),
	)
	require.NoError(t, err, "startControlListener")
	t.Cleanup(cleanup)

	resp := sendControlCommand(t, socketPath, `{not json}`)
	assert.False(t, resp.OK, "expected error for invalid JSON")
}

// newTestProgram creates a tea.Program for listener-only tests. Callers do
// not wait for the event loop before sending input.
func newTestProgram(t *testing.T) *tea.Program {
	t.Helper()
	return tea.NewProgram(
		newModel(testEndpoint, withExternalIODisabled()),
		tea.WithoutRenderer(),
	)
}

// --- Stale socket safety tests ---

func TestRemoveStaleSocket_NonexistentPath(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "nosuch.sock")
	assert.NoError(t, removeStaleSocket(t.Context(), path))
}

func TestRemoveStaleSocket_RegularFileRefused(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "file.txt")
	require.NoError(t, os.WriteFile(path, []byte("data"), 0o600))

	err := removeStaleSocket(t.Context(), path)
	require.Error(t, err, "expected error for regular file")
	assert.FileExists(t, path, "regular file should not be deleted")
}

func TestRemoveStaleSocket_StaleSocketRemoved(t *testing.T) {
	t.Parallel()
	// Use a short path to stay within the Unix socket length limit.
	path := shortSocketPath(t, "stale")
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", path)
	require.NoError(t, err)
	ln.Close()

	require.NoError(t, removeStaleSocket(t.Context(), path),
		"expected stale socket to be removed")
	assert.NoFileExists(t, path, "stale socket should be removed")
}

func TestRemoveStaleSocket_LiveSocketRefused(t *testing.T) {
	t.Parallel()
	path := shortSocketPath(t, "live")
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", path)
	require.NoError(t, err)
	defer ln.Close()

	err = removeStaleSocket(t.Context(), path)
	require.Error(t, err, "expected error for live socket")
	assert.FileExists(t, path, "live socket should not be deleted")
}

func TestEnsureSocketDir_CreatesParentDir(t *testing.T) {
	t.Parallel()
	base := shortSocketPath(t, "dir")
	// Remove the file shortSocketPath created, use it as a subdir.
	os.Remove(base)
	socketDir := filepath.Join(base, "sub")
	t.Cleanup(func() { os.RemoveAll(base) })

	require.NoError(t, ensureSocketDir(socketDir),
		"expected ensureSocketDir to create dirs")

	_, err := os.Stat(socketDir)
	require.NoError(t, err, "stat created dir")
	// Permission assertions are Unix-only; see
	// TestEnsureSocketDirTightensExistingDir in
	// control_unix_test.go.
}

func TestStartControlListener_CreatesCustomParentDir(t *testing.T) {
	t.Parallel()
	base := shortSocketPath(t, "cust")
	os.Remove(base)
	socketPath := filepath.Join(base, "sub", "t.sock")
	t.Cleanup(func() { os.RemoveAll(base) })

	cleanup, err := startControlListener(t.Context(),
		socketPath, newTestProgram(t),
	)
	require.NoError(t, err,
		"custom socket path with missing parent should work")
	cleanup()
}

// shortSocketPath returns a temporary socket path short enough for
// the Unix socket 104-byte name limit on macOS.
func shortSocketPath(t *testing.T, prefix string) string {
	t.Helper()
	f, err := os.CreateTemp("", prefix)
	require.NoError(t, err)
	path := f.Name()
	f.Close()
	os.Remove(path)
	t.Cleanup(func() { os.Remove(path) })
	return path
}

// --- Runtime metadata tests ---

func TestTUIRuntimeWriteAndRead(t *testing.T) { //nolint:paralleltest // os.Setenv of ROBOREV_DATA_DIR through setupTuiTestEnv
	assert := assert.New(t)
	require := require.New(t)

	tmpDir := setupTuiTestEnv(t)

	info := TUIRuntimeInfo{
		PID:        12345,
		SocketPath: filepath.Join(tmpDir, "tui.12345.sock"),
		ServerAddr: "http://127.0.0.1:7373",
	}

	require.NoError(WriteTUIRuntime(info))

	runtimes, err := ListAllTUIRuntimes()
	require.NoError(err)
	require.Len(runtimes, 1)
	assert.Equal(12345, runtimes[0].PID)
	assert.Equal(info.SocketPath, runtimes[0].SocketPath)
}

func TestCleanupStaleTUIRuntimes(t *testing.T) { //nolint:paralleltest // os.Setenv of ROBOREV_DATA_DIR through setupTuiTestEnv
	assert := assert.New(t)
	require := require.New(t)

	setupTuiTestEnv(t)

	// Create a real stale socket (listener closed, PID dead).
	sockPath := shortSocketPath(t, "stale")
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", sockPath)
	require.NoError(err)
	ln.Close() // leave stale socket file behind

	info := TUIRuntimeInfo{
		PID:        999999999,
		SocketPath: sockPath,
		ServerAddr: "http://127.0.0.1:7373",
	}
	require.NoError(WriteTUIRuntime(info))

	cleaned := CleanupStaleTUIRuntimes(t.Context())
	assert.Equal(1, cleaned)

	runtimes, _ := ListAllTUIRuntimes()
	assert.Empty(runtimes)
	assert.NoFileExists(sockPath,
		"stale socket file should be removed")
}

func TestCleanupStaleTUIRuntimes_NonSocketPreserved(t *testing.T) { //nolint:paralleltest // os.Setenv of ROBOREV_DATA_DIR through setupTuiTestEnv
	assert := assert.New(t)
	require := require.New(t)

	tmpDir := setupTuiTestEnv(t)

	// Write metadata pointing to a regular file (not a socket).
	// Cleanup should remove the metadata but not the file.
	filePath := filepath.Join(tmpDir, "tui.999999999.sock")
	require.NoError(os.WriteFile(filePath, []byte{}, 0o600))

	info := TUIRuntimeInfo{
		PID:        999999999,
		SocketPath: filePath,
		ServerAddr: "http://127.0.0.1:7373",
	}
	require.NoError(WriteTUIRuntime(info))

	cleaned := CleanupStaleTUIRuntimes(t.Context())
	assert.Equal(1, cleaned)

	// Metadata should be gone.
	runtimes, _ := ListAllTUIRuntimes()
	assert.Empty(runtimes)
	// The regular file must NOT have been deleted.
	assert.FileExists(filePath,
		"regular file should not be removed")
}

// --- Helper ---

func sendControlCommand(
	t *testing.T, socketPath, command string,
) controlResponse {
	t.Helper()

	dialer := net.Dialer{Timeout: 2 * time.Second}
	conn, err := dialer.DialContext(
		t.Context(), "unix", socketPath,
	)
	require.NoError(t, err, "dial socket")
	defer conn.Close()

	require.NoError(t,
		conn.SetDeadline(time.Now().Add(5*time.Second)),
		"set deadline")

	_, err = fmt.Fprintf(conn, "%s\n", command)
	require.NoError(t, err, "write command")

	buf := make([]byte, 64*1024)
	n, err := conn.Read(buf)
	require.NoError(t, err, "read response")

	var resp controlResponse
	require.NoError(t,
		json.Unmarshal(buf[:n], &resp),
		"unmarshal response %q", string(buf[:n]))
	return resp
}
