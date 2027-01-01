package agent

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"go.kenn.io/kit/agentcli"

	"go.kenn.io/roborev/internal/agent/launch"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/procutil"
)

// ClaudeAgent runs code reviews using Claude Code CLI
type ClaudeAgent struct {
	Command   string         // The claude command to run (default: "claude")
	Model     string         // Model to use (e.g., "opus", "sonnet", or full name)
	Reasoning ReasoningLevel // Reasoning level mapped to --effort flag
	Agentic   bool           // Whether agentic mode is enabled (allow file edits)
	SessionID string         // Existing session ID to resume

	// Set by WithStrictReview. A strict agent never resumes a session.
	strictPolicy *config.ReviewToolPolicy
	strictMCP    ReviewMCP
	// Set by PrepareReviewToolPolicy when user settings hold credential keys.
	strictSettingsPath string
}

const (
	claudeDangerousFlag = "--dangerously-skip-permissions"
	claudeEffortFlag    = "--effort"
)

// NewClaudeAgent creates a new Claude Code agent
func NewClaudeAgent(command string) *ClaudeAgent {
	if command == "" {
		command = "claude"
	}
	return &ClaudeAgent{Command: command, Reasoning: ReasoningStandard}
}

func (a *ClaudeAgent) clone(mut func(*ClaudeAgent)) *ClaudeAgent {
	c := *a
	c.strictPolicy = a.strictPolicy.Clone()
	if mut != nil {
		mut(&c)
	}
	if c.strictPolicy != nil {
		c.Agentic = false
		c.SessionID = ""
	}
	return &c
}

func (a *ClaudeAgent) WithReasoning(level ReasoningLevel) Agent {
	return a.clone(func(c *ClaudeAgent) { c.Reasoning = level })
}

func (a *ClaudeAgent) WithAgentic(agentic bool) Agent {
	return a.clone(func(c *ClaudeAgent) { c.Agentic = agentic })
}

func (a *ClaudeAgent) WithModel(model string) Agent {
	if model == "" {
		return a
	}
	return a.clone(func(c *ClaudeAgent) { c.Model = model })
}

func (a *ClaudeAgent) WithSessionID(sessionID string) Agent {
	return a.clone(func(c *ClaudeAgent) { c.SessionID = sessionID })
}

func (a *ClaudeAgent) WithCommand(command string) Agent {
	return a.clone(func(c *ClaudeAgent) { c.Command = command })
}

func (a *ClaudeAgent) Name() string {
	return "claude-code"
}

func (a *ClaudeAgent) CommandName() string {
	return a.Command
}

func (a *ClaudeAgent) signInProbe() ([]string, []string, bool) {
	model, baseURL, err := parseModel(a.Model)
	if err != nil || baseURL != "" {
		return nil, nil, false
	}
	env, err := buildClaudeEnv(os.Environ(), model, baseURL)
	return []string{"auth", "status", "--text"}, env, err == nil
}

func (a *ClaudeAgent) CommandLine() string {
	if a.strictPolicy != nil {
		return shellCommandLine(a.Command, a.buildStrictArgs(true))
	}
	agenticMode := a.Agentic || AllowUnsafeAgents()
	return a.commandLine(agenticMode)
}

// PlanningCommandLine returns Claude's representative read-only planning command.
func (a *ClaudeAgent) PlanningCommandLine() string {
	return shellCommandLine(a.Command, a.clone(func(c *ClaudeAgent) { c.SessionID = "" }).buildPlanningArgs(true))
}

func (a *ClaudeAgent) commandLine(agenticMode bool) string {
	return shellCommandLine(a.Command, a.buildArgs(agenticMode, true))
}

// shellCommandLine joins command and args for display, single-quoting each
// word a POSIX shell would split or expand. The browser UI copies the result
// to paste into a shell, and the system prompt note has spaces and a ';'.
func shellCommandLine(command string, args []string) string {
	words := make([]string, 0, len(args)+1)
	for _, w := range append([]string{command}, args...) {
		if w != "" && strings.Trim(w, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_./,:=@%+") == "" {
			words = append(words, w)
			continue
		}
		words = append(words, "'"+strings.ReplaceAll(w, "'", `'\''`)+"'")
	}
	return strings.Join(words, " ")
}

