package agent

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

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
	MarkSignInNeeded("claude", "claude", "")
	t.Cleanup(func() { ClearSignInNeeded("claude-code", "") })
	assert.True(t, SignInNeeded("claude-code"))
	assert.Equal(t, "claude-code isn't signed in. Run `claude auth login`.", SignInMessage("claude"))
	ClearSignInNeeded("claude-code", "")
	assert.False(t, SignInNeeded("claude"))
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
	ClearSignInNeeded("codex", "")
	assert.Equal(t, before, SignInEpoch())

	MarkSignInNeeded("codex", "codex", "")
	assert.NotEqual(t, before, SignInEpoch())
	ClearSignInNeeded("codex", "")
	assert.False(t, SignInNeeded("codex"))

	t.Cleanup(func() { SetProbedSignOut("codex", "", false) })
	SetProbedSignOut("codex", "codex", true)
	before = SignInEpoch()

	ClearSignInNeeded("codex", "")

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

	t.Run("claude", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "claude")
		script := `#!/bin/sh
if [ "$1 $2 $3" = "auth status --text" ]; then
  if [ -n "$ANTHROPIC_API_KEY$ANTHROPIC_AUTH_TOKEN" ]; then echo 'Not logged in'; exit 0; fi
  echo 'Not logged in. Run claude auth login to authenticate.'; exit 1
fi
echo unrelated; exit 1
`
		require.NoError(t, os.WriteFile(path, []byte(script), 0o755))
		t.Setenv("ANTHROPIC_API_KEY", "inherited")
		SetAnthropicAPIKey("")
		t.Cleanup(func() { SetAnthropicAPIKey(""); ClearSignInNeeded("claude-code", "") })
		a := NewClaudeAgent(path)
		ProbeSignIn(t.Context(), a)
		assert.True(t, SignInNeeded("claude-code"))
		assert.Contains(t, SignInMessage("claude"), "claude auth login")
		SetAnthropicAPIKey("key")
		ProbeSignIn(t.Context(), a)
		assert.False(t, SignInNeeded("claude-code"))
		SetAnthropicAPIKey("")
		ProbeSignIn(t.Context(), a)
		require.True(t, SignInNeeded("claude-code"))
		ProbeSignIn(t.Context(), a.WithModel("model@http://127.0.0.1:1"))
		assert.True(t, SignInNeeded("claude-code"))
		MarkSignInNeeded("claude", "claude", "")
		ProbeSignIn(t.Context(), a.WithModel("model@http://127.0.0.1:1"))
		assert.True(t, SignInNeeded("claude-code"))
	})

	t.Run("agy", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "agy")
		require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh\nif [ \"$1 $2\" = \"login --status\" ]; then echo \"Error: not signed in; run 'agy login' to sign in\"; exit 1; fi\necho unrelated; exit 1\n"), 0o755))
		t.Cleanup(func() { ClearSignInNeeded("gemini", "") })
		ProbeSignIn(t.Context(), NewGeminiAgent(path))
		assert.True(t, SignInNeeded("gemini"))
		assert.Contains(t, SignInMessage("gemini"), "agy login")
	})

	t.Run("unsupported gemini", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "gemini")
		require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh\necho 'Not logged in'; exit 1\n"), 0o755))
		ClearSignInNeeded("gemini", "")
		t.Cleanup(func() { ClearSignInNeeded("gemini", "") })
		ProbeSignIn(t.Context(), NewGeminiAgent(path))
		assert.False(t, SignInNeeded("gemini"))
	})
}

func TestProbeSignInPreservesInconclusiveResult(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture")
	}
	path := filepath.Join(t.TempDir(), "claude")
	a := NewClaudeAgent(path)
	t.Cleanup(func() { ClearSignInNeeded("claude-code", "") })
	write := func(script string) { require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh\n"+script), 0o755)) }
	write("echo 'Not logged in'; exit 1\n")
	ProbeSignIn(t.Context(), a)
	require.True(t, SignInNeeded("claude-code"))

	write("echo unrelated; exit 1\n")
	ProbeSignIn(t.Context(), a)
	assert.True(t, SignInNeeded("claude-code"))
	write("echo 'Not logged in'; head -c 8192 /dev/zero; exit 1\n")
	ProbeSignIn(t.Context(), a)
	assert.True(t, SignInNeeded("claude-code"))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	ProbeSignIn(ctx, a)
	assert.True(t, SignInNeeded("claude-code"))
	require.NoError(t, os.Remove(path))
	ProbeSignIn(t.Context(), a)
	assert.True(t, SignInNeeded("claude-code"))
}

