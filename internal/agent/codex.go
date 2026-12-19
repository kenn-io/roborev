package agent

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/procutil"
)

// CodexAgent runs code reviews using the Codex CLI
type CodexAgent struct {
	Command                   string         // The codex command to run (default: "codex")
	Model                     string         // Model to use (e.g., "o3", "o4-mini")
	Reasoning                 ReasoningLevel // Reasoning level for the agent
	Agentic                   bool           // Whether agentic mode is enabled (allow file edits)
	SessionID                 string         // Existing session/thread ID to resume
	SuppressSkillInstructions bool           // Whether to suppress Codex skill instructions
	IgnoreUserConfig          bool           // Whether to pass --ignore-user-config
	ConfigOverrides           []string       // Extra `-c key=value` overrides injected from roborev config
	providerEnvKey            string         // Environment variable holding the selected provider credential
	omitThreadSource          bool           // True when this Codex CLI rejects --thread-source
	userAuthOverrides         []string       // Sign-in keys forwarded from the ignored user config
	sandbox                   *CodexSandbox
}

const (
	codexDangerousFlag         = "--dangerously-bypass-approvals-and-sandbox"
	codexAutoApproveFlag       = "--full-auto"
	codexIgnoreUserConfigFlag  = "--ignore-user-config"
	codexThreadSourceFlag      = "--thread-source"
	codexThreadSourceRoborev   = "roborev"
	codexDisableSkillsConfig   = "skills.include_instructions=false"
	codexReadOnlySandboxConfig = `sandbox_mode="read-only"`
	// codexDisableHooksConfig turns off Codex lifecycle hooks from the user's
	// ~/.codex/hooks.json and the reviewed repo's .codex/hooks.json. A Stop
	// hook that blocks until the agent writes a file can never be satisfied in
	// a read-only review: Codex starts another turn each time it is blocked, so
	// the review repeats its result until the job times out.
	codexDisableHooksConfig = "features.hooks=false"
)

var (
	codexDangerousSupport        capabilityCache
	codexAutoApproveSupport      capabilityCache
	codexIgnoreUserConfigSupport capabilityCache
	codexThreadSourceSupport     capabilityCache
)

// errNoCodexJSON indicates no valid codex --json events were parsed.
var errNoCodexJSON = errors.New("no valid codex --json events parsed from output")

// errCodexStreamFailed indicates codex emitted a failure event in the JSON stream.
var errCodexStreamFailed = errors.New("codex stream reported failure")

// NewCodexAgent creates a new Codex agent with standard reasoning
func NewCodexAgent(command string) *CodexAgent {
	if command == "" {
		command = "codex"
	}
	return &CodexAgent{Command: command, Reasoning: ReasoningStandard}
}

func (a *CodexAgent) clone(opts ...agentCloneOption) *CodexAgent {
	cfg := newAgentCloneConfig(
		a.Command,
		a.Model,
		a.Reasoning,
		a.Agentic,
		a.SessionID,
		opts...,
	)
	return &CodexAgent{
		Command:                   cfg.Command,
		Model:                     cfg.Model,
		Reasoning:                 cfg.Reasoning,
		Agentic:                   cfg.Agentic,
		SessionID:                 cfg.SessionID,
		SuppressSkillInstructions: a.SuppressSkillInstructions,
		IgnoreUserConfig:          a.IgnoreUserConfig,
		ConfigOverrides:           a.ConfigOverrides,
		providerEnvKey:            a.providerEnvKey,
		omitThreadSource:          a.omitThreadSource,
		userAuthOverrides:         a.userAuthOverrides,
		sandbox:                   a.sandbox,
	}
}

// WithReasoning returns a copy of the agent with the specified reasoning level
func (a *CodexAgent) WithReasoning(level ReasoningLevel) Agent {
	return a.clone(withClonedReasoning(level))
}

// WithAgentic returns a copy of the agent configured for agentic mode.
func (a *CodexAgent) WithAgentic(agentic bool) Agent {
	return a.clone(withClonedAgentic(agentic))
}

// WithModel returns a copy of the agent configured to use the specified model.
func (a *CodexAgent) WithModel(model string) Agent {
	if model == "" {
		return a
	}
	return a.clone(withClonedModel(model))
}

