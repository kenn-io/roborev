package tui

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"github.com/google/go-cmp/cmp"
	"github.com/mattn/go-runewidth"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	robogit "go.kenn.io/roborev/internal/git"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/listing"
	"go.kenn.io/roborev/internal/testutil"
)

func TestTUICloseReviewSuccess(t *testing.T) {
	t.Parallel()
	_, m := mockServerModel(t, expectJSONPost(t, "", closeRequest{JobID: 100, Closed: true}, map[string]bool{"success": true}))
	cmd := m.closeReview(42, 100, true, false, 1)
	msg := cmd()

	result := assertMsgType[closedResultMsg](t, msg)
	require.NoError(t, result.err, "Expected no error, got %v", result.err)
	require.True(t, result.reviewView, "Expected reviewView to be true")
	require.EqualValues(t, 100, result.jobID, "Expected jobID=100, got %d", result.jobID)
}

func TestCommitPatchHookLeavesIndexClean(t *testing.T) {
	t.Parallel()
	repo := testutil.InitTestRepo(t)
	repo.CommitFile("restored.txt", "original\n", "add restored")
	repo.CommitFile("notes.txt", "original\n", "add notes")
	repo.WriteFile("base.txt", "changed\n")
	repo.WriteFile("restored.txt", "changed\n")
	patch := repo.Run("diff") + "\n" // left applied in the working tree
	repo.WriteFile("other.txt", "unrelated")
	repo.WriteFile("notes.txt", "staged\n")
	repo.Run("add", "other.txt", "notes.txt")
	repo.WriteFile("notes.txt", "unstaged\n")
	hooks := t.TempDir()
	repo.Run("config", "core.hooksPath", hooks)
	require.NoError(t, os.WriteFile(filepath.Join(hooks, "pre-commit"), []byte("#!/bin/sh\n"+
		"echo formatted >base.txt\n"+
		"echo generated >generated.txt\n"+
		"git checkout -q HEAD -- restored.txt\n"+
		"git add base.txt generated.txt notes.txt\n"), 0o755))

	require.NoError(t, commitPatch(t.Context(), repo.Root, patch, "apply", robogit.CommitOptions{}))

	assert.Equal(t, "formatted", repo.Run("show", "HEAD:base.txt"))
	assert.Equal(t, "generated", repo.Run("show", "HEAD:generated.txt"))
	assert.Equal(t, "staged", repo.Run("show", ":notes.txt"))
	assert.Equal(t, "MM notes.txt\nA  other.txt", repo.Run("status", "--porcelain"))
}

func TestCommitPatchWithMetadata(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}

	repo := testutil.InitTestRepo(t)
	path := filepath.Join(repo.Root, "base.txt")
	require.NoError(t, os.WriteFile(path, []byte("changed\n"), 0o644))

	patch := repo.Run("diff", "--", "base.txt")
	require.NotEmpty(t, patch)

	err := commitPatch(t.Context(), repo.Root, patch, "apply patch", robogit.CommitOptions{
		Author:    "Fix Author <fix@example.com>",
		CoAuthors: []string{"Pair Reviewer <pair@example.com>"},
	})
	require.NoError(t, err)

	show := repo.Run("show", "-s", "--format=%an <%ae>%n%B", "HEAD")
	assert.Contains(t, show, "Fix Author <fix@example.com>")
	assert.Contains(t, show, "Co-authored-by: Pair Reviewer <pair@example.com>")
}

func TestTUICloseReviewNotFound(t *testing.T) {
	t.Parallel()
	_, m := mockServerModel(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	cmd := m.closeReview(999, 100, true, false, 1)
	msg := cmd()

	result := assertMsgType[closedResultMsg](t, msg)
	assert.EqualError(t, result.err, "review not found")
}

func TestTUICloseFromReviewView_Navigation(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name         string
		initialIdx   int
		initialJobID int64
		actions      func(model) model
		expectedIdx  int
		expectedJob  int64
		expectedView viewKind
	}{
		{
			name:         "NextVisible",
			initialIdx:   1,
			initialJobID: 2,
			actions: func(m model) model {
				m2, _ := pressKey(m, 'a')

				assertSelection(t, m2, 1, 2)
				assertView(t, m2, viewReview)

				m3, _ := pressSpecial(m2, tea.KeyEscape)
				return m3
			},
			expectedIdx:  2,
			expectedJob:  3,
			expectedView: viewQueue,
		},
		{
			name:         "FallbackPrev",
			initialIdx:   2,
			initialJobID: 3,
			actions: func(m model) model {
				m2, _ := pressKey(m, 'a')
				m3, _ := pressSpecial(m2, tea.KeyEscape)
				return m3
			},
			expectedIdx:  1,
			expectedJob:  2,
			expectedView: viewQueue,
		},
		{
			name:         "ExitWithQ",
			initialIdx:   1,
			initialJobID: 2,
			actions: func(m model) model {
				m2, _ := pressKey(m, 'a')
				m3, _ := pressKey(m2, 'q')
				return m3
			},
			expectedIdx:  2,
			expectedJob:  3,
			expectedView: viewQueue,
		},
		{
			name:         "ExitWithCtrlC",
			initialIdx:   1,
			initialJobID: 2,
			actions: func(m model) model {
				m2, _ := pressKey(m, 'a')
				m3, _ := pressCtrl(m2, 'c')
				return m3
			},
			expectedIdx:  2,
			expectedJob:  3,
			expectedView: viewQueue,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			jobs := []storage.ReviewJob{
				makeJob(1, withClosed(new(false))),
				makeJob(2, withClosed(new(false))),
				makeJob(3, withClosed(new(false))),
			}

			m := setupTestModel(jobs, func(m *model) {
				m.currentView = viewReview
				m.hideClosed = true
				m.selectedIdx = tc.initialIdx
				m.selectedJobID = tc.initialJobID
				m.currentReview = makeReview(10, &m.jobs[tc.initialIdx])
			})

			m2 := tc.actions(m)

			assertSelection(t, m2, tc.expectedIdx, tc.expectedJob)
			assertView(t, m2, tc.expectedView)
		})
	}
}