func TestProxySignInFailureRemainsVisible(t *testing.T) {
	const proxy = "model@http://127.0.0.1:8080"
	t.Cleanup(func() { ClearSignInNeeded("claude-code", ""); ClearSignInNeeded("claude-code", proxy) })
	SetProbedSignOut("claude-code", "claude", true)
	MarkSignInNeeded("claude-code", "claude", "")
	assert.False(t, SignInNeededForModel("claude-code", proxy))
	MarkSignInNeeded("claude-code", "claude", proxy)
	assert.True(t, SignInNeededForModel("claude-code", proxy))
	ClearSignInNeeded("claude-code", "")
	assert.True(t, SignInNeededForModel("claude-code", proxy))
	assert.False(t, SignInNeeded("claude-code"))
	ClearSignInNeeded("claude-code", proxy)
	assert.False(t, SignInNeededForModel("claude-code", proxy))
	SetProbedSignOut("claude-code", "claude", true)
	ClearSignInNeeded("claude-code", proxy)
	assert.True(t, SignInNeeded("claude-code"))
	assert.False(t, SignInNeededForModel("claude-code", proxy))
}

func TestProxySignInStateIsSeparateByBaseURL(t *testing.T) {
	const first = "model@http://127.0.0.1:8080"
	const sameProxy = "other@http://127.0.0.1:8080"
	const second = "model@http://127.0.0.1:8081"
	t.Cleanup(func() { ClearSignInNeeded("claude-code", first); ClearSignInNeeded("claude-code", second) })

	MarkSignInNeeded("claude-code", "claude", first)
	assert.True(t, SignInNeededForModel("claude-code", sameProxy))
	assert.False(t, SignInNeededForModel("claude-code", second))
	ClearSignInNeeded("claude-code", second)
	assert.True(t, SignInNeededForModel("claude-code", first))

	MarkSignInNeeded("claude-code", "claude", second)
	ClearSignInNeeded("claude-code", sameProxy)
	assert.False(t, SignInNeededForModel("claude-code", first))
	assert.True(t, SignInNeededForModel("claude-code", second))
}

func TestProbeSignInFirstInconclusiveResultIsUnknown(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture")
	}
	path := filepath.Join(t.TempDir(), "claude")
	a := NewClaudeAgent(path)
	reset := func() {
		ClearSignInNeeded("claude-code", "")
		probedKnown.Delete("claude-code")
		probedUnknown.Delete("claude-code")
		probedSignOut.Delete("claude-code")
	}
	reset()
	t.Cleanup(reset)
	write := func(script string) { require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh\n"+script), 0o755)) }
	// A signed-out command that outlasts the probe's deadline.
	prev := identityProbeTimeout
	identityProbeTimeout = 100 * time.Millisecond
	t.Cleanup(func() { identityProbeTimeout = prev })
	write("sleep 2; echo 'Not logged in'; exit 1\n")
	epoch := SignInEpoch()

	ProbeSignIn(t.Context(), a)
	assert.True(t, SignInUnknownForModel("claude-code", ""))
	assert.False(t, SignInNeeded("claude-code"))
	assert.NotEqual(t, epoch, SignInEpoch(), "a cached health result must see the change")
	assert.Equal(t, "claude-code's sign-in couldn't be checked.", SignInProblemForModel("claude-code", ""))
	assert.True(t, IsSignInUnknownMessage(SignInProblemForModel("claude-code", "")))
	assert.False(t, SignInUnknownForModel("claude-code", "model@http://127.0.0.1:1"), "a proxy route has its own sign-in")

	// Another try can settle it either way.
	write("echo 'Not logged in'; exit 1\n")
	ProbeSignIn(t.Context(), a)
	assert.False(t, SignInUnknownForModel("claude-code", ""))
	assert.True(t, SignInNeeded("claude-code"))
	assert.Contains(t, SignInProblemForModel("claude-code", ""), "claude auth login")

	reset()
	write("sleep 2; exit 0\n")
	ProbeSignIn(t.Context(), a)
	require.True(t, SignInUnknownForModel("claude-code", ""))
	write("exit 0\n")
	ProbeSignIn(t.Context(), a)
	assert.False(t, SignInUnknownForModel("claude-code", ""))
	assert.Empty(t, SignInProblemForModel("claude-code", ""))

	// Once signed in is known, a later inconclusive probe keeps it.
	write("sleep 2; exit 1\n")
	ProbeSignIn(t.Context(), a)
	assert.False(t, SignInUnknownForModel("claude-code", ""))
	assert.Empty(t, SignInProblemForModel("claude-code", ""))
}

func TestSuccessfulRunSettlesUnknownSignIn(t *testing.T) {
	t.Cleanup(func() {
		ClearSignInNeeded("claude-code", "")
		probedKnown.Delete("claude-code")
		probedUnknown.Delete("claude-code")
	})
	SetProbedSignInUnknown("claude-code", true)
	require.True(t, SignInUnknownForModel("claude-code", ""))
	ClearSignInNeeded("claude-code", "")
	assert.False(t, SignInUnknownForModel("claude-code", ""))
	recordInconclusiveProbe("claude-code")
	assert.False(t, SignInUnknownForModel("claude-code", ""), "the run already settled it")
}