// WithProvider selects a daemon-owned Codex provider profile for this job.
func (a *CodexAgent) WithProvider(provider string, cfg config.CodexConfig) (*CodexAgent, error) {
	if a.sandbox != nil {
		return nil, errors.New("codex provider profiles are unavailable with the isolated credential route")
	}
	profile, err := cfg.ProviderProfile(provider)
	if err != nil {
		return nil, err
	}
	if profile.EnvKey != "" && strings.TrimSpace(os.Getenv(profile.EnvKey)) == "" {
		return nil, fmt.Errorf("codex provider %q requires the %s environment variable", provider, profile.EnvKey)
	}
	overrides, err := cfg.ProviderOverrideArgs(provider)
	if err != nil {
		return nil, err
	}
	clone := a.clone()
	clone.ConfigOverrides = make([]string, 0, len(a.ConfigOverrides)+len(overrides))
	for _, override := range a.ConfigOverrides {
		if !strings.HasPrefix(override, "model_provider=") && !strings.HasPrefix(override, "model_catalog_json=") {
			clone.ConfigOverrides = append(clone.ConfigOverrides, override)
		}
	}
	clone.ConfigOverrides = append(clone.ConfigOverrides, overrides...)
	clone.providerEnvKey = profile.EnvKey
	return clone, nil
}

// WithSessionID returns a copy of the agent configured to resume a prior session.
func (a *CodexAgent) WithSessionID(sessionID string) Agent {
	return a.clone(withClonedSessionID(sessionID))
}

// WithCommand returns a copy of the agent that runs command.
func (a *CodexAgent) WithCommand(command string) Agent {
	return a.clone(withClonedCommand(command))
}

// WithCodexSkillsDisabled returns a copy of agent with Codex skill instructions
// suppressed when the agent is Codex.
func WithCodexSkillsDisabled(a Agent, disabled bool) Agent {
	codexAgent, ok := a.(*CodexAgent)
	if !ok {
		return a
	}
	clone := *codexAgent
	clone.SuppressSkillInstructions = disabled
	return &clone
}

// WithCodexUserConfigIgnored returns a copy of agent configured to ignore the
// Codex user config when the agent is Codex.
func WithCodexUserConfigIgnored(a Agent, ignored bool) Agent {
	codexAgent, ok := a.(*CodexAgent)
	if !ok {
		return a
	}
	clone := *codexAgent
	clone.IgnoreUserConfig = ignored
	return &clone
}

// codexReasoningEffort maps ReasoningLevel to codex-specific effort values
func (a *CodexAgent) codexReasoningEffort() string {
	switch a.Reasoning {
	case ReasoningMaximum:
		if codexModelSupportsMaxReasoning(a.Model) {
			return "max"
		}
		return "xhigh"
	case ReasoningXHigh:
		return "xhigh"
	case ReasoningThorough, ReasoningHigh:
		return "high"
	case ReasoningMedium:
		return "medium"
	case ReasoningFast, ReasoningLow:
		return "low"
	case ReasoningMax:
		return "max"
	default:
		return "" // use codex default
	}
}

func codexModelSupportsMaxReasoning(model string) bool {
	switch model {
	case "gpt-5.6-sol", "gpt-5.6-terra", "gpt-5.6-luna":
		return true
	default:
		return false
	}
}

func (a *CodexAgent) Name() string {
	return "codex"
}

func (a *CodexAgent) CommandName() string {
	return a.Command
}

func (a *CodexAgent) CommandLine() string {
	agenticMode := a.Agentic || AllowUnsafeAgents()
	return a.commandLine(agenticMode, CodexSandboxDisabled())
}

// PlanningCommandLine returns Codex's representative read-only planning command.
func (a *CodexAgent) PlanningCommandLine() string {
	return a.commandLine(false, false)
}

func (a *CodexAgent) commandLine(agenticMode, sandboxBroken bool) string {
	args := a.commandArgs(codexArgOptions{
		agenticMode:   agenticMode,
		autoApprove:   !agenticMode,
		sandboxBroken: sandboxBroken,
		preview:       true,
	}, runtime.GOOS)
	return a.Command + " " + strings.Join(args, " ")
}

func (a *CodexAgent) buildArgs(
	repoPath string,
	agenticMode, autoApprove, sandboxBroken bool,
) []string {
	return a.buildArgsWithSchema(
		repoPath, agenticMode, autoApprove, sandboxBroken, "",
	)
}

func (a *CodexAgent) buildArgsWithSchema(
	repoPath string,
	agenticMode, autoApprove, sandboxBroken bool,
	schemaPath string,
) []string {
	return a.commandArgs(codexArgOptions{
		repoPath:      repoPath,
		agenticMode:   agenticMode,
		autoApprove:   autoApprove,
		sandboxBroken: sandboxBroken,
		schemaPath:    schemaPath,
	}, runtime.GOOS)
}

type codexArgOptions struct {
	repoPath      string
	agenticMode   bool
	autoApprove   bool
	sandboxBroken bool
	preview       bool
	schemaPath    string
}

