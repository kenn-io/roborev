package agent

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestIsSignInError(t *testing.T) {
	for msg, want := range map[string]bool{
		"stderr: Error: Not logged in":                      true,
		"Not logged in · Please run /login":                 true,
		"HTTP 401 Unauthorized":                             true,
		"exit status 41":                                    true,
		"exit status 411":                                   false,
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
	assert.Equal(t, "claude-code isn't signed in. Run `claude login`.", SignInMessage("claude"))
	ClearSignInNeeded("claude-code")
	assert.False(t, SignInNeeded("claude"))
}
