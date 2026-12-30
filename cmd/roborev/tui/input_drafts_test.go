package tui

import (
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
)

func typeText(m model, text string) model {
	for _, r := range text {
		m, _ = pressKey(m, r)
	}
	return m
}

func commentDraftModel() model {
	return setupTestModel([]storage.ReviewJob{
		makeJob(1, withRef("abc1234")),
		makeJob(2, withRef("def5678")),
	}, func(m *model) {
		m.selectedIdx = 0
		m.selectedJobID = 1
		m.width = 80
		m.height = 24
	})
}

func selectDraftJob(m model, idx int) model {
	m.selectedIdx = idx
	m.selectedJobID = m.jobs[idx].ID
	return m
}

func TestCommentEscKeepsDraftPerJob(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)

	m, _ := pressKey(commentDraftModel(), 'c')
	m = typeText(m, "first draft")
	m, cmd := pressSpecial(m, tea.KeyEsc)
	assert.Nil(cmd)
	assert.Equal(viewQueue, m.currentView)

	m, _ = pressKey(selectDraftJob(m, 1), 'c')
	assert.Empty(m.commentText, "another job must not inherit the draft")
	m = typeText(m, "second draft")
	m, _ = pressSpecial(m, tea.KeyEsc)

	m, _ = pressKey(selectDraftJob(m, 0), 'c')
	assert.Equal("first draft", m.commentText)
	m, _ = pressSpecial(m, tea.KeyEsc)
	m, _ = pressKey(selectDraftJob(m, 1), 'c')
	assert.Equal("second draft", m.commentText)
}

func TestCommentEscClosesEmptyBox(t *testing.T) {
	t.Parallel()
	m, _ := pressKey(commentDraftModel(), 'c')
	m, _ = pressSpecial(m, tea.KeyEsc)
	assert.Equal(t, viewQueue, m.currentView)
}

func TestCommentSuccessClearsOnlyPostedText(t *testing.T) {
	t.Parallel()
	posted := commentResultMsg{jobID: 1, comment: "posted"}

	for _, tc := range []struct {
		name, edit, want string
		visitOther       bool
	}{
		{name: "posted text is cleared", want: ""},
		{name: "text added while sending is kept", edit: " plus more", want: "posted plus more"},
		{name: "posted text is cleared after visiting another job", visitOther: true, want: ""},
		{name: "added text is kept after visiting another job", edit: " plus more", visitOther: true, want: "posted plus more"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			m, _ := pressKey(commentDraftModel(), 'c')
			m = typeText(m, "posted")
			m, cmd := pressSpecial(m, tea.KeyEnter)
			require.NotNil(t, cmd)
			if tc.edit != "" {
				m, _ = pressKey(m, 'c')
				m = typeText(m, tc.edit)
				m, _ = pressSpecial(m, tea.KeyEsc)
			}
			if tc.visitOther {
				m, _ = pressKey(selectDraftJob(m, 1), 'c')
				m, _ = pressSpecial(m, tea.KeyEsc)
			}
			m, _ = updateModel(t, m, posted)
			m, _ = pressKey(selectDraftJob(m, 0), 'c')
			assert.Equal(t, tc.want, m.commentText)
		})
	}
}

func fixDraftModel(jobID int64) model {
	job := makeJob(jobID)
	return initTestModel(
		withCurrentView(viewReview),
		withReview(&storage.Review{JobID: jobID, Job: &job}),
		withTasksEnabled(true),
	)
}

func showReview(m model, jobID int64) model {
	job := makeJob(jobID)
	m.currentView = viewReview
	m.currentReview = &storage.Review{JobID: jobID, Job: &job}
	return m
}

func TestFixPanelEscKeepsDraftPerJob(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		keys []rune
	}{
		{name: "focused", keys: []rune{tea.KeyEsc}},
		{name: "unfocused", keys: []rune{tea.KeyTab, tea.KeyEsc}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			m, _ := pressKey(fixDraftModel(1), 'F')
			m = typeText(m, "keep the API")
			for _, key := range tc.keys {
				m, _ = pressSpecial(m, key)
			}
			assertFixPanelClosed(t, m)

			m, _ = pressKey(showReview(m, 2), 'F')
			assertFixPanelOpen(t, m, 2)
			assert.Empty(t, m.fixPromptText, "another job must not inherit the draft")
			m, _ = pressSpecial(m, tea.KeyEsc)

			m, _ = pressKey(showReview(m, 1), 'F')
			assert.Equal(t, "keep the API", m.fixPromptText)
		})
	}
}

func TestFixPanelReopenedWhileOpenKeepsText(t *testing.T) {
	t.Parallel()
	m, _ := pressKey(fixDraftModel(1), 'F')
	m = typeText(m, "keep the API")
	m, _ = pressSpecial(m, tea.KeyTab)
	m, _ = pressKey(m, 'F')
	assert.Equal(t, "keep the API", m.fixPromptText)
}

