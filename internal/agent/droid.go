package agent

import (
	"context"
	"fmt"
	"io"
	"strings"

	"go.kenn.io/roborev/internal/agent/launch"
)

var droidDriver = &cliDriver{
	name:           "droid",
	defaultCommand: "droid",
	commandLine: func(a *cliAgent, agentic, planning bool) string {
		return a.Command + " " + strings.Join(droidBuildArgs(a, agentic, planning), " ")
	},
	review: droidReview,
}

// NewDroidAgent creates a new Droid agent with standard reasoning.
func NewDroidAgent(command string) *cliAgent {
	return newCLIAgent(droidDriver, command)
}

func droidReasoningEffort(level ReasoningLevel) string {
	switch level {
	case ReasoningMaximum, ReasoningThorough, ReasoningHigh:
		return "high"
	case ReasoningMedium:
		return "medium"
	case ReasoningFast, ReasoningLow:
		return "low"
	default:
		return "" // use droid default
	}
}

func droidBuildArgs(a *cliAgent, agenticMode, planning bool) []string {
	args := []string{"exec", "--tag", "roborev"}

	// Droid defaults to read-only. Even --auto low permits file edits.
	if !planning {
		if agenticMode {
			args = append(args, "--auto", "medium")
		} else {
			args = append(args, "--auto", "low")
		}
	}

	if a.Model != "" {
		args = append(args, "-m", a.Model)
	}

	if effort := droidReasoningEffort(a.Reasoning); effort != "" {
		args = append(args, "--reasoning-effort", effort)
	}

	return args
}

func droidReview(ctx context.Context, a *cliAgent, repoPath, _, prompt string, output io.Writer) (string, error) {
	agenticMode := effectiveAgentic(ctx, a.Agentic)

	res := launch.RunBufferedCLI(ctx, launch.BufferedCLISpec{
		Command:      a.Command,
		Args:         droidBuildArgs(a, agenticMode, planningReadOnly(ctx)),
		Dir:          repoPath,
		Stdin:        strings.NewReader(prompt),
		Output:       output,
		StreamStderr: true,
	})
	if res.RunErr != nil {
		if output != nil {
			_, _ = io.WriteString(output, res.Stdout)
		}
		if res.CtxErr != nil {
			return "", res.CtxErr
		}
		return "", fmt.Errorf("droid failed: %w\nstderr: %s", res.RunErr, res.Stderr)
	}

	if len(res.Stdout) == 0 {
		return "No review output generated", nil
	}
	return res.Stdout, nil
}

func init() {
	Register(NewDroidAgent(""))
}
