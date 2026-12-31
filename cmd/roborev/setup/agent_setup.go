// Package setup holds the commands that install, configure and check roborev: init, Git
// hooks, agent setup, skills, MCP, quickstart, config and doctor.
package setup

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"maps"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	kitagenthook "go.kenn.io/kit/agenthook"
	"go.kenn.io/kit/agentsetup"

	"go.kenn.io/roborev/cmd/roborev/cli"
	"go.kenn.io/roborev/cmd/roborev/lifecycle"
	"go.kenn.io/roborev/internal/agenthook"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/githook"
	"go.kenn.io/roborev/internal/mcpconfig"
	"go.kenn.io/roborev/internal/skills"
)

const approveFlag = "--approve-new-codex-hooks"

func AgentSetupCmd() *cobra.Command {
	var cmd *cobra.Command
	var mcp bool
	var codexExecutable string
	var approveCodexHooks bool
	setup := agentsetup.Options{SetupCommand: "roborev agent setup", Items: func(name string) ([]agentsetup.Item, error) {
		if name != "claude" && name != "codex" {
			return unknownAgentItems(), nil
		}
		check, _ := cmd.Flags().GetBool("check")
		printOnly, _ := cmd.Flags().GetBool("print")
		if check && (cmd.Flags().Changed("server") || cmd.Flags().Changed("mcp")) {
			return nil, errors.New("--check cannot be combined with --server or --mcp")
		}
		if printOnly {
			binary, err := githook.ResolveRoborevPath("")
			if err != nil {
				return nil, err
			}
			address := ""
			if cmd.Flags().Changed("server") {
				address = lifecycle.ServerAddr
			}
			return []agentsetup.Item{agentsetup.MCP(name, "roborev", mcpconfig.Server(mcpconfig.Options{Agent: skills.Agent(name), Executable: binary.Path, Server: address}))}, mcpconfig.CheckDataDir(skills.Agent(name))
		}
		var selected *bool
		if cmd.Flags().Changed("mcp") && !check {
			selected = &mcp
		}
		var server *string
		if cmd.Flags().Changed("server") && !check {
			server = &lifecycle.ServerAddr
		}
		return agentSetupItems(name, selected, server, false, approveCodexHooks, cmd.ErrOrStderr())
	}}
	cmd = agentsetup.NewCommand(setup)
	cmd.Long = "Install hooks and skills for Claude Code and Codex. Use --mcp to register the server and MCP skills."
	cmd.Example = "  roborev agent setup --check"
	cmd.Flags().BoolVar(&mcp, "mcp", false, "register MCP and use MCP skills")
	cmd.Flags().StringVar(&codexExecutable, "codex-executable", "", "Codex executable for setup and checks")
	cmd.Flags().BoolVar(&approveCodexHooks, "approve-new-codex-hooks", false, "approve newly installed Codex hooks after obtaining consent")
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		check, _ := cmd.Flags().GetBool("check")
		printOnly, _ := cmd.Flags().GetBool("print")
		if err := cli.RejectBlank(cmd, "agent"); err != nil && !check && !printOnly {
			return err
		}
		if approveCodexHooks && (check || printOnly) {
			return errors.New("--approve-new-codex-hooks cannot be combined with --check or --print")
		}
		executable, err := useCodexExecutable(cmd, codexExecutable)
		if err != nil {
			return err
		}
		err = runSetupKeepingCodexFlags(cmd, args, setup, executable, approveCodexHooks)
		if errors.Is(err, agentsetup.ErrNotReady) {
			return &cli.ExitError{Code: 1, Cause: err, Silent: true}
		}
		return err
	}
	return cmd
}

// runSetupKeepingCodexFlags runs Kit's setup command rebuilt so the commands it
// suggests repeat --codex-executable and --approve-new-codex-hooks. Kit builds
// them from SetupCommand alone, so a retry would otherwise lose both.
func runSetupKeepingCodexFlags(cmd *cobra.Command, args []string, setup agentsetup.Options, executable string, approve bool) error {
	if executable != "" {
		setup.SetupCommand = withCodexExecutable(setup.SetupCommand, executable)
	}
	if approve {
		setup.SetupCommand += " " + approveFlag
	}
	inner := agentsetup.NewCommand(setup)
	cmd.Flags().Visit(func(flag *pflag.Flag) {
		if inner.Flags().Lookup(flag.Name) == nil {
			return
		}
		if slice, ok := flag.Value.(pflag.SliceValue); ok {
			for _, value := range slice.GetSlice() {
				_ = inner.Flags().Set(flag.Name, value)
			}
			return
		}
		_ = inner.Flags().Set(flag.Name, flag.Value.String())
	})
	var out bytes.Buffer
	inner.SetContext(cmd.Context())
	inner.SetIn(cmd.InOrStdin())
	inner.SetOut(&out)
	inner.SetErr(cmd.ErrOrStderr())
	err := inner.RunE(inner, args)
	text := out.String()
	// --check rejects the approval flag, so drop it from the check hint.
	if i := strings.LastIndex(text, "Run `"); approve && i >= 0 {
		if j := strings.LastIndex(text[i:], " "+approveFlag); j >= 0 {
			j += i
			text = text[:j] + text[j+len(" "+approveFlag):]
		}
	}
	if _, writeErr := io.WriteString(cmd.OutOrStdout(), text); writeErr != nil {
		return writeErr
	}
	return err
}

