package agent

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strings"

	"go.kenn.io/roborev/internal/proctrack"
	"go.kenn.io/roborev/internal/procutil"
)

// DroidAgent runs code reviews using Factory's Droid CLI
type DroidAgent struct {
	Command   string         // The droid command to run (default: "droid")
	Model     string         // Factory model ID passed with -m (e.g. "custom:My-Model-0")
	Reasoning ReasoningLevel // Reasoning level for the agent
	Agentic   bool           // Whether agentic mode is enabled (allow file edits)
}

// NewDroidAgent creates a new Droid agent with standard reasoning
func NewDroidAgent(command string) *DroidAgent {
	if command == "" {
		command = "droid"
	}
	return &DroidAgent{Command: command, Reasoning: ReasoningStandard}
}

func (a *DroidAgent) clone(opts ...agentCloneOption) *DroidAgent {
	cfg := newAgentCloneConfig(
		a.Command,
		a.Model,
		a.Reasoning,
		a.Agentic,
		"",
		opts...,
	)
	return &DroidAgent{
		Command:   cfg.Command,
		Model:     cfg.Model,
		Reasoning: cfg.Reasoning,
		Agentic:   cfg.Agentic,
	}
}

// WithReasoning returns a copy of the agent with the specified reasoning level
func (a *DroidAgent) WithReasoning(level ReasoningLevel) Agent {
	return a.clone(withClonedReasoning(level))
}

// WithAgentic returns a copy of the agent configured for agentic mode.
func (a *DroidAgent) WithAgentic(agentic bool) Agent {
	return a.clone(withClonedAgentic(agentic))
}

// WithModel returns a copy of the agent configured to use the specified model.
func (a *DroidAgent) WithModel(model string) Agent {
	if model == "" {
		return a
	}
	return a.clone(withClonedModel(model))
}

// WithCommand returns a copy of the agent that runs command.
func (a *DroidAgent) WithCommand(command string) Agent {
	return a.clone(withClonedCommand(command))
}

// droidReasoningEffort maps ReasoningLevel to droid-specific effort values
func (a *DroidAgent) droidReasoningEffort() string {
	switch a.Reasoning {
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

func (a *DroidAgent) Name() string {
	return "droid"
}

func (a *DroidAgent) CommandName() string {
	return a.Command
}

func (a *DroidAgent) CommandLine() string {
	agenticMode := a.Agentic || AllowUnsafeAgents()
	return a.commandLine(agenticMode, false)
}

// PlanningCommandLine returns Droid's representative read-only planning command.
func (a *DroidAgent) PlanningCommandLine() string {
	return a.commandLine(false, true)
}

func (a *DroidAgent) commandLine(agenticMode, planning bool) string {
	args := a.buildArgs(agenticMode, planning)
	return a.Command + " " + strings.Join(args, " ")
}

func (a *DroidAgent) buildArgs(agenticMode, planning bool) []string {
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

	// Set reasoning effort if specified
	if effort := a.droidReasoningEffort(); effort != "" {
		args = append(args, "--reasoning-effort", effort)
	}

	return args
}

func (a *DroidAgent) Review(ctx context.Context, repoPath, commitSHA, prompt string, output io.Writer) (string, error) {
	// Use agentic mode if either per-job setting or global setting enables it
	agenticMode := effectiveAgentic(ctx, a.Agentic)

	args := a.buildArgs(agenticMode, planningReadOnly(ctx))

	cmd := procutil.CommandContext(ctx, a.Command, args...)
	cmd.Dir = repoPath
	cmd.Stdin = strings.NewReader(prompt)
	tracker := configureSubprocess(ctx, cmd)

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	if sw := newSyncWriter(output); sw != nil {
		cmd.Stderr = io.MultiWriter(&stderr, sw)
	} else {
		cmd.Stderr = &stderr
	}

	if err := proctrack.Run(ctx, cmd); err != nil {
		if ctxErr := contextProcessError(ctx, tracker, err, nil); ctxErr != nil {
			return "", ctxErr
		}
		return "", fmt.Errorf("droid failed: %w\nstderr: %s", err, stderr.String())
	}

	result := stdout.String()
	if len(result) == 0 {
		return "No review output generated", nil
	}

	return result, nil
}

func init() {
	Register(NewDroidAgent(""))
}
