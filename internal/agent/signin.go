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
	"time"
)

// signInErrorPattern matches the output that supported agent CLIs print when
// they run without a signed-in account. It lists only wording those CLIs
// produce, so a stray 401 in echoed tool output doesn't match.
var signInErrorPattern = regexp.MustCompile(
	`(?i)not logged in|not signed in|please (?:run /login|log ?in|sign ?in)|` +
		`please set an auth method`,
)

// signedOut maps an agent and route to the executable that reported the failure.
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
	return SignInMessageForModel(name, "")
}

// SignInMessageForModel reports the instruction for the selected route.
func SignInMessageForModel(name, model string) string {
	key := signInKey(name, model)
	command, ok := signedOut.Load(key)
	if !ok && key.baseURL == "" {
		if result, ok := probedSignOut.Load(key.name); ok {
			command = result.(signInProbeResult).command
		}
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

type signInStateKey struct {
	name    string
	baseURL string
}

func signInKey(name, model string) signInStateKey {
	name = CanonicalName(name)
	_, baseURL, err := parseModel(model)
	if name != "claude-code" || err != nil {
		baseURL = ""
	}
	return signInStateKey{name: name, baseURL: baseURL}
}

// MarkSignInNeeded records a failed run until a run of the same kind succeeds.
func MarkSignInNeeded(name, command string, model string) {
	key := signInKey(name, model)
	signedOut.Store(key, command)
	signInEpoch.Add(1)
}

// ClearSignInNeeded forgets a sign-in failure after a successful run.
func ClearSignInNeeded(name string, model string) {
	key := signInKey(name, model)
	_, failed := signedOut.LoadAndDelete(key)
	probed := false
	if key.baseURL == "" {
		_, probed = probedSignOut.LoadAndDelete(key.name)
	}
	if failed || probed {
		signInEpoch.Add(1)
	}
}

// SignInNeeded reports a failed native run or preflight check.
func SignInNeeded(name string) bool {
	return SignInNeededForModel(name, "")
}

// SignInNeededForModel reports a failure for the selected model's route.
func SignInNeededForModel(name, model string) bool {
	key := signInKey(name, model)
	if _, ok := signedOut.Load(key); ok {
		return true
	}
	if key.baseURL != "" {
		return false
	}
	_, ok := probedSignOut.Load(key.name)
	return ok
}

// PreflightSignInNeeded reports a sign-out detected by a login probe.
func PreflightSignInNeeded() bool {
	found := false
	probedSignOut.Range(func(_, _ any) bool { found = true; return false })
	return found
}

// SetProbedSignOut records a preflight result without changing a failed run.
func SetProbedSignOut(name, command string, missing bool) {
	setProbedSignOut(name, command, command, missing)
}

type signInProbeResult struct {
	command    string
	executable string
}

func setProbedSignOut(name, command, executable string, missing bool) {
	key := CanonicalName(name)
	if swapProbedSignOut(key, signInProbeResult{command, executable}, missing) {
		signInEpoch.Add(1)
	}
}

// swapProbedSignOut stores or removes a probe result and reports whether it changed.
func swapProbedSignOut(key string, result signInProbeResult, missing bool) bool {
	if !missing {
		_, had := probedSignOut.LoadAndDelete(key)
		return had
	}
	prev, had := probedSignOut.Swap(key, result)
	return !had || prev != result
}

// signInProbeTimeout lets background health checks outlast a slow CLI start.
var signInProbeTimeout = 30 * time.Second

// ProbeSignInForeground bounds an interactive check by the version probe deadline.
func ProbeSignInForeground(ctx context.Context, a Agent) ProbeResult {
	ctx, cancel := context.WithTimeout(ctx, identityProbeTimeout)
	defer cancel()
	return ProbeSignIn(ctx, a)
}

type ProbeResult int

const (
	ProbeUnsupported ProbeResult = iota
	ProbeComplete
	ProbeInconclusive
)

// ProbeSignIn checks supported agents without starting a review.
func ProbeSignIn(ctx context.Context, a Agent) ProbeResult {
	if ca, ok := a.(CommandAgent); ok {
		key := CanonicalName(a.Name())
		if result, ok := probedSignOut.Load(key); ok && result.(signInProbeResult).executable != ca.CommandName() {
			if probedSignOut.CompareAndDelete(key, result) {
				signInEpoch.Add(1)
			}
		}
	}
	p, ok := a.(interface {
		signInProbe() ([]string, []string, bool)
	})
	if !ok {
		return ProbeUnsupported
	}
	args, env, ok := p.signInProbe()
	if !ok {
		return ProbeUnsupported
	}
	ctx, cancel := context.WithTimeout(ctx, signInProbeTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, a.(CommandAgent).CommandName(), args...)
	cmd.Env = env
	configureCapabilityProbe(ctx, cmd)
	cmd.WaitDelay = identityProbeWaitDelay
	output := &limitedProbeWriter{limit: identityProbeMaxOutput}
	cmd.Stdout, cmd.Stderr = output, output
	err := cmd.Run()
	if ctx.Err() != nil || output.truncated {
		return ProbeInconclusive
	}
	if err == nil {
		ClearSignInNeeded(a.Name(), "")
		return ProbeComplete
	}
	var exitErr *exec.ExitError
	// Older Claude versions treat "auth status" as a prompt and reject --text.
	if _, ok := a.(*ClaudeAgent); ok && errors.As(err, &exitErr) && exitErr.ExitCode() == 1 && strings.TrimSpace(string(output.Bytes())) == "error: unknown option '--text'" {
		return ProbeUnsupported
	}
	if errors.As(err, &exitErr) && IsSignInError(string(output.Bytes())) {
		setProbedSignOut(a.Name(), Executable(a), a.(CommandAgent).CommandName(), true)
		return ProbeComplete
	}
	return ProbeInconclusive
}