func (a *CodexAgent) commandArgs(opts codexArgOptions, goos string) []string {
	// Hooks are for interactive and agentic sessions. Decide before the nono
	// sandbox forces agentic mode, so sandboxed reviews also skip them.
	disableHooks := !opts.agenticMode
	if a.sandbox != nil {
		opts.agenticMode, opts.autoApprove = true, false
	}
	ignoreUserConfig := a.IgnoreUserConfig && a.sandbox == nil
	args := []string{"exec"}
	if a.SessionID != "" {
		args = append(args, "resume")
	}
	args = append(args, "--json")
	if !a.omitThreadSource {
		args = append(args, codexThreadSourceFlag, codexThreadSourceRoborev)
	}
	if ignoreUserConfig {
		args = append(args, codexIgnoreUserConfigFlag)
	}
	if goos == "windows" && ignoreUserConfig && opts.autoApprove && !opts.agenticMode && !opts.sandboxBroken {
		// Ignoring user config also drops the native Windows sandbox selection.
		// Supply a default before user overrides so an explicit unelevated
		// setting still wins. The read-only policy is set separately below.
		args = append(args, "-c", `windows.sandbox="elevated"`)
	}
	if ignoreUserConfig {
		// Ignoring user config also drops where the Codex login is stored.
		// Like the Windows default, these go before user overrides so an
		// explicit [agent.codex.config] setting still wins.
		for _, override := range a.userAuthOverrides {
			args = append(args, "-c", override)
		}
	}
	// User-provided overrides go before roborev's own -c flags so roborev's
	// safety settings (skills, sandbox, reasoning) win on any key conflict.
	for _, override := range a.ConfigOverrides {
		args = append(args, "-c", override)
	}
	if a.sandbox != nil {
		args = append(args, "-c", `web_search="disabled"`, "-c", `model_provider="roborev-route"`)
	}
	if opts.agenticMode {
		args = append(args, codexDangerousFlag)
	}
	if opts.autoApprove {
		if opts.sandboxBroken {
			// --full-auto still uses bwrap internally, so we
			// need the full bypass flag on broken systems.
			args = append(args, codexDangerousFlag)
		} else if a.SessionID != "" {
			args = append(args, "-c", codexReadOnlySandboxConfig)
		} else {
			args = append(args, "--sandbox", "read-only")
		}
	}
	if a.SessionID == "" && !opts.preview {
		args = append(args, "-C", opts.repoPath)
	}
	if a.Model != "" {
		args = append(args, "-m", a.Model)
	}
	if a.SuppressSkillInstructions {
		args = append(args, "-c", codexDisableSkillsConfig)
	}
	if disableHooks {
		args = append(args, "-c", codexDisableHooksConfig)
	}
	if effort := a.codexReasoningEffort(); effort != "" {
		args = append(args, "-c", fmt.Sprintf(`model_reasoning_effort="%s"`, effort))
	}
	if opts.schemaPath != "" {
		args = append(args, "--output-schema", opts.schemaPath)
	}
	if a.SessionID != "" {
		args = append(args, a.SessionID)
	}
	if !opts.preview {
		// "-" must come after all flags to read prompt from stdin
		// This avoids Windows command line length limits (~32KB)
		args = append(args, "-")
	}
	return args
}

// codexUserAuthWarnings holds the config problems already logged, so a broken
// Codex config warns once instead of on every review.
var codexUserAuthWarnings sync.Map

func warnCodexUserAuthOnce(msg string) {
	if _, seen := codexUserAuthWarnings.LoadOrStore(msg, struct{}{}); !seen {
		log.Print(msg)
	}
}

// codexUserAuthOverrides returns the sign-in settings from the Codex user
// config that --ignore-user-config would otherwise drop. A config that cannot
// be read is logged and skipped so the review still runs with Codex defaults.
func codexUserAuthOverrides() []string {
	codexHome, err := config.CodexHomeDir()
	if err != nil {
		warnCodexUserAuthOnce(fmt.Sprintf("codex: cannot locate Codex config to forward sign-in settings: %v", err))
		return nil
	}
	overrides, err := config.CodexUserAuthOverrideArgs(codexHome)
	if err != nil {
		warnCodexUserAuthOnce(fmt.Sprintf("codex: cannot read sign-in settings from Codex config: %v", err))
		return nil
	}
	return overrides
}

func codexSupportsDangerousFlag(ctx context.Context, command string, ignoreUserConfig bool) (bool, error) {
	cacheKey := codexSupportCacheKey(command, ignoreUserConfig)
	if cached, ok := codexDangerousSupport.Load(cacheKey); ok {
		return cached.(bool), nil
	}
	cmd := procutil.CommandContext(ctx, command, codexExecHelpArgs(ignoreUserConfig)...)
	configureCapabilityProbe(ctx, cmd)
	output, err := cmd.CombinedOutput()
	supported := strings.Contains(string(output), codexDangerousFlag)
	if err != nil && !supported {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return false, ctxErr
		}
		return false, fmt.Errorf("check %s exec --help: %w: %s", command, err, output)
	}
	codexDangerousSupport.Store(cacheKey, supported)
	return supported, nil
}

