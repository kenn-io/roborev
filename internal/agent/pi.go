package agent

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/proctrack"
	"go.kenn.io/roborev/internal/procutil"
)

const (
	piJSONSchemaInstallCommand      = "pi install npm:@nqbao/pi-json-schema"
	piReadOnlyTools                 = "read,grep,find,ls"
	piStructuredReviewReadOnlyTools = piReadOnlyTools + ",json_output"
)

// PiAgent runs code reviews using the pi CLI
type PiAgent struct {
	Command             string         // The pi command to run (default: "pi")
	Model               string         // Model to use (provider/model format or just model)
	Provider            string         // Explicit provider (optional)
	Reasoning           ReasoningLevel // Reasoning level
	Agentic             bool           // Agentic mode
	SessionID           string         // Existing session ID to resume
	JSONSchemaExtension string         // Pi extension source for classifier schema output
	LaunchArgs          []string       // Additional arguments prepended to every Pi invocation
}

// NewPiAgent creates a new pi agent
func NewPiAgent(command string) *PiAgent {
	if command == "" {
		command = "pi"
	}
	return &PiAgent{
		Command:             command,
		Reasoning:           ReasoningStandard,
		JSONSchemaExtension: config.DefaultPiJSONSchemaExtension,
	}
}

func (a *PiAgent) clone(opts ...agentCloneOption) *PiAgent {
	cfg := newAgentCloneConfig(
		a.Command,
		a.Model,
		a.Reasoning,
		a.Agentic,
		a.SessionID,
		opts...,
	)
	return &PiAgent{
		Command:             cfg.Command,
		Model:               cfg.Model,
		Provider:            a.Provider,
		Reasoning:           cfg.Reasoning,
		Agentic:             cfg.Agentic,
		SessionID:           cfg.SessionID,
		JSONSchemaExtension: a.JSONSchemaExtension,
		LaunchArgs:          slices.Clone(a.LaunchArgs),
	}
}

func (a *PiAgent) Name() string {
	return "pi"
}

// WithReasoning returns a copy of the agent configured with the specified reasoning level.
func (a *PiAgent) WithReasoning(level ReasoningLevel) Agent {
	return a.clone(withClonedReasoning(level))
}

// WithAgentic returns a copy of the agent configured for agentic mode.
func (a *PiAgent) WithAgentic(agentic bool) Agent {
	return a.clone(withClonedAgentic(agentic))
}

// WithModel returns a copy of the agent configured to use the specified model.
func (a *PiAgent) WithModel(model string) Agent {
	if model == "" {
		return a
	}
	return a.clone(withClonedModel(model))
}

// WithProvider returns a copy of the agent configured to use the specified provider.
func (a *PiAgent) WithProvider(provider string) Agent {
	if provider == "" {
		return a
	}
	cloned := a.clone()
	cloned.Provider = provider
	return cloned
}

// WithSessionID returns a copy of the agent configured to resume a prior session.
func (a *PiAgent) WithSessionID(sessionID string) Agent {
	return a.clone(withClonedSessionID(sessionID))
}

// WithCommand returns a copy of the agent that runs command.
func (a *PiAgent) WithCommand(command string) Agent {
	return a.clone(withClonedCommand(command))
}

func (a *PiAgent) CommandName() string {
	return a.Command
}

func (a *PiAgent) CommandLine() string {
	args := a.buildArgs("", a.Agentic || AllowUnsafeAgents())
	return a.Command + " " + strings.Join(args, " ")
}

// PlanningCommandLine returns Pi's representative read-only planning command.
func (a *PiAgent) PlanningCommandLine() string {
	args := append(a.buildArgs("", false), "--no-extensions")
	return a.Command + " " + strings.Join(args, " ")
}

func (a *PiAgent) buildArgs(sessionPath string, agenticMode bool) []string {
	args := slices.Clone(a.LaunchArgs)
	args = append(args, "-p", "--mode", "json")
	if !agenticMode {
		args = append(args, "--tools", piReadOnlyTools)
	}
	if sessionPath != "" {
		args = append(args, "--session", sessionPath)
	}
	if a.Provider != "" {
		args = append(args, "--provider", a.Provider)
	}
	if a.Model != "" {
		args = append(args, "--model", a.Model)
	}
	if level := a.thinkingLevel(); level != "" {
		args = append(args, "--thinking", level)
	}
	return args
}