// parseModel splits a model spec of the form "<model>@<base_url>" into its
// components. The split happens at the first "@" whose suffix starts with
// http:// or https:// (so proxy URLs embedded after the model are recognized
// while leaving the rest of the spec intact).
//
// Rejections (return error):
//   - Proxy URL containing userinfo (user:pass@host) — these leak into
//     child-process env, /proc, and error messages. Operators must use
//     ROBOREV_CLAUDE_PROXY_TOKEN for proxy auth.
//   - Trailing bare "@" with no URL suffix (e.g. "sonnet@") — malformed
//     input that previously fell through to native routing silently.
//   - Leading "@http(s)://" with no model — proxy mode must pin tier
//     aliases to a concrete model name.
//   - Bare "http(s)://" URL with no "<model>@" prefix — same reason.
//   - Leading "@" with non-URL suffix (e.g. "@foo") — would pass through to
//     Claude as `--model @foo` and produce a confusing downstream error.
func parseModel(spec string) (model, baseURL string, err error) {
	if strings.HasPrefix(spec, "@http://") || strings.HasPrefix(spec, "@https://") {
		if err := validateProxyURL(spec[1:]); err != nil {
			return "", "", err
		}
		safe := redactProxyURL(spec[1:])
		return "", "", fmt.Errorf("model spec %q has proxy URL but no model; use '<model>@%s'", "@"+safe, safe)
	}
	if strings.HasPrefix(spec, "http://") || strings.HasPrefix(spec, "https://") {
		if err := validateProxyURL(spec); err != nil {
			return "", "", err
		}
		safe := redactProxyURL(spec)
		return "", "", fmt.Errorf("model spec %q is a bare proxy URL; use '<model>@%s'", safe, safe)
	}
	if strings.HasPrefix(spec, "@") {
		return "", "", fmt.Errorf("model spec %q starts with '@'; model name must come before the '@<base_url>' suffix", redactProxyURL(spec))
	}
	for i := 1; i < len(spec); i++ {
		if spec[i] != '@' {
			continue
		}
		suffix := spec[i+1:]
		if strings.HasPrefix(suffix, "http://") || strings.HasPrefix(suffix, "https://") {
			if err := validateProxyURL(suffix); err != nil {
				return "", "", err
			}
			model := spec[:i]
			// Reject specs like "foo@httpx://bar@http://host" where the model
			// component itself contains a URL-like substring — these indicate
			// a malformed multi-URL spec that would otherwise silently pass
			// a nonsensical --model argument to Claude.
			if strings.Contains(model, "://") {
				return "", "", fmt.Errorf("model spec %q has URL-like substring in model component %q; only one '@<base_url>' suffix is allowed", redactProxyURL(spec), redactProxyURL(model))
			}
			return model, suffix, nil
		}
	}
	if strings.HasSuffix(spec, "@") {
		return "", "", fmt.Errorf("model spec %q has trailing '@' — remove it or append a proxy URL as '<model>@http(s)://<host>'", redactProxyURL(spec))
	}
	return spec, "", nil
}

// ValidateModelSpec rejects malformed or credential-bearing proxy URLs in a
// model specification before the job is persisted. When agentName is Claude
// Code, full Claude model@proxy syntax is validated; for any agent (or empty
// agent before resolution), any embedded-credential URL or proxy suffix is
// still checked so passwords are never stored in the job database.
func ValidateModelSpec(agentName, spec string) error {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return nil
	}
	if CanonicalName(agentName) == "claude-code" ||
		strings.Contains(spec, "@http://") ||
		strings.Contains(spec, "@https://") ||
		strings.HasPrefix(spec, "http://") ||
		strings.HasPrefix(spec, "https://") {
		_, _, err := parseModel(spec)
		return err
	}
	return nil
}

// redactProxyURL removes embedded credentials before formatting a proxy URL in
// error messages.
func redactProxyURL(raw string) string {
	if u, err := url.Parse(raw); err == nil && u.User != nil {
		u.User = url.User("REDACTED")
		return u.String()
	}
	if schemeEnd := strings.Index(raw, "://"); schemeEnd >= 0 {
		rest := raw[schemeEnd+3:]
		end := strings.IndexAny(rest, "/?#")
		authority := rest
		if end >= 0 {
			authority = rest[:end]
		}
		if at := strings.LastIndex(authority, "@"); at >= 0 {
			return raw[:schemeEnd+3] + "REDACTED@" + rest[at+1:]
		}
	}
	return raw
}

// validateProxyURL rejects proxy URLs that would leak credentials via the
// child-process environment. The parsed URL must not contain userinfo; http://
// is only permitted for loopback hosts so real credentials aren't forwarded
// over plaintext to remote endpoints.
func validateProxyURL(raw string) error {
	safe := redactProxyURL(raw)
	u, err := url.ParseRequestURI(raw)
	if err != nil {
		if uerr, ok := errors.AsType[*url.Error](err); ok {
			return fmt.Errorf("invalid proxy URL %q: %w", safe, uerr.Err)
		}
		return fmt.Errorf("invalid proxy URL %q: %w", safe, err)
	}
	if u.Host == "" {
		return fmt.Errorf("proxy URL %q has no host", safe)
	}
	if u.User != nil {
		return fmt.Errorf("proxy URL must not embed credentials; set ROBOREV_CLAUDE_PROXY_TOKEN instead")
	}
	// Reject fragments — they have no server-side meaning for HTTP requests
	// and indicate operator error. Belt-and-suspenders: also scan the raw
	// string in case ParseRequestURI's fragment handling changes.
	if u.Fragment != "" || strings.Contains(raw, "#") {
		return fmt.Errorf("proxy URL %q must not contain a fragment", safe)
	}
	if u.Scheme == "http" && !isLoopbackHost(u.Hostname()) {
		return fmt.Errorf("proxy URL %q uses http:// with a non-loopback host; use https:// or a loopback address", safe)
	}
	return nil
}