// codexSupportsNonInteractive checks that codex supports --sandbox,
// needed for non-agentic review mode (--sandbox read-only).
func codexSupportsNonInteractive(ctx context.Context, command string, ignoreUserConfig bool) (bool, error) {
	cacheKey := codexSupportCacheKey(command, ignoreUserConfig)
	if cached, ok := codexAutoApproveSupport.Load(cacheKey); ok {
		return cached.(bool), nil
	}
	cmd := procutil.CommandContext(ctx, command, codexExecHelpArgs(ignoreUserConfig)...)
	configureCapabilityProbe(ctx, cmd)
	output, err := cmd.CombinedOutput()
	supported := strings.Contains(string(output), "--sandbox")
	if err != nil && !supported {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return false, ctxErr
		}
		return false, fmt.Errorf("check %s exec --help: %w: %s", command, err, output)
	}
	codexAutoApproveSupport.Store(cacheKey, supported)
	return supported, nil
}

func codexSupportCacheKey(command string, ignoreUserConfig bool) capabilityProbeKey {
	key := capabilityCacheKey(command)
	key.ignoreUserConfig = ignoreUserConfig
	return key
}

func codexExecHelpArgs(ignoreUserConfig bool) []string {
	args := []string{"exec"}
	if ignoreUserConfig {
		args = append(args, codexIgnoreUserConfigFlag)
	}
	return append(args, "--help")
}

// codexSupportsIgnoreUserConfig checks whether codex exec supports
// --ignore-user-config, which is not available in older Codex CLIs.
// Only treats the flag as supported when codex exits cleanly with the
// flag at the exec position — falling back to plain --help would
// produce false positives if the flag is listed globally but rejected
// in the exec subcommand.
func codexSupportsIgnoreUserConfig(ctx context.Context, command string) (bool, error) {
	cacheKey := capabilityCacheKey(command)
	if cached, ok := codexIgnoreUserConfigSupport.Load(cacheKey); ok {
		return cached.(bool), nil
	}

	cmd := procutil.CommandContext(ctx, command, "exec", codexIgnoreUserConfigFlag, "--help")
	configureCapabilityProbe(ctx, cmd)
	output, err := cmd.CombinedOutput()
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return false, ctxErr
		}
		codexIgnoreUserConfigSupport.Store(cacheKey, false)
		return false, nil
	}
	supported := strings.Contains(string(output), codexIgnoreUserConfigFlag)
	codexIgnoreUserConfigSupport.Store(cacheKey, supported)
	return supported, nil
}

// codexSupportsThreadSource reports whether `codex exec` accepts
// --thread-source at the exec position. Older CLIs reject the flag.
func codexSupportsThreadSource(
	ctx context.Context, command string, ignoreUserConfig bool,
) (bool, error) {
	cacheKey := codexSupportCacheKey(command, ignoreUserConfig)
	if cached, ok := codexThreadSourceSupport.Load(cacheKey); ok {
		return cached.(bool), nil
	}

	args := []string{"exec"}
	if ignoreUserConfig {
		args = append(args, codexIgnoreUserConfigFlag)
	}
	args = append(args, codexThreadSourceFlag, codexThreadSourceRoborev, "--help")
	cmd := procutil.CommandContext(ctx, command, args...)
	configureCapabilityProbe(ctx, cmd)
	output, err := cmd.CombinedOutput()
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return false, ctxErr
		}
		codexThreadSourceSupport.Store(cacheKey, false)
		return false, nil
	}
	supported := strings.Contains(string(output), codexThreadSourceFlag)
	codexThreadSourceSupport.Store(cacheKey, supported)
	return supported, nil
}

func (a *CodexAgent) Review(ctx context.Context, repoPath, commitSHA, prompt string, output io.Writer) (string, error) {
	return a.review(ctx, repoPath, commitSHA, prompt, "", output)
}

