package main

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/agent"
)

// nonSessionAgent implements agent.Agent but not agent.SessionAgent.
type nonSessionAgent struct{}

func (a *nonSessionAgent) Name() string { return "non-session" }
func (a *nonSessionAgent) Review(ctx context.Context, repoPath, commitSHA, prompt string, output io.Writer) (string, error) {
	return "", nil
}
func (a *nonSessionAgent) WithReasoning(level agent.ReasoningLevel) agent.Agent { return a }
func (a *nonSessionAgent) WithAgentic(agentic bool) agent.Agent                 { return a }
func (a *nonSessionAgent) WithModel(model string) agent.Agent                   { return a }
func (a *nonSessionAgent) CommandLine() string                                  { return "non-session" }

// checkerSessionAgent is a session agent whose resume check fails with err.
type checkerSessionAgent struct {
	nonSessionAgent
	err     error
	checked []string // directories the resume check was asked about
}

func (a *checkerSessionAgent) WithSessionID(id string) agent.Agent { return &sessionBoundAgent{id: id} }

func (a *checkerSessionAgent) CheckSessionResume(id, dir string) error {
	a.checked = append(a.checked, dir)
	return a.err
}

type sessionBoundAgent struct {
	nonSessionAgent
	id string
}

func TestFixSessionTracker_UnresumableSessionWarnsOnceAndRunsFresh(t *testing.T) {
	base := &checkerSessionAgent{err: errors.New("recorded in another directory")}
	logged := &strings.Builder{}
	tr := &fixSessionTracker{enabled: true, base: base, out: logged}
	tr.Capture("0123456789abcdef")

	for range 2 {
		a, resuming, err := tr.NextAgent(t.TempDir())
		require.NoError(t, err)
		assert.Same(t, agent.Agent(base), a)
		assert.False(t, resuming)
	}
	assert.Equal(t, 1, strings.Count(logged.String(), "Warning:"))
	assert.Contains(t, logged.String(), "0123456789ab")
	assert.Contains(t, logged.String(), "recorded in another directory")

	quiet := &strings.Builder{}
	tr = &fixSessionTracker{enabled: true, base: base, quiet: true, out: quiet}
	tr.Capture("0123456789abcdef")
	_, resuming, err := tr.NextAgent(t.TempDir())
	require.NoError(t, err)
	assert.False(t, resuming)
	assert.Empty(t, quiet.String())
}

func TestFixSessionTracker_ChecksResumeInTheRunDirectory(t *testing.T) {
	base := &checkerSessionAgent{}
	tr := &fixSessionTracker{enabled: true, base: base}
	tr.Capture("sess")
	first, second := t.TempDir(), t.TempDir()

	tr.NextAgent(first)
	tr.NextAgent(second)

	assert.Equal(t, []string{first, second}, base.checked)
}

func TestFixSessionTracker_ResumableSessionResumes(t *testing.T) {
	base := &checkerSessionAgent{}
	tr := &fixSessionTracker{enabled: true, base: base, out: io.Discard}
	tr.Capture("sess")

	a, resuming, err := tr.NextAgent(t.TempDir())
	require.NoError(t, err)
	assert.True(t, resuming)
	assert.Equal(t, "sess", a.(*sessionBoundAgent).id)
}

func TestFixSessionTracker_RejectsUnusableExplicitSession(t *testing.T) {
	tests := []struct {
		name string
		base agent.Agent
		want string
	}{
		{"unsupported", &nonSessionAgent{}, "does not support session resume"},
		{"other checkout", &checkerSessionAgent{err: errors.New("recorded in another directory")}, "recorded in another directory"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tr := &fixSessionTracker{enabled: true, base: tt.base, last: "existing-session", initial: true}
			a, resuming, err := tr.NextAgent(t.TempDir())
			require.ErrorIs(t, err, errStartFixSession)
			require.ErrorContains(t, err, tt.want)
			assert.Nil(t, a)
			assert.False(t, resuming)
		})
	}
}

func TestFixSessionTracker_FreshFallbackRequiresAnEstablishedFixSession(t *testing.T) {
	tr := &fixSessionTracker{enabled: true, base: agent.NewTestAgent(), last: "existing-session", initial: true}
	require.ErrorContains(t, tr.CaptureWriter(io.Discard).ResetSessionID(), "did not resume the supplied session")

	tr.Capture("existing-session")
	require.NoError(t, tr.CaptureWriter(io.Discard).ResetSessionID())
}

