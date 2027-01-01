package agent

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"io"
	"regexp"
	"strings"
	"unicode"

	"go.kenn.io/roborev/internal/agent/launch"
)

var openCodeDriver = &cliDriver{
	name:           "opencode",
	defaultCommand: "opencode",
	commandLine: func(a *cliAgent, agentic, _ bool) string {
		args := openCodeBuildArgs(a)
		if !agentic {
			args = append(args, "--agent", "plan")
		}
		return a.Command + " " + strings.Join(args, " ")
	},
	review: openCodeReview,
}

// NewOpenCodeAgent creates a new OpenCode agent.
func NewOpenCodeAgent(command string) *sessionCLIAgent {
	return newSessionCLIAgent(openCodeDriver, command)
}

func openCodeBuildArgs(a *cliAgent) []string {
	args := []string{"run", "--format", "json"}
	if a.SessionID != "" {
		args = append(args, "--session", a.SessionID)
	}
	if a.Model != "" {
		args = append(args, "--model", a.Model)
	}
	return args
}

func openCodeReview(
	ctx context.Context,
	a *cliAgent,
	repoPath, _, prompt string,
	output io.Writer,
) (string, error) {
	args := openCodeBuildArgs(a)
	if !effectiveAgentic(ctx, a.Agentic) {
		args = append(args, "--agent", "plan")
	}

	runResult, runErr := launch.RunStreamingCLI(ctx, launch.StreamingCLISpec{
		Name:    "opencode",
		Command: a.Command,
		Args:    args,
		Dir:     repoPath,
		Stdin:   strings.NewReader(prompt),
		Output:  output,
		// opencode prints sqlite-migration progress to stderr
		// on every invocation, drowning the live log with
		// noise. Skip stderr streaming; the full stderr is
		// still captured by RunStreamingCLI and surfaced via
		// FormatDetailedCLIWaitError on non-zero exit.
		StreamStderr: false,
		DrainStdout:  true,
		Parse:        parseOpenCodeJSON,
	})
	if runErr != nil {
		return "", runErr
	}

	if runResult.WaitErr != nil {
		return "", launch.FormatDetailedCLIWaitError(runResult, launch.DetailedCLIWaitErrorOptions{
			AgentName:     "opencode",
			Stderr:        runResult.Stderr,
			PartialOutput: runResult.Result,
		})
	}

	if runResult.ParseErr != nil {
		return runResult.Result, runResult.ParseErr
	}

	if runResult.Result == "" {
		return "No review output generated", nil
	}
	return runResult.Result, nil
}

// opencodeEvent represents a top-level JSONL event from opencode --format json.
type opencodeEvent struct {
	Type string         `json:"type"`
	Part jsontext.Value `json:"part,omitempty"`
}

// opencodePart represents the nested part payload in opencode events.
type opencodePart struct {
	Type string `json:"type"`
	Text string `json:"text,omitempty"`
}

// parseOpenCodeJSON reads JSONL from opencode --format json, streams
// raw lines to the output writer (for live rendering + log capture),
// and extracts the final result text from "text" events.
func parseOpenCodeJSON(
	r io.Reader, sw *launch.SyncWriter,
) (string, error) {
	textParts := newTrailingReviewText()

	err := scanStreamJSONLines(r, sw, func(line string) error {
		var ev opencodeEvent
		if json.Unmarshal([]byte(line), &ev) == nil && ev.Part != nil {
			var part opencodePart
			if json.Unmarshal(ev.Part, &part) == nil && part.Type != "" {
				if part.Type == "tool" {
					textParts.ResetAfterTool()
				}
				if part.Type == "text" && part.Text != "" {
					textParts.Add(stripTerminalControls(part.Text))
				}
			}
		}
		return nil
	})
	if err != nil {
		return textParts.Join(""), err
	}

	return textParts.Join(""), nil
}

// ansiPattern matches ANSI CSI and OSC escape sequences.
var ansiPattern = regexp.MustCompile(
	`\x1b\[[0-9;?]*[a-zA-Z]` +
		`|\x1b\]([^\x07\x1b]|\x1b[^\\])*(\x07|\x1b\\)`,
)

// stripTerminalControls removes ANSI escape sequences and
// non-printable control characters from s while preserving
// newlines and tabs. Used to sanitize agent output at ingestion
// before it is stored or rendered.
func stripTerminalControls(s string) string {
	s = ansiPattern.ReplaceAllString(s, "")
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r == '\t' || r == '\n' || !unicode.IsControl(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func init() {
	Register(NewOpenCodeAgent(""))
}