func (a *CodexAgent) review(
	ctx context.Context,
	repoPath, commitSHA, prompt, schemaPath string,
	output io.Writer,
) (string, error) {
	sandboxBroken := CodexSandboxDisabled()
	if planningReadOnly(ctx) && a.sandbox != nil {
		return "", fmt.Errorf("planning requires the Codex read-only sandbox; agentic sandbox is configured")
	}
	if a.sandbox != nil && a.SessionID != "" {
		return "", fmt.Errorf("sandboxed Codex cannot resume a session with a fresh CODEX_HOME")
	}
	if planningReadOnly(ctx) && sandboxBroken {
		return "", fmt.Errorf("planning requires the Codex read-only sandbox; sandbox is disabled")
	}
	agenticMode := effectiveAgentic(ctx, a.Agentic)
	runAgent := a
	if a.sandbox != nil {
		// The wrapped command starts in a private directory.
		if !filepath.IsAbs(a.Command) || !filepath.IsAbs(repoPath) || !filepath.IsAbs(a.sandbox.Job.WorkDir) {
			return "", fmt.Errorf("sandbox Codex command, repo, and work dir must be absolute")
		}
	}
	// Codex loads .codex/config.toml from a project its user config trusts,
	// and a linked worktree inherits the trust of its main repository. That
	// file can start MCP servers, so an untrusted checkout must not get the
	// user config's trust list.
	untrusted := a.sandbox == nil && untrustedCheckout(ctx)
	if untrusted && !runAgent.IgnoreUserConfig {
		clone := *runAgent
		clone.IgnoreUserConfig = true
		runAgent = &clone
	}
	if a.sandbox == nil && runAgent.IgnoreUserConfig {
		supported, err := codexSupportsIgnoreUserConfig(ctx, a.Command)
		if err != nil {
			return "", err
		}
		if !supported && untrusted {
			return "", fmt.Errorf("codex does not support %s, which reviews of an untrusted checkout require; upgrade codex", codexIgnoreUserConfigFlag)
		}
		if !supported {
			clone := *runAgent
			clone.IgnoreUserConfig = false
			runAgent = &clone
		} else if overrides := codexUserAuthOverrides(); len(overrides) > 0 {
			clone := *runAgent
			clone.userAuthOverrides = overrides
			runAgent = &clone
		}
	}

	// Sandboxed Codex skips host-side capability probes.
	if a.sandbox == nil {
		threadSourceOK, err := codexSupportsThreadSource(
			ctx, runAgent.Command, runAgent.IgnoreUserConfig,
		)
		if err != nil {
			return "", err
		}
		if !threadSourceOK {
			clone := *runAgent
			clone.omitThreadSource = true
			runAgent = &clone
		}
	}

	if agenticMode && a.sandbox == nil {
		supported, err := codexSupportsDangerousFlag(ctx, a.Command, runAgent.IgnoreUserConfig)
		if err != nil {
			return "", MarkUnavailable(err)
		}
		if !supported {
			return "", fmt.Errorf("codex does not support %s; upgrade codex or disable allow_unsafe_agents", codexDangerousFlag)
		}
	}

	// Non-agentic reviews use Codex's read-only sandbox.
	autoApprove := false
	if !agenticMode && a.sandbox == nil {
		supported, err := codexSupportsNonInteractive(ctx, a.Command, runAgent.IgnoreUserConfig)
		if err != nil {
			return "", MarkUnavailable(err)
		}
		if !supported {
			return "", fmt.Errorf("codex version too old for non-interactive execution; upgrade codex or use --agentic")
		}
		autoApprove = true
	}

	// Use codex exec with --json for JSONL streaming output
	// The prompt is piped via stdin using "-" to avoid command line length limits on Windows
	if sandboxBroken && autoApprove {
		log.Printf("codex: sandbox disabled via config, using %s", codexAutoApproveFlag)
	}
	args := runAgent.buildArgsWithSchema(
		repoPath, agenticMode, autoApprove, sandboxBroken, schemaPath,
	)
	command := a.Command
	var env []string
	var cancel func() error
	if a.sandbox != nil {
		job, cleanup, err := a.sandbox.prepare(repoPath)
		if err != nil {
			return "", err
		}
		defer cleanup()
		wrapped, wrappedEnv, cleanup, err := job.Command(ctx, append([]string{"/bin/sh", "-c", `exec "$0" "$@" -c "model_providers.roborev-route.base_url=\"$CODEX_BASE_URL\""`, command}, args...))
		if err != nil {
			return "", err
		}
		defer cleanup()
		command, args, env = wrapped[0], wrapped[1:], wrappedEnv
		cancel = func() error { cleanup(); return nil }
	}
	stdoutDiagnostics := newCodexDiagnosticCapture()

	runResult, runErr := runStreamingCLI(ctx, streamingCLISpec{
		Name:         "codex",
		Command:      command,
		Args:         args,
		Env:          env,
		Cancel:       cancel,
		Dir:          repoPath,
		Stdin:        strings.NewReader(prompt),
		Output:       output,
		StreamStderr: true,
		Redact:       []string{os.Getenv(a.providerEnvKey)},
		Parse: func(r io.Reader, sw *syncWriter) (string, error) {
			return a.parseStreamJSON(io.TeeReader(r, stdoutDiagnostics), sw, schemaPath != "")
		},
	})
	runResult.Stdout = stdoutDiagnostics.String()
	if runErr != nil {
		return "", MarkUnavailable(runErr)
	}

	if runResult.WaitErr != nil {
		if errors.Is(runResult.ParseErr, errNoCodexJSON) {
			return "", markCodexNoJSONUnavailable(
				formatCodexNoJSONWaitError(runResult), runResult.Stderr, stdoutDiagnostics,
			)
		}
		return "", formatStreamingCLIWaitError("codex", runResult, runResult.Stderr)
	}

	if runResult.ParseErr != nil {
		if errors.Is(runResult.ParseErr, errNoCodexJSON) {
			return "", markCodexNoJSONUnavailable(
				formatCodexNoJSONError(runResult), runResult.Stderr, stdoutDiagnostics,
			)
		}
		return "", runResult.ParseErr
	}

	if runResult.Result == "" {
		return "No review output generated", nil
	}

	return runResult.Result, nil
}

