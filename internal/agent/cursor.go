package agent

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"

	"go.kenn.io/roborev/internal/agent/launch"
)

var cursorDriver = &cliDriver{
	name:           "cursor",
	defaultCommand: "agent",
	commandLine: func(a *cliAgent, agentic, _ bool) string {
		return a.Command + " " + strings.Join(cursorBuildArgs(a, agentic), " ")
	},
	review: cursorReview,
}

// NewCursorAgent creates a new Cursor agent.
func NewCursorAgent(command string) *cliAgent {
	return newCLIAgent(cursorDriver, command)
}

func cursorBuildArgs(a *cliAgent, agenticMode bool) []string {
	// -p enables non-interactive print mode (like Claude Code's -p flag)
	args := []string{"-p", "--output-format", "stream-json"}

	// Default to "auto" which lets the agent CLI pick a model based on the task
	model := a.Model
	if model == "" {
		model = "auto"
	}
	args = append(args, "--model", model)

	if agenticMode {
		args = append(args, "--force")
	} else {
		args = append(args, "--mode", "plan")
	}

	return args
}

func cursorReview(ctx context.Context, a *cliAgent, repoPath, _, prompt string, output io.Writer) (string, error) {
	agenticMode := effectiveAgentic(ctx, a.Agentic)

	args := cursorBuildArgs(a, agenticMode)
	env := launch.BaseEnv(ctx)
	if launch.UntrustedCheckout(ctx) {
		// Cursor keeps workspace trust grants in its data directory, and a
		// grant for a parent directory also trusts the checkout. A trusted
		// workspace runs hooks from .cursor/hooks.json and .claude settings.
		// An empty data directory makes print mode refuse the checkout
		// instead. Login is stored elsewhere and still works.
		dataDir, err := os.MkdirTemp("", "roborev-cursor-data-")
		if err != nil {
			return "", fmt.Errorf("create cursor data dir: %w", err)
		}
		defer os.RemoveAll(dataDir)
		env = append(launch.FilterEnv(env, "CURSOR_DATA_DIR"), "CURSOR_DATA_DIR="+dataDir)
	}

	runResult, runErr := launch.RunStreamingCLI(ctx, launch.StreamingCLISpec{
		Name:    "cursor agent",
		Command: a.Command,
		Args:    args,
		Dir:     repoPath,
		Env:     env,
		Stdin:   strings.NewReader(prompt),
		Output:  output,
		Parse: func(r io.Reader, sw *launch.SyncWriter) (string, error) {
			if sw == nil {
				return parseStreamJSON(r, nil)
			}
			return parseStreamJSON(r, sw)
		},
	})
	if runErr != nil {
		return "", runErr
	}
	if runResult.WaitErr != nil {
		return "", launch.FormatStreamingCLIWaitError("cursor agent", runResult, runResult.Stderr)
	}
	if runResult.ParseErr != nil {
		return "", runResult.ParseErr
	}
	if runResult.Result == "" {
		return "No review output generated", nil
	}
	return runResult.Result, nil
}

func init() {
	Register(NewCursorAgent(""))
}