// setupArg quotes a path for the retry command. Windows users paste it into
// cmd.exe or PowerShell, and both read double quotes; cmd.exe ignores single ones.
func setupArg(s string) string {
	if runtime.GOOS == "windows" {
		return `"` + s + `"`
	}
	return daemonapi.ShellEscape(s)
}

// withCodexExecutable adds the executable to the retry command. cmd.exe expands
// %VAR% even inside double quotes, and PowerShell re-parses quoted text, so a
// Windows path with % travels as base64 that neither shell touches.
func withCodexExecutable(command, path string) string {
	if runtime.GOOS != "windows" || !strings.Contains(path, "%") {
		return command + " --codex-executable " + setupArg(path)
	}
	return command + " --codex-executable " + executableBase64Prefix + base64.StdEncoding.EncodeToString([]byte(path))
}

const executableBase64Prefix = "base64:"

func useCodexExecutable(cmd *cobra.Command, executable string) (string, error) {
	if executable == "" {
		return "", nil
	}
	agents, _ := cmd.Flags().GetStringSlice("agent")
	if !slices.ContainsFunc(agents, func(a string) bool { return strings.EqualFold(strings.TrimSpace(a), "codex") }) {
		return "", errors.New("--codex-executable requires --agent codex")
	}
	if encoded, ok := strings.CutPrefix(executable, executableBase64Prefix); ok {
		decoded, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil {
			return "", fmt.Errorf("--codex-executable: %w", err)
		}
		executable = string(decoded)
	}
	cmd.SetContext(agentsetup.WithCodexExecutable(cmd.Context(), executable))
	return executable, nil
}

func unknownAgentItems() []agentsetup.Item {
	check := func(context.Context) (agentsetup.Status, error) {
		return agentsetup.Status{State: agentsetup.StateUnknown, Reason: "Setup checks cover Claude Code and Codex", NextStep: "Run roborev agent setup --agent claude or --agent codex"}, nil
	}
	return []agentsetup.Item{{Name: "setup", Check: check}}
}

// AgentReadiness checks an agent in its installed skill mode. Quickstart asks
// about hooks only; doctor also checks skills and MCP when enabled.
func AgentReadiness(ctx context.Context, name string, hooksOnly bool) (agentsetup.Row, []string) {
	if name != "claude" && name != "codex" {
		row := agentsetup.Row{Agent: name, Piece: "setup", State: agentsetup.StateUnknown, Reason: "Setup checks cover Claude Code and Codex", NextStep: "Run roborev agent setup --agent claude or --agent codex"}
		return row, []string{"setup: unknown: Setup checks cover Claude Code and Codex"}
	}
	report, _ := agentsetup.Run(ctx, agentsetup.Options{Agents: []string{name}, CheckOnly: true, SetupCommand: "roborev agent setup", Items: func(name string) ([]agentsetup.Item, error) {
		return agentSetupItems(name, nil, nil, hooksOnly, false, io.Discard)
	}})
	return readinessSummary(report.Rows)
}

func readinessSeverity(state agentsetup.State) int {
	switch state {
	case agentsetup.StateOK:
		return 0
	case agentsetup.StateFailed:
		return 3
	case agentsetup.StateUnknown:
		return 1
	default:
		return 2
	}
}

