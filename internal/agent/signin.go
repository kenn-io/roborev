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

// signedOut maps an agent and route to the executable that reported the
// failure, which is "" when it is unknown.
var (
	signedOut     sync.Map
	probedSignOut sync.Map
	probeKnown    sync.Map
	probeUnknown  sync.Map
	probeMu       sync.Mutex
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
	return SignInMessageForModel(name, "")
}

// SignInMessageForModel reports the instruction for the selected route.
func SignInMessageForModel(name, model string) string {
	key := signInKey(name, model)
	command, ok := signedOut.Load(key)
	if !ok && key.baseURL == "" {
		command, _ = probedSignOut.Load(CanonicalName(name))
	}
	c, _ := command.(string)
	return signInMessage(name, c)
}

type signInStateKey struct {
	name, baseURL string
}

func signInKey(name, model string) signInStateKey {
	name = CanonicalName(name)
	_, baseURL, err := parseModel(model)
	if name != "claude-code" || err != nil {
		baseURL = ""
	}
	return signInStateKey{name, baseURL}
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
// executable command. It stays recorded until a run or sign-in probe succeeds.
func MarkSignInNeeded(name, command string) {
	MarkSignInNeededForModel(name, command, "")
}

// MarkSignInNeededForModel records a failed run for its route.
func MarkSignInNeededForModel(name, command, model string) {
	signedOut.Store(signInKey(name, model), command)
	signInEpoch.Add(1)
}

// ClearSignInNeeded forgets a sign-in failure after a successful run.
func ClearSignInNeeded(name string) {
	ClearSignInNeededForModel(name, "")
}

// ClearSignInNeededForModel clears a successful run's route.
func ClearSignInNeededForModel(name, model string) {
	probeMu.Lock()
	defer probeMu.Unlock()
	key := signInKey(name, model)
	_, failed := signedOut.LoadAndDelete(key)
	probed := false
	if key.baseURL == "" {
		_, probed = probedSignOut.LoadAndDelete(key.name)
		probeKnown.Delete(key.name)
		_, unknown := probeUnknown.LoadAndDelete(key.name)
		probed = probed || unknown
	}
	if failed || probed {
		signInEpoch.Add(1)
	}
}

// SignInNeeded reports a failed run or preflight check that needs sign-in.
func SignInNeeded(name string) bool {
	return SignInNeededForModel(name, "")
}

// SignInNeededForModel reports sign-in failures for the selected route.
func SignInNeededForModel(name, model string) bool {
	key := signInKey(name, model)
	_, ok := signedOut.Load(key)
	if ok {
		return true
	}
	if key.baseURL != "" {
		return false
	}
	_, ok = probedSignOut.Load(key.name)
	return ok
}

// PreflightSignInNeeded reports a sign-out detected by the login probe.
func PreflightSignInNeeded() bool {
	found := false
	probedSignOut.Range(func(_, _ any) bool { found = true; return false })
	return found
}

// SetProbedSignOut records a preflight result without changing a failed run.
func SetProbedSignOut(name, command string, missing bool) {
	probeMu.Lock()
	defer probeMu.Unlock()
	name = CanonicalName(name)
	_, wasOut := probedSignOut.Load(name)
	_, wasUnknown := probeUnknown.LoadAndDelete(name)
	probeKnown.Store(name, true)
	if missing {
		probedSignOut.Store(name, command)
	} else {
		probedSignOut.Delete(name)
	}
	if wasOut != missing || wasUnknown {
		signInEpoch.Add(1)
	}
}

// SignInUnknownForModel reports an inconclusive first probe for this route.
func SignInUnknownForModel(name, model string) bool {
	key := signInKey(name, model)
	if key.baseURL != "" || SignInNeededForModel(name, model) {
		return false
	}
	_, unknown := probeUnknown.Load(key.name)
	return unknown
}

func recordUnknownProbe(name string) {
	probeMu.Lock()
	defer probeMu.Unlock()
	name = CanonicalName(name)
	if _, known := probeKnown.Load(name); !known {
		if _, loaded := probeUnknown.LoadOrStore(name, true); !loaded {
			signInEpoch.Add(1)
		}
	}
}

// ProbeSignIn checks supported agents without starting a review.
func ProbeSignIn(ctx context.Context, a Agent) {
	p, ok := a.(interface {
		signInProbe() ([]string, []string, bool)
	})
	if !ok {
		SetProbedSignOut(a.Name(), "", false)
		return
	}
	args, env, ok := p.signInProbe()
	if !ok {
		if claude, ok := a.(*ClaudeAgent); ok && signInKey(a.Name(), claude.Model).baseURL != "" {
			return
		}
		SetProbedSignOut(a.Name(), "", false)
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
		recordUnknownProbe(a.Name())
		return
	}
	var exitErr *exec.ExitError
	if err == nil {
		ClearSignInNeeded(a.Name())
		SetProbedSignOut(a.Name(), "", false)
	} else if errors.As(err, &exitErr) && IsSignInError(string(output.Bytes())) {
		SetProbedSignOut(a.Name(), Executable(a), true)
	} else {
		recordUnknownProbe(a.Name())
	}
}
