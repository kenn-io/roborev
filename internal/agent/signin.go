package agent

import (
	"fmt"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
)

// signInErrorPattern matches the output that supported agent CLIs print when
// they run without a signed-in account. It lists only wording those CLIs
// produce, so a stray 401 in echoed tool output doesn't match.
var signInErrorPattern = regexp.MustCompile(
	`(?i)not logged in|not signed in|please (?:run /login|log ?in|sign ?in)|` +
		`please set an auth method|` +
		`missing bearer or basic authentication`,
)

var (
	signedOut   sync.Map // canonical agent name -> struct{}
	signInEpoch atomic.Uint64
)

// SignInEpoch counts changes to which agents are signed out, so a cached
// health result can tell that it predates one.
func SignInEpoch() uint64 { return signInEpoch.Load() }

// IsSignInError reports whether an agent failure message says the agent CLI
// is not signed in.
func IsSignInError(msg string) bool {
	return signInErrorPattern.MatchString(msg)
}

// SignInMessage is the message a person sees when name needs to sign in. It
// names the executable that will run, since Gemini resolves to agy when
// that's installed.
func SignInMessage(name string) string {
	name = CanonicalName(name)
	command := ""
	if a, err := Get(name); err == nil {
		if ca, ok := applyResolvedCommand(a).(CommandAgent); ok {
			command = commandBaseName(ca.CommandName())
		}
	}
	switch command {
	case "claude":
		return fmt.Sprintf("%s isn't signed in. Run `claude auth login`.", name)
	case "codex", "agy":
		return fmt.Sprintf("%s isn't signed in. Run `%s login`.", name, command)
	}
	return fmt.Sprintf("%s isn't signed in. Sign in to its CLI.", name)
}

// SignInErrorText returns the stored job error for a signed-out agent: the
// sign-in instruction, then the agent's own output under Details.
func SignInErrorText(name, details string) string {
	return SignInMessage(name) + "\n\nDetails: " + strings.TrimSpace(details)
}

// MarkSignInNeeded records that name failed with a sign-in error. It stays
// recorded until a review by that agent succeeds.
func MarkSignInNeeded(name string) {
	signedOut.Store(CanonicalName(name), struct{}{})
	signInEpoch.Add(1)
}

// ClearSignInNeeded forgets a sign-in failure after a successful review.
func ClearSignInNeeded(name string) {
	signedOut.Delete(CanonicalName(name))
	signInEpoch.Add(1)
}

// SignInNeeded reports whether name's last review failed for lack of sign-in.
func SignInNeeded(name string) bool {
	_, ok := signedOut.Load(CanonicalName(name))
	return ok
}