func isLoopbackHost(host string) bool {
	if host == "localhost" {
		return true
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback()
	}
	return false
}

func (a *ClaudeAgent) buildArgs(agenticMode, includeEffort bool) []string {
	// Always use stdin piping + stream-json for non-interactive execution
	// (following claude-code-action pattern from Anthropic)
	args := []string{"-p", "--verbose", "--output-format", "stream-json"}

	// buildArgs is also called from CommandLine() for display; on parse error
	// fall back to the raw configured model so operators see what they typed
	// in logs. Review() re-parses and surfaces the error before execution.
	model, _, parseErr := parseModel(a.Model)
	if parseErr != nil {
		model = a.Model
	}
	if model != "" {
		args = append(args, "--model", model)
	}
	if a.SessionID != "" {
		args = append(args, "--resume", a.SessionID)
	}

	if includeEffort {
		if effort := reasoningEffort(a.Reasoning); effort != "" {
			args = append(args, claudeEffortFlag, effort)
		}
	}

	if agenticMode {
		// Agentic mode: Claude can use tools and make file changes
		args = append(args, claudeDangerousFlag)
		args = append(args, "--allowedTools", "Edit,MultiEdit,Write,Read,Glob,Grep,Bash")
		args = append(args, "--append-system-prompt", claudeLargeFileNote)
	} else {
		// Preapproval alone leaves other tools loaded. Limit built-ins and MCP tools.
		tools := strings.Join(claudeReadOnlyTools, ",")
		args = append(args, "--allowedTools", tools, "--tools", tools, "--disallowedTools", "mcp__*")
		args = append(args, "--append-system-prompt", claudeToolNote(claudeReadOnlyTools))
	}
	return args
}

// claudeReadOnlyTools are the only tools a non-agentic Claude session loads.
var claudeReadOnlyTools = []string{"Read", "Glob", "Grep"}

// claudeLargeFileNote tells Claude how to read all of a file, such as the
// prompt file prompt.Builder.Prepare hands off. Read refuses a large file
// without allow_large, and with it still stops at what fits the model's
// context. Keep it on one line: cmd.exe cuts multi-line arguments (see
// npmClaudeExe).
const claudeLargeFileNote = "When you must read a whole file, such as a task prompt file, " +
	"call Read with allow_large: true. If the result is cut short, " +
	"read the remaining lines with offset."

// claudeToolNote is the system prompt note for a session limited to tools.
// Review prompts invite checking the repository, and without it the model
// reaches for git through a shell that --tools removed.
func claudeToolNote(tools []string) string {
	return "Your only tools for inspecting the repository are " + strings.Join(tools, ", ") + ". " +
		"There is no shell, so do not try to run git or other commands; " +
		"use these tools instead. " + claudeLargeFileNote
}

// claudeUntrustedCheckoutArgs load only user settings and no MCP servers.
// Project and local settings can define hooks, which Claude Code runs under
// -p without a trust prompt, and .mcp.json can start stdio servers; both come
// from the reviewed checkout. CLAUDE.md and rules still load as review context.
var claudeUntrustedCheckoutArgs = []string{"--setting-sources", "user", "--strict-mcp-config"}

// withUntrustedCheckoutArgs appends claudeUntrustedCheckoutArgs when ctx runs
// in an untrusted checkout. Strict and bare sessions already skip project
// configuration with --restricted or --bare.
func withUntrustedCheckoutArgs(ctx context.Context, args []string) []string {
	if !launch.UntrustedCheckout(ctx) {
		return args
	}
	return append(args, claudeUntrustedCheckoutArgs...)
}

func (a *ClaudeAgent) buildPlanningArgs(includeEffort bool) []string {
	args := a.buildArgs(false, includeEffort)
	// Override any configured default permission mode.
	return append(args, "--permission-mode", "plan")
}

func claudeSupportsDangerousFlag(ctx context.Context, command string) (bool, error) {
	return probeHelpFlag(ctx, command, []string{"--help"}, claudeDangerousFlag)
}

func claudeSupportsEffortFlag(ctx context.Context, command string) bool {
	out, _, _ := probeHelpOutput(ctx, command, []string{"--help"}, func(out string) bool {
		return strings.Contains(out, claudeEffortFlag)
	})
	return strings.Contains(out, claudeEffortFlag)
}

