package agent

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log"
	"strings"

	"go.kenn.io/roborev/internal/agent/launch"
)

var errNoCopilotJSON = errors.New("no valid copilot JSON events parsed from output")

const copilotPlanningTools = "view,glob,grep,skill"

func copilotSupportsAllowAllTools(ctx context.Context, command string) (bool, error) {
	return probeHelpFlag(ctx, command, []string{"--help"}, "--allow-all-tools")
}

func copilotSupportsStreamOff(ctx context.Context, command string) (bool, error) {
	return probeHelpFlag(ctx, command, []string{"--help"}, "--stream")
}

func copilotSupportsJSONOutput(ctx context.Context, command string) (bool, error) {
	return probeHelpFlag(ctx, command, []string{"--help"}, "--output-format")
}

func copilotSupportsDisableBuiltInMCPs(ctx context.Context, command string) (bool, error) {
	return probeHelpFlag(ctx, command, []string{"--help"}, "--disable-builtin-mcps")
}

func copilotSupportsAvailableTools(ctx context.Context, command string) (bool, error) {
	return probeHelpFlag(ctx, command, []string{"--help"}, "--available-tools")
}

// copilotReviewDenyTools lists tools denied in review mode to enforce read-only
// behavior. Deny rules take precedence over --allow-all-tools in copilot's
// permission system.
var copilotReviewDenyTools = []string{
	"write",
	"shell(git push:*)",
	"shell(git commit:*)",
	"shell(git checkout:*)",
	"shell(git reset:*)",
	"shell(git rebase:*)",
	"shell(git merge:*)",
	"shell(git stash:*)",
	"shell(git clean:*)",
	"shell(rm:*)",
}

var copilotDriver = &cliDriver{
	name:           "copilot",
	defaultCommand: "copilot",
	commandLine: func(a *cliAgent, agentic, planning bool) string {
		if planning {
			return a.Command + " " + strings.Join(copilotPlanningArgs(a, true, true, true, true), " ")
		}
		return a.Command + " " + strings.Join(copilotCommandArgs(a, agentic, false, false, false, false), " ")
	},
	review: copilotReview,
}

// NewCopilotAgent creates a new Copilot agent.
func NewCopilotAgent(command string) *cliAgent {
	return newCLIAgent(copilotDriver, command)
}

func copilotPlanningArgs(a *cliAgent, includePermissions, includeStreamOff, includeJSONOutput, includeDisableBuiltInMCPs bool) []string {
	args := copilotCommandArgs(a, false, includePermissions, includeStreamOff, includeJSONOutput, includeDisableBuiltInMCPs)
	return append(args, "--available-tools="+copilotPlanningTools)
}

func copilotReview(ctx context.Context, a *cliAgent, repoPath, _, prompt string, output io.Writer) (string, error) {
	planningMode := planningReadOnly(ctx)
	if planningMode {
		supported, err := copilotSupportsAvailableTools(ctx, a.Command)
		if err != nil {
			return "", fmt.Errorf("check Copilot planning tool restrictions: %w", err)
		}
		if !supported {
			return "", errors.New("copilot planning requires --available-tools support to keep the planner read-only")
		}
	}
	agenticMode := effectiveAgentic(ctx, a.Agentic)

	supportsAllowAllTools, err := copilotSupportsAllowAllTools(ctx, a.Command)
	if err != nil {
		log.Printf("copilot: cannot detect --allow-all-tools support: %v", err)
	}

	supportsStreamOff, err := copilotSupportsStreamOff(ctx, a.Command)
	if err != nil {
		log.Printf("copilot: cannot detect --stream support: %v", err)
	}

	supportsJSONOutput, err := copilotSupportsJSONOutput(ctx, a.Command)
	if err != nil {
		log.Printf("copilot: cannot detect --output-format support: %v", err)
	}

	supportsDisableBuiltInMCPs, err := copilotSupportsDisableBuiltInMCPs(ctx, a.Command)
	if err != nil {
		log.Printf("copilot: cannot detect --disable-builtin-mcps support: %v", err)
	}

	var args []string
	if planningMode {
		args = copilotPlanningArgs(a, supportsAllowAllTools, supportsStreamOff, supportsJSONOutput, supportsDisableBuiltInMCPs)
	} else {
		args = copilotCommandArgs(
			a,
			agenticMode,
			supportsAllowAllTools,
			supportsStreamOff,
			supportsJSONOutput,
			supportsDisableBuiltInMCPs,
		)
	}

	// copilot authenticates with a GitHub token, so it is exempt from the
	// GitHub half of the forge credential strip (see launch/forge_env.go).
	res := launch.RunBufferedCLI(ctx, launch.BufferedCLISpec{
		Command:        a.Command,
		Args:           args,
		Dir:            repoPath,
		Stdin:          strings.NewReader(prompt),
		Output:         output,
		StreamStdout:   !supportsJSONOutput,
		StreamStderr:   true,
		SubprocessOpts: []launch.SubprocessOption{launch.WithGitHubCredentials()},
	})
	result := res.Stdout
	if supportsJSONOutput {
		// Failed and canceled runs can still emit a session and partial response.
		if sessionCapture, ok := output.(*SessionCaptureWriter); ok {
			sessionCapture.capture([]byte(lineTerminated(result)))
		}
	}
	if res.RunErr != nil {
		if supportsJSONOutput {
			writeCopilotReviewOutput(output, result)
		}
		if res.CtxErr != nil {
			return result, res.CtxErr
		}
		return result, fmt.Errorf("copilot failed: %w\nstderr: %s", res.RunErr, res.Stderr)
	}

	if supportsJSONOutput {
		parsed, parseErr := parseCopilotJSON(strings.NewReader(result))
		if parseErr != nil && !errors.Is(parseErr, errNoCopilotJSON) {
			writeCopilotReviewOutput(output, result)
			return result, parseErr
		}
		if parsed != "" {
			writeCopilotReviewOutput(output, parsed)
			return parsed, nil
		}
		if errors.Is(parseErr, errNoCopilotJSON) {
			writeCopilotReviewOutput(output, result)
		}
	}
	if len(result) == 0 {
		return "No review output generated", nil
	}

	return result, nil
}

