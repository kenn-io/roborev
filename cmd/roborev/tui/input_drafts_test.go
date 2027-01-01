package tui

import (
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

func TestEmptyCommentBoxRendersInNarrowTerminal(t *testing.T) {
	t.Parallel()
	m := commentDraftModel()
	m.width = 24
	m, _ = pressKey(m, 'c')
	require.NotPanics(t, func() { m.renderRespondView() })
	assert.Contains(t, m.renderRespondView(), "Type your comment")
}