type closeRequest struct {
	JobID  int64 `json:"job_id"`
	Closed bool  `json:"closed"`
}

func TestTUICloseReviewInBackgroundSuccess(t *testing.T) {
	t.Parallel()
	_, m := mockServerModel(t, expectJSONPost(t, "/api/review/close", closeRequest{JobID: 42, Closed: true}, map[string]bool{"success": true}))
	cmd := m.closeReviewInBackground(closedResultMsg{jobID: 42, newState: true, seq: 1})
	msg := cmd()

	result := assertMsgType[closedResultMsg](t, msg)
	require.NoError(t, result.err, "Expected no error, got %v", result.err)
	require.EqualValues(t, 42, result.jobID, "Expected jobID=42, got %d", result.jobID)
	require.False(t, result.oldState, "Expected oldState=false")
	require.False(t, result.reviewView, "Expected reviewView to be false")
}

func TestTUICloseReviewInBackgroundFailure(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		status  int
		wantErr string
	}{
		{name: "not found", status: http.StatusNotFound, wantErr: "no review"},
		{name: "server error", status: http.StatusInternalServerError},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, m := mockServerModel(t, func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "/api/review/close", r.URL.Path)
				assert.Equal(t, http.MethodPost, r.Method)
				w.WriteHeader(tt.status)
			})
			result := assertMsgType[closedResultMsg](t, m.closeReviewInBackground(closedResultMsg{jobID: 42, newState: true, seq: 1})())

			require.Error(t, result.err)
			assert.Contains(t, result.err.Error(), tt.wantErr)
			assert.EqualValues(t, 42, result.jobID, "jobID kept for rollback")
			assert.False(t, result.oldState, "oldState kept for rollback")
		})
	}
}

func TestTUIClosedRollbackAfterPollRefresh(t *testing.T) {
	t.Parallel()
	m := setupTestModel([]storage.ReviewJob{
		makeJob(42, withStatus(storage.JobStatusDone), withClosed(new(false))),
	}, func(m *model) {
		m.currentView = viewQueue
		m.selectedIdx = 0
		m.selectedJobID = 42
		m.jobStats = listing.JobStats{Done: 1, Closed: 0, Open: 1}
		m.pendingClosed = make(map[int64]pendingState)
	})

	result, _ := m.handleCloseKey()
	m = result.(model)
	assertJobStats(t, m, 1, 0)

	pollMsg := jobsMsg{
		jobs: []storage.ReviewJob{
			makeJob(42, withStatus(storage.JobStatusDone),
				withClosed(new(false))),
		},
		stats: listing.JobStats{Done: 1, Closed: 0, Open: 1},
	}
	m, _ = updateModel(t, m, pollMsg)

	assertJobStats(t, m, 1, 0)

	errMsg := closedResultMsg{
		jobID:            42,
		restoreSelection: false,
		oldState:         false,
		newState:         true,
		seq:              1,
		err:              fmt.Errorf("server error"),
	}
	m, _ = updateModel(t, m, errMsg)
	assertJobStats(t, m, 0, 1)
	require.NotNil(t, m.jobs[0].Closed)
	assert.False(t, *m.jobs[0].Closed, "closed flag rolled back")
	require.Error(t, m.err, "expected server error for rollback")
}

func TestTUIClosedPollConfirmsNoDoubleCount(t *testing.T) {
	t.Parallel()
	m := setupTestModel([]storage.ReviewJob{
		makeJob(42, withStatus(storage.JobStatusDone), withClosed(new(false))),
	}, func(m *model) {
		m.currentView = viewQueue
		m.selectedIdx = 0
		m.selectedJobID = 42
		m.jobStats = listing.JobStats{Done: 1, Closed: 0, Open: 1}
		m.pendingClosed = make(map[int64]pendingState)
	})

	result, _ := m.handleCloseKey()
	m = result.(model)
	assertJobStats(t, m, 1, 0)

	pollMsg := jobsMsg{
		jobs: []storage.ReviewJob{
			makeJob(42, withStatus(storage.JobStatusDone),
				withClosed(new(true))),
		},
		stats: listing.JobStats{Done: 1, Closed: 1, Open: 0},
	}
	m, _ = updateModel(t, m, pollMsg)

	assertJobStats(t, m, 1, 0)
}

func TestTUIClosedSuccessNoRollback(t *testing.T) {
	t.Parallel()
	m := setupTestModel([]storage.ReviewJob{
		makeJob(42, withStatus(storage.JobStatusDone), withClosed(new(false))),
	})

	*m.jobs[0].Closed = true

	successMsg := closedResultMsg{
		jobID:            42,
		restoreSelection: false,
		oldState:         false,
		seq:              1,
		err:              nil,
	}

	m, _ = updateModel(t, m, successMsg)

	require.NotNil(t, m.jobs[0].Closed)
	assert.True(t, *m.jobs[0].Closed, "closed stays true after success")
	require.NoError(t, m.err)
}

