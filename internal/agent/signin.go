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

	"go.kenn.io/roborev/internal/agent/launch"
)

// signInMessagePattern matches CLI sign-in failure wording only when it starts
// an error line or error-envelope segment, rather than appearing mid-sentence
// inside echoed project code or test output (for example "cart shown when the
// user is not logged in").
var signInMessagePattern = regexp.MustCompile(
	`^(?:(?:you(?:'re| are)\s+)?not (?:logged|signed) in(?:\b|$)|` +
		`please (?:run /login|log ?in|sign ?in)(?:\b|$)|` +
		`please set an auth method(?:\b|$))`,
)

// signInEnvelopePrefix matches leading error-wrapper prefixes that adapters
// and CLIs prepend to stderr/stream diagnostics before the CLI's own message.
var signInEnvelopePrefix = regexp.MustCompile(
	`^(?:agent|stderr|stream errors|stream|error|fatal|warning|details|` +
		`parse error|(?:[a-z0-9._-]+\s+)?stream reported failure|` +
		`[a-z0-9._-]+\s+failed)\s*:\s*`,
)

// signInLineMarkers are adapter diagnostic markers that can appear mid-line
// (for example after an exit status or inside "(parse error: ...)") and
// introduce the CLI's own error text.
var signInLineMarkers = []string{
	"stderr:",
	"stream errors:",
	"stream:",
	"parse error:",
	"stream reported failure:",
}

// stripPartialOutput removes the "\npartial output: ..." section appended by
// FormatDetailedCLIWaitError so partial review text discussing the user's code
// is never classified as a provider sign-in or quota failure.
//
// Matching is pure ASCII case-folding directly on msg's byte offsets so
// expanding or shrinking Unicode case mappings and invalid UTF-8 bytes cannot
// shift indices or panic.
func stripPartialOutput(msg string) string {
	const marker = "\npartial output:"
	if len(msg) < len(marker) {
		return msg
	}
	for i := 0; i <= len(msg)-len(marker); i++ {
		if msg[i] == '\n' && asciiEqualFold(msg[i:i+len(marker)], marker) {
			return msg[:i]
		}
	}
	return msg
}

func asciiEqualFold(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range len(a) {
		ca, cb := a[i], b[i]
		if ca >= 'A' && ca <= 'Z' {
			ca += 'a' - 'A'
		}
		if cb >= 'A' && cb <= 'Z' {
			cb += 'a' - 'A'
		}
		if ca != cb {
			return false
		}
	}
	return true
}

func isSignInMarkerBoundary(line string, idx int) bool {
	if idx <= 0 {
		return true
	}
	b := line[idx-1]
	isIdent := (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') || b == '_' || b == '-'
	return !isIdent
}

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
	cleaned := strings.ToLower(typographicApostrophes.Replace(stripPartialOutput(msg)))
	for line := range strings.SplitSeq(cleaned, "\n") {
		if matchesSignInLine(line) {
			return true
		}
		for _, marker := range signInLineMarkers {
			offset := 0
			for {
				idx := strings.Index(line[offset:], marker)
				if idx < 0 {
					break
				}
				absIdx := offset + idx
				if isSignInMarkerBoundary(line, absIdx) && matchesSignInLine(line[absIdx+len(marker):]) {
					return true
				}
				offset = absIdx + len(marker)
			}
		}
	}
	return false
}

func matchesSignInLine(s string) bool {
	s = strings.TrimSpace(s)
	for {
		loc := signInEnvelopePrefix.FindStringIndex(s)
		if loc == nil {
			break
		}
		s = strings.TrimSpace(s[loc[1]:])
	}
	return signInMessagePattern.MatchString(s)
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
	if missing {
		probedSignOut.Store(name, command)
	} else {
		probedSignOut.Delete(name)
	}
}

// SignInProbeResult reports the outcome of running an agent CLI's own login
// status check.
type SignInProbeResult int

const (
	SignInProbeUnsupported SignInProbeResult = iota
	SignInProbeSignedIn
	SignInProbeSignedOut
	SignInProbeInconclusive
)

// ProbeSignInStatus runs the agent CLI's own sign-in status command without
// mutating global sign-in state.
func ProbeSignInStatus(ctx context.Context, a Agent) SignInProbeResult {
	if a == nil {
		return SignInProbeUnsupported
	}
	p, ok := a.(interface {
		signInProbe() ([]string, []string, bool)
	})
	if !ok {
		return SignInProbeUnsupported
	}
	args, env, ok := p.signInProbe()
	if !ok {
		return SignInProbeUnsupported
	}
	ctx, cancel := context.WithTimeout(ctx, identityProbeTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, a.(CommandAgent).CommandName(), args...)
	cmd.Env = env
	launch.ConfigureCapabilityProbe(ctx, cmd)
	cmd.WaitDelay = identityProbeWaitDelay
	output := &limitedProbeWriter{limit: identityProbeMaxOutput}
	cmd.Stdout, cmd.Stderr = output, output
	err := cmd.Run()
	if ctx.Err() != nil || output.truncated {
		return SignInProbeInconclusive
	}
	var exitErr *exec.ExitError
	if err == nil {
		return SignInProbeSignedIn
	}
	if errors.As(err, &exitErr) && IsSignInError(string(output.Bytes())) {
		return SignInProbeSignedOut
	}
	return SignInProbeInconclusive
}

// ProbeSignIn checks supported agents without starting a review.
func ProbeSignIn(ctx context.Context, a Agent) {
	switch ProbeSignInStatus(ctx, a) {
	case SignInProbeSignedIn:
		ClearSignInNeeded(a.Name())
	case SignInProbeSignedOut:
		SetProbedSignOut(a.Name(), Executable(a), true)
	}
}
