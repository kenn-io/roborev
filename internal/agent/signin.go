package agent

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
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
	signedOut     sync.Map
	probedSignOut sync.Map
	signInEpoch   atomic.Uint64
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
	name = CanonicalName(name)
	switch command {
	case "claude":
		return fmt.Sprintf("%s isn't signed in. Run `claude auth login`.", name)
	case "codex", "agy":
		return fmt.Sprintf("%s isn't signed in. Run `%s login`.", name, command)
	}
	return fmt.Sprintf("%s isn't signed in. Sign in to its CLI.", name)
}

// SignInMessage reports the instruction for a failed run or preflight check.
func SignInMessage(name string) string {
	command, ok := signedOut.Load(CanonicalName(name))
	if !ok {
		command, _ = probedSignOut.Load(CanonicalName(name))
	}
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
	name, _, ok := strings.Cut(summary, " isn't signed in.")
	// An ACP agent name can hold spaces, colons, and newlines.
	if !found || !ok || name == "" {
		return false
	}
	for _, command := range []string{"claude", "codex", "agy", ""} {
		if summary == signInMessage(name, command) {
			return true
		}
	}
	return false
}

// MarkSignInNeeded records that name failed with a sign-in error from the
// executable command. It stays recorded until a run by that agent succeeds.
func MarkSignInNeeded(name, command string) {
	signedOut.Store(CanonicalName(name), command)
	signInEpoch.Add(1)
}

// ClearSignInNeeded forgets sign-in failures after a successful run or probe.
func ClearSignInNeeded(name string) {
	_, failed := signedOut.LoadAndDelete(CanonicalName(name))
	_, probed := probedSignOut.LoadAndDelete(CanonicalName(name))
	if failed || probed {
		signInEpoch.Add(1)
	}
}

// SignInNeeded reports a failed run or preflight check that needs sign-in.
func SignInNeeded(name string) bool {
	_, ok := signedOut.Load(CanonicalName(name))
	if ok {
		return true
	}
	_, ok = probedSignOut.Load(CanonicalName(name))
	return ok
}

// SignInNeededForModel excludes Claude proxy routes from native login state.
func SignInNeededForModel(name, model string) bool {
	if CanonicalName(name) == "claude-code" {
		_, baseURL, err := parseModel(model)
		if err == nil && baseURL != "" {
			return false
		}
	}
	return SignInNeeded(name)
}

// PreflightSignInNeeded reports a sign-out detected by a login probe.
func PreflightSignInNeeded() bool {
	found := false
	probedSignOut.Range(func(_, _ any) bool { found = true; return false })
	return found
}

// SetProbedSignOut records a preflight result without changing a failed run.
func SetProbedSignOut(name, command string, missing bool) {
	name = CanonicalName(name)
	previous, wasOut := probedSignOut.Load(name)
	if missing {
		probedSignOut.Store(name, command)
	} else {
		probedSignOut.Delete(name)
	}
	if wasOut != missing || (missing && previous != command) {
		signInEpoch.Add(1)
	}
}

// ProbeSignIn checks supported agents without starting a review.
func ProbeSignIn(ctx context.Context, a Agent) {
	p, ok := a.(interface {
		signInProbe() ([]string, []string, bool)
	})
	if !ok {
		return
	}
	args, env, ok := p.signInProbe()
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, identityProbeTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, a.(CommandAgent).CommandName(), args...)
	cmd.Env = env
	configureCapabilityProbe(ctx, cmd)
	cmd.WaitDelay = identityProbeWaitDelay
	output := &limitedProbeWriter{limit: identityProbeMaxOutput}
	cmd.Stdout, cmd.Stderr = output, output
	err := cmd.Run()
	if ctx.Err() != nil || output.truncated {
		return
	}
	var exitErr *exec.ExitError
	if err == nil {
		ClearSignInNeeded(a.Name())
	} else if errors.As(err, &exitErr) && IsSignInError(string(output.Bytes())) {
		SetProbedSignOut(a.Name(), Executable(a), true)
	}
}