func agentSetupItems(name string, mcp *bool, server *string, hooksOnly, approve bool, errOut io.Writer) ([]agentsetup.Item, error) {
	agent := kitagenthook.Agent(name)
	binary, err := githook.ResolveRoborevPath("")
	if err != nil {
		return nil, err
	}
	selected := false
	if status, ok := skills.StatusForAgent(skills.Agent(name)); ok {
		selected = status.MCP
	}
	if mcp != nil {
		selected = *mcp
	}
	opts := agenthook.InstallOptions{Agent: name, Executable: binary.Path, MCP: selected, Timeout: 10 * time.Second}
	if server != nil {
		opts.RoborevServerAddr = *server
	}
	hooks, err := agenthook.KitInstallOptions(agent, opts)
	if err != nil {
		return nil, err
	}
	hookItem := agentsetup.Hooks(name, hooks)
	if approve && name == "codex" {
		install := hookItem.Install
		hookItem.Install = func(ctx context.Context) error {
			ran := false
			var installErr error
			status, err := agentsetup.ApproveNewCodexHooks(ctx, hooks.WorkspaceDir, func(ctx context.Context) error {
				ran = true
				installErr = install(ctx)
				return installErr
			}, hookItem.Check)
			if installErr != nil {
				return installErr
			}
			if !ran {
				if installErr := install(ctx); installErr != nil {
					return installErr
				}
			}
			if err != nil {
				_, _ = fmt.Fprintf(errOut, "Could not approve Codex hooks: %v\n", err)
			} else if status.State != agentsetup.StateOK {
				_, _ = fmt.Fprintf(errOut, "Could not approve Codex hooks: %s\n", status.Reason)
			}
			return nil
		}
	}
	if mcp == nil && hooksOnly {
		checkHook := hookItem.Check
		hookItem.Check = func(ctx context.Context) (agentsetup.Status, error) {
			status, err := checkHook(ctx)
			if err != nil || status.State != agentsetup.StateOutdated {
				return status, err
			}
			alternate := opts
			alternate.MCP = !selected
			alternateHooks, err := agenthook.KitInstallOptions(agent, alternate)
			if err != nil {
				return status, err
			}
			return agentsetup.Hooks(name, alternateHooks).Check(ctx)
		}
	}
	items := []agentsetup.Item{hookItem}
	if hooksOnly {
		return items, nil
	}
	path, err := kitagenthook.ConfigPath(agent)
	if err != nil {
		return nil, err
	}
	replace := fmt.Sprintf("%s --mcp=%t --replace", skillsInstallRetry(agenthook.SkillsDir(agent, path), name, runtime.GOOS == "windows"), selected)
	items = append(items, agentsetup.Item{
		Name: "bundled skills",
		Install: func(context.Context) error {
			kept, err := agenthook.InstallSkills(agent, path, selected)
			if err != nil && len(kept) > 0 {
				return fmt.Errorf("%w; kept %s; replace all of them with %s", err, strings.Join(kept, ", "), replace)
			}
			return err
		},
		Check: func(context.Context) (agentsetup.Status, error) {
			status, _ := skills.StatusForAgentMode(skills.Agent(agent), &selected)
			states := slices.Collect(maps.Values(status.Skills))
			if len(status.Kept) > 0 {
				return agentsetup.Status{State: agentsetup.StateModified, Reason: "kept skills that differ from this release: " + strings.Join(status.Kept, ", "), NextStep: replace}, nil
			}
			switch {
			case !status.Available || len(states) == 0 || slices.Contains(states, skills.SkillMissing):
				return agentsetup.Status{State: agentsetup.StateMissing}, nil
			case slices.Contains(states, skills.SkillOutdated):
				return agentsetup.Status{State: agentsetup.StateOutdated}, nil
			default:
				return agentsetup.Status{State: agentsetup.StateOK}, nil
			}
		},
	})
	if selected {
		address := ""
		if server != nil {
			address = *server
		}
		mcpItem := agentsetup.MCP(name, "roborev", mcpconfig.Server(mcpconfig.Options{Agent: skills.Agent(name), Executable: binary.Path, Server: address}))
		installMCP := checkingDataDir(name, mcpItem.Install)
		var mcpErr error
		mcpItem.Install = func(ctx context.Context) error {
			mcpErr = installMCP(ctx)
			return mcpErr
		}
		for i := range items {
			install := items[i].Install
			items[i].Install = func(ctx context.Context) error {
				if mcpErr != nil {
					return fmt.Errorf("MCP setup failed: %w", mcpErr)
				}
				return install(ctx)
			}
		}
		items = append([]agentsetup.Item{mcpItem}, items...)
	}
	return items, nil
}

// checkingDataDir stops an MCP install that would save an unusable data folder.
func checkingDataDir(name string, install func(context.Context) error) func(context.Context) error {
	return func(ctx context.Context) error {
		if err := mcpconfig.CheckDataDir(skills.Agent(name)); err != nil {
			return err
		}
		return install(ctx)
	}
}

func readinessSummary(rows []agentsetup.Row) (agentsetup.Row, []string) {
	worst := agentsetup.Row{State: agentsetup.StateOK}
	for _, row := range rows {
		if readinessSeverity(row.State) > readinessSeverity(worst.State) {
			worst = row
		}
	}
	var details []string
	for _, row := range rows {
		detail := fmt.Sprintf("%s: %s", row.Piece, row.State)
		if row.Reason != "" {
			detail += ": " + row.Reason
		}
		if row.NextStep != "" && row.NextStep != worst.NextStep {
			detail += "; " + row.NextStep
		}
		details = append(details, detail)
	}
	return worst, details
}