// claudeSupportsToolsFlag reports whether the installed claude binary
// recognizes the `--tools` flag (used by ClassifyWithSchema with `""`
// as a deny-all). Older versions do not, and silently passing the flag
// to a binary that ignores it would leave file/shell tools enabled
// against untrusted commit text. Errors are treated as "unsupported"
// so the caller fails closed.
func claudeSupportsToolsFlag(ctx context.Context, command string) bool {
	out, exitedZero, err := probeHelpOutput(ctx, command, []string{"--help"}, nil)
	return err == nil && exitedZero && strings.Contains(out, "--tools")
}

func claudeSupportsBareFlag(ctx context.Context, command string) bool {
	out, exitedZero, err := probeHelpOutput(ctx, command, []string{"--help"}, nil)
	return err == nil && exitedZero && strings.Contains(out, "--bare")
}

func claudeStdin(prompt string) *strings.Reader {
	return strings.NewReader(agentcli.EscapeClaudeMentions(prompt))
}

func (a *ClaudeAgent) Review(ctx context.Context, repoPath, commitSHA, prompt string, output io.Writer) (string, error) {
	if a.strictPolicy != nil {
		return a.strictReview(ctx, repoPath, prompt, nil, output)
	}
	model, baseURL, err := parseModel(a.Model)
	if err != nil {
		return "", err
	}

	// Use agentic mode if either per-job setting or global setting enables it
	agenticMode := effectiveAgentic(ctx, a.Agentic)

	if agenticMode {
		supported, err := claudeSupportsDangerousFlag(ctx, a.Command)
		if err != nil {
			return "", err
		}
		if !supported {
			return "", fmt.Errorf("claude does not support %s; upgrade claude or disable allow_unsafe_agents", claudeDangerousFlag)
		}
	}

	// Only pass --effort if the installed Claude Code supports it
	includeEffort := reasoningEffort(a.Reasoning) != "" && claudeSupportsEffortFlag(ctx, a.Command)

	// Build args - always uses stdin piping + stream-json for non-interactive execution
	args := a.buildArgs(agenticMode, includeEffort)
	if planningReadOnly(ctx) {
		args = a.buildPlanningArgs(includeEffort)
	}
	args = withUntrustedCheckoutArgs(ctx, args)

	cmd := procutil.CommandContext(ctx, a.Command, args...)
	cmd.Dir = repoPath
	env, err := buildClaudeEnv(cmd.Environ(), model, baseURL)
	if err != nil {
		return "", err
	}

	runResult, runErr := launch.RunStreamingCLI(ctx, launch.StreamingCLISpec{
		Name:    "claude",
		Command: a.Command,
		Args:    args,
		Dir:     repoPath,
		Env:     env,
		Stdin:   claudeStdin(prompt),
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
		return "", launch.FormatDetailedCLIWaitError(runResult, launch.DetailedCLIWaitErrorOptions{
			AgentName:     a.Name(),
			Stderr:        runResult.Stderr,
			PartialOutput: runResult.Result,
		})
	}

	if runResult.ParseErr != nil {
		return "", runResult.ParseErr
	}

	if runResult.Result == "" {
		return "No review output generated", nil
	}

	return runResult.Result, nil
}

// claudeStreamMessage represents a message in Claude's stream-json output format
type claudeStreamMessage struct {
	Type    string `json:"type"`
	Subtype string `json:"subtype,omitempty"`
	IsError bool   `json:"is_error,omitempty"`
	Message struct {
		Content jsontext.Value `json:"content,omitempty"`
	} `json:"message,omitempty"`
	Result string `json:"result,omitempty"`
	Error  struct {
		Message string `json:"message,omitempty"`
	} `json:"error,omitempty"`
}

// extractContentText extracts only the text that appears after the last tool-use
// block in a Claude message content field. Content can be a plain string or an
// array of content blocks (e.g. [{"type":"text","text":"..."}]).
func extractContentText(raw jsontext.Value) string {
	if len(raw) == 0 {
		return ""
	}
	// Try string first (simple format)
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	// Try array of content blocks (real Claude Code format)
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &blocks) == nil {
		texts := newTrailingReviewText()
		for _, b := range blocks {
			switch b.Type {
			case "text":
				texts.Add(b.Text)
			case "tool_use", "tool_result":
				texts.ResetAfterTool()
			}
		}
		return texts.Join("\n")
	}
	return ""
}

