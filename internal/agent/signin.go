package agent

import (
	"fmt"
	"regexp"
	"strings"
	"sync"
)

// signInErrorPattern matches the stderr that supported agent CLIs print when
// they run without a signed-in account.
var signInErrorPattern = regexp.MustCompile(
	`(?i)not logged in|not signed in|please (?:run /login|log ?in|sign ?in)|` +
		`\b401\b|unauthorized|exit status 41\b|` +
		`authentication (?:required|failed)|invalid (?:api key|credentials)`,
)

var signedOut sync.Map // canonical agent name -> struct{}

// IsSignInError reports whether an agent failure message says the agent CLI
// is not signed in.
func IsSignInError(msg string) bool {
	return signInErrorPattern.MatchString(msg)
}

// SignInMessage is the message a person sees when name needs to sign in.
func SignInMessage(name string) string {
	name = CanonicalName(name)
	command := name
	if name == "claude-code" {
		command = "claude"
	}
	return fmt.Sprintf("%s isn't signed in. Run `%s login`.", name, command)
}

// SignInErrorText returns the stored job error for a signed-out agent: the
// sign-in instruction, then the agent's own output under Details.
func SignInErrorText(name, details string) string {
	return SignInMessage(name) + "\n\nDetails: " + strings.TrimSpace(details)
}

// MarkSignInNeeded records that name failed with a sign-in error. It stays
// recorded until a review by that agent succeeds.
func MarkSignInNeeded(name string) { signedOut.Store(CanonicalName(name), struct{}{}) }

// ClearSignInNeeded forgets a sign-in failure after a successful review.
func ClearSignInNeeded(name string) { signedOut.Delete(CanonicalName(name)) }

// SignInNeeded reports whether name's last review failed for lack of sign-in.
func SignInNeeded(name string) bool {
	_, ok := signedOut.Load(CanonicalName(name))
	return ok
}