// structuredReviewArgs builds a structured review invocation. schemaInstalled
// says the user's pi settings already load the schema extension, so passing it
// again with --extension would load a second copy and pi would exit with a
// flag conflict.
func (a *PiAgent) structuredReviewArgs(
	promptPath, outputPath string,
	schema jsontext.Value,
	agenticMode bool,
	sessionPath string,
	schemaInstalled bool,
) []string {
	args := slices.Clone(a.LaunchArgs)
	args = append(args, "--mode", "json")
	if sessionPath != "" {
		args = append(args, "--session", sessionPath)
	}
	if !schemaInstalled {
		args = append(args, "--extension", a.jsonSchemaExtension())
	}
	args = append(args,
		"--json-schema", string(schema),
		"--json-output", outputPath,
		"--json-fallback", "none",
		"-p",
	)
	if !agenticMode {
		args = append(args, "--tools", piStructuredReviewReadOnlyTools)
	}
	if a.Provider != "" {
		args = append(args, "--provider", a.Provider)
	}
	if a.Model != "" {
		args = append(args, "--model", a.Model)
	}
	if level := a.thinkingLevel(); level != "" {
		args = append(args, "--thinking", level)
	}
	return append(args,
		"@"+promptPath,
		"Follow the attached instructions and write the result with the structured JSON output tool.",
	)
}

func (a *PiAgent) thinkingLevel() string {
	switch a.Reasoning {
	case ReasoningMaximum, ReasoningThorough, ReasoningHigh:
		return "high"
	case ReasoningFast, ReasoningLow:
		return "low"
	case ReasoningXHigh:
		return "xhigh"
	case ReasoningMax:
		return "max"
	default: // Standard
		return "medium"
	}
}

func (a *PiAgent) classifyArgs(promptPath, outputPath string, schema jsontext.Value) []string {
	args := slices.Clone(a.LaunchArgs)
	args = append(args,
		"--mode", "json",
		"--no-session",
		"--no-extensions",
		"--no-builtin-tools",
		"--no-skills",
		"--no-prompt-templates",
		"--no-themes",
		"--no-context-files",
		"--extension", a.jsonSchemaExtension(),
		"--json-schema", string(schema),
		"--json-output", outputPath,
		"--json-fallback", "none",
		"-p",
	)
	if a.Provider != "" {
		args = append(args, "--provider", a.Provider)
	}
	if a.Model != "" {
		args = append(args, "--model", a.Model)
	}
	if level := a.thinkingLevel(); level != "" {
		args = append(args, "--thinking", level)
	}
	return append(args,
		"@"+promptPath,
		"Classify according to the attached instructions and write the result with the structured JSON output tool.",
	)
}

var piNoApproveSupport capabilityCache

// piUntrustedCheckoutArgs returns the flags an untrusted checkout needs.
// Pi loads extensions, MCP servers and packages from a trusted project's .pi
// directory, and a user setting or saved trust entry can trust it. Pi also
// reads the project's sessionDir before it checks trust, so a run that saves
// a new session names Pi's default session directory explicitly. Pi releases
// without --no-approve load project files unconditionally, so they cannot
// review an untrusted checkout. newSession is false when the run resumes a
// session file or saves none.
func (a *PiAgent) piUntrustedCheckoutArgs(ctx context.Context, repoPath string, newSession bool) ([]string, error) {
	if !untrustedCheckout(ctx) {
		return nil, nil
	}
	if !piSupportsNoApprove(ctx, a.Command) {
		return nil, fmt.Errorf("pi does not support --no-approve, which reviews of an untrusted checkout require; upgrade pi")
	}
	args := []string{"--no-approve"}
	if newSession {
		dir, err := piDefaultSessionDir(repoPath)
		if err != nil {
			return nil, err
		}
		args = append(args, "--session-dir", dir)
	}
	return args, nil
}