const codexDiagnosticClassificationChunk = 4096

type codexDiagnosticCapture struct {
	rendered       strings.Builder
	tail           string
	classification LimitClassification
}

func newCodexDiagnosticCapture() *codexDiagnosticCapture {
	return &codexDiagnosticCapture{}
}

func (c *codexDiagnosticCapture) Write(p []byte) (int, error) {
	written := len(p)
	_, _ = c.rendered.Write(p)

	for len(p) > 0 {
		chunkLen := min(len(p), codexDiagnosticClassificationChunk)
		c.classifyChunk(string(p[:chunkLen]))
		p = p[chunkLen:]
	}
	return written, nil
}

func (c *codexDiagnosticCapture) classifyChunk(chunk string) {
	window := c.tail + chunk
	c.classification = preferLimitClassification(
		c.classification,
		ClassifyLimit("codex", window),
	)

	overlap := maxLimitRuleSubstringLength("codex") - 1
	if overlap <= 0 || len(window) <= overlap {
		c.tail = window
		return
	}
	c.tail = window[len(window)-overlap:]
}

func (c *codexDiagnosticCapture) String() string {
	return c.rendered.String()
}

func (c *codexDiagnosticCapture) Classification() LimitClassification {
	return c.classification
}

func markCodexNoJSONUnavailable(
	err error,
	stderr string,
	stdoutDiagnostics *codexDiagnosticCapture,
) error {
	classification := preferLimitClassification(
		stdoutDiagnostics.Classification(),
		ClassifyLimit("codex", stderr),
	)
	return MarkUnavailable(WithLimitClassification(err, classification))
}

func maxLimitRuleSubstringLength(agentName string) int {
	maxLength := 0
	for _, rule := range defaultLimitRules {
		if limitRuleAppliesToAgent(rule, agentName) && len(rule.Substring) > maxLength {
			maxLength = len(rule.Substring)
		}
	}
	return maxLength
}

func preferLimitClassification(current, candidate LimitClassification) LimitClassification {
	priority := func(kind LimitKind) int {
		switch kind {
		case LimitKindQuota:
			return 4
		case LimitKindSession:
			return 3
		case LimitKindPermanent:
			return 2
		case LimitKindTransient:
			return 1
		default:
			return 0
		}
	}
	if priority(candidate.Kind) > priority(current.Kind) {
		candidate.Message = ""
		return candidate
	}
	return current
}

func formatCodexNoJSONWaitError(runResult streamingCLIResult) error {
	return fmt.Errorf(
		"codex failed: %w (parse error: %w)%s",
		runResult.WaitErr,
		errNoCodexJSON,
		codexNoJSONDiagnostics(runResult),
	)
}

func formatCodexNoJSONError(runResult streamingCLIResult) error {
	return fmt.Errorf(
		"codex CLI did not emit valid --json events; upgrade codex or check CLI compatibility: %w%s",
		errNoCodexJSON,
		codexNoJSONDiagnostics(runResult),
	)
}

func codexNoJSONDiagnostics(runResult streamingCLIResult) string {
	var detail strings.Builder
	if stderr := runResult.Stderr; stderr != "" {
		fmt.Fprintf(&detail, "\nstderr: %s", stderr)
	}
	if stdout := runResult.Stdout; stdout != "" {
		fmt.Fprintf(&detail, "\nstdout: %s", stdout)
	}
	return detail.String()
}

func (a *CodexAgent) ReviewWithSchema(
	ctx context.Context,
	repoPath, gitRef, prompt string,
	schema jsontext.Value,
	out io.Writer,
) (jsontext.Value, error) {
	schemaFile, err := os.CreateTemp(a.schemaDir(), "roborev-codex-review-schema-*.json")
	if err != nil {
		return nil, fmt.Errorf("create codex review schema: %w", err)
	}
	schemaPath := schemaFile.Name()
	defer os.Remove(schemaPath)
	if _, err := schemaFile.Write(schema); err != nil {
		schemaFile.Close()
		return nil, fmt.Errorf("write codex review schema: %w", err)
	}
	if err := schemaFile.Close(); err != nil {
		return nil, fmt.Errorf("close codex review schema: %w", err)
	}
	result, err := a.review(
		ctx, repoPath, gitRef, prompt, schemaPath, out,
	)
	if err != nil {
		return nil, err
	}
	trimmed := strings.TrimSpace(result)
	if !jsontext.Value(trimmed).IsValid() || !strings.HasPrefix(trimmed, "{") {
		return nil, fmt.Errorf("codex structured review output is not a JSON object")
	}
	return jsontext.Value(trimmed), nil
}