// parseStreamJSON parses Claude's stream-json output and extracts the final result.
// Uses bufio.Reader.ReadString to read lines without buffer size limits.
// On success, returns (result, nil). On failure, returns (partialOutput, error)
// where partialOutput contains any assistant messages collected before the error.
func parseStreamJSON(r io.Reader, output io.Writer) (string, error) {
	var lastResult string
	assistantMessages := newTrailingReviewText()
	var errorMessages []string
	var validEventsParsed bool

	err := scanStreamJSONLines(r, output, func(line string) error {
		var msg claudeStreamMessage
		if jsonErr := json.Unmarshal([]byte(line), &msg); jsonErr == nil {
			validEventsParsed = true

			if msg.Type == "assistant" {
				if text := extractContentText(msg.Message.Content); text != "" {
					assistantMessages.Add(text)
				}
			}
			if msg.Type == "tool_use" || msg.Type == "tool_result" {
				assistantMessages.ResetAfterTool()
			}

			if msg.Type == "result" {
				if msg.IsError {
					errMsg := "review returned error"
					if msg.Error.Message != "" {
						errMsg = msg.Error.Message
					} else if msg.Result != "" {
						errMsg = msg.Result
					}
					errorMessages = append(errorMessages, errMsg)
				} else if msg.Result != "" {
					lastResult = msg.Result
				}
			}

			if msg.Type == "error" && msg.Error.Message != "" {
				errorMessages = append(errorMessages, msg.Error.Message)
			}
		}
		return nil
	})
	if err != nil {
		return "", err
	}

	// Error if we didn't parse any valid events
	if !validEventsParsed {
		return "", fmt.Errorf("no valid stream-json events parsed from output")
	}

	// Build partial output for error context
	partial := assistantMessages.Join("\n")

	// If error events were received but we got no result, report them with any partial output
	if len(errorMessages) > 0 && lastResult == "" {
		return partial, fmt.Errorf("stream errors: %s", strings.Join(errorMessages, "; "))
	}

	// Prefer the result field if present, otherwise join assistant messages
	if lastResult != "" {
		return lastResult, nil
	}
	if result := assistantMessages.Join("\n"); result != "" {
		return result, nil
	}

	return "", nil
}

// claudeStripKeys lists every Anthropic-related env var that roborev
// strips from the inherited environment before launching Claude. Keeping
// this in one place means Review and ClassifyWithSchema cannot drift on
// what they sanitize.
var claudeStripKeys = []string{
	"ANTHROPIC_API_KEY",
	"CLAUDECODE",
	"CLAUDE_CODE_ENTRYPOINT",
	"ANTHROPIC_BASE_URL",
	"ANTHROPIC_AUTH_TOKEN",
	"ANTHROPIC_DEFAULT_OPUS_MODEL",
	"ANTHROPIC_DEFAULT_SONNET_MODEL",
	"ANTHROPIC_DEFAULT_HAIKU_MODEL",
	"CLAUDE_CODE_SUBAGENT_MODEL",
}

// expandEnvStrict is os.ExpandEnv that reports false if any referenced
// variable is unset or empty.
func expandEnvStrict(s string) (string, bool) {
	ok := true
	expanded := os.Expand(s, func(name string) string {
		value := os.Getenv(name)
		ok = ok && value != ""
		return value
	})
	return expanded, ok
}

// buildClaudeEnv returns the env Claude should run with, given the
// process baseEnv (cmd.Environ()), the resolved model, and an optional
// proxy baseURL. Strips inherited Anthropic routing vars so roborev owns
// the routing decision: native mode uses Anthropic defaults, proxy mode
// injects a validated block. Never forwards ANTHROPIC_API_KEY to a
// third-party proxy.
func buildClaudeEnv(baseEnv []string, model, baseURL string) ([]string, error) {
	env := launch.FilterEnv(baseEnv, claudeStripKeys...)
	if baseURL != "" {
		// Route Claude Code to an OpenAI/Anthropic-compatible proxy
		// (Ollama, LiteLLM, etc.). Pin all tier aliases to the same
		// model so Claude's internal tier-switching stays on the proxy
		// target. Proxy auth is opt-in via ROBOREV_CLAUDE_PROXY_TOKEN.
		// Trim whitespace; reject embedded control characters.
		authToken := strings.TrimSpace(os.Getenv("ROBOREV_CLAUDE_PROXY_TOKEN"))
		if strings.ContainsAny(authToken, "\n\r\x00") {
			return nil, fmt.Errorf("ROBOREV_CLAUDE_PROXY_TOKEN must not contain control characters (newline, carriage return, or NUL)")
		}
		if authToken == "" {
			authToken = "proxy"
		}
		env = append(env,
			"ANTHROPIC_BASE_URL="+baseURL,
			"ANTHROPIC_AUTH_TOKEN="+authToken,
			"ANTHROPIC_DEFAULT_OPUS_MODEL="+model,
			"ANTHROPIC_DEFAULT_SONNET_MODEL="+model,
			"ANTHROPIC_DEFAULT_HAIKU_MODEL="+model,
			"CLAUDE_CODE_SUBAGENT_MODEL="+model,
		)
	} else if apiKey := AnthropicAPIKey(); apiKey != "" {
		apiKey, ok := expandEnvStrict(apiKey)
		apiKey = strings.TrimSpace(apiKey)
		if !ok || apiKey == "" {
			return nil, errors.New("anthropic_api_key names an environment variable that is unset or empty; set it in the environment that starts roborev")
		}
		env = append(env, "ANTHROPIC_API_KEY="+apiKey)
	}
	// Tag sessions with CLAUDE_CODE_ENTRYPOINT=roborev so transcript readers
	// can distinguish roborev runs from interactive or other SDK launches,
	// matching Codex's --thread-source roborev.
	env = append(env, "CLAUDE_NO_SOUND=1", "CLAUDE_CODE_ENTRYPOINT=roborev")
	return env, nil
}

