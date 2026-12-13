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
		`please set an auth method`,
)

// signedOut maps a canonical agent name to the executable that reported the
// failure, which is "" when it is unknown.
var (
	signedOut   sync.Map
	signInEpoch atomic.Uint64
)

// SignInEpoch counts changes to which agents are signed out, so a cached
// health result can tell that it predates one.
func SignInEpoch() uint64 { return signInEpoch.Load() }

// Executable returns the base name of the command a runs, or "" when a isn't
// a command agent.
func Executable(a Agent) string {
	if ca, ok := a.(CommandAgent); ok {
		return commandBaseName(ca.CommandName())
	}
	return ""
}

// IsSignInError reports whether an agent failure message says the agent CLI
// is not signed in.
func IsSignInError(msg string) bool {
	return signInErrorPattern.MatchString(msg)
}

// signInMessage is the message a person sees when name needs to sign in. It
// names a login command only for an executable whose login is known; any
// other executable gets generic guidance.
func signInMessage(name, command string) string {
	return CanonicalName(name) + signedOutPhrase + signInGuidance(command)
}

const signedOutPhrase = " isn't signed in."

// signInGuidance is the sentence that follows signedOutPhrase for command.
func signInGuidance(command string) string {
	switch command {
	case "claude":
		return " Run `claude auth login`."
	case "codex", "agy":
		return fmt.Sprintf(" Run `%s login`.", command)
	}
	return " Sign in to its CLI."
}

// SignInMessage is the message for an agent whose failure MarkSignInNeeded
// recorded, based on the executable that failed.
func SignInMessage(name string) string {
	command, _ := signedOut.Load(CanonicalName(name))
	c, _ := command.(string)
	return signInMessage(name, c)
}

// SignInErrorText returns the stored job error for a signed-out agent whose
// failed run used command: the sign-in instruction, then the agent's own
// output under Details.
func SignInErrorText(name, command, details string) string {
	return signInMessage(name, command) + "\n\nDetails: " + strings.TrimSpace(details)
}

// IsSignInFailure reports whether a stored job error has the shape
// SignInErrorText writes. It names no agent, since the agent that ran can be a
// stand-in for the job's stored agent.
func IsSignInFailure(stored string) bool {
	summary, _, found := strings.Cut(stored, "\n\nDetails: ")
	name, guidance, signedOut := strings.Cut(summary, signedOutPhrase)
	// An ACP agent name can hold spaces; a wrapped error holds ": ".
	if !found || !signedOut || name == "" ||
		strings.Contains(name, ": ") || strings.Contains(name, "\n") {
		return false
	}
	switch guidance {
	case signInGuidance("claude"), signInGuidance("codex"),
		signInGuidance("agy"), signInGuidance(""):
		return true
	}
	return false
}

// MarkSignInNeeded records that name failed with a sign-in error from the
// executable command. It stays recorded until a run by that agent succeeds.
func MarkSignInNeeded(name, command string) {
	signedOut.Store(CanonicalName(name), command)
	signInEpoch.Add(1)
}

// ClearSignInNeeded forgets a sign-in failure after a successful run.
func ClearSignInNeeded(name string) {
	if _, ok := signedOut.LoadAndDelete(CanonicalName(name)); ok {
		signInEpoch.Add(1)
	}
}

// SignInNeeded reports whether name's last run failed for lack of sign-in.
func SignInNeeded(name string) bool {
	_, ok := signedOut.Load(CanonicalName(name))
	return ok
}
