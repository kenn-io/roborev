package tui

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/assert"

	"go.kenn.io/roborev/internal/storage"
)

func TestReviewFixPanelOpenFromReview(t *testing.T) {
	t.Parallel()
	job := makeJob(1)
	m := initTestModel(
		withCurrentView(viewReview),
		withReview(&storage.Review{JobID: 1, Job: &job}),
		withTestJobs(job),
		withSelection(0, 1),
		withTasksEnabled(true),
	)

	got, _ := pressKey(m, 'F')

	assertFixPanelOpen(t, got, 1)
	assertView(t, got, viewReview)
}

func TestReviewFixPanelRejectsDirtyReview(t *testing.T) {
	t.Parallel()
	job := makeJob(42)
	job.GitRef = "dirty"
	m := initTestModel(
		withCurrentView(viewReview),
		withReview(&storage.Review{JobID: job.ID, Job: &job}),
		withTasksEnabled(true),
	)

	got, cmd := pressKey(m, 'F')

	assert.Nil(t, cmd)
	assertFixPanelClosed(t, got)
	assertView(t, got, viewReview)
	assert.Contains(t, got.flashMessage, "roborev fix 42 in your checkout")
}

func TestReviewFixPanelTabTogglesReviewFocus(t *testing.T) {
	t.Parallel()
	job := makeJob(1)
	m := initTestModel(
		withCurrentView(viewReview),
		withReview(&storage.Review{JobID: 1, Job: &job}),
		withFixPanel(true, true),
	)

	// Tab shifts focus to review
	got, _ := pressSpecial(m, tea.KeyTab)
	assertFixPanelState(t, got, true, false)

	// Tab again shifts focus back to fix panel
	got2, _ := pressSpecial(got, tea.KeyTab)
	assertFixPanelState(t, got2, true, true)
}

func TestReviewFixPanelTextInput(t *testing.T) {
	t.Parallel()
	job := makeJob(1)
	m := initTestModel(
		withCurrentView(viewReview),
		withReview(&storage.Review{JobID: 1, Job: &job}),
		withFixPanel(true, true),
	)

	for _, ch := range "hello" {
		m, _ = pressKey(m, ch)
	}

	assert.Equal(t, "hello", m.fixPromptText)
}

func TestReviewFixPanelTextNotCapturedWhenUnfocused(t *testing.T) {
	t.Parallel()
	m := initTestModel(
		withCurrentView(viewReview),
		withFixPanel(true, false),
	)

	got, _ := pressKey(m, 'x')
	assert.Empty(t, got.fixPromptText)
}

func TestReviewFixPanelEscWhenFocusedClosesPanel(t *testing.T) {
	t.Parallel()
	job := makeJob(1)
	m := initTestModel(
		withCurrentView(viewReview),
		withReview(&storage.Review{JobID: 1, Job: &job}),
		withFixPanel(true, true),
		withFixPrompt(0, "some text"),
	)

	got, _ := pressSpecial(m, tea.KeyEsc)

	assertFixPanelClosed(t, got)
	assertView(t, got, viewReview)
}

func TestReviewFixPanelEscWhenUnfocusedClosesPanel(t *testing.T) {
	t.Parallel()
	job := makeJob(1)
	m := initTestModel(
		withCurrentView(viewReview),
		withReview(&storage.Review{Job: &job}),
		withFixPanel(true, false),
		withReviewFromView(viewQueue),
	)

	got, _ := pressSpecial(m, tea.KeyEsc)

	assertFixPanelState(t, got, false, false)
	// Should stay in review view (not navigate back to queue)
	assertView(t, got, viewReview)
}

func TestReviewFixPanelPendingConsumedOnLoad(t *testing.T) {
	t.Parallel()
	m := initTestModel(
		withFixPanelPending(true),
		withFixPrompt(5, ""),
		withSelection(0, 5),
	)

	review := &storage.Review{ID: 1, JobID: 5}
	got, _ := updateModel(t, m, reviewMsg{review: review, jobID: 5})

	assert.False(t, got.reviewFixPanelPending)
	assertFixPanelOpen(t, got, 5)
}

func TestReviewFixPanelEnterSubmitsAndNavigatesToTasks(t *testing.T) {
	t.Parallel()
	_, m := mockServerModel(t, func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(storage.ReviewJob{ID: 1})
	})
	m.currentView = viewReview
	m.tasksEnabled = true
	m.reviewFixPanelOpen = true
	m.reviewFixPanelFocused = true
	m.fixPromptJobID = 1
	m.fixPromptText = "fix the lint errors"

	got, _ := pressSpecial(m, tea.KeyEnter)

	assertFixPanelClosed(t, got)
	assertView(t, got, viewTasks)
}

func TestReviewFixPanelBackspaceDeletesRune(t *testing.T) {
	t.Parallel()
	m := initTestModel(
		withCurrentView(viewReview),
		withFixPanel(true, true),
		withFixPrompt(0, "hello"),
	)

	got, _ := pressSpecial(m, tea.KeyBackspace)

	assert.Equal(t, "hell", got.fixPromptText)
}