func TestFixPanelSubmitSendsRestoredTextAndDropsDraft(t *testing.T) {
	t.Parallel()
	var sent struct {
		Prompt string `json:"prompt"`
	}
	_, m := mockServerModel(t, func(w http.ResponseWriter, r *http.Request) {
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&sent))
		w.WriteHeader(http.StatusCreated)
		assert.NoError(t, json.NewEncoder(w).Encode(storage.ReviewJob{ID: 9}))
	})
	m.tasksEnabled = true
	m, _ = pressKey(showReview(m, 1), 'F')
	m = typeText(m, "keep the API")
	m, _ = pressSpecial(m, tea.KeyEsc)
	m, _ = pressKey(m, 'F')
	m, cmd := pressSpecial(m, tea.KeyEnter)
	require.NotNil(t, cmd)
	result := cmd()
	assert.Equal(t, "keep the API", sent.Prompt)

	m, _ = updateModel(t, m, result)
	m, _ = pressKey(showReview(m, 1), 'F')
	assert.Empty(t, m.fixPromptText)
}

func TestCommentSuccessLeavesReopenedBoxUsable(t *testing.T) {
	t.Parallel()
	m, _ := pressKey(commentDraftModel(), 'c')
	m = typeText(m, "posted")
	m, _ = pressSpecial(m, tea.KeyEnter)
	m, _ = pressKey(m, 'c')
	m, _ = updateModel(t, m, commentResultMsg{jobID: 1, comment: "posted"})
	m = typeText(m, "another")
	m, _ = pressSpecial(m, tea.KeyEsc)
	m, _ = pressKey(m, 'c')
	assert.Equal(t, "another", m.commentText)
	assert.Equal(t, int64(1), m.commentJobID)
}

func TestCommentSuccessLeavesNoOlderDraft(t *testing.T) {
	t.Parallel()
	m, _ := pressKey(commentDraftModel(), 'c')
	m = typeText(m, "old")
	m, _ = pressSpecial(m, tea.KeyEsc)
	m, _ = pressKey(selectDraftJob(m, 1), 'c')
	m, _ = pressSpecial(m, tea.KeyEsc)

	m, _ = pressKey(selectDraftJob(m, 0), 'c')
	m = typeText(m, " and new")
	m, _ = pressSpecial(m, tea.KeyEnter)
	m, _ = updateModel(t, m, commentResultMsg{jobID: 1, comment: "old and new"})
	m, _ = pressKey(m, 'c')
	assert.Empty(t, m.commentText)
}

func TestFixPanelRestoresTextWhenSubmitFails(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		// before runs while the request is in flight.
		before func(model) model
		want   string
	}{
		{
			name:   "panel closed",
			before: func(m model) model { return m },
			want:   "keep the API",
		},
		{
			name: "panel reopened empty",
			before: func(m model) model {
				m, _ = pressKey(showReview(m, 1), 'F')
				return m
			},
			want: "keep the API",
		},
		{
			name: "newer text wins in an open panel",
			before: func(m model) model {
				m, _ = pressKey(showReview(m, 1), 'F')
				return typeText(m, "newer")
			},
			want: "newer",
		},
		{
			name: "newer text wins in a closed panel",
			before: func(m model) model {
				m, _ = pressKey(showReview(m, 1), 'F')
				m, _ = pressSpecial(typeText(m, "newer"), tea.KeyEsc)
				return m
			},
			want: "newer",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, m := mockServerModel(t, func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusInternalServerError)
			})
			m.tasksEnabled = true
			m, _ = pressKey(showReview(m, 1), 'F')
			m = typeText(m, "keep the API")
			m, cmd := pressSpecial(m, tea.KeyEnter)
			require.NotNil(t, cmd)
			result := cmd()

			m, _ = updateModel(t, tc.before(m), result)
			m, _ = pressSpecial(showReview(m, 1), tea.KeyEsc)
			m, _ = pressKey(showReview(m, 1), 'F')
			assert.Equal(t, tc.want, m.fixPromptText)
		})
	}
}

func TestFixPanelRestoredTextSurvivesFailedReviewLoad(t *testing.T) {
	t.Parallel()
	m := splitModel(withReview(splitTestReview()), withSelection(1, 2), withTasksEnabled(true))
	m, _ = pressKey(m, 'F')
	require.True(t, m.reviewFixPanelPending)
	m, _ = updateModel(t, m, fixTriggerResultMsg{
		err: errors.New("rejected"), parentJobID: 2, prompt: "keep the API",
	})
	m.dispatchReviewFollow(2)
	for range 2 { // the first failure retries, the second gives up
		m, _ = updateModel(t, m, reviewFollowErrMsg{
			jobID: 2, gen: m.detailFollowGen, fetchSeq: m.reviewFetchSeq,
			err: errors.New("offline"),
		})
	}
	require.False(t, m.reviewFixPanelPending)

	m, _ = pressKey(m, 'F')
	require.True(t, m.reviewFixPanelPending)
	assert.Equal(t, int64(2), m.fixPromptJobID)
	assert.Equal(t, "keep the API", m.fixPromptText)
}

func TestEmptyCommentBoxRendersInNarrowTerminal(t *testing.T) {
	t.Parallel()
	m := commentDraftModel()
	m.width = 24
	m, _ = pressKey(m, 'c')
	require.NotPanics(t, func() { m.renderRespondView() })
	assert.Contains(t, m.renderRespondView(), "Type your comment")
}