// piDefaultSessionDir returns the directory Pi saves a session for cwd in
// when no setting overrides it, so resolvePiSessionPath still finds it.
func piDefaultSessionDir(cwd string) (string, error) {
	abs, err := filepath.Abs(cwd)
	if err != nil {
		return "", fmt.Errorf("resolve pi session directory: %w", err)
	}
	// Pi drops one leading separator, then replaces separators and colons.
	if abs != "" && (abs[0] == '/' || abs[0] == '\\') {
		abs = abs[1:]
	}
	safe := strings.NewReplacer("/", "-", "\\", "-", ":", "-").Replace(abs)
	return filepath.Join(piDataDir(), "sessions", "--"+safe+"--"), nil
}

func piSupportsNoApprove(ctx context.Context, command string) bool {
	cacheKey := capabilityCacheKey(command)
	if cached, ok := piNoApproveSupport.Load(cacheKey); ok {
		return cached.(bool)
	}
	cmd := procutil.CommandContext(ctx, command, "--help")
	configureCapabilityProbe(ctx, cmd)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return false
	}
	supported := strings.Contains(string(output), "--no-approve")
	piNoApproveSupport.Store(cacheKey, supported)
	return supported
}

func (a *PiAgent) jsonSchemaExtension() string {
	if ext := strings.TrimSpace(a.JSONSchemaExtension); ext != "" {
		return ext
	}
	return config.DefaultPiJSONSchemaExtension
}

