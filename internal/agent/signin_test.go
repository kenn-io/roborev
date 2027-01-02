package agent

import (
	"os"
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
		"exit status 41":                                                     false,
		"You've hit your weekly limit":                                       false,
		"Access denied: web search is not authorized here.":                  false,
		"cart shown when the user is not logged in":                                                            false,
		"stderr: test_cart.go:42: cart shown when the user is not logged in":                                   false,
		"stderr: expected 'please sign in' banner":                                                             false,
		"agent: claude-code failed\npartial output: Not logged in":                                             false,
		"codex stream reported failure: Not logged in":                                                         true,
		"codex failed: exit status 1 (parse error: codex stream reported failure: Not logged in)":              true,
		"upstream: not logged in":                                                                              false,
		"downstream: please sign in":                                                                           false,
		"stderr: stream: Not logged in":                                                                        true,
		"\u023a\u023a\u023a\u023a\u023a\u023a\u023a\u023a\u023a\u023a\npartial output: Not logged in":          false,
		"\u0130\u0130\u0130\u0130\npartial output: Not logged in":                                              false,
		"codex failed: \xff\xfe\xfd\npartial output: Not logged in":                                            false,
		"codex stream reported failure: Not logged in\npartial output: \u023a\u023a\xff":                       true,
	} {
		assert.Equal(t, want, IsSignInError(msg), msg)
	}
}

func TestStripPartialOutputPreservesUnicodeAndInvalidUTF8(t *testing.T) {
	// U+023A expands from 2 to 3 UTF-8 bytes when lowercased; U+0130 expands
	// from 2 to 3 bytes; invalid bytes must not shift offsets or panic.
	for _, prefix := range []string{
		"prefix \u023a\u023a\u023a\u023a\u023a\u023a\u023a\u023a",
		"prefix \u0130\u0130\u0130\u0130",
		"prefix \xff\xfe\xfd",
	} {
		got := stripPartialOutput(prefix + "\nPartial Output: body")
		assert.Equal(t, prefix, got)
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
	write := func(name, body string) string {
		path := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0o755))
		return path
	}
	t.Cleanup(func() { ClearSignInNeeded("claude-code"); ClearSignInNeeded("gemini"); SetAnthropicAPIKey("") })
	t.Setenv("ANTHROPIC_API_KEY", "inherited")
	SetAnthropicAPIKey("")
	claude := write("claude", `if [ "$*" != "auth status --text" ]; then echo unrelated; exit 2; fi
if [ -n "$ANTHROPIC_API_KEY$ANTHROPIC_AUTH_TOKEN" ]; then exit 0; fi
echo 'Not logged in'; exit 1
`)
	a := NewClaudeAgent(claude)
	ProbeSignIn(t.Context(), a)
	require.True(t, SignInNeeded("claude-code"))
	assert.Contains(t, SignInMessage("claude"), "claude auth login")
	ProbeSignIn(t.Context(), a.WithModel("model@http://127.0.0.1:1"))
	assert.True(t, SignInNeeded("claude-code"))
	SetAnthropicAPIKey("configured")
	MarkSignInNeeded("claude-code", "claude")
	ProbeSignIn(t.Context(), a)
	assert.False(t, SignInNeeded("claude-code"))
	agy := write("agy", `if [ "$*" != "login --status" ]; then echo unrelated; exit 2; fi
echo 'not signed in'; exit 1
`)
	ProbeSignIn(t.Context(), NewGeminiAgent(agy))
	assert.Contains(t, SignInMessage("gemini"), "agy login")
	write("agy", `if [ "$*" != "login --status" ]; then echo unrelated; exit 2; fi
exit 0
`)
	ProbeSignIn(t.Context(), NewGeminiAgent(agy))
	assert.False(t, SignInNeeded("gemini"))
	write("agy", `if [ "$*" != "login --status" ]; then echo unrelated; exit 2; fi
 echo unrelated; exit 1
`)
	ProbeSignIn(t.Context(), NewGeminiAgent(agy))
	assert.False(t, SignInNeeded("gemini"))

	t.Cleanup(func() { ClearSignInNeeded("codex") })
	t.Setenv("OPENAI_API_KEY", "")
	codex := write("codex", `if [ "$*" != "login status" ]; then echo unrelated; exit 2; fi
echo 'Not logged in'; exit 1
`)
	ProbeSignIn(t.Context(), NewCodexAgent(codex))
	require.True(t, SignInNeeded("codex"))
	assert.Contains(t, SignInMessage("codex"), "codex login")

	write("codex", `if [ "$*" != "login status" ]; then echo unrelated; exit 2; fi
echo 'Logged in using ChatGPT'; exit 0
`)
	ProbeSignIn(t.Context(), NewCodexAgent(codex))
	assert.False(t, SignInNeeded("codex"))

	// OPENAI_API_KEY disables `codex login status` probing because Codex can
	// authenticate via API key without stored ChatGPT credentials.
	t.Setenv("OPENAI_API_KEY", "sk-test")
	write("codex", `echo 'Not logged in'; exit 1`)
	assert.Equal(t, SignInProbeUnsupported, ProbeSignInStatus(t.Context(), NewCodexAgent(codex)))
}
