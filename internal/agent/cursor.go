package agent

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"

	"go.kenn.io/roborev/internal/agent/launch"
)

// CursorAgent runs reviews via the Cursor CLI.
type CursorAgent struct {
	Command   string
	Model     string
	Reasoning ReasoningLevel
	Agentic   bool
	// Trust passes --trust in non-agentic (--mode plan) reviews. Opt-in via
	// global [agent.cursor] trust = true; trusting a checkout lets Cursor load
	// its .cursor/ and .claude/ hooks and MCP servers.
	Trust bool
}

// NewCursorAgent creates a new Cursor agent.
func NewCursorAgent(command string) *CursorAgent {
	if command == "" {
		command = "agent"
	}
	return &CursorAgent{
		Command:   command,
		Reasoning: ReasoningStandard,
	}
}

func (a *CursorAgent) Name() string        { return "cursor" }
func (a *CursorAgent) CommandName() string { return a.Command }

func (a *CursorAgent) WithReasoning(level ReasoningLevel) Agent {
	return cloneAgent(a, func(c *CursorAgent) { c.Reasoning = level })
}

func (a *CursorAgent) WithAgentic(agentic bool) Agent {
	return cloneAgent(a, func(c *CursorAgent) { c.Agentic = agentic })
}

func (a *CursorAgent) WithModel(model string) Agent {
	if model == "" {
		return a
	}
	return cloneAgent(a, func(c *CursorAgent) { c.Model = model })
}

func (a *CursorAgent) WithCommand(command string) Agent {
	return cloneAgent(a, func(c *CursorAgent) { c.Command = command })
}

func (a *CursorAgent) WithTrust(trust bool) *CursorAgent {
	return cloneAgent(a, func(c *CursorAgent) { c.Trust = trust })
}

func (a *CursorAgent) CommandLine() string {
	return a.Command + " " + strings.Join(a.buildArgs(a.Agentic || AllowUnsafeAgents()), " ")
}

func (a *CursorAgent) buildArgs(agenticMode bool) []string {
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
		if a.Trust {
			args = append(args, "--trust")
		}
	}

	return args
}

func (a *CursorAgent) Review(ctx context.Context, repoPath, _, prompt string, output io.Writer) (string, error) {
	agenticMode := effectiveAgentic(ctx, a.Agentic)

	args := a.buildArgs(agenticMode)
	env := os.Environ()
	if launch.UntrustedCheckout(ctx) {
		// Cursor keeps workspace trust grants in its data directory, and a
		// grant for a parent directory also trusts the checkout. A trusted
		// workspace runs hooks from .cursor/hooks.json and .claude settings.
		// An empty data directory makes non-agentic print mode refuse the
		// checkout unless the operator explicitly enables [agent.cursor]
		// trust = true (agentic mode passes --force, which implies trust), and
		// avoids reading or mutating the host's persistent trust store.
		// Login is stored elsewhere and still works.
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
