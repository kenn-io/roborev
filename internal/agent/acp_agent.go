package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	acp "github.com/coder/acp-go-sdk"
	"go.kenn.io/kit/agentcli"

	"go.kenn.io/roborev/internal/agent/launch"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/proctrack"
	"go.kenn.io/roborev/internal/procutil"
	"go.kenn.io/roborev/internal/version"
)

// Security error for path traversal attempts
var ErrPathTraversal = errors.New("path traversal attempt detected")

const (
	defaultACPName            = "acp"
	defaultACPCommand         = "acp-agent"
	defaultACPReadOnlyMode    = "plan"
	defaultACPAutoApproveMode = "auto-approve"
	defaultACPTimeoutSeconds  = 600
)

// ACPAgent runs code reviews using the Agent Client Protocol via acp-go-sdk
type ACPAgent struct {
	agentName       string   // Agent name (from configuration)
	Command         string   // ACP agent command (configured via TOML)
	Args            []string // Additional arguments for the agent
	Model           string   // Model to use
	Mode            string   // Mode to use
	ReadOnlyMode    string
	AutoApproveMode string
	Reasoning       ReasoningLevel // Reasoning level
	Agentic         bool           // Agentic mode
	Timeout         time.Duration  // Command timeout
	SessionID       string         // Current ACP session ID
	repoRoot        string         // Repository root for path validation
}

func NewACPAgent(command string) *ACPAgent {
	if command == "" {
		command = defaultACPCommand
	}

	return &ACPAgent{
		agentName:       defaultACPName,
		Command:         command,
		Args:            []string{},
		Model:           "",
		Mode:            defaultACPReadOnlyMode,
		ReadOnlyMode:    defaultACPReadOnlyMode,
		AutoApproveMode: defaultACPAutoApproveMode,
		Timeout:         time.Duration(defaultACPTimeoutSeconds) * time.Second,
		Reasoning:       ReasoningStandard,
		SessionID:       "", // Initialize with empty session ID
	}
}

func NewACPAgentFromConfig(name string, config *config.ACPAgentConfig) *ACPAgent {
	if config == nil {
		return NewACPAgent("")
	}

	agent := NewACPAgent(config.Command)
	if agentName := strings.TrimSpace(name); agentName != "" {
		agent.agentName = agentName
	}
	if len(config.Args) > 0 {
		agent.Args = append([]string(nil), config.Args...)
	}
	if model := strings.TrimSpace(config.Model); model != "" {
		agent.Model = model
	}
	if readOnlyMode := strings.TrimSpace(config.ReadOnlyMode); readOnlyMode != "" {
		agent.ReadOnlyMode = readOnlyMode
	}
	if autoApproveMode := strings.TrimSpace(config.AutoApproveMode); autoApproveMode != "" {
		agent.AutoApproveMode = autoApproveMode
	}
	if config.DisableModeNegotiation {
		agent.Mode = ""
	} else {
		// A review mode must never select the mode that permits edits.
		if mode := strings.TrimSpace(config.Mode); mode != "" && mode != agent.AutoApproveMode {
			agent.ReadOnlyMode = mode
		}
		agent.Mode = agent.ReadOnlyMode
	}

	timeout := time.Duration(defaultACPTimeoutSeconds) * time.Second
	if config.Timeout > 0 {
		timeout = time.Duration(config.Timeout) * time.Second
	}
	agent.Timeout = timeout

	return agent
}

func (a *ACPAgent) Name() string {
	return a.agentName
}

func (a *ACPAgent) CommandName() string {
	return a.Command
}

func (a *ACPAgent) CommandLine() string {
	return a.Command + " " + strings.Join(a.Args, " ")
}

// PlanningCommandLine describes the ACP mode negotiated for a read-only plan.
func (a *ACPAgent) PlanningCommandLine() string {
	planningAgent := a.withPlanningMode()
	commandLine := planningAgent.CommandLine()
	if planningAgent.Mode == "" {
		return commandLine + " (ACP mode negotiation disabled)"
	}
	return fmt.Sprintf("%s (ACP mode: %s)", commandLine, planningAgent.Mode)
}

