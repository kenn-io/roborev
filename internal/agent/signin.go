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

// signedOut maps an agent and route to the executable that reported the failure.
var (
	signedOut     sync.Map
	probedSignOut sync.Map
	// probedKnown holds each agent whose sign-in state some check or run has
	// settled, and probedUnknown each agent whose probes have settled nothing.
	probedKnown   sync.Map
	probedUnknown sync.Map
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
		command, _ = probedSignOut.Load(key.name)
	}
	c, _ := command.(string)
	return signInMessage(name, c)
}

// SignInProblemForModel returns the sentence that keeps the selected route from
// running: that it isn't signed in, or that its sign-in couldn't be checked. It
// returns "" when the route can run.
func SignInProblemForModel(name, model string) string {
	if SignInNeededForModel(name, model) {
		return SignInMessageForModel(name, model)
	}
	if SignInUnknownForModel(name, model) {
		return SignInUnknownMessage(name)
	}
	return ""
}

// SignInUnknownMessage is the message a person sees when no check has settled
// whether name is signed in.
func SignInUnknownMessage(name string) string {
	return fmt.Sprintf("%s's sign-in couldn't be checked.", CanonicalName(name))
}

// IsSignInUnknownMessage reports whether msg has the shape SignInUnknownMessage
// writes.
func IsSignInUnknownMessage(msg string) bool {
	name, ok := strings.CutSuffix(msg, "'s sign-in couldn't be checked.")
	return ok && name != "" && msg == SignInUnknownMessage(name)
}

// SignInUnknownForModel reports whether the first probe of the selected route
// ended without an answer and nothing else has settled its sign-in state.
func SignInUnknownForModel(name, model string) bool {
	key := signInKey(name, model)
	if key.baseURL != "" {
		return false
	}
	_, ok := probedUnknown.Load(key.name)
	return ok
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
	if key.baseURL == "" {
		settleSignIn(key.name)
	}
	signInEpoch.Add(1)
}

// settleSignIn records that a check or run has answered whether name is signed
// in, so a later inconclusive probe keeps what was known.
func settleSignIn(name string) bool {
	probedKnown.Store(name, struct{}{})
	_, wasUnknown := probedUnknown.LoadAndDelete(name)
	return wasUnknown
}

// ClearSignInNeeded forgets a sign-in failure after a successful run.
func ClearSignInNeeded(name string, model string) {
	key := signInKey(name, model)
	_, failed := signedOut.LoadAndDelete(key)
	probed := false
	if key.baseURL == "" {
		_, probed = probedSignOut.LoadAndDelete(key.name)
		probed = settleSignIn(key.name) || probed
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
	key := CanonicalName(name)
	if missing {
		probedSignOut.Store(key, command)
	} else {
		probedSignOut.Delete(key)
	}
	if settleSignIn(key) {
		signInEpoch.Add(1)
	}
}

// SetProbedSignInUnknown records whether the first probe of name ended without
// an answer.
func SetProbedSignInUnknown(name string, unknown bool) {
	key := CanonicalName(name)
	if !unknown {
		if _, was := probedUnknown.LoadAndDelete(key); was {
			signInEpoch.Add(1)
		}
		return
	}
	if _, loaded := probedUnknown.LoadOrStore(key, struct{}{}); !loaded {
		signInEpoch.Add(1)
	}
}

// recordInconclusiveProbe keeps a sign-in state that is already known and
// otherwise marks it unknown.
func recordInconclusiveProbe(name string) {
	key := CanonicalName(name)
	if _, known := probedKnown.Load(key); !known {
		SetProbedSignInUnknown(key, true)
	}
}

// ProbeSignIn checks supported agents without starting a review. It reports
// whether a probe was attempted. A probe that ends without an answer keeps any
// result already known; with none, the agent's sign-in is unknown until a
// later probe, run, or the user's recheck settles it.
func ProbeSignIn(ctx context.Context, a Agent) bool {
	p, ok := a.(interface {
		signInProbe() ([]string, []string, bool)
	})
	if !ok {
		return false
	}
	args, env, ok := p.signInProbe()
	if !ok {
		return false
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
		recordInconclusiveProbe(a.Name())
		return true
	}
	if err == nil {
		SetProbedSignOut(a.Name(), "", false)
		return true
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && IsSignInError(string(output.Bytes())) {
		SetProbedSignOut(a.Name(), Executable(a), true)
		return true
	}
	recordInconclusiveProbe(a.Name())
	return true
}