func TestTUIClosedToggleMovesSelectionWithHideActive(t *testing.T) {
	t.Parallel()
	m := setupTestModel([]storage.ReviewJob{
		makeJob(1, withClosed(new(false))),
		makeJob(2, withClosed(new(false))),
		makeJob(3, withClosed(new(false))),
	}, func(m *model) {
		m.currentView = viewQueue
		m.hideClosed = true
		m.selectedIdx = 1
		m.selectedJobID = 2
	})

	m.jobs[1].Closed = new(true)
	assert.
		False(t, m.isJobVisible(m.jobs[1]),
			"closed job should be hidden")

	prevIdx := m.findPrevVisibleJob(m.selectedIdx)
	assert.Equal(t, 2, prevIdx, "Expected prev visible job at index 2, got %d", prevIdx)
}

func TestTUIClosedRollbackRestoresSelection(t *testing.T) {
	t.Parallel()
	threeOpen := func() []storage.ReviewJob {
		return []storage.ReviewJob{
			makeJob(1, withStatus(storage.JobStatusDone), withClosed(new(false))),
			makeJob(2, withStatus(storage.JobStatusDone), withClosed(new(false))),
			makeJob(3, withStatus(storage.JobStatusDone), withClosed(new(false))),
		}
	}
	tests := []struct {
		name string
		// between runs after the close moved the selection and before the
		// failed result arrives.
		between  func(t *testing.T, m model) model
		wantView viewKind
	}{
		{name: "after hide-closed move", wantView: viewQueue},
		{
			name: "after poll refresh",
			between: func(t *testing.T, m model) model {
				m, _ = updateModel(t, m, jobsMsg{
					jobs:  threeOpen(),
					stats: listing.JobStats{Done: 3, Closed: 0, Open: 3},
				})
				assertSelection(t, m, 2, 3)
				return m
			},
			wantView: viewQueue,
		},
		{
			name: "after leaving queue",
			between: func(_ *testing.T, m model) model {
				m.currentView = viewReview
				// viewReview requires a loaded review (normalizeSplitState
				// repairs a dangling viewReview/nil-currentReview pair back
				// to viewQueue in every layout).
				m.currentReview = &storage.Review{JobID: 3, Job: &m.jobs[2]}
				return m
			},
			wantView: viewReview,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			m := setupTestModel(threeOpen(), func(m *model) {
				m.currentView = viewQueue
				m.hideClosed = true
				m.selectedIdx = 1
				m.selectedJobID = 2
				m.jobStats = listing.JobStats{Done: 3, Closed: 0, Open: 3}
				m.pendingClosed = make(map[int64]pendingState)
			})

			result, _ := m.handleCloseKey()
			m = result.(model)
			assertSelection(t, m, 2, 3)
			if tt.between != nil {
				m = tt.between(t, m)
			}

			m, _ = updateModel(t, m, closedResultMsg{
				jobID:            2,
				restoreSelection: true,
				oldState:         false,
				newState:         true,
				seq:              1,
				err:              fmt.Errorf("server error"),
			})

			assert.Equal(t, tt.wantView, m.currentView)
			assertSelection(t, m, 1, 2)
			require.NotNil(t, m.jobs[1].Closed)
			assert.False(t, *m.jobs[1].Closed, "job 2 should be rolled back to open")
			assert.Equal(t, "server error", m.flashMessage)
			assert.Equal(t, viewQueue, m.flashView)
			assert.True(t, m.flashWarning, "rollback flash should use warning styling")
		})
	}
}

// Regression: closing the last open job from review view, then
// receiving an SSE-triggered refresh that excludes the closed job,
// should preserve the anchor so ←/→ navigation and escape-to-queue
// both land near the bottom — not at the top.
func TestCloseFromReviewViewRefreshPreservesAnchor(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)

	// 5 open jobs; user is on the last one (index 4, ID 1).
	m := setupTestModel([]storage.ReviewJob{
		makeJob(5, withStatus(storage.JobStatusDone), withClosed(new(false))),
		makeJob(4, withStatus(storage.JobStatusDone), withClosed(new(false))),
		makeJob(3, withStatus(storage.JobStatusDone), withClosed(new(false))),
		makeJob(2, withStatus(storage.JobStatusDone), withClosed(new(false))),
		makeJob(1, withStatus(storage.JobStatusDone), withClosed(new(false))),
	}, func(m *model) {
		m.currentView = viewReview
		m.hideClosed = true
		m.selectedIdx = 4
		m.selectedJobID = 1
		m.currentReview = &storage.Review{
			ID:     10,
			Closed: false,
			Job:    &storage.ReviewJob{ID: 1, Status: storage.JobStatusDone},
		}
		m.jobStats = listing.JobStats{Done: 5, Closed: 0, Open: 5}
		m.pendingClosed = make(map[int64]pendingState)
		m.pendingReviewClosed = make(map[int64]pendingState)
	})

	// Close the review from review view (press 'a').
	result, _ := m.handleCloseKey()
	m = result.(model)

	// Simulate SSE refresh: server returns only open jobs (job 1 filtered
	// out server-side because closed=false was sent).
	m, _ = updateModel(t, m, jobsMsg{
		jobs: []storage.ReviewJob{
			makeJob(5, withStatus(storage.JobStatusDone), withClosed(new(false))),
			makeJob(4, withStatus(storage.JobStatusDone), withClosed(new(false))),
			makeJob(3, withStatus(storage.JobStatusDone), withClosed(new(false))),
			makeJob(2, withStatus(storage.JobStatusDone), withClosed(new(false))),
		},
		stats: listing.JobStats{Done: 5, Closed: 1, Open: 4},
	})

	// Anchor should be preserved (out of bounds) so navigation stays
	// relative to the closed review's original position.
	assert.Equal(4, m.selectedIdx,
		"selectedIdx should be unchanged in review view")
	assert.Equal(int64(1), m.selectedJobID,
		"selectedJobID should be unchanged in review view")

	// → (next newer) should navigate to the immediate adjacent review
	// (Job 2 at index 3), not skip it.
	nextIdx := m.stepVisibleJobIndex(-1, eligibleReviewRow)
	assert.Equal(3, nextIdx,
		"next viewable should be Job 2 (adjacent to closed Job 1)")
	assert.Equal(int64(2), m.jobs[nextIdx].ID)

	// Escape to queue: normalizeSelectionIfHidden should clamp to the
	// nearest visible job near the bottom.
	m.currentView = viewQueue
	m.normalizeSelectionIfHidden()
	assert.Equal(3, m.selectedIdx,
		"escape to queue should land near bottom, not top")
	assert.Equal(int64(2), m.selectedJobID)
}