func (a *ACPAgent) WithReasoning(level ReasoningLevel) Agent {
	return &ACPAgent{
		agentName:       a.agentName,
		Command:         a.Command,
		Args:            a.Args,
		Model:           a.Model,
		ReadOnlyMode:    a.ReadOnlyMode,
		AutoApproveMode: a.AutoApproveMode,
		Mode:            a.Mode,
		Reasoning:       level,     // Use the provided level parameter
		Agentic:         a.Agentic, // Preserve Agentic field
		Timeout:         a.Timeout,
		SessionID:       a.SessionID, // Preserve SessionID
	}
}

func (a *ACPAgent) WithAgentic(agentic bool) Agent {
	// Set the appropriate mode based on agentic flag
	mode := a.ReadOnlyMode
	if agentic && a.AutoApproveMode != "" {
		mode = a.AutoApproveMode
	}
	if strings.TrimSpace(a.Mode) == "" {
		mode = ""
	}

	return &ACPAgent{
		agentName:       a.agentName,
		Command:         a.Command,
		Args:            a.Args,
		Model:           a.Model,
		ReadOnlyMode:    a.ReadOnlyMode,
		AutoApproveMode: a.AutoApproveMode,
		Mode:            mode,
		Reasoning:       a.Reasoning,
		Agentic:         agentic,
		Timeout:         a.Timeout,
		SessionID:       a.SessionID, // Preserve SessionID
	}
}

func (a *ACPAgent) WithModel(model string) Agent {
	if model == "" {
		return a
	}

	return &ACPAgent{
		agentName:       a.agentName,
		Command:         a.Command,
		Args:            a.Args,
		Model:           model,
		ReadOnlyMode:    a.ReadOnlyMode,
		AutoApproveMode: a.AutoApproveMode,
		Mode:            a.Mode,
		Reasoning:       a.Reasoning,
		Agentic:         a.Agentic, // Preserve Agentic field
		Timeout:         a.Timeout,
		SessionID:       a.SessionID, // Preserve SessionID
	}
}

// Review implements the main review functionality using ACP SDK
func (a *ACPAgent) Review(ctx context.Context, repoPath, commitSHA, task string, output io.Writer) (string, error) {
	if planningReadOnly(ctx) {
		a = a.withPlanningMode()
	}
	review, err := a.runPrompt(ctx, repoPath, commitSHA, task, output)
	var cancelled *acpCancelledError
	if !errors.As(err, &cancelled) || !cancelled.refusedTool {
		return review, err
	}

	if output != nil {
		fmt.Fprintln(output, "\nThe agent stopped after roborev refused a command or edit. Asking it to try again without them.")
	}
	review, err = a.runPrompt(ctx, repoPath, commitSHA, task+"\n\n"+retryReviewNotice, output)
	if err == nil {
		return review, nil
	}
	err = fmt.Errorf("%s stopped because roborev refused a command or edit, and a second attempt also failed. This job is read-only. The job log may show what was refused.\n\nTo use another reviewer, pass --agent <other>. To switch automatically next time, set default_backup_agent in your config.\n\nDetails: %w", a.Name(), err)
	if errors.As(err, &cancelled) {
		err = WithLimitClassification(err, LimitClassification{Kind: LimitKindPermanent, Agent: a.Name(), Message: err.Error()})
	}
	return "", err
}

const retryReviewNotice = "Your previous attempt ended when roborev refused a command or edit. This job is read-only. Do not run commands or edit files. If you can't read something the task needs, say so."

type acpCancelledError struct {
	refusedTool bool
}

func (*acpCancelledError) Error() string {
	return "agent did not complete processing: cancelled"
}

const readOnlyReviewNotice = "This review is read-only: read files directly. Shell commands such as git and edits may be refused."

func (a *ACPAgent) reviewPrompt(commitSHA, repoPath, prompt string, info *acp.Implementation) string {
	notice := ""
	if info != nil && info.Name == "Antigravity ACP Server" && !a.mutatingOperationsAllowed() {
		notice = "\n\n" + readOnlyReviewNotice
	}
	return fmt.Sprintf("Review the code changes in commit %s.\n\nRepository: %s%s\n\nPrompt: %s", commitSHA, repoPath, notice, agentcli.EscapeClaudeMentions(prompt))
}

