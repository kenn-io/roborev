package agent

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIsSignInError(t *testing.T) {
	for msg, want := range map[string]bool{
		"stderr: Error: Not logged in":                                              true,
		"Not logged in · Please run /login":                                         true,
		"401 Unauthorized: Missing bearer or basic authentication":                  false,
		"Please set an Auth method in your settings.json or specify GEMINI_API_KEY": true,
		"mcp proxy returned HTTP 401 unauthorized for tool":                         false,
		"exit status 41":                                    false,
		"You've hit your weekly limit":                      false,
		"Access denied: web search is not authorized here.": false,
	} {
		assert.Equal(t, want, IsSignInError(msg), msg)
	}
}

func TestIsSignInFailure(t *testing.T) {
	assert.True(t, IsSignInFailure(SignInErrorText("codex", "codex", "Not logged in\nmore")))
	assert.False(t, IsSignInFailure("stderr: Error: Not logged in"))
	assert.False(t, IsSignInFailure("agent: external service isn't signed in.\n\nDetails: permission denied"))
	assert.True(t, IsSignInFailure(SignInErrorText("acp.work: spaced\nagent", "", "Not logged in")))
}

func TestSignInNeededClearsAfterSuccess(t *testing.T) {
	MarkSignInNeeded("claude", "claude")
	t.Cleanup(func() { ClearSignInNeeded("claude-code") })
	assert.True(t, SignInNeeded("claude-code"))
	assert.Equal(t, "claude-code isn't signed in. Run `claude auth login`.", SignInMessage("claude"))
	ClearSignInNeeded("claude-code")
	assert.False(t, SignInNeeded("claude"))
}

func TestSignInFailuresFollowClaudeRoute(t *testing.T) {
	proxy := "model@http://127.0.0.1:1234"
	other := "model@http://127.0.0.1:5678"
	t.Cleanup(func() {
		ClearSignInNeeded("claude-code")
		ClearSignInNeededForModel("claude-code", proxy)
		ClearSignInNeededForModel("claude-code", other)
	})
	MarkSignInNeeded("claude-code", "claude")
	assert.False(t, SignInNeededForModel("claude-code", proxy))
	MarkSignInNeededForModel("claude-code", "claude", proxy)
	assert.True(t, SignInNeededForModel("claude-code", proxy))
	assert.False(t, SignInNeededForModel("claude-code", other))
	ClearSignInNeededForModel("claude-code", proxy)
	assert.True(t, SignInNeeded("claude-code"))
	assert.False(t, SignInNeededForModel("claude-code", proxy))
	MarkSignInNeededForModel("claude-code", "claude", proxy)
	ClearSignInNeeded("claude-code")
	assert.True(t, SignInNeededForModel("claude-code", proxy))
}

func TestSignInMessageFollowsTheExecutable(t *testing.T) {
	for _, tc := range []struct{ name, command, want string }{
		{"codex", "codex", "codex isn't signed in. Run `codex login`."},
		{"gemini", "agy", "gemini isn't signed in. Run `agy login`."},
		{"codex", "codex-nightly", "codex isn't signed in. Sign in to its CLI."},
		{"gemini", "gemini", "gemini isn't signed in. Sign in to its CLI."},
		{"codex", "", "codex isn't signed in. Sign in to its CLI."},
	} {
		assert.Equal(t, tc.want, signInMessage(tc.name, tc.command), tc.name+" "+tc.command)
		assert.Equal(t, tc.want+"\n\nDetails: raw", SignInErrorText(tc.name, tc.command, " raw "))
	}
}

func TestClearSignInNeededKeepsEpochWhenNothingChanged(t *testing.T) {
	before := SignInEpoch()
	ClearSignInNeeded("codex")
	assert.Equal(t, before, SignInEpoch())

	MarkSignInNeeded("codex", "codex")
	assert.NotEqual(t, before, SignInEpoch())
	ClearSignInNeeded("codex")
	assert.False(t, SignInNeeded("codex"))

	t.Cleanup(func() { SetProbedSignOut("codex", "", false) })
	SetProbedSignOut("codex", "codex", true)
	before = SignInEpoch()

	ClearSignInNeeded("codex")

	assert.False(t, SignInNeeded("codex"))
	assert.NotEqual(t, before, SignInEpoch())
}