// Regression: when a job is removed from the middle of the list while
// in a review-anchored view, selectedIdx stays in bounds but points to
// a different job. normalizeSelectionIfHidden must resync selectedJobID.
func TestNormalizeResyncsStaleJobID(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)

	m := setupTestModel([]storage.ReviewJob{
		makeJob(5, withStatus(storage.JobStatusDone), withClosed(new(false))),
		makeJob(4, withStatus(storage.JobStatusDone), withClosed(new(false))),
		makeJob(3, withStatus(storage.JobStatusDone), withClosed(new(false))),
		makeJob(2, withStatus(storage.JobStatusDone), withClosed(new(false))),
		makeJob(1, withStatus(storage.JobStatusDone), withClosed(new(false))),
	}, func(m *model) {
		m.currentView = viewReview
		m.hideClosed = true
		m.selectedIdx = 2
		m.selectedJobID = 3
		m.currentReview = &storage.Review{
			ID:  10,
			Job: &storage.ReviewJob{ID: 3, Status: storage.JobStatusDone},
		}
		m.pendingClosed = make(map[int64]pendingState)
		m.pendingReviewClosed = make(map[int64]pendingState)
	})

	// Refresh removes Job 3 from the middle.
	m, _ = updateModel(t, m, jobsMsg{
		jobs: []storage.ReviewJob{
			makeJob(5, withStatus(storage.JobStatusDone), withClosed(new(false))),
			makeJob(4, withStatus(storage.JobStatusDone), withClosed(new(false))),
			makeJob(2, withStatus(storage.JobStatusDone), withClosed(new(false))),
			makeJob(1, withStatus(storage.JobStatusDone), withClosed(new(false))),
		},
	})

	// Anchor preserved in review view (selectedIdx=2, selectedJobID=3).
	assert.Equal(2, m.selectedIdx)
	assert.Equal(int64(3), m.selectedJobID)

	// Escape to queue: selectedIdx=2 is in bounds but points to Job 2.
	// normalizeSelectionIfHidden must resync selectedJobID.
	m.currentView = viewQueue
	m.normalizeSelectionIfHidden()
	assert.Equal(2, m.selectedIdx)
	assert.Equal(int64(2), m.selectedJobID,
		"selectedJobID should be resynced to match jobs[selectedIdx]")
}