func TestFixSessionTracker_DisabledAlwaysReturnsBase(t *testing.T) {
	base := agent.NewTestAgent()
	logged := &strings.Builder{}
	tr := &fixSessionTracker{
		enabled: false,
		base:    base,
		out:     logged,
	}

	a, resuming, err := tr.NextAgent(t.TempDir())
	require.NoError(t, err)
	assert.Same(t, agent.Agent(base), a)
	assert.False(t, resuming)

	tr.Capture("test-session-1")
	a, resuming, err = tr.NextAgent(t.TempDir())
	require.NoError(t, err)
	assert.Same(t, agent.Agent(base), a, "disabled tracker ignores Capture")
	assert.False(t, resuming)
	assert.Empty(t, logged.String(), "disabled tracker never logs")
}

func TestFixSessionTracker_EnabledFirstCallReturnsBase(t *testing.T) {
	base := agent.NewTestAgent()
	tr := &fixSessionTracker{enabled: true, base: base, out: io.Discard}

	a, resuming, err := tr.NextAgent(t.TempDir())
	require.NoError(t, err)
	assert.Same(t, agent.Agent(base), a)
	assert.False(t, resuming)
}

func TestFixSessionTracker_AfterCaptureReturnsResumedAgent(t *testing.T) {
	base := agent.NewTestAgent()
	tr := &fixSessionTracker{enabled: true, base: base, out: io.Discard}

	tr.Capture("test-session-1")
	a, resuming, err := tr.NextAgent(t.TempDir())
	require.NoError(t, err)
	require.True(t, resuming)
	resumed, ok := a.(*agent.TestAgent)
	require.True(t, ok)
	assert.Equal(t, "test-session-1", resumed.SessionID)
}

func TestFixSessionTracker_EmptyIDDroppedAndOpaqueIDCaptured(t *testing.T) {
	base := agent.NewTestAgent()
	tr := &fixSessionTracker{enabled: true, base: base, out: io.Discard}

	tr.Capture("")
	a, resuming, err := tr.NextAgent(t.TempDir())
	require.NoError(t, err)
	assert.Same(t, agent.Agent(base), a)
	assert.False(t, resuming)

	tr.Capture("contains spaces")
	a, resuming, err = tr.NextAgent(t.TempDir())
	require.NoError(t, err)
	require.True(t, resuming)
	resumed, ok := a.(*agent.TestAgent)
	require.True(t, ok)
	assert.Equal(t, "contains spaces", resumed.SessionID)
}

func TestFixSessionTracker_ResetClearsLast(t *testing.T) {
	base := agent.NewTestAgent()
	tr := &fixSessionTracker{enabled: true, base: base, out: io.Discard}

	tr.Capture("test-session-1")
	err := tr.ResetAfterError(errors.New("agent failed"))
	require.ErrorContains(t, err, "agent failed")
	require.NotErrorIs(t, err, errStartFixSession, "a failure after the session is established does not abort the run")

	a, resuming, err := tr.NextAgent(t.TempDir())
	require.NoError(t, err)
	assert.Same(t, agent.Agent(base), a)
	assert.False(t, resuming)
}

func TestFixSessionTracker_NonSessionAgentWarnsOnce(t *testing.T) {
	base := &nonSessionAgent{}
	logged := &strings.Builder{}
	tr := &fixSessionTracker{
		enabled: true,
		base:    base,
		out:     logged,
	}

	for range 5 {
		a, resuming, err := tr.NextAgent(t.TempDir())
		require.NoError(t, err)
		assert.Same(t, agent.Agent(base), a)
		assert.False(t, resuming)
	}

	out := logged.String()
	count := strings.Count(out, "does not support session resume")
	assert.Equal(t, 1, count, "warning fires exactly once across many calls")
}

func TestFixSessionTracker_NonSessionAgentWarningRespectsQuiet(t *testing.T) {
	base := &nonSessionAgent{}
	logged := &strings.Builder{}
	tr := &fixSessionTracker{
		enabled: true,
		base:    base,
		quiet:   true,
		out:     logged,
	}

	tr.NextAgent(t.TempDir())
	tr.NextAgent(t.TempDir())
	assert.Empty(t, logged.String(), "no warning when --quiet")
}

func TestShortSessionIDKeepsCharactersWhole(t *testing.T) {
	assert.Equal(t, "abcdefghijk📄", shortSessionID("abcdefghijk📄rest"))
}