// ClassifyWithSchema runs a single constrained Pi invocation and returns the
// JSON document written by the pi-json-schema extension. The invocation disables
// builtin tools, extension discovery, skills, prompt templates, themes, context
// file discovery, and session persistence; only the explicit schema-output
// extension is loaded.
func (a *PiAgent) ClassifyWithSchema(
	ctx context.Context,
	repoPath, gitRef, prompt string,
	schema jsontext.Value,
	out io.Writer,
) (jsontext.Value, error) {
	tmpDir, err := os.MkdirTemp("", "roborev-pi-classify-*")
	if err != nil {
		return nil, fmt.Errorf("create temp classify dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	promptPath := filepath.Join(tmpDir, "prompt.md")
	if err := os.WriteFile(promptPath, []byte(prompt), 0o600); err != nil {
		return nil, fmt.Errorf("write classify prompt: %w", err)
	}
	outputPath := filepath.Join(tmpDir, "result.json")

	args := a.classifyArgs(promptPath, outputPath, schema)
	// Classification already runs with --no-session.
	untrustedArgs, err := a.piUntrustedCheckoutArgs(ctx, repoPath, false)
	if err != nil {
		return nil, err
	}
	args = append(args, untrustedArgs...)
	cmd := procutil.CommandContext(ctx, a.Command, args...)
	cmd.Dir = repoPath
	tracker := configureSubprocess(ctx, cmd)

	var stdoutBuf bytes.Buffer
	var stderrBuf bytes.Buffer
	if out != nil {
		sw := newSyncWriter(out)
		cmd.Stdout = io.MultiWriter(&stdoutBuf, sw)
		cmd.Stderr = io.MultiWriter(&stderrBuf, sw)
	} else {
		cmd.Stdout = &stdoutBuf
		cmd.Stderr = &stderrBuf
	}

	if err := proctrack.Run(ctx, cmd); err != nil {
		if ctxErr := contextProcessError(ctx, tracker, err, nil); ctxErr != nil {
			return nil, ctxErr
		}
		stderr := strings.TrimSpace(stderrBuf.String())
		if piMissingJSONSchemaExtension(stderr) {
			return nil, fmt.Errorf(
				"pi classifier failed: %w\nstderr: %s\n\nPi JSON Schema extension is required for classify_agent = \"pi\". Install it with: %s",
				err, stderr, piJSONSchemaInstallCommand)
		}
		return nil, fmt.Errorf("pi classifier failed: %w\nstderr: %s", err, stderr)
	}

	result, err := os.ReadFile(outputPath)
	if err != nil {
		return nil, piMissingOutputError(stdoutBuf.Bytes(), "classifier", err)
	}
	result = bytes.TrimSpace(result)
	if !jsontext.Value(result).IsValid() {
		return nil, fmt.Errorf("pi classifier output is not valid JSON: %q", string(result))
	}
	return jsontext.Value(result), nil
}

func (a *PiAgent) ReviewWithSchema(
	ctx context.Context,
	repoPath, gitRef, prompt string,
	schema jsontext.Value,
	out io.Writer,
) (jsontext.Value, error) {
	tmpDir, err := os.MkdirTemp("", "roborev-pi-review-*")
	if err != nil {
		return nil, fmt.Errorf("create temp structured review dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)
	promptPath := filepath.Join(tmpDir, "prompt.md")
	if err := os.WriteFile(promptPath, []byte(prompt), 0o600); err != nil {
		return nil, fmt.Errorf("write structured review prompt: %w", err)
	}
	outputPath := filepath.Join(tmpDir, "result.json")
	sessionPath := resolvePiSessionPath(a.SessionID)
	if a.SessionID != "" && sessionPath == "" {
		return nil, fmt.Errorf("pi session not found; cannot resume requested session")
	}
	agenticMode := effectiveAgentic(ctx, a.Agentic)
	// Planning and a --no-extensions launch argument disable discovered
	// extensions, so either way the schema extension is loaded explicitly,
	// even when the user installed it.
	readOnly := planningReadOnly(ctx)
	untrustedArgs, err := a.piUntrustedCheckoutArgs(ctx, repoPath, sessionPath == "")
	if err != nil {
		return nil, err
	}
	// Pi ignores an untrusted checkout's settings, so its package list does
	// not install the schema extension.
	settingsRepo := repoPath
	if untrustedCheckout(ctx) {
		settingsRepo = ""
	}
	schemaInstalled := !readOnly && !piDisablesExtensions(a.LaunchArgs) &&
		piSettingsInstallPackage(settingsRepo, a.jsonSchemaExtension())
	args := a.structuredReviewArgs(promptPath, outputPath, schema, agenticMode, sessionPath, schemaInstalled)
	if readOnly {
		// Disable discovered extensions; the explicit schema extension remains enabled.
		args = append(args, "--no-extensions")
	}
	args = append(args, untrustedArgs...)

	cmd := procutil.CommandContext(ctx, a.Command, args...)
	cmd.Dir = repoPath
	tracker := configureSubprocess(ctx, cmd)
	var stdoutBuf, stderrBuf bytes.Buffer
	if out != nil {
		sw := newSyncWriter(out)
		cmd.Stdout = io.MultiWriter(&stdoutBuf, sw)
		cmd.Stderr = io.MultiWriter(&stderrBuf, sw)
	} else {
		cmd.Stdout = &stdoutBuf
		cmd.Stderr = &stderrBuf
	}
	if err := proctrack.Run(ctx, cmd); err != nil {
		if ctxErr := contextProcessError(ctx, tracker, err, nil); ctxErr != nil {
			return nil, ctxErr
		}
		stderr := strings.TrimSpace(stderrBuf.String())
		if piMissingJSONSchemaExtension(stderr) {
			return nil, fmt.Errorf(
				"pi structured review failed: %w\nstderr: %s\n\nPi JSON Schema extension is required. Install it with: %s",
				err, stderr, piJSONSchemaInstallCommand,
			)
		}
		return nil, fmt.Errorf(
			"pi structured review failed: %w\nstderr: %s", err, stderr,
		)
	}
	result, err := os.ReadFile(outputPath)
	if err != nil {
		return nil, piMissingOutputError(stdoutBuf.Bytes(), "structured review", err)
	}
	result = bytes.TrimSpace(result)
	if !jsontext.Value(result).IsValid() || len(result) == 0 || result[0] != '{' {
		return nil, fmt.Errorf("pi structured review output is not a JSON object")
	}
	return jsontext.Value(result), nil
}

func piMissingJSONSchemaExtension(stderr string) bool {
	msg := strings.ToLower(stderr)
	if !strings.Contains(msg, "unknown option") && !strings.Contains(msg, "unrecognized option") {
		return false
	}
	return strings.Contains(msg, "--json-schema") ||
		strings.Contains(msg, "--json-output") ||
		strings.Contains(msg, "--json-fallback")
}

var _ StructuredReviewAgent = (*PiAgent)(nil)

func (a *PiAgent) Review(
	ctx context.Context,
	repoPath, commitSHA, prompt string,
	output io.Writer,
) (string, error) {
	// Write prompt to a temporary file to avoid command line length limits
	// and to properly handle special characters.
	promptPath, cleanup, err := createPromptFile("pi", prompt)
	if err != nil {
		return "", err
	}
	defer cleanup()

	sessionPath := resolvePiSessionPath(a.SessionID)
	if a.SessionID != "" && sessionPath == "" {
		return "", fmt.Errorf("pi session not found; cannot resume requested session")
	}
	agenticMode := effectiveAgentic(ctx, a.Agentic)
	args := a.buildArgs(sessionPath, agenticMode)
	if planningReadOnly(ctx) {
		args = append(args, "--no-extensions")
	}
	untrustedArgs, err := a.piUntrustedCheckoutArgs(ctx, repoPath, sessionPath == "")
	if err != nil {
		return "", err
	}
	args = append(args, untrustedArgs...)

	// Add the prompt file as an input argument (prefixed with @)
	// Pi treats @files as context/input.
	// Since the prompt contains the instructions, we pass it as a file.
	// But pi might expect instructions as text arguments.
	// The docs say: pi [options] [@files...] [messages...]
	// If we only provide @file, pi reads it. Does it treat it as a user message or context?
	// Usually @file is context.
	// We want the prompt to be the "message".
	// But if the prompt is huge, we can't pass it as an argument.
	// If we pass @file, pi loads the file.
	// We might need to add a small trigger message like "Follow the instructions in the attached file."
	args = append(args, "@"+promptPath, "Please follow the instructions in the attached file to review the code.")

	cmd := procutil.CommandContext(ctx, a.Command, args...)
	cmd.Dir = repoPath
	tracker := configureSubprocess(ctx, cmd)

	// Capture stdout for the result
	var stdoutBuf bytes.Buffer
	var stderrBuf bytes.Buffer

	// Stream stdout to output writer if provided
	if output != nil {
		sw := newSyncWriter(output)
		cmd.Stdout = io.MultiWriter(&stdoutBuf, sw)
		cmd.Stderr = io.MultiWriter(&stderrBuf, sw)
	} else {
		cmd.Stdout = &stdoutBuf
		cmd.Stderr = &stderrBuf
	}

	if err := proctrack.Run(ctx, cmd); err != nil {
		if ctxErr := contextProcessError(ctx, tracker, err, nil); ctxErr != nil {
			return "", ctxErr
		}
		return "", fmt.Errorf("pi failed: %w\nstderr: %s", err, stderrBuf.String())
	}

	result := stdoutBuf.String()
	if result == "" {
		if stderrBuf.Len() > 0 {
			return stderrBuf.String(), nil
		}
		return "No review output generated", nil
	}

	stream, parseErr := parsePiJSON(strings.NewReader(result))
	if parseErr != nil {
		return "", parseErr
	}
	if err := stream.err(); err != nil {
		return "", fmt.Errorf("pi failed: %w", err)
	}
	parsed := stream.Text
	if parsed == "" {
		if stderrBuf.Len() > 0 {
			return stderrBuf.String(), nil
		}
		return "No review output generated", nil
	}
	return parsed, nil
}

// piNpmPackageName returns the package name of an "npm:" pi package source,
// without its version, or "" for any other kind of source.
func piNpmPackageName(source string) string {
	name, ok := strings.CutPrefix(strings.TrimSpace(source), "npm:")
	if !ok {
		return ""
	}
	// A scoped name starts with "@", so only a later "@" starts the version.
	if i := strings.LastIndex(name, "@"); i > 0 {
		name = name[:i]
	}
	return name
}

// piDisablesExtensions reports whether args turn off pi's extension
// discovery. Explicit --extension paths still load when it is off.
func piDisablesExtensions(args []string) bool {
	return slices.Contains(args, "--no-extensions") || slices.Contains(args, "-ne")
}

// piSettingsInstallPackage reports whether the user's global pi settings, or
// the repository's own, install the npm package that source names, at any
// version. pi loads installed packages itself, and two copies of an extension
// conflict over the flags they register.
func piSettingsInstallPackage(repoPath, source string) bool {
	name := piNpmPackageName(source)
	if name == "" {
		return false
	}
	paths := []string{filepath.Join(piDataDir(), "settings.json")}
	if repoPath != "" {
		paths = append(paths, filepath.Join(repoPath, ".pi", "settings.json"))
	}
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var settings struct {
			Packages []jsontext.Value `json:"packages"`
		}
		if json.Unmarshal(data, &settings) != nil {
			continue
		}
		for _, raw := range settings.Packages {
			var installed string
			if json.Unmarshal(raw, &installed) != nil {
				var entry struct {
					Source string `json:"source"`
				}
				if json.Unmarshal(raw, &entry) != nil {
					continue
				}
				installed = entry.Source
			}
			if piNpmPackageName(installed) == name {
				return true
			}
		}
	}
	return false
}

func piDataDir() string {
	if dir := os.Getenv("PI_CODING_AGENT_DIR"); dir != "" {
		return dir
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".pi", "agent")
}

func resolvePiSessionPath(sessionID string) string {
	if sessionID == "" {
		return ""
	}
	matches, err := filepath.Glob(filepath.Join(piDataDir(), "sessions", "*", "*_"+sessionID+".jsonl"))
	if err != nil || len(matches) == 0 {
		return ""
	}
	return matches[0]
}

// piStream is what a Pi --mode json event stream reports.
type piStream struct {
	Text string // latest assistant text
	// Error is the provider error on the final assistant message. Pi exits 0
	// after a provider rejects a request, so this is the only failure signal.
	Error string
}

// err returns the provider error that ended the stream, if any.
func (s piStream) err() error {
	if s.Error == "" {
		return nil
	}
	return fmt.Errorf("pi provider error: %s", s.Error)
}

func parsePiJSON(r io.Reader) (piStream, error) {
	var stream piStream
	if err := scanStreamJSONLines(r, nil, stream.observe); err != nil {
		return stream, fmt.Errorf("read pi stream: %w", err)
	}
	return stream, nil
}

func (s *piStream) observe(line string) error {
	var ev struct {
		Type    string `json:"type"`
		Message struct {
			Role    string `json:"role"`
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text,omitempty"`
			} `json:"content"`
			StopReason   string `json:"stopReason"`
			ErrorMessage string `json:"errorMessage"`
		} `json:"message"`
	}
	if err := json.Unmarshal([]byte(line), &ev); err != nil {
		return nil
	}
	if ev.Message.Role != "assistant" {
		return nil
	}
	if ev.Type == "message_end" {
		// A later message, such as a successful retry, clears the error.
		s.Error = ""
		if ev.Message.StopReason == "error" {
			s.Error = strings.TrimSpace(ev.Message.ErrorMessage)
			if s.Error == "" {
				s.Error = "request failed without an error message"
			}
		}
	}
	var parts []string
	for _, item := range ev.Message.Content {
		if item.Type == "text" && item.Text != "" {
			parts = append(parts, item.Text)
		}
	}
	if len(parts) > 0 {
		s.Text = strings.Join(parts, "\n")
	}
	return nil
}

// piMissingOutputError explains why a Pi run that exited 0 wrote no
// structured output. A provider error in the event stream is the usual cause.
func piMissingOutputError(stdout []byte, label string, readErr error) error {
	if stream, _ := parsePiJSON(bytes.NewReader(stdout)); stream.err() != nil {
		return fmt.Errorf("pi %s failed: %w", label, stream.err())
	}
	return fmt.Errorf("read pi %s output: %w", label, readErr)
}

func init() {
	Register(NewPiAgent(""))
}

var _ SchemaAgent = (*PiAgent)(nil)