// A jobs refresh that drops the viewed job (or returns none) must keep the
// anchor in review-rooted views, so ←/→ and esc back to the review keep
// their context, and must clamp the selection in queue-rooted views, so
// esc/q does not leave a stale selectedIdx.
func TestRefreshWhileViewingJobSelection(t *testing.T) {
	t.Parallel()
	reviewOfJob1 := func() *storage.Review {
		return &storage.Review{ID: 10, Job: &storage.ReviewJob{ID: 1, Status: storage.JobStatusDone}}
	}
	tests := []struct {
		name  string
		setup func(m *model)
		// empty refreshes a one-job list to no jobs; otherwise the refresh
		// drops job 1 from three.
		empty    bool
		anchored bool
	}{
		{
			name: "prompt from review",
			setup: func(m *model) {
				m.currentView = viewKindPrompt
				m.promptFromQueue = false
				m.currentReview = reviewOfJob1()
			},
			anchored: true,
		},
		{
			// logReviewAnchored is set by openLogView from the calling
			// view's isReviewAnchored(), e.g. review -> prompt -> log.
			name: "log from review",
			setup: func(m *model) {
				m.currentView = viewLog
				m.logFromView = viewQueue
				m.logReviewAnchored = true
			},
			anchored: true,
		},
		{
			name: "prompt from review, empty refresh",
			setup: func(m *model) {
				m.currentView = viewKindPrompt
				m.promptFromQueue = false
				m.currentReview = reviewOfJob1()
			},
			empty:    true,
			anchored: true,
		},
		{
			// The log view does not require a loaded review.
			name: "log from review, empty refresh",
			setup: func(m *model) {
				m.currentView = viewLog
				m.logReviewAnchored = true
			},
			empty:    true,
			anchored: true,
		},
		{
			name: "prompt from queue",
			setup: func(m *model) {
				m.currentView = viewKindPrompt
				m.promptFromQueue = true
			},
		},
		{
			name: "log from queue",
			setup: func(m *model) {
				m.currentView = viewLog
				m.logFromView = viewQueue
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			open := func(id int64) storage.ReviewJob {
				return makeJob(id, withStatus(storage.JobStatusDone), withClosed(new(false)))
			}
			jobs := []storage.ReviewJob{open(3), open(2), open(1)}
			refreshed := []storage.ReviewJob{open(3), open(2)}
			selectedIdx := 2
			if tt.empty {
				jobs, refreshed, selectedIdx = []storage.ReviewJob{open(1)}, []storage.ReviewJob{}, 0
			}
			m := setupTestModel(jobs, func(m *model) {
				m.hideClosed = true
				m.selectedIdx = selectedIdx
				m.selectedJobID = 1
				tt.setup(m)
			})

			m, _ = updateModel(t, m, jobsMsg{jobs: refreshed})

			if !tt.anchored {
				assert.True(t, m.selectedIdx >= 0 && m.selectedIdx < len(m.jobs),
					"selectedIdx should be in bounds after refresh")
				return
			}
			wantIdx := selectedIdx
			if tt.empty {
				wantIdx = -1
			}
			assert.Equal(t, wantIdx, m.selectedIdx)
			assert.Equal(t, int64(1), m.selectedJobID, "selectedJobID should be preserved")
			if !tt.empty {
				// -> from the anchor finds the review adjacent to removed Job 1.
				assert.Equal(t, 1, m.stepVisibleJobIndex(-1, eligibleReviewRow))
			}
		})
	}
}

func TestTUISetJobClosedHelper(t *testing.T) {
	t.Parallel()
	m := newModel(localhostEndpoint, withExternalIODisabled())

	m.jobs = []storage.ReviewJob{
		makeJob(100),
	}

	m.setJobClosed(100, true)

	require.NotNil(t, m.jobs[0].Closed, "Expected Closed to be allocated")
	assert.True(t, *m.jobs[0].Closed)

	m.setJobClosed(100, false)
	assert.False(t, *m.jobs[0].Closed)

	m.setJobClosed(999, true)
	assert.False(t, *m.jobs[0].Closed, "Non-existent job should not affect existing job")
}

func TestTUICancelJobSuccess(t *testing.T) {
	t.Parallel()
	type cancelRequest struct {
		JobID int64 `json:"job_id"`
	}
	_, m := mockServerModel(t, expectJSONPost(t, "/api/job/cancel", cancelRequest{JobID: 42}, map[string]any{"success": true}))
	oldFinishedAt := time.Now().Add(-1 * time.Hour)
	cmd := m.cancelJob(42, storage.JobStatusRunning, &oldFinishedAt, false)
	msg := cmd()

	result := assertMsgType[cancelResultMsg](t, msg)
	require.NoError(t, result.err, "Expected no error, got %v", result.err)
	assert.EqualValues(t, 42, result.jobID, "Expected jobID=42, got %d", result.jobID)
	assert.Equal(t, storage.JobStatusRunning, result.oldState, "Expected oldState=running, got %s", result.oldState)

	assert.True(t, result.oldFinishedAt != nil && result.oldFinishedAt.Equal(oldFinishedAt), "Expected oldFinishedAt to be preserved")
}

func TestTUICancelJobNotFound(t *testing.T) {
	t.Parallel()
	_, m := mockServerModel(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(map[string]string{"error": "not found"})
	})
	cmd := m.cancelJob(99, storage.JobStatusQueued, nil, false)
	msg := cmd()

	result := assertMsgType[cancelResultMsg](t, msg)
	require.Error(t, result.err,
		"expected not-found response to include error")
	assert.Equal(t, storage.JobStatusQueued, result.oldState, "Expected oldState=queued for rollback, got %s", result.oldState)
	assert.Nil(t, result.oldFinishedAt, "Expected oldFinishedAt=nil for queued job, got %v", result.oldFinishedAt)
}

func TestTUICancelRollbackOnError(t *testing.T) {
	t.Parallel()
	originalFinished := time.Now().Add(-2 * time.Minute)
	tests := []struct {
		name        string
		oldStatus   storage.JobStatus
		oldFinished *time.Time
	}{
		{"running without finishedAt", storage.JobStatusRunning, nil},
		{"queued with finishedAt", storage.JobStatusQueued, &originalFinished},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			m := setupTestModel([]storage.ReviewJob{
				makeJob(42, withStatus(tt.oldStatus),
					withStartedAt(time.Now().Add(-5*time.Minute)),
					withFinishedAt(tt.oldFinished)),
			}, func(m *model) {
				m.selectedIdx = 0
				m.selectedJobID = 42
			})
			now := time.Now()
			m.jobs[0].Status = storage.JobStatusCanceled
			m.jobs[0].FinishedAt = &now

			m2, _ := updateModel(t, m, cancelResultMsg{
				jobID:         42,
				oldState:      tt.oldStatus,
				oldFinishedAt: tt.oldFinished,
				err:           fmt.Errorf("server error"),
			})
			assert.Equal(t, tt.oldStatus, m2.jobs[0].Status)
			assert.Equal(t, tt.oldFinished, m2.jobs[0].FinishedAt)
			require.Error(t, m2.err, "expected cancel error on rollback")
		})
	}
}

