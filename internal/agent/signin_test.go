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

func TestProbedSignOutChangesEpoch(t *testing.T) {
	ClearSignInNeeded("claude-code", "")
	t.Cleanup(func() { ClearSignInNeeded("claude-code", "") })
	before := SignInEpoch()
	SetProbedSignOut("claude-code", "claude", true)
	assert.Greater(t, SignInEpoch(), before)
	before = SignInEpoch()
	SetProbedSignOut("claude-code", "claude", true)
	assert.Equal(t, before, SignInEpoch())
	MarkSignInNeeded("claude-code", "claude", "")
	before = SignInEpoch()
	SetProbedSignOut("claude-code", "", false)
	assert.Greater(t, SignInEpoch(), before)
	assert.True(t, SignInNeeded("claude-code"))
	before = SignInEpoch()
	SetProbedSignOut("claude-code", "", false)
	assert.Equal(t, before, SignInEpoch())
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
  if [ -n "$ANTHROPIC_API_KEY$ANTHROPIC_AUTH_TOKEN" ]; then echo 'API key: ANTHROPIC_API_KEY'; exit 0; fi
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
		MarkSignInNeeded("claude", "claude", "")
		count := filepath.Join(t.TempDir(), "proxy-probe")
		require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh\ntouch '"+count+"'\nexit 0\n"), 0o755))
		ProbeSignIn(t.Context(), a.WithModel("model@http://127.0.0.1:1"))
		assert.NoFileExists(t, count)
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
	assert.Equal(t, ProbeInconclusive, ProbeSignIn(t.Context(), a))
	assert.True(t, SignInNeeded("claude-code"))
	ClearSignInNeeded("claude-code", "")
	write("echo 'Not logged in'; head -c 8192 /dev/zero; exit 1\n")
	assert.Equal(t, ProbeInconclusive, ProbeSignIn(t.Context(), a))
	assert.False(t, SignInNeeded("claude-code"))
	started := filepath.Join(t.TempDir(), "started")
	write("echo 'Not logged in'; touch '" + started + "'; exec sleep 30\n")
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	done := make(chan struct{})
	go func() { ProbeSignIn(ctx, a); close(done) }()
	// The external process must print its output before cancellation.
	require.Eventually(t, func() bool { _, err := os.Stat(started); return err == nil }, 5*time.Second, 10*time.Millisecond)
	cancel()
	<-done
	assert.False(t, SignInNeeded("claude-code"))
	setProbedSignOut("claude-code", "claude", path, true)
	assert.True(t, SignInNeeded("claude-code"))
	require.NoError(t, os.Remove(path))
	ProbeSignIn(t.Context(), a)
	assert.True(t, SignInNeeded("claude-code"))
}

func TestProbeSignInOlderClaude(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture")
	}
	path := filepath.Join(t.TempDir(), "claude")
	a := NewClaudeAgent(path)
	t.Cleanup(func() { ClearSignInNeeded("claude-code", "") })
	write := func(script string) { require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh\n"+script), 0o755)) }
	write("echo \"error: unknown option '--text'\" >&2; exit 1\n")
	assert.Equal(t, ProbeUnsupported, ProbeSignIn(t.Context(), a))
	MarkSignInNeeded("claude-code", "claude", "")
	assert.Equal(t, ProbeUnsupported, ProbeSignIn(t.Context(), a))
	assert.True(t, SignInNeeded("claude-code"))
	write("echo \"error: unknown option '--text'\" >&2; exit 2\n")
	assert.Equal(t, ProbeInconclusive, ProbeSignIn(t.Context(), a))
	write("echo \"error: unknown option '--other'\" >&2; exit 1\n")
	assert.Equal(t, ProbeInconclusive, ProbeSignIn(t.Context(), a))
}

func TestProbeSignInExecutableChangesToUnsupportedGemini(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture")
	}
	dir := t.TempDir()
	agy := filepath.Join(dir, "agy")
	path := filepath.Join(dir, "gemini")
	require.NoError(t, os.WriteFile(agy, []byte("#!/bin/sh\necho 'not signed in'; exit 1\n"), 0o755))
	started := filepath.Join(dir, "gemini-started")
	require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh\ntouch '"+started+"'\necho 'Not logged in'; exit 1\n"), 0o755))
	ClearSignInNeeded("gemini", "")
	t.Cleanup(func() { ClearSignInNeeded("gemini", "") })
	ProbeSignIn(t.Context(), NewGeminiAgent(agy))
	require.True(t, SignInNeeded("gemini"))
	ProbeSignIn(t.Context(), NewGeminiAgent(path))
	assert.False(t, SignInNeeded("gemini"))
	MarkSignInNeeded("gemini", "gemini", "")
	ProbeSignIn(t.Context(), NewGeminiAgent(path))
	assert.True(t, SignInNeeded("gemini"))
	assert.NoFileExists(t, started)
}

