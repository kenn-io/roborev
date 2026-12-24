package tui

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"go.kenn.io/roborev/internal/storage"
)

// cmdHeaderLine returns the rendered "Command:" header line from a full view,
// or "" if none is present. Used to assert on the command header in isolation
// from the rest of the rendered screen.
func cmdHeaderLine(view string) string {
	for ln := range strings.SplitSeq(view, "\n") {
		if strings.Contains(ln, "Command:") {
			return ln
		}
	}
	return ""
}

func TestCommandHeaderLines(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	m := newModel(localhostEndpoint, withExternalIODisabled())
	job := makeJob(1, withAgent("test"))

	m.width = 80
	lines := m.commandHeaderLines(&job, false)
	if assert.Len(lines, 1) {
		assert.NotContains(lines[0], "…")
		assert.Contains(lines[0], "Command: test")
	}
	noCommand := makeJob(1, withAgent("")) // no agent -> no command line
	assert.Empty(m.commandHeaderLines(&noCommand, false))

	m.width = 12 // narrower than "Command: test" (13)
	lines = m.commandHeaderLines(&job, false)
	if assert.Len(lines, 1) {
		assert.Contains(lines[0], "…", "a collapsed command is truncated")
	}

	lines = m.commandHeaderLines(&job, true)
	assert.Greater(len(lines), 1, "expanded command should wrap to multiple lines")
	joined := strings.Join(lines, " ")
	assert.Contains(joined, "Command:")
	assert.Contains(joined, "test")
	for _, ln := range lines {
		assert.NotContains(ln, "…", "wrapped lines must not be truncated")
	}
}

func TestLogVisibleLinesShrinksWhenCommandExpanded(t *testing.T) {
	t.Parallel()
	m := newModel(localhostEndpoint, withExternalIODisabled())
	m.height = 30
	m.width = 12 // forces the command to wrap when expanded
	m.fullLog.jobID = 1
	m.jobs = []storage.ReviewJob{makeJob(1, withAgent("test"))}

	collapsed := m.logVisibleLines()
	m.logCmdExpanded = true
	expanded := m.logVisibleLines()

	assert.Greater(t, collapsed, expanded,
		"expanding a wrapped command must reserve more header lines")
}

func TestLogViewTogglesCommandExpand(t *testing.T) {
	t.Parallel()
	m := newModel(localhostEndpoint, withExternalIODisabled())
	m.currentView = viewLog
	m.fullLog.jobID = 1
	m.logFromView = viewQueue
	m.height = 30
	m.width = 80
	m.jobs = []storage.ReviewJob{makeJob(1, withAgent("test"))}

	assert.False(t, m.logCmdExpanded)

	m2, _ := pressKey(m, 'i')
	assert.True(t, m2.logCmdExpanded, "i should expand the command in the log view")

	m3, _ := pressKey(m2, 'i')
	assert.False(t, m3.logCmdExpanded, "i should collapse the command again")
}

func TestPromptViewTogglesCommandExpand(t *testing.T) {
	t.Parallel()
	m := initTestModel(withCurrentView(viewKindPrompt), withDimensions(80, 30))
	job := makeJob(1, withAgent("test"))
	m.currentReview = &storage.Review{
		ID:     1,
		JobID:  1,
		Agent:  "test",
		Prompt: "hello",
		Job:    &job,
	}

	assert.True(t, m.promptCmdExpanded)

	m2, _ := pressKey(m, 'i')
	assert.False(t, m2.promptCmdExpanded, "i should collapse the command in the prompt view")

	m3, _ := pressKey(m2, 'i')
	assert.True(t, m3.promptCmdExpanded, "i should expand the command again")
}

func TestQueueViewIgnoresCommandExpandKey(t *testing.T) {
	t.Parallel()
	m := initTestModel(withCurrentView(viewQueue), withDimensions(80, 30))
	m.jobs = []storage.ReviewJob{makeJob(1, withAgent("test"))}
	m.selectedIdx = 0

	m2, _ := pressKey(m, 'i')
	assert.Equal(t, m.promptCmdExpanded, m2.promptCmdExpanded,
		"i should not toggle prompt command expand outside the prompt view")
	assert.Equal(t, m.logCmdExpanded, m2.logCmdExpanded,
		"i should not toggle log command expand outside the log view")
}

func TestLogViewRendersFullCommandWhenExpanded(t *testing.T) {
	t.Parallel()
	m := newModel(localhostEndpoint, withExternalIODisabled())
	m.currentView = viewLog
	m.fullLog.jobID = 1
	m.logFromView = viewQueue
	m.height = 30
	m.width = 12 // forces truncation when collapsed
	m.jobs = []storage.ReviewJob{makeJob(1, withAgent("test"))}
	m.jobs[0].Model = "mo\u202edel"
	m.fullLog.lines = []logLine{{text: "out"}}

	assert.NotContains(t, m.renderLogView(), "\u202e")
	collapsed := cmdHeaderLine(m.View().Content)
	assert.Contains(t, collapsed, "…", "collapsed command header should be truncated")

	m.logCmdExpanded = true
	expanded := cmdHeaderLine(m.View().Content)
	assert.NotContains(t, expanded, "…", "expanded command header line should not be truncated")
}

func TestCommandExpansionStateIsIndependentByView(t *testing.T) {
	t.Parallel()
	m := initTestModel(withDimensions(12, 30))
	job := makeJob(1, withAgent("test"))
	m.jobs = []storage.ReviewJob{job}
	m.currentReview = &storage.Review{
		ID:     1,
		JobID:  1,
		Agent:  "test",
		Prompt: "hello",
		Job:    &job,
	}

	assert.True(t, m.promptCmdExpanded)
	assert.False(t, m.logCmdExpanded)

	m.currentView = viewKindPrompt
	promptCollapsed, _ := pressKey(m, 'i')
	assert.False(t, promptCollapsed.promptCmdExpanded)
	assert.False(t, promptCollapsed.logCmdExpanded)

	promptCollapsed.currentView = viewLog
	promptCollapsed.fullLog.jobID = 1
	logExpanded, _ := pressKey(promptCollapsed, 'i')
	assert.False(t, logExpanded.promptCmdExpanded)
	assert.True(t, logExpanded.logCmdExpanded)
}

func TestPromptViewLabelsCommandToggle(t *testing.T) {
	t.Parallel()
	m := initTestModel(withCurrentView(viewKindPrompt), withDimensions(160, 30))
	job := makeJob(1, withAgent("test"))
	m.currentReview = &storage.Review{
		ID:     1,
		JobID:  1,
		Agent:  "te\u202est",
		Prompt: "hello",
		Job:    &job,
	}

	view := m.View().Content
	assert.Contains(t, view, "toggle cmd")
	assert.NotContains(t, view, "\u202e")
	assert.NotContains(t, view, "expand cmd")
}