var _ StructuredReviewAgent = (*CodexAgent)(nil)

// codexEvent represents a top-level event in codex's --json JSONL output.
type codexEvent struct {
	Type    string `json:"type"`
	Message string `json:"message,omitempty"`
	Error   struct {
		Message string `json:"message,omitempty"`
	} `json:"error,omitempty"`
	Item struct {
		ID      string `json:"id,omitempty"`
		Type    string `json:"type,omitempty"`
		Text    string `json:"text,omitempty"`
		Command string `json:"command,omitempty"`
		Status  string `json:"status,omitempty"`
	} `json:"item,omitempty"`
}

func isCodexEventType(eventType string) bool {
	return eventType == "error" ||
		strings.HasPrefix(eventType, "thread.") ||
		strings.HasPrefix(eventType, "turn.") ||
		strings.HasPrefix(eventType, "item.")
}

func isCodexToolEvent(ev codexEvent) bool {
	if ev.Type != "item.started" &&
		ev.Type != "item.updated" &&
		ev.Type != "item.completed" {
		return false
	}
	switch ev.Item.Type {
	case "command_execution", "file_change":
		return true
	default:
		return false
	}
}

func codexFailureEventError(ev codexEvent) error {
	var fallback string
	switch ev.Type {
	case "turn.failed":
		fallback = "turn failed"
	case "error":
		fallback = "stream error"
	default:
		return nil
	}
	msg := ev.Error.Message
	if msg == "" {
		msg = ev.Message
	}
	if msg == "" {
		return fmt.Errorf("%w: %s", errCodexStreamFailed, fallback)
	}
	return fmt.Errorf("%w: %s%s", errCodexStreamFailed, msg, codexMissingAuthHint(msg))
}

// codexMissingAuthMarker is the wording of the 401 Codex receives when it
// sends no credentials at all, for example because the login is stored in the
// OS keyring but Codex is looking for ~/.codex/auth.json.
const codexMissingAuthMarker = "missing bearer or basic authentication"

func codexMissingAuthHint(msg string) string {
	if !strings.Contains(strings.ToLower(msg), codexMissingAuthMarker) {
		return ""
	}
	return " (Codex found no login for this review: check `codex login status`" +
		" in the daemon's environment. If the login is stored in the OS" +
		` keyring, set cli_auth_credentials_store = "keyring" in` +
		" $CODEX_HOME/config.toml or under [agent.codex.config])"
}

// parseStreamJSON parses codex's --json JSONL output and extracts review text.
// Codex emits events like thread.started, turn.started, item.completed (with agent_message),
// and turn.completed. The agent_message items contain the actual review text.
// With finalMessageOnly, only the last agent_message after the last tool event
// counts: --output-schema constrains Codex's final response, and earlier
// messages are free-form.
func (a *CodexAgent) parseStreamJSON(r io.Reader, sw *syncWriter, finalMessageOnly bool) (string, error) {
	var validEventsParsed bool
	agentMessages := newTrailingReviewText()
	var streamFailure error
	var turnFailed bool

	err := scanStreamJSONLines(r, sw, func(line string) error {
		var ev codexEvent
		if jsonErr := json.Unmarshal([]byte(line), &ev); jsonErr == nil {
			if isCodexEventType(ev.Type) {
				validEventsParsed = true

				if streamFailure == nil ||
					(ev.Type == "turn.failed" && (ev.Error.Message != "" || ev.Message != "")) {
					streamFailure = codexFailureEventError(ev)
				}
				switch ev.Type {
				case "turn.failed":
					turnFailed = true
				case "turn.completed":
					// Codex reports reconnect attempts as error events and
					// keeps the turn running. Only turn.failed is terminal,
					// so a completed turn has recovered from earlier errors.
					if !turnFailed {
						streamFailure = nil
					}
				}

				if isCodexToolEvent(ev) {
					// The persisted review is defined as the assistant text
					// after the last tool event in the stream.
					agentMessages.ResetAfterTool()
				}

				// Collect agent_message text from completed/updated items.
				// For messages with IDs, keep only the latest text per ID to avoid duplicates
				// from incremental updates while preserving first-seen order.
				if (ev.Type == "item.completed" || ev.Type == "item.updated") &&
					ev.Item.Type == "agent_message" && ev.Item.Text != "" {
					agentMessages.AddWithID(ev.Item.ID, ev.Item.Text)
				}
			}
		}
		return nil
	})
	if err != nil {
		return "", err
	}

	if !validEventsParsed {
		return "", errNoCodexJSON
	}

	if streamFailure != nil {
		return "", streamFailure
	}

	if finalMessageOnly {
		return agentMessages.Last(), nil
	}

	if result := agentMessages.Join("\n"); result != "" {
		return result, nil
	}

	return "", nil
}