// The Codex missing-credentials phrase is classified once, by the limit rules.
func TestCodexMissingCredentialsClassifiesAsSignIn(t *testing.T) {
	got := ClassifyLimit("codex", "401 Unauthorized: Missing bearer or basic authentication")
	assert.Equal(t, LimitKindPermanent, got.Kind)
	assert.True(t, got.SignIn)
	assert.False(t, ClassifyLimit("codex", "stream disconnected before completion: access denied").SignIn)
}

func TestProbeSignIn(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture")
	}
	dir := t.TempDir()
	write := func(name, script string) string {
		path := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh\n"+script), 0o755))
		return path
	}
	claude := write("claude", "if [ -n \"$ANTHROPIC_API_KEY$ANTHROPIC_AUTH_TOKEN\" ]; then exit 0; fi\necho 'Not logged in'; exit 1\n")
	t.Setenv("ANTHROPIC_API_KEY", "inherited")
	SetAnthropicAPIKey("")
	t.Cleanup(func() { SetAnthropicAPIKey(""); ClearSignInNeeded("claude-code"); ClearSignInNeeded("gemini") })
	a := NewClaudeAgent(claude)
	ProbeSignIn(t.Context(), a)
	require.True(t, SignInNeeded("claude-code"))
	assert.Contains(t, SignInMessage("claude"), "claude auth login")
	SetAnthropicAPIKey("configured")
	ProbeSignIn(t.Context(), a)
	assert.False(t, SignInNeeded("claude-code"))
	SetAnthropicAPIKey("")
	ProbeSignIn(t.Context(), a)
	require.True(t, SignInNeeded("claude-code"))
	write("claude", "exit 0\n")
	ProbeSignIn(t.Context(), a.WithModel("model@http://127.0.0.1:1"))
	assert.True(t, SignInNeeded("claude-code"))
	agy := write("agy", "echo 'not signed in'; exit 1\n")
	ProbeSignIn(t.Context(), NewGeminiAgent(agy))
	assert.Contains(t, SignInMessage("gemini"), "agy login")
	legacy := write("gemini", "echo 'not signed in'; exit 1\n")
	ProbeSignIn(t.Context(), NewGeminiAgent(legacy))
	assert.False(t, SignInNeeded("gemini"))
	ClearSignInNeeded("claude-code")
	write("claude", "echo unrelated; exit 1\n")
	ProbeSignIn(t.Context(), a)
	assert.False(t, SignInNeeded("claude-code"))
	assert.True(t, SignInUnknownForModel("claude-code", ""))
	assert.False(t, SignInUnknownForModel("claude-code", "model@http://127.0.0.1:1"))
	write("claude", "echo 'Not logged in'; i=0; while [ $i -lt 5000 ]; do printf x; i=$((i+1)); done; exit 1\n")
	ProbeSignIn(t.Context(), a)
	assert.False(t, SignInNeeded("claude-code"))
	ClearSignInNeeded("claude-code")
	fifo := filepath.Join(dir, "started")
	require.NoError(t, exec.CommandContext(t.Context(), "mkfifo", fifo).Run())
	wait := filepath.Join(dir, "wait")
	require.NoError(t, exec.CommandContext(t.Context(), "mkfifo", wait).Run())
	started, err := os.OpenFile(fifo, os.O_RDWR, 0)
	require.NoError(t, err)
	t.Cleanup(func() { _ = started.Close() })
	write("claude", "echo 'Not logged in'; printf x > '"+fifo+"'; read value < '"+wait+"'\n")
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	done := make(chan struct{})
	go func() { defer close(done); ProbeSignIn(ctx, a) }()
	ready := make(chan error, 1)
	go func() {
		var marker [1]byte
		_, err := started.Read(marker[:])
		ready <- err
	}()
	select {
	case err := <-ready:
		require.NoError(t, err)
	case <-done:
		t.Fatal("probe returned before producing output")
	}
	cancel()
	<-done
	assert.False(t, SignInNeeded("claude-code"))
	assert.True(t, SignInUnknownForModel("claude-code", ""))
	write("claude", "exit 0\n")
	ProbeSignIn(t.Context(), a)
	assert.False(t, SignInUnknownForModel("claude-code", ""))
	write("claude", "exit 1\n")
	ProbeSignIn(t.Context(), a)
	assert.False(t, SignInUnknownForModel("claude-code", ""))
}