func TestFixKeyFromQueueFetchesReviewWithPendingFlag(t *testing.T) {
	t.Parallel()
	review := storage.Review{
		ID: 1, JobID: 42,
		Job: &storage.ReviewJob{ID: 42, Status: storage.JobStatusDone},
	}
	_, m := mockServerModel(t, mockReviewHandler(
		review, []storage.Response{},
	))
	job := makeJob(42)
	m.currentView = viewQueue
	m.jobs = []storage.ReviewJob{job}
	m.selectedIdx = 0
	m.selectedJobID = 42
	m.tasksEnabled = true

	got, cmd := pressKey(m, 'F')

	assert.True(t, got.reviewFixPanelPending)
	assert.EqualValues(t, 42, got.selectedJobID)
	assert.NotNil(t, cmd)
}

func TestTasksKeysDisabledShowFlash(t *testing.T) {
	t.Parallel()
	job := makeJob(42)
	views := []struct {
		name string
		opts []testModelOption
		want string
	}{
		{"queue", []testModelOption{withCurrentView(viewQueue)}, "Press o: Tasks workflow on"},
		{
			"review",
			[]testModelOption{
				withCurrentView(viewReview),
				withReview(&storage.Review{JobID: 42, Job: &job}),
			},
			"Go queue, o: Tasks workflow on",
		},
	}
	for _, v := range views {
		for _, key := range []rune{'F', 'T'} {
			t.Run(fmt.Sprintf("%s/%c", v.name, key), func(t *testing.T) {
				t.Parallel()
				opts := append([]testModelOption{
					withTestJobs(job),
					withSelection(0, 42),
				}, v.opts...)
				m := initTestModel(opts...)

				got, cmd := pressKey(m, key)

				assert.Nil(t, cmd)
				assert.False(t, got.reviewFixPanelPending)
				assert.Equal(t, v.want, got.flashMessage)
			})
		}
	}
}

func TestFixPanelClosedOnReviewNav(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		key         rune
		selectedIdx int
	}{
		{"next", 'j', 0},
		{"prev", 'k', 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			jobs := []storage.ReviewJob{makeJob(1), makeJob(2)}
			selected := jobs[tt.selectedIdx]
			m := initTestModel(
				withCurrentView(viewReview),
				withReview(&storage.Review{JobID: selected.ID, Job: &selected}),
				withTestJobs(jobs...),
				withSelection(tt.selectedIdx, selected.ID),
				withFixPanel(true, false),
				withFixPrompt(selected.ID, "some instructions"),
			)

			got, _ := pressKey(m, tt.key)
			assertFixPanelClosed(t, got)
		})
	}
}

func TestFixPanelClosedOnQuitFromReview(t *testing.T) {
	t.Parallel()
	job := makeJob(1)
	m := initTestModel(
		withCurrentView(viewReview),
		withReview(&storage.Review{JobID: 1, Job: &job}),
		withTestJobs(job),
		withSelection(0, 1),
		withFixPanel(true, false),
		withFixPrompt(1, "instructions"),
	)

	got, _ := pressKey(m, 'q')

	assertFixPanelClosed(t, got)
	assert.NotEqual(t, viewReview, got.currentView)
}

func TestFixPanelPendingNotConsumedByWrongReview(t *testing.T) {
	t.Parallel()
	m := initTestModel(
		withFixPanelPending(true),
		withFixPrompt(5, ""),
		withSelection(0, 10),
	)

	// A review for job 10 loads, but pending was for job 5
	got, _ := updateModel(t, m, reviewMsg{
		review: &storage.Review{ID: 2, JobID: 10}, jobID: 10,
	})

	assert.False(t, got.reviewFixPanelOpen)
	// The pending panel is bound to job 5, and the pane has just accepted
	// job 10's review: acceptReview closes a panel (open OR pending) whose
	// job is not the one now displayed, so the pending flag is dropped
	// with it rather than left armed for a job the user is no longer on.
	assert.False(t, got.reviewFixPanelPending)
	assert.Zero(t, got.fixPromptJobID)
}

func TestFixPanelPendingClearedOnStaleFetch(t *testing.T) {
	t.Parallel()
	m := initTestModel(
		withFixPanelPending(true),
		withFixPrompt(5, ""),
		withSelection(0, 10), // User navigated away
	)

	// Stale review for job 5 arrives after user moved to job 10
	got, _ := updateModel(t, m, reviewMsg{
		review: &storage.Review{ID: 1, JobID: 5}, jobID: 5,
	})

	assert.False(t, got.reviewFixPanelPending)
	assertFixPanelClosed(t, got)
}

func TestFixPanelClosedOnPromptKey(t *testing.T) {
	t.Parallel()
	job := makeJob(1)
	m := initTestModel(
		withCurrentView(viewReview),
		withReview(&storage.Review{
			JobID:  1,
			Job:    &job,
			Prompt: "review prompt text",
		}),
		withTestJobs(job),
		withSelection(0, 1),
		withFixPanel(true, false),
		withFixPrompt(1, "fix instructions"),
	)

	// Press 'p' to switch to prompt view
	got, _ := pressKey(m, 'p')

	assertView(t, got, viewKindPrompt)
	assertFixPanelClosed(t, got)
}

func TestFixPanelPendingClearedOnEscFromReview(t *testing.T) {
	t.Parallel()
	job := makeJob(1)
	m := initTestModel(
		withCurrentView(viewReview),
		withReview(&storage.Review{JobID: 1, Job: &job}),
		withTestJobs(job),
		withSelection(0, 1),
		withFixPanelPending(true),
		withFixPrompt(1, ""),
	)

	got, _ := pressSpecial(m, tea.KeyEsc)

	assert.NotEqual(t, viewReview, got.currentView)
	assert.False(t, got.reviewFixPanelPending)
	assert.EqualValues(t, 0, got.fixPromptJobID)
}