func lineTerminated(text string) string {
	if text == "" || strings.HasSuffix(text, "\n") {
		return text
	}
	return text + "\n"
}

func writeCopilotReviewOutput(output io.Writer, text string) {
	if text == "" {
		return
	}
	sw := launch.NewSyncWriter(output)
	if sw == nil {
		return
	}
	_, _ = sw.Write([]byte(lineTerminated(text)))
}

func copilotCommandArgs(
	a *cliAgent,
	agenticMode, includePermissions, includeStreamOff, includeJSONOutput, includeDisableBuiltInMCPs bool,
) []string {
	args := []string{}
	if includePermissions {
		args = append(args, "-s", "--allow-all-tools")
	}
	if includeStreamOff {
		args = append(args, "--stream", "off")
	}
	if includeJSONOutput {
		args = append(args, "--output-format", "json")
	}
	if includeDisableBuiltInMCPs && !agenticMode {
		args = append(args, "--disable-builtin-mcps")
	}
	if a.Model != "" {
		args = append(args, "--model", a.Model)
	}
	if includePermissions && !agenticMode {
		for _, tool := range copilotReviewDenyTools {
			args = append(args, "--deny-tool", tool)
		}
	}
	return args
}

type copilotEvent struct {
	Type string `json:"type"`
	Data struct {
		MessageID    string           `json:"messageId,omitempty"`
		Content      string           `json:"content,omitempty"`
		ToolCalls    []jsontext.Value `json:"toolCalls,omitempty"`
		ToolRequests []jsontext.Value `json:"toolRequests,omitempty"`
	} `json:"data,omitempty"`
}

func parseCopilotJSON(r io.Reader) (string, error) {
	var validEventsParsed bool
	assistantMessages := newTrailingReviewText()

	err := scanStreamJSONLines(r, nil, func(line string) error {
		var ev copilotEvent
		if jsonErr := json.Unmarshal([]byte(line), &ev); jsonErr != nil {
			return nil
		}
		if ev.Type == "" {
			return nil
		}
		validEventsParsed = true

		if ev.Type == "assistant.tool_call" ||
			ev.Type == "assistant.tool_result" ||
			strings.HasPrefix(ev.Type, "tool.") {
			assistantMessages.ResetAfterTool()
		}

		if ev.Type == "assistant.message" {
			if len(ev.Data.ToolCalls) > 0 || len(ev.Data.ToolRequests) > 0 {
				assistantMessages.ResetAfterTool()
				return nil
			}
			if ev.Data.Content != "" {
				assistantMessages.AddWithID(ev.Data.MessageID, ev.Data.Content)
			}
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	if !validEventsParsed {
		return "", errNoCopilotJSON
	}
	return assistantMessages.Join("\n"), nil
}

func init() {
	Register(NewCopilotAgent(""))
}