func (a *ACPAgent) withPlanningMode() *ACPAgent {
	clone := *a
	clone.Agentic = false
	if strings.TrimSpace(clone.Mode) != "" {
		clone.Mode = clone.ReadOnlyMode
	}
	return &clone
}

func (a *ACPAgent) runPrompt(
	ctx context.Context, repoPath, commitSHA, prompt string, output io.Writer,
) (_ string, err error) {
	// Set timeout context
	var cancel context.CancelFunc
	ctx, cancel = context.WithTimeout(ctx, a.Timeout)
	defer cancel()

	// Build the command with arguments
	cmd := procutil.CommandContext(ctx, a.Command, a.Args...)
	procutil.HideConsole(cmd)
	// ACP agents do not go through ConfigureSubprocess, so strip forge
	// credentials here too (see launch/forge_env.go). There is no opt-out, so log
	// what was removed to keep a resulting auth failure diagnosable.
	cmd.Env = append(launch.StripUntrustedEnvLogged(launch.ApplyEnvAllowlist(ctx, cmd.Environ()), "acp agent "+a.Command), launch.HookSuppressEnvEntry)
	if launch.IsCIReview(ctx) {
		cmd.Env = launch.CIReviewEnv(cmd.Env, launch.CIReviewDir(ctx), repoPath)
	}
	cmd.Env = launch.UntrustedCheckoutEnv(ctx, cmd.Env)

	// Keep the agent's stderr so a crash or startup failure explains itself
	// instead of surfacing only as a closed ACP connection. This defer runs
	// after the cleanup defer below has waited for the process, so the buffer
	// is complete and no longer being written. WaitDelay stops a descendant
	// that inherited stderr from holding that wait open.
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	cmd.WaitDelay = launch.StreamingCLIWaitDelay
	defer func() {
		if msg := strings.TrimSpace(stderr.String()); err != nil && msg != "" {
			err = fmt.Errorf("%w\nstderr: %s", err, msg)
		}
	}()

	// Set up stdio pipes for communication with the agent
	var stdinPipe io.WriteCloser
	var stdoutPipe io.ReadCloser
	var pipesCleanup func() error

	// Initialize pipes with proper cleanup
	pipeInit := func() error {
		var err error
		stdinPipe, err = cmd.StdinPipe()
		if err != nil {
			return fmt.Errorf("failed to create stdin pipe: %w", err)
		}
		stdoutPipe, err = cmd.StdoutPipe()
		if err != nil {
			_ = stdinPipe.Close()
			return fmt.Errorf("failed to create stdout pipe: %w", err)
		}

		// Set up cleanup function that will be called in reverse order
		pipesCleanup = func() error {
			var pipeErrors []error
			if closeErr := stdoutPipe.Close(); closeErr != nil {
				pipeErrors = append(pipeErrors, closeErr)
			}
			if closeErr := stdinPipe.Close(); closeErr != nil {
				pipeErrors = append(pipeErrors, closeErr)
			}
			if len(pipeErrors) > 0 {
				return fmt.Errorf("pipe cleanup errors: %v", pipeErrors)
			}
			return nil
		}
		return nil
	}

	if err := pipeInit(); err != nil {
		return "", err
	}

	// Start the agent process
	proc, err := proctrack.Start(ctx, cmd)
	if err != nil {
		_ = pipesCleanup()
		return "", fmt.Errorf("failed to start ACP agent: %w", err)
	}

	repoRoot := repoPath
	cwd := repoPath
	clientCapabilities := acp.ClientCapabilities{
		Fs:       acp.FileSystemCapabilities{ReadTextFile: true, WriteTextFile: true},
		Terminal: true,
	}

	// Defer cleanup in proper order: terminals -> pipes -> process
	// Create a client that handles agent responses
	client := &acpClient{
		ciReviewDir:    launch.CIReviewDir(ctx),
		envAllowlist:   launch.EffectiveEnvAllowlist(ctx),
		agent:          a,
		output:         output,
		result:         &bytes.Buffer{},
		sessionID:      "",
		repoRoot:       repoRoot,
		terminals:      make(map[string]*acpTerminal),
		nextTerminalID: 1,
		procScope:      proctrack.FromContext(ctx),
	}

	// Deferred cleanup to ensure no orphaned terminal processes
	defer func() {
		// Cancel all active terminals first
		client.terminalsMutex.Lock()
		for _, terminal := range client.terminals {
			terminal.cancel()
		}
		client.terminalsMutex.Unlock()

		// Then clean up pipes
		if pipesCleanup != nil {
			_ = pipesCleanup()
		}

		// Finally clean up process resources
		if cmd.Process != nil {
			if cmd.ProcessState == nil || !cmd.ProcessState.Exited() {
				_ = cmd.Process.Kill()
			}
			_ = proc.Wait()
		}
	}()

	// Create the ACP connection
	conn := acp.NewClientSideConnection(client, stdinPipe, stdoutPipe)

	initResp, err := conn.Initialize(ctx, acp.InitializeRequest{
		ProtocolVersion: acp.ProtocolVersionNumber,
		ClientInfo: &acp.Implementation{
			Name:    "roborev",
			Version: version.Version,
		},
		ClientCapabilities: clientCapabilities,
	})
	if err != nil {
		// Check process state to provide better error context
		if cmd.ProcessState != nil && cmd.ProcessState.Exited() {
			return "", fmt.Errorf("failed to initialize ACP connection (agent exited with code %d): %w",
				cmd.ProcessState.ExitCode(), err)
		}
		return "", fmt.Errorf("failed to initialize ACP connection: %w", err)
	}

	// Create a new session
	sessionResp, err := conn.NewSession(ctx, acp.NewSessionRequest{
		Cwd:        cwd,
		McpServers: []acp.McpServer{},
	})
	if err != nil {
		return "", fmt.Errorf("failed to create session: %w", err)
	}

	// Store the session ID for request-scoped validation.
	client.sessionID = string(sessionResp.SessionId)

	if a.Mode != "" {
		if err := validateConfiguredMode(a.Mode, sessionResp.Modes); err != nil {
			return "", err
		}

		_, err = conn.SetSessionMode(ctx, acp.SetSessionModeRequest{SessionId: sessionResp.SessionId, ModeId: acp.SessionModeId(a.Mode)})
		if err != nil {
			return "", fmt.Errorf("failed to set session mode: %w", err)
		}
	}

	if a.Model != "" {
		modelConfigID, err := validateConfiguredModel(a.Model, sessionResp.ConfigOptions)
		if err != nil {
			return "", err
		}

		_, err = conn.SetSessionConfigOption(ctx, acp.SetSessionConfigOptionRequest{ValueId: &acp.SetSessionConfigOptionValueId{
			SessionId: sessionResp.SessionId,
			ConfigId:  modelConfigID,
			Value:     acp.SessionConfigValueId(a.Model),
		}})
		if err != nil {
			return "", fmt.Errorf("failed to set session model: %w", err)
		}
	}

	// Send the prompt request
	promptRequest := acp.PromptRequest{
		SessionId: sessionResp.SessionId,
		Prompt: []acp.ContentBlock{
			acp.TextBlock(a.reviewPrompt(commitSHA, repoPath, prompt, initResp.AgentInfo)),
		},
	}

	promptResponse, err := conn.Prompt(ctx, promptRequest)
	if err != nil {
		return "", fmt.Errorf("failed to send prompt: %w", err)
	}

	// Wait for the agent to finish processing
	if promptResponse.StopReason == acp.StopReasonCancelled {
		client.resultMutex.Lock()
		defer client.resultMutex.Unlock()
		return "", &acpCancelledError{refusedTool: client.refusedTool}
	}
	if promptResponse.StopReason != acp.StopReasonEndTurn {
		return "", fmt.Errorf("agent did not complete processing: %s", promptResponse.StopReason)
	}

	return client.resultString(), nil
}