func TestSuccessfulProbeClearsNativeReviewFailure(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture")
	}
	const proxy = "model@http://127.0.0.1:8080"
	path := filepath.Join(t.TempDir(), "claude")
	require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh\nexit 0\n"), 0o755))
	t.Cleanup(func() { ClearSignInNeeded("claude-code", ""); ClearSignInNeeded("claude-code", proxy) })
	MarkSignInNeeded("claude-code", "claude", "")
	MarkSignInNeeded("claude-code", "claude", proxy)
	SetProbedSignOut("claude-code", "claude", true)
	require.True(t, SignInNeeded("claude-code"))

	ProbeSignIn(t.Context(), NewClaudeAgent(path))

	assert.False(t, SignInNeeded("claude-code"))
	assert.True(t, SignInNeededForModel("claude-code", proxy))
}

func TestProbeSignInOutlastsVersionProbeDeadline(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture")
	}
	prev := identityProbeTimeout
	identityProbeTimeout = 50 * time.Millisecond
	t.Cleanup(func() { identityProbeTimeout = prev; ClearSignInNeeded("claude-code", "") })
	path := filepath.Join(t.TempDir(), "claude")
	require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh\nsleep 0.3; echo 'Not logged in'; exit 1\n"), 0o755))

	ProbeSignIn(t.Context(), NewClaudeAgent(path))

	assert.True(t, SignInNeeded("claude-code"), "a slow CLI start still reports the sign-out")
}

func TestForegroundSignInProbeStopsSlowAgent(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture")
	}
	prev := identityProbeTimeout
	identityProbeTimeout = 50 * time.Millisecond
	t.Cleanup(func() { identityProbeTimeout = prev; ClearSignInNeeded("claude-code", "") })
	path := filepath.Join(t.TempDir(), "claude")
	survived := filepath.Join(t.TempDir(), "survived")
	require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh\nsleep 1\ntouch '"+survived+"'\n"), 0o755))
	ClearSignInNeeded("claude-code", "")

	ProbeSignInForeground(t.Context(), NewClaudeAgent(path))

	assert.NoFileExists(t, survived)
	assert.False(t, SignInNeeded("claude-code"))
}

func TestProxySignInFailureRemainsVisible(t *testing.T) {
	const proxy = "model@http://127.0.0.1:8080"
	const sameProxy = "other@http://127.0.0.1:8080"
	const second = "model@http://127.0.0.1:8081"
	cleanup := func(t *testing.T) {
		t.Helper()
		t.Cleanup(func() {
			ClearSignInNeeded("claude-code", "")
			ClearSignInNeeded("claude-code", proxy)
			ClearSignInNeeded("claude-code", second)
		})
	}
	t.Run("native failure does not affect proxy", func(t *testing.T) {
		cleanup(t)
		SetProbedSignOut("claude-code", "claude", true)
		MarkSignInNeeded("claude-code", "claude", "")
		assert.False(t, SignInNeededForModel("claude-code", proxy))
	})
	t.Run("proxy failures are scoped to endpoint", func(t *testing.T) {
		cleanup(t)
		MarkSignInNeeded("claude-code", "claude", proxy)
		assert.True(t, SignInNeededForModel("claude-code", sameProxy))
		assert.False(t, SignInNeededForModel("claude-code", second))
		ClearSignInNeeded("claude-code", second)
		assert.True(t, SignInNeededForModel("claude-code", proxy))
		MarkSignInNeeded("claude-code", "claude", second)
		ClearSignInNeeded("claude-code", sameProxy)
		assert.False(t, SignInNeededForModel("claude-code", proxy))
		assert.True(t, SignInNeededForModel("claude-code", second))
	})
	t.Run("clearing native and proxy failures is independent", func(t *testing.T) {
		cleanup(t)
		MarkSignInNeeded("claude-code", "claude", "")
		MarkSignInNeeded("claude-code", "claude", proxy)
		ClearSignInNeeded("claude-code", "")
		assert.True(t, SignInNeededForModel("claude-code", proxy))
		assert.False(t, SignInNeeded("claude-code"))
		SetProbedSignOut("claude-code", "claude", true)
		ClearSignInNeeded("claude-code", proxy)
		assert.True(t, SignInNeeded("claude-code"))
		assert.False(t, SignInNeededForModel("claude-code", proxy))
	})
}