func init() {
	Register(NewCodexAgent(""))
}

// CodexAgent does NOT implement SchemaAgent on purpose.
//
// codex's --sandbox read-only blocks writes but still allows reads, and
// codex exec has no equivalent to claude --tools "" that disables the
// shell/file tool entirely. Allowing codex to classify untrusted commit
// text would let a prompt-injected commit read local secrets and
// exfiltrate them via the JSON `reason` field.

// ProbeCodexLogin checks the resolved Codex configuration without starting a review.
// An inconclusive probe clears only the preflight result, never a failed run.
func ProbeCodexLogin(ctx context.Context, cfg *config.Config) {
	a, err := GetAvailableExactWithConfigFromConfig(nil, "codex", cfg)
	if err != nil {
		SetProbedSignOut("codex", "", false)
		return
	}
	codex, ok := a.(*CodexAgent)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, identityProbeTimeout)
	defer cancel()
	ignored := config.ResolveIgnoreCodexReviewUserConfig("", cfg)
	if ignored {
		ignored, err = codexSupportsIgnoreUserConfig(ctx, codex.Command)
		if err != nil {
			SetProbedSignOut("codex", "", false)
			return
		}
	}
	result, ok := codexLoginProbe(ctx, codex, false)
	if ignored && (!ok || result.providerUser) {
		result, ok = codexLoginProbe(ctx, codex, true)
	}
	missing := ok && result.requiresAuth && result.accountNull && (result.baseURL == "" || ignored && result.baseURLUser) && os.Getenv("CODEX_API_KEY") == ""
	recordCodexProbe(codex, ok, missing)
}

func recordCodexProbe(codex *CodexAgent, ok, missing bool) {
	if ok && !missing {
		ClearSignInNeeded("codex")
	} else {
		SetProbedSignOut("codex", Executable(codex), missing)
	}
}

type codexLoginResult struct {
	requiresAuth, accountNull, providerUser, baseURLUser bool
	baseURL                                              string
}

func codexLoginProbe(ctx context.Context, a *CodexAgent, resetProvider bool) (codexLoginResult, bool) {
	var args []string
	if resetProvider {
		args = append(args, "-c", `model_provider="openai"`)
	}
	in, reader, stop, err := startCodexAppServerProbe(ctx, a, args)
	if err != nil {
		return codexLoginResult{}, false
	}
	defer stop()
	_, err = io.WriteString(in, "{\"id\":1,\"method\":\"initialize\",\"params\":{\"clientInfo\":{\"name\":\"roborev\",\"version\":\"1\"}}}\n{\"method\":\"initialized\"}\n{\"id\":2,\"method\":\"account/read\",\"params\":{\"refreshToken\":false}}\n{\"id\":3,\"method\":\"config/read\",\"params\":{\"includeLayers\":false}}\n")
	if err != nil {
		return codexLoginResult{}, false
	}
	var result codexLoginResult
	seenAccount, seenConfig := false, false
	for {
		line, err := reader.ReadBytes('\n')
		if err != nil {
			return result, false
		}
		var msg struct {
			ID     int            `json:"id"`
			Result jsontext.Value `json:"result"`
			Error  jsontext.Value `json:"error"`
		}
		if json.Unmarshal(line, &msg) != nil || len(msg.Error) > 0 {
			if msg.ID == 2 || msg.ID == 3 {
				return result, false
			}
			continue
		}
		switch msg.ID {
		case 2:
			var account struct {
				Requires *bool          `json:"requiresOpenaiAuth"`
				Account  jsontext.Value `json:"account"`
			}
			if json.Unmarshal(msg.Result, &account) != nil || account.Requires == nil || len(account.Account) == 0 {
				return result, false
			}
			result.requiresAuth, result.accountNull = *account.Requires, string(account.Account) == "null"
			seenAccount = true
		case 3:
			var cfg struct {
				Config struct {
					BaseURL *string `json:"openai_base_url"`
				} `json:"config"`
				Origins map[string]struct {
					Name struct {
						Type string `json:"type"`
					} `json:"name"`
				} `json:"origins"`
			}
			if json.Unmarshal(msg.Result, &cfg) != nil || cfg.Origins == nil {
				return result, false
			}
			if cfg.Config.BaseURL != nil {
				result.baseURL = *cfg.Config.BaseURL
			}
			result.baseURLUser = cfg.Origins["openai_base_url"].Name.Type == "user"
			result.providerUser = cfg.Origins["model_provider"].Name.Type == "user"
			seenConfig = true
		}
		if seenAccount && seenConfig {
			return result, true
		}
	}
}