func init() {
	Register(NewClaudeAgent(""))
}

// classifyArgs builds the argv for a schema-constrained one-shot classify call.
func (a *ClaudeAgent) classifyArgs(schema jsontext.Value) []string {
	// Classify is a routing decision over commit messages and diffs from
	// shared repos — never trust that input. Disable ALL tools (including
	// Read/Glob/Grep) so a prompt-injected commit cannot exfiltrate
	// secrets via the JSON `reason` field by reading ~/.ssh, ~/.roborev,
	// or any other local file. The schema constraint pins output to
	// {design_review, reason} regardless. Never pass
	// --dangerously-skip-permissions.
	args := []string{
		"-p", "--output-format", "stream-json", "--verbose",
		"--json-schema", string(schema),
		"--tools", "",
	}
	// parseModel returns model + optional baseURL; we only need the model
	// name on the CLI here. baseURL is wired via env in ClassifyWithSchema.
	model, _, parseErr := parseModel(a.Model)
	if parseErr != nil {
		model = a.Model
	}
	if model != "" {
		args = append(args, "--model", model)
	}
	if eff := reasoningEffort(a.Reasoning); eff != "" {
		args = append(args, claudeEffortFlag, eff)
	}
	return args
}

type claudeStructuredOutputBlock struct {
	Type   string         `json:"type"`
	Name   string         `json:"name,omitempty"`
	Input  jsontext.Value `json:"input,omitempty"`
	Caller struct {
		Type string `json:"type,omitempty"`
	} `json:"caller,omitempty"`
}

func extractClaudeStructuredOutput(raw jsontext.Value) (jsontext.Value, bool, error) {
	if len(raw) == 0 {
		return nil, false, nil
	}
	var blocks []claudeStructuredOutputBlock
	if err := json.Unmarshal(raw, &blocks); err != nil {
		return nil, false, nil
	}
	for _, block := range blocks {
		if block.Type != "tool_use" || block.Name != "StructuredOutput" {
			continue
		}
		// caller is optional: Anthropic-compatible proxies omit it, so only
		// an explicit non-direct caller is rejected.
		if block.Caller.Type != "" && block.Caller.Type != "direct" {
			return nil, true, fmt.Errorf("claude structured output tool use has non-direct caller %q", block.Caller.Type)
		}
		if len(bytes.TrimSpace(block.Input)) == 0 || bytes.Equal(bytes.TrimSpace(block.Input), []byte("null")) {
			return nil, true, fmt.Errorf("claude structured output tool use is missing input")
		}
		return block.Input, true, nil
	}
	return nil, false, nil
}

func validateClaudeClassifyJSON(label string, raw jsontext.Value) (jsontext.Value, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("claude %s is empty", label)
	}
	if !jsontext.Value(trimmed).IsValid() {
		return nil, fmt.Errorf("claude %s is not valid JSON: %q", label, string(raw))
	}
	if trimmed[0] != '{' {
		return nil, fmt.Errorf("claude %s is not a JSON object: %q", label, string(trimmed))
	}
	return jsontext.Value(append([]byte(nil), trimmed...)), nil
}

