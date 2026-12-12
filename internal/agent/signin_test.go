package agent

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestIsSignInError(t *testing.T) {
	for msg, want := range map[string]bool{
		"stderr: Error: Not logged in":                                              true,
		"Not logged in · Please run /login":                                         true,
		"401 Unauthorized: Missing bearer or basic authentication":                  true,
		"Please set an Auth method in your settings.json or specify GEMINI_API_KEY": true,
		"mcp proxy returned HTTP 401 unauthorized for tool":                         false,
		"exit status 41":                                    false,
		"You've hit your weekly limit":                      false,
		"Access denied: web search is not authorized here.": false,
	} {
		assert.Equal(t, want, IsSignInError(msg), msg)
	}
}

func TestSignInNeededClearsAfterSuccess(t *testing.T) {
	MarkSignInNeeded("claude")
	t.Cleanup(func() { ClearSignInNeeded("claude-code") })
	assert.True(t, SignInNeeded("claude-code"))
	assert.Equal(t, "claude-code isn't signed in. Run `claude auth login`.", SignInMessage("claude"))
	ClearSignInNeeded("claude-code")
	assert.False(t, SignInNeeded("claude"))
}

func TestSignInMessageOnlyNamesVerifiedLogins(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	assert.NotContains(t, SignInMessage("gemini"), "gemini login")
}