func TestTUICancelOptimisticUpdate(t *testing.T) {
	t.Parallel()
	startTime := time.Now().Add(-5 * time.Minute)
	m := setupTestModel([]storage.ReviewJob{
		makeJob(42, withStatus(storage.JobStatusRunning), withStartedAt(startTime), withFinishedAt(nil)),
	}, func(m *model) {
		m.selectedIdx = 0
		m.selectedJobID = 42
		m.currentView = viewQueue
	})

	m2, cmd := pressKey(m, 'x')

	assert.Equal(t, storage.JobStatusCanceled, m2.jobs[0].Status, "Expected status 'canceled', got '%s'", m2.jobs[0].Status)

	assert.NotNil(t, m2.jobs[0].FinishedAt, "expected optimistic cancel to set finishedAt")
	assert.NotNil(t, cmd, "expected cancel command to be returned")
}

func TestTUICancelOnlyRunningOrQueued(t *testing.T) {
	t.Parallel()
	testCases := []storage.JobStatus{
		storage.JobStatusDone,
		storage.JobStatusFailed,
		storage.JobStatusCanceled,
	}

	for _, status := range testCases {
		t.Run(string(status), func(t *testing.T) {
			finishedAt := time.Now().Add(-1 * time.Hour)
			m := setupTestModel([]storage.ReviewJob{
				makeJob(1, withStatus(status), withFinishedAt(&finishedAt)),
			}, func(m *model) {
				m.selectedIdx = 0
				m.currentView = viewQueue
			})

			m2, cmd := pressKey(m, 'x')
			assert.Equal(t, status, m2.jobs[0].Status, "Expected status to remain '%s', got '%s'", status, m2.jobs[0].Status)

			assert.True(t, m2.jobs[0].FinishedAt != nil && m2.jobs[0].FinishedAt.Equal(finishedAt), "Expected FinishedAt to remain unchanged")
			assert.Nil(t, cmd, "Expected no command for non-cancellable job, got %v", cmd)
		})
	}
}

func TestTUIRespondTextPreservation(t *testing.T) {
	t.Parallel()
	m := setupTestModel([]storage.ReviewJob{
		makeJob(1, withRef("abc1234")),
		makeJob(2, withRef("def5678")),
	}, func(m *model) {
		m.selectedIdx = 0
		m.selectedJobID = 1
		m.width = 80
		m.height = 24
	})

	m, _ = pressKey(m, 'c')

	require.Equal(t, viewKindComment, m.currentView, "Expected viewKindComment, got %v", m.currentView)
	require.Equal(t, int64(1), m.commentJobID, "Expected commentJobID=1, got %d", m.commentJobID)

	m.commentText = "My draft response"

	m.currentView = m.commentFromView
	errMsg := commentResultMsg{jobID: 1, err: fmt.Errorf("network error")}
	m, _ = updateModel(t, m, errMsg)
	assert.Equal(t, "My draft response", m.commentText, "Expected text preserved after error, got %q", m.commentText)
	assert.Equal(t, int64(1), m.commentJobID, "Expected commentJobID preserved after error, got %d", m.commentJobID)

	m.currentView = viewQueue
	m.selectedIdx = 0
	m, _ = pressKey(m, 'c')
	assert.Equal(t, "My draft response", m.commentText, "Expected text preserved on retry for same job, got %q", m.commentText)

	m.currentView = viewQueue
	m.selectedIdx = 1
	m.selectedJobID = 2
	m, _ = pressKey(m, 'c')

	assert.Empty(t, m.commentText, "Expected text cleared for different job")
	assert.Equal(t, int64(2), m.commentJobID, "Expected commentJobID=2, got %d", m.commentJobID)
}

func TestTUIRespondSuccessClearsOnlyMatchingJob(t *testing.T) {
	t.Parallel()
	m := setupTestModel([]storage.ReviewJob{
		makeJob(1, withRef("abc1234")),
		makeJob(2, withRef("def5678")),
	}, func(m *model) {
		m.commentJobID = 2
		m.commentText = "New draft for job 2"
	})

	successMsg := commentResultMsg{jobID: 1, comment: "New draft for job 2"}
	m, _ = updateModel(t, m, successMsg)
	assert.Equal(t, "New draft for job 2", m.commentText, "Expected draft preserved for different job, got %q", m.commentText)
	assert.Equal(t, int64(2), m.commentJobID, "Expected commentJobID=2 preserved, got %d", m.commentJobID)

	successMsg = commentResultMsg{jobID: 2, comment: "New draft for job 2"}
	m, _ = updateModel(t, m, successMsg)

	assert.Empty(t, m.commentText, "Expected text cleared for matching job")
	assert.Equal(t, int64(0), m.commentJobID, "Expected commentJobID=0 after success, got %d", m.commentJobID)
}