// parseClaudeClassifyStream reads Claude's stream-json output and returns the
// schema-constrained classifier JSON. Claude Code versions observed at 2.1.161
// can emit JSON Schema output as a direct StructuredOutput tool-use block
// instead of the older final result field, so accept both shapes and ignore
// assistant prose.
func parseClaudeClassifyStream(r io.Reader) (jsontext.Value, error) {
	var final jsontext.Value
	var finalLabel string
	var found bool
	err := scanStreamJSONLines(r, nil, func(text string) error {
		line := []byte(text)
		if len(line) == 0 || line[0] != '{' {
			return nil
		}
		var msg claudeStreamMessage
		if err := json.Unmarshal(line, &msg); err != nil {
			return nil
		}
		if msg.Type == "assistant" {
			structured, ok, err := extractClaudeStructuredOutput(msg.Message.Content)
			if err != nil {
				return err
			}
			if ok {
				final = structured
				finalLabel = "structured output"
				found = true
			}
		}
		if msg.Type == "result" && msg.Result != "" {
			final = jsontext.Value(msg.Result)
			finalLabel = "result"
			found = true
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("read stream: %w", err)
	}
	if !found {
		return nil, fmt.Errorf("no result or structured output event in claude stream")
	}
	return validateClaudeClassifyJSON(finalLabel, final)
}

// schemaWaitError keeps parsed stream diagnostics on failed schema calls.
func (a *ClaudeAgent) schemaWaitError(waitErr error, stdout []byte, stderr string) error {
	_, parseErr := parseStreamJSON(bytes.NewReader(stdout), nil)
	return launch.FormatDetailedCLIWaitError(launch.StreamingCLIResult{
		ParseErr: parseErr,
		WaitErr:  waitErr,
	}, launch.DetailedCLIWaitErrorOptions{
		AgentName: a.Name(),
		Stderr:    strings.TrimSpace(stderr),
	})
}

// ClassifyWithSchema runs a single constrained Claude Code invocation and
// returns the final JSON conforming to schema. Implements SchemaAgent.
func (a *ClaudeAgent) ClassifyWithSchema(
	ctx context.Context,
	repoPath, gitRef, prompt string,
	schema jsontext.Value,
	out io.Writer,
) (jsontext.Value, error) {
	return a.classifyWithSchema(ctx, repoPath, gitRef, prompt, schema, out, false)
}

// ClassifyGoalWithSchema suppresses lifecycle hooks and ambient configuration.
// Bare mode requires configured API-key or proxy credentials; OAuth is not read.
func (a *ClaudeAgent) ClassifyGoalWithSchema(ctx context.Context, repoPath, gitRef, prompt string, schema jsontext.Value, out io.Writer) (jsontext.Value, error) {
	return a.classifyWithSchema(ctx, repoPath, gitRef, prompt, schema, out, true)
}

// ValidateGoalReview checks the configured model, credentials, and CLI
// capabilities used by ClassifyGoalWithSchema without starting a review.
func (a *ClaudeAgent) ValidateGoalReview(ctx context.Context) error {
	_, err := a.schemaEnv(ctx, nil, true)
	return err
}

func (a *ClaudeAgent) schemaEnv(ctx context.Context, baseEnv []string, isolated bool) ([]string, error) {
	// Refuse to run if the installed claude binary doesn't recognize
	// `--tools` — without that flag, classifyArgs's deny-all is silently
	// dropped and the model would have file/shell access against
	// untrusted commit text.
	if !claudeSupportsToolsFlag(ctx, a.Command) {
		return nil, fmt.Errorf("claude binary does not support --tools flag (required for safe classification — upgrade claude or remove it as classify_agent)")
	}
	model, baseURL, err := parseModel(a.Model)
	if err != nil {
		return nil, err
	}
	if isolated {
		if !claudeSupportsBareFlag(ctx, a.Command) {
			return nil, fmt.Errorf("claude goal review requires --bare support; upgrade Claude or use Pi")
		}
		if baseURL == "" && AnthropicAPIKey() == "" {
			return nil, fmt.Errorf("claude goal review requires a configured Anthropic API key or proxy model; OAuth is unavailable in isolated bare mode")
		}
	}
	env, err := buildClaudeEnv(baseEnv, model, baseURL)
	if err != nil {
		return nil, err
	}
	if isolated && baseURL != "" {
		// Use only the explicitly configured proxy token, never a native key.
		for _, entry := range env {
			if token, ok := strings.CutPrefix(entry, "ANTHROPIC_AUTH_TOKEN="); ok {
				env = append(env, "ANTHROPIC_API_KEY="+token)
				break
			}
		}
	}
	return env, nil
}

// repoEnviron returns the process environment as exec.Cmd.Environ reports it
// once Dir is repoPath, so PWD names the reviewed repo, not the daemon's cwd.
func repoEnviron(repoPath string) []string {
	return (&exec.Cmd{Dir: repoPath}).Environ()
}

func (a *ClaudeAgent) runSchema(
	ctx context.Context,
	repoPath, prompt string,
	args, env []string,
	out io.Writer,
) (jsontext.Value, error) {
	res := launch.RunBufferedCLI(ctx, launch.BufferedCLISpec{
		Command:      a.runCommand(),
		Args:         args,
		Dir:          repoPath,
		Env:          env,
		Stdin:        claudeStdin(prompt),
		Output:       out,
		StreamStdout: true,
	})
	// ErrWaitDelay means the command succeeded but a descendant kept a
	// pipe open. Still require a complete schema result below.
	if res.RunErr != nil && (res.CtxErr != nil || !errors.Is(res.RunErr, exec.ErrWaitDelay)) {
		return nil, a.schemaWaitError(res.RunErr, []byte(res.Stdout), res.Stderr)
	}
	return parseClaudeClassifyStream(strings.NewReader(res.Stdout))
}

func (a *ClaudeAgent) classifyWithSchema(ctx context.Context, repoPath, gitRef, prompt string, schema jsontext.Value, out io.Writer, isolated bool) (jsontext.Value, error) {
	args := a.classifyArgs(schema)
	if isolated {
		args = append(args, "--bare", "--strict-mcp-config", "--mcp-config", `{ "mcpServers": {} }`, "--no-session-persistence")
	} else {
		args = withUntrustedCheckoutArgs(ctx, args)
	}
	env, err := a.schemaEnv(ctx, repoEnviron(repoPath), isolated)
	if err != nil {
		return nil, err
	}
	return a.runSchema(ctx, repoPath, prompt, args, env, out)
}

func (a *ClaudeAgent) ReviewWithSchema(
	ctx context.Context,
	repoPath, gitRef, prompt string,
	schema jsontext.Value,
	out io.Writer,
) (jsontext.Value, error) {
	if a.strictPolicy != nil {
		result, err := a.strictReview(ctx, repoPath, prompt, schema, out)
		if err != nil {
			return nil, err
		}
		return jsontext.Value(result), nil
	}
	model, baseURL, err := parseModel(a.Model)
	if err != nil {
		return nil, err
	}
	agenticMode := effectiveAgentic(ctx, a.Agentic)
	if agenticMode {
		supported, supportErr := claudeSupportsDangerousFlag(ctx, a.Command)
		if supportErr != nil {
			return nil, supportErr
		}
		if !supported {
			return nil, fmt.Errorf(
				"claude does not support %s; upgrade claude or disable allow_unsafe_agents",
				claudeDangerousFlag,
			)
		}
	}
	includeEffort := reasoningEffort(a.Reasoning) != "" &&
		claudeSupportsEffortFlag(ctx, a.Command)
	args := a.buildArgs(agenticMode, includeEffort)
	if planningReadOnly(ctx) {
		args = a.buildPlanningArgs(includeEffort)
	}
	args = withUntrustedCheckoutArgs(ctx, args)
	args = append(args, "--json-schema", string(schema))

	env, err := buildClaudeEnv(repoEnviron(repoPath), model, baseURL)
	if err != nil {
		return nil, err
	}
	return a.runSchema(ctx, repoPath, prompt, args, env, out)
}

// Compile-time assertion that ClaudeAgent implements SchemaAgent.
var (
	_ SchemaAgent           = (*ClaudeAgent)(nil)
	_ StructuredReviewAgent = (*ClaudeAgent)(nil)
)

// npmShims are the non-blank lines before and after the invocation in the
// claude.cmd that cmd-shim 4.1 and later, then cmd-shim 3.0 and 4.0, generate.
var npmShims = [][2][]string{
	{{
		"@ECHO off", "GOTO start", ":find_dp0", "SET dp0=%~dp0", "EXIT /b",
		":start", "SETLOCAL", "CALL :find_dp0",
	}, nil},
	{
		{"@ECHO off", "SETLOCAL", "CALL :find_dp0"},
		{"ENDLOCAL", "EXIT /b %errorlevel%", ":find_dp0", "SET dp0=%~dp0", "EXIT /b"},
	},
}

const npmShimTarget = `"%dp0%\node_modules\@anthropic-ai\claude-code\bin\claude.exe"`

// npmClaudeExe returns the claude.exe beside npm's generated claude.cmd, or
// resolved unchanged, since cmd.exe cuts multi-line arguments like --json-schema.
func npmClaudeExe(resolved string) string {
	if !strings.EqualFold(filepath.Ext(resolved), ".cmd") {
		return resolved
	}
	data, err := os.ReadFile(resolved)
	if err != nil {
		return resolved
	}
	var lines []string
	for l := range strings.SplitSeq(string(data), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			lines = append(lines, l)
		}
	}
	var call []string
	for _, sh := range npmShims {
		n := len(sh[0])
		if len(lines) == n+1+len(sh[1]) &&
			slices.EqualFunc(lines[:n], sh[0], strings.EqualFold) &&
			slices.EqualFunc(lines[n+1:], sh[1], strings.EqualFold) {
			call = strings.Fields(lines[n])
			break
		}
	}
	if len(call) != 2 || call[1] != "%*" || !strings.EqualFold(call[0], npmShimTarget) {
		return resolved
	}
	exe := filepath.Join(filepath.Dir(resolved), "node_modules", "@anthropic-ai", "claude-code", "bin", "claude.exe")
	if _, err := os.Stat(exe); err != nil {
		return resolved
	}
	return exe
}

// runCommand is the command used for runs that pass a JSON argument. Only the
// default "claude" on Windows is rewritten; an explicit claude_code_cmd is kept.
func (a *ClaudeAgent) runCommand() string {
	if a.Command != "claude" || runtime.GOOS != "windows" {
		return a.Command
	}
	resolved, err := resolveExecutable(a.Command)
	if err != nil {
		return a.Command
	}
	return npmClaudeExe(resolved)
}
