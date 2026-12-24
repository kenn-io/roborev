package agent

import (
	"context"
	"encoding/json/jsontext"
	"fmt"
	"io"
	"slices"
	"strings"

	"go.kenn.io/roborev/internal/agent/launch"
)

var kiloDriver = &cliDriver{
	name:           "kilo",
	defaultCommand: "kilo",
	commandLine: func(a *cliAgent, agentic, planning bool) string {
		args := kiloBuildArgs(a, agentic && !planning)
		if planning {
			args = append(args, "--agent", "plan")
		}
		return a.Command + " " + strings.Join(args, " ")
	},
	review: kiloReview,
}

// NewKiloAgent creates a new Kilo agent.
func NewKiloAgent(command string) *sessionCLIAgent {
	return newSessionCLIAgent(kiloDriver, command)
}

func kiloVariant(level ReasoningLevel) string {
	switch level {
	case ReasoningMaximum, ReasoningThorough:
		return "high"
	case ReasoningFast:
		return "minimal"
	case ReasoningLow:
		return "low"
	case ReasoningMedium:
		return "medium"
	case ReasoningHigh:
		return "high"
	case ReasoningXHigh:
		return "xhigh"
	case ReasoningMax:
		return "max"
	default:
		return "" // use kilo default
	}
}

func kiloBuildArgs(a *cliAgent, agenticMode bool) []string {
	args := []string{"run", "--format", "json"}
	if a.SessionID != "" {
		args = append(args, "--session", a.SessionID)
	}
	if a.Model != "" {
		args = append(args, "--model", a.Model)
	}
	if agenticMode {
		args = append(args, "--auto")
	}
	if variant := kiloVariant(a.Reasoning); variant != "" {
		args = append(args, "--variant", variant)
	}
	return args
}

// kiloReview runs kilo with --format json and parses the JSONL stream
// (same envelope as opencode: {"type":"...","part":{"type":"text","text":"..."}}).
func kiloReview(
	ctx context.Context,
	a *cliAgent,
	repoPath, _, prompt string,
	output io.Writer,
) (string, error) {
	args := kiloBuildArgs(a, a.Agentic || AllowUnsafeAgents())
	if planningReadOnly(ctx) {
		args = slices.DeleteFunc(args, func(arg string) bool { return arg == "--auto" })
		args = append(args, "--agent", "plan")
	}
	runResult, runErr := launch.RunStreamingCLI(ctx, launch.StreamingCLISpec{
		Name:          "kilo",
		Command:       a.Command,
		Args:          args,
		Dir:           repoPath,
		Stdin:         strings.NewReader(prompt),
		Output:        output,
		StreamStderr:  true,
		CaptureStdout: true,
		DrainStdout:   true,
		Parse:         parseOpenCodeJSON,
	})
	if runErr != nil {
		return "", runErr
	}

	if runResult.WaitErr != nil {
		errText := stripTerminalControls(runResult.Stderr)
		return "", launch.FormatDetailedCLIWaitError(runResult, launch.DetailedCLIWaitErrorOptions{
			AgentName:      "kilo",
			Stderr:         errText,
			FallbackOutput: stripTerminalControls(runResult.Stdout),
			FallbackLabel:  "output",
			PartialOutput:  runResult.Result,
		})
	}

	if runResult.ParseErr != nil {
		return runResult.Result, runResult.ParseErr
	}

	if runResult.Result == "" {
		// No review text parsed. Surface stderr or non-JSON
		// stdout so the actual error is visible instead of
		// a generic "no output" message.
		errOut := stripTerminalControls(runResult.Stderr)
		if errOut = strings.TrimSpace(errOut); errOut != "" {
			return "", fmt.Errorf("kilo produced no output: %s", errOut)
		}
		if raw := strings.TrimSpace(stripTerminalControls(runResult.Stdout)); raw != "" && hasNonJSONLine(raw) {
			return "", fmt.Errorf("kilo produced no output: %s", raw)
		}
		return "No review output generated", nil
	}
	return runResult.Result, nil
}

// hasNonJSONLine returns true if s contains any non-empty line
// that is not valid JSON. Used to distinguish plain-text error
// output from valid JSONL with no text events.
func hasNonJSONLine(s string) bool {
	for line := range strings.SplitSeq(s, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if !jsontext.Value([]byte(line)).IsValid() {
			return true
		}
	}
	return false
}

func init() {
	Register(NewKiloAgent(""))
}