func TestTUIRespondBackspaceMultiByte(t *testing.T) {
	t.Parallel()
	m := newModel(localhostEndpoint, withExternalIODisabled())
	m.currentView = viewKindComment
	m.commentJobID = 1

	m, _ = pressKeys(m, []rune("Hello 世界"))
	assert.Equal(t, "Hello 世界", m.commentText, "Expected commentText='Hello 世界', got %q", m.commentText)

	m, _ = pressSpecial(m, tea.KeyBackspace)
	assert.Equal(t, "Hello 世", m.commentText, "Expected commentText='Hello 世' after backspace, got %q", m.commentText)

	m, _ = pressSpecial(m, tea.KeyBackspace)
	assert.Equal(t, "Hello ", m.commentText, "Expected commentText='Hello ' after second backspace, got %q", m.commentText)
}

func TestTUIRespondViewTruncationMultiByte(t *testing.T) {
	t.Parallel()
	m := newModel(localhostEndpoint, withExternalIODisabled())
	m.currentView = viewKindComment
	m.commentJobID = 1
	m.width = 30
	m.height = 20

	m.commentText = "あいうえおかきくけこさしすせそ"

	output := m.renderRespondView()
	assert.True(t, utf8.ValidString(output), "rendered output should remain valid UTF-8")
	assert.True(t, strings.ContainsRune(output, 'あ'), "rendered output should include original response text")

	lines := strings.Split(stripANSI(output), "\n")
	var expectedWidth int
	for _, line := range lines {
		if strings.HasPrefix(line, "│") && strings.HasSuffix(line, "│") {

			width := runewidth.StringWidth(line)
			if expectedWidth == 0 {
				expectedWidth = width
			}
			assert.Equal(t, expectedWidth, width, "Line visual width %d != expected %d: %q", width, expectedWidth, line)
		}
	}
	assert.NotEqual(t, expectedWidth, 0,
		"expected content area to produce visual width")
}

func TestTUIRespondViewTabExpansion(t *testing.T) {
	t.Parallel()
	m := newModel(localhostEndpoint, withExternalIODisabled())
	m.currentView = viewKindComment
	m.commentJobID = 1
	m.width = 40
	m.height = 20

	m.commentText = "a\tb\tc"

	output := m.renderRespondView()
	plainOutput := stripANSI(output)
	assert.
		NotContains(t, plainOutput, "\t",
			"tabs should be expanded to spaces in rendered output")

	assert.Contains(t, plainOutput, "a    b    c", "Expected tabs expanded to 4 spaces, got: %q", plainOutput)
}

func TestCancelKeyMovesSelectionWithHideClosed(t *testing.T) {
	t.Parallel()
	m := setupTestModel([]storage.ReviewJob{
		makeJob(1, withStatus(storage.JobStatusDone), withClosed(new(false))),
		makeJob(2, withStatus(storage.JobStatusRunning)),
		makeJob(3, withStatus(storage.JobStatusDone), withClosed(new(false))),
	}, func(m *model) {
		m.currentView = viewQueue
		m.hideClosed = true
		m.selectedIdx = 1
		m.selectedJobID = 2
	})

	result, _ := m.handleCancelKey()
	m2 := result.(model)

	require.Equal(t, storage.JobStatusCanceled, m2.jobs[1].Status, "expected canceled, got %s", m2.jobs[1].Status)
	assert.
		NotEqual(t, 1, m2.selectedIdx,
			"selected index should move away from hidden canceled job")
	assert.True(t, m2.isJobVisible(m2.jobs[m2.selectedIdx]),
		"selected job should remain visible after selection move")
}

func TestClosedKeyUpdatesStatsOptimistically(t *testing.T) {
	t.Parallel()
	m := setupTestModel([]storage.ReviewJob{
		makeJob(1, withStatus(storage.JobStatusDone),
			withClosed(new(false))),
		makeJob(2, withStatus(storage.JobStatusDone),
			withClosed(new(false))),
	}, func(m *model) {
		m.currentView = viewQueue
		m.selectedIdx = 0
		m.selectedJobID = 1
		m.jobStats = listing.JobStats{
			Done: 2, Closed: 0, Open: 2,
		}
		m.pendingClosed = make(map[int64]pendingState)
	})

	result, _ := m.handleCloseKey()
	m2 := result.(model)

	assertJobStats(t, m2, 1, 1)
}

func TestClosedKeyUpdatesStatsFromReviewView(t *testing.T) {
	t.Parallel()
	m := setupTestModel([]storage.ReviewJob{
		makeJob(1, withStatus(storage.JobStatusDone),
			withClosed(new(false))),
	}, func(m *model) {
		m.currentView = viewReview
		m.currentReview = &storage.Review{
			ID:     42,
			Closed: false,
			Job: &storage.ReviewJob{
				ID:     1,
				Status: storage.JobStatusDone,
			},
		}
		m.jobStats = listing.JobStats{
			Done: 1, Closed: 0, Open: 1,
		}
		m.pendingClosed = make(map[int64]pendingState)
		m.pendingReviewClosed = make(map[int64]pendingState)
	})

	result, _ := m.handleCloseKey()
	m2 := result.(model)

	assertJobStats(t, m2, 1, 0)
}

func setupTestModel(jobs []storage.ReviewJob, opts ...testModelOption) model {
	return initTestModel(append([]testModelOption{withTestJobs(jobs...)}, opts...)...)
}

func assertSelection(t *testing.T, m model, idx int, jobID int64) {
	t.Helper()
	assert.Equal(t, idx, m.selectedIdx, "Expected selectedIdx=%d, got %d", idx, m.selectedIdx)
	assert.Equal(t, jobID, m.selectedJobID, "Expected selectedJobID=%d, got %d", jobID, m.selectedJobID)
}

