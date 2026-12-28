package agent

import (
	"context"
	"fmt"
	"io"
	"strings"

	"go.kenn.io/roborev/internal/agent/launch"
)

// maxPromptArgLen is a conservative limit for passing prompts as
// CLI arguments. macOS ARG_MAX is ~1 MB; we leave headroom for
// the command name, flags, and environment.
const maxPromptArgLen = 512 * 1024

// stripKiroReview strips Kiro chrome and returns the cleaned text
// plus a bool indicating whether a "> " review marker was found.
// When no marker is found the full ANSI-stripped text is returned
// (hasMarker == false), which may be non-review noise.
func stripKiroReview(raw string) (string, bool) {
	s := stripTerminalControls(raw)

	// Kiro prepends a splash screen and tip box before the response.
	// The "> " prompt marker appears near the top; limit the search
	// to avoid mistaking markdown blockquotes for the start marker.
	lines := strings.Split(s, "\n")
	limit := min(30, len(lines))
	start := -1
	for i, line := range lines[:limit] {
		if strings.HasPrefix(line, "> ") || line == ">" {
			start = i
			break
		}
	}
	if start == -1 {
		return strings.TrimSpace(s), false
	}

	// Strip the prompt marker from the first content line.
	// A bare ">" (no trailing content) is skipped entirely.
	if lines[start] == ">" {
		start++
		if start >= len(lines) {
			return "", true
		}
	} else {
		lines[start] = strings.TrimPrefix(lines[start], "> ")
	}

	// Drop the timing footer ("▸ Time: Xs") and anything after it.
	// Trim trailing blank lines first so they don't push the real
	// footer outside the scan window, then scan the last 5 non-blank
	// lines to avoid truncating review content that happens to
	// contain "▸ Time:" in a code snippet.
	end := len(lines)
	for end > start && strings.TrimSpace(lines[end-1]) == "" {
		end--
	}
	scanFrom := max(start, end-5)
	for i := scanFrom; i < end; i++ {
		if strings.HasPrefix(strings.TrimSpace(lines[i]), "▸ Time:") {
			end = i
			break
		}
	}

	return strings.TrimSpace(strings.Join(lines[start:end], "\n")), true
}

// KiroAgent runs code reviews using the Kiro CLI (kiro-cli)
var kiroDriver = &cliDriver{
	name:           "kiro",
	defaultCommand: "kiro-cli",
	commandLine: func(a *cliAgent, agentic, _ bool) string {
		return a.Command + " " + strings.Join(kiroBuildArgs(a, agentic), " ") + " -- <prompt>"
	},
	review: kiroReview,
}

// NewKiroAgent creates a new Kiro agent with standard reasoning.
func NewKiroAgent(command string) *cliAgent {
	return newCLIAgent(kiroDriver, command)
}

func kiroBuildArgs(a *cliAgent, agenticMode bool) []string {
	args := []string{"chat", "--no-interactive"}
	if a.Model != "" {
		args = append(args, "--model", a.Model)
	}
	if agenticMode {
		args = append(args, "--trust-all-tools")
	}
	return args
}

func kiroReview(ctx context.Context, a *cliAgent, repoPath, _, prompt string, output io.Writer) (string, error) {
	if len(prompt) > maxPromptArgLen {
		return "", fmt.Errorf(
			"prompt too large for kiro-cli argv (%d bytes, max %d)",
			len(prompt), maxPromptArgLen,
		)
	}

	agenticMode := effectiveAgentic(ctx, a.Agentic)

	// kiro-cli chat --no-interactive [--trust-all-tools] <prompt>
	// The prompt is passed as a positional argument
	// (kiro-cli does not support stdin).
	args := append(kiroBuildArgs(a, agenticMode), "--", prompt)

	// kiro-cli emits ANSI terminal escape codes that are not
	// suitable for streaming. Capture and return stripped text.
	// Local Kiro launches retain legacy GitHub-token authentication. CI reviews
	// reject Kiro because they strip those publishing tokens.
	res := launch.RunBufferedCLI(ctx, launch.BufferedCLISpec{
		Command:        a.Command,
		Args:           args,
		Dir:            repoPath,
		SubprocessOpts: []launch.SubprocessOption{launch.WithGitHubCredentials()},
	})
	if res.RunErr != nil {
		if res.CtxErr != nil {
			return "", res.CtxErr
		}
		return "", fmt.Errorf("kiro failed: %w\nstderr: %s", res.RunErr, res.Stderr)
	}

	// Prefer the stream that contains a "> " review marker.
	// - stdout with marker and content → use stdout
	// - stdout empty or marker-only → try stderr
	// - stdout has content but no marker → use stderr only
	//   if stderr has a marker (otherwise keep stdout)
	result, stdoutMarker := stripKiroReview(res.Stdout)
	if !stdoutMarker || len(result) == 0 {
		alt, stderrMarker := stripKiroReview(res.Stderr)
		if len(alt) > 0 && (len(result) == 0 || stderrMarker) {
			result = alt
		}
	}
	if len(result) == 0 {
		return "No review output generated", nil
	}
	if sw := launch.NewSyncWriter(output); sw != nil {
		_, _ = sw.Write([]byte(result + "\n"))
	}
	return result, nil
}

func init() {
	Register(NewKiroAgent(""))
}