func assertView(t *testing.T, m model, view viewKind) {
	t.Helper()
	assert.Equal(t, view, m.currentView, "Expected view=%d, got %d", view, m.currentView)
}

func withStartedAt(t time.Time) func(*storage.ReviewJob) {
	return func(j *storage.ReviewJob) { j.StartedAt = &t }
}

func withFinishedAt(t *time.Time) func(*storage.ReviewJob) {
	return func(j *storage.ReviewJob) { j.FinishedAt = t }
}

func expectJSONPost[Req any, Res any](t *testing.T, path string, expected Req, response Res) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method, "Expected POST, got %s", r.Method)

		if path != "" && r.URL.Path != path {
			assert.Equal(t, path, r.URL.Path, "Expected path %s, got %s", path, r.URL.Path)
		}

		var req Req
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			assert.NoError(t, err, "Failed to decode request body: %v", err)
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		if diff := cmp.Diff(expected, req); diff != "" {
			assert.Empty(t, diff, "Request payload mismatch (-want +got):\n%s", diff)
			http.Error(w, "payload mismatch", http.StatusBadRequest)
			return
		}
		json.NewEncoder(w).Encode(response)
	}
}

func assertMsgType[T any](t *testing.T, msg tea.Msg) T {
	t.Helper()
	result, ok := msg.(T)
	require.True(t, ok, "Expected %T, got %T: %v", new(T), msg, msg)
	return result
}

func assertJobStats(t *testing.T, m model, closed, open int) {
	t.Helper()
	require.Equal(t, m.jobStats.Closed, closed, "expected Closed=%d, got %d", closed, m.jobStats.Closed)
	require.Equal(t, m.jobStats.Open, open, "expected Open=%d, got %d", open, m.jobStats.Open)
}

func TestApplyFixPatchConfirmsOtherFolder(t *testing.T) {
	t.Parallel()
	cases := []string{
		"own folder", "linked worktree", "changed target",
		"temporary worktree", "temporary worktree, changed clone",
	}
	for _, name := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			reviewed, other, third := testutil.InitTestRepo(t), testutil.InitTestRepo(t), testutil.InitTestRepo(t)
			reviewed.WriteFile("base.txt", "fixed\n")
			patch := reviewed.Run("diff") + "\n"
			reviewed.Run("restore", "base.txt")

			branch, target, cwd := "main", reviewed.Root, other.Root
			temporary := strings.HasPrefix(name, "temporary")
			switch {
			case name == "own folder":
				cwd = reviewed.Root
			case name == "linked worktree":
				branch, target, cwd = "feature", filepath.Join(t.TempDir(), "linked"), reviewed.Root
				reviewed.Run("worktree", "add", "-q", "-b", branch, target)
			case temporary:
				branch = "feature"
				reviewed.Run("branch", branch)
				third.Run("branch", branch)
			}

			job := storage.ReviewJob{ID: 2, RepoPath: reviewed.Root, Branch: branch, JobType: storage.JobTypeFix}
			_, m := mockServerModel(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/job/patch":
					fmt.Fprint(w, patch)
				case "/api/jobs":
					assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{"jobs": []storage.ReviewJob{job}}))
				default:
					fmt.Fprint(w, "{}")
				}
			})
			m.cwdWorktreePath = filepath.ToSlash(cwd)
			head := reviewed.Run("rev-parse", branch)
			assertCommitted := func(result applyPatchResultMsg) {
				require.NoError(t, result.err)
				require.True(t, result.success)
				assert.Equal(t, "fixed", reviewed.Run("show", branch+":base.txt"))
			}

			result := assertMsgType[applyPatchResultMsg](t, m.applyFixPatch(2, "")())
			if name == "own folder" {
				assert.Empty(t, result.confirmDir)
				assertCommitted(result)
				return
			}

			require.True(t, sameDir(target, result.confirmDir), "confirm %q", result.confirmDir)
			assert.Equal(t, temporary, result.needWorktree)
			asked, _ := m.handleApplyPatchResultMsg(result)
			confirm := asked.(model)
			require.Equal(t, viewKindWorktreeConfirm, confirm.currentView)
			wantLine := fmt.Sprintf("Branch %q is checked out in:", branch)
			if temporary {
				wantLine = fmt.Sprintf("Branch %q is not checked out in any worktree of:", branch)
			}
			assert.Contains(t, confirm.renderWorktreeConfirmView(), wantLine+"\n  "+result.confirmDir)

			canceled, cmd := pressSpecial(confirm, tea.KeyEscape)
			assert.Nil(t, cmd)
			assert.Equal(t, viewTasks, canceled.currentView)
			assert.Equal(t, head, reviewed.Run("rev-parse", branch))

			changed := strings.Contains(name, "changed")
			if changed {
				job.RepoPath = third.Root
			}
			_, cmd = pressSpecial(confirm, tea.KeyEnter)
			result = assertMsgType[applyPatchResultMsg](t, cmd())
			if changed {
				assert.True(t, sameDir(third.Root, result.confirmDir), "confirm %q", result.confirmDir)
				assert.Equal(t, temporary, result.needWorktree)
				assert.Equal(t, head, reviewed.Run("rev-parse", branch))
				assert.Equal(t, "base", third.Run("show", branch+":base.txt"))
				return
			}
			assert.Empty(t, result.confirmDir)
			assertCommitted(result)
		})
	}
}
