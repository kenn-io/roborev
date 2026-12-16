package main

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"go.kenn.io/roborev/internal/skills"
)

func skillsCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "skills",
		Short: "Manage AI agent skills",
		Long:  "Install and manage roborev skills for AI agents (Claude Code, Codex, Factory Droid, Grok Build, Copilot, Cursor, Gemini, Hermes, omp, Qwen, ZCode)",
		RunE: func(cmd *cobra.Command, args []string) error {
			available, err := skills.ListSkills()
			if err != nil {
				return fmt.Errorf("list skills: %w", err)
			}
			if len(available) == 0 {
				fmt.Println("No skills available.")
				return nil
			}

			statuses := skills.Status()

			// Build a map of agent -> skill -> state for quick lookup
			type agentLabel struct {
				agent  skills.Agent
				label  string
				prefix string
			}
			agents := []agentLabel{
				{skills.AgentClaude, "Claude Code", "/"},
				{skills.AgentCodex, "Codex", "$"},
				{skills.AgentDroid, "Factory Droid", "/"},
				{skills.AgentGrok, "Grok Build", "/"},
				{skills.AgentCopilot, "Copilot", "/"},
				{skills.AgentCursor, "Cursor", "/"},
				{skills.AgentGemini, "Gemini", "/"},
				{skills.AgentHermes, "Hermes", "/"},
				{skills.AgentOmp, "omp", "/skill:"},
				{skills.AgentQwen, "Qwen", "/"},
				{skills.AgentZcode, "ZCode", "/"},
			}

			fmt.Println("Skills:")
			for _, s := range available {
				fmt.Printf("\n  %s\n", s.Name)
				if s.Description != "" {
					fmt.Printf("  %s\n", s.Description)
				}

				for _, a := range agents {
					if !slices.Contains(s.SupportedAgents, a.agent) {
						continue
					}

					var as *skills.AgentStatus
					for i := range statuses {
						if statuses[i].Agent == a.agent {
							as = &statuses[i]
							break
						}
					}

					state := skills.SkillMissing
					if as != nil {
						state = as.Skills[s.DirName]
					}

					var badge string
					switch state {
					case skills.SkillCurrent:
						badge = "installed"
					case skills.SkillOutdated:
						badge = "outdated"
					case skills.SkillMissing:
						if as != nil && as.Err != nil {
							badge = "error"
						} else if as != nil && !as.Available {
							badge = "no agent"
						} else {
							badge = "not installed"
						}
					}

					fmt.Printf("    %s %-12s  %s%s\n", a.label, "("+badge+")", a.prefix, s.Name)
				}
			}

			// Determine if any action is needed
			var needsInstall, needsUpdate bool
			for _, as := range statuses {
				if !as.Available {
					continue
				}
				for _, state := range as.Skills {
					if state == skills.SkillMissing {
						needsInstall = true
					}
					if state == skills.SkillOutdated {
						needsUpdate = true
					}
				}
			}

			for _, a := range agents {
				for _, as := range statuses {
					if as.Agent == a.agent && as.Err != nil {
						fmt.Printf("\n%s: %v\n", a.label, as.Err)
					}
				}
			}

			if needsInstall || needsUpdate {
				fmt.Printf("\nRun 'roborev skills install' to install or update.\n")
			}

			return nil
		},
	}

	var updateAgent string
	var installPath string
	var installAgent string
	var installMCP, updateMCP bool
	var installReplace, updateReplace []string
	installCmd := &cobra.Command{
		Use:   "install",
		Args:  cobra.NoArgs,
		Short: "Install roborev skills for AI agents",
		Long: `Install roborev skills to your AI agent configuration directories.

Skills are installed for agents whose config directories exist:
  - Claude Code: ~/.claude/skills/ (or $CLAUDE_CONFIG_DIR/skills/ if set)
  - Codex: ~/.codex/skills/ (or $CODEX_HOME/skills/ if set)
  - Factory Droid: ~/.factory/skills/
  - Grok Build: ~/.grok/skills/ (or $GROK_HOME/skills/ if set)
  - Copilot, Cursor, Gemini, Qwen: ~/.<agent>/skills/
  - Hermes: ~/.hermes/skills/ (or $HERMES_HOME/skills/ if set)
  - omp: ~/.omp/agent/skills/ (follows PI_CONFIG_DIR, OMP_PROFILE, PI_PROFILE
    and PI_CODING_AGENT_DIR)
  - ZCode: ~/.zcode/skills/

Use --path to install directly into a custom final skills directory. Custom
installs use the Claude variant by default; use --agent to select another supported agent.

This command is idempotent - running it multiple times is safe.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			var mode *bool
			if cmd.Flags().Changed("mcp") {
				mode = &installMCP
			}
			pathChanged := cmd.Flags().Changed("path")
			agentChanged := cmd.Flags().Changed("agent")
			if len(installReplace) > 0 && !pathChanged && !agentChanged {
				return fmt.Errorf("--replace requires --agent")
			}
			if agentChanged || pathChanged {
				if err := validateSkillSelection(skills.Agent(installAgent), installReplace); err != nil {
					return err
				}
			}

			var opts []skills.Option
			if agentChanged && !pathChanged {
				opts = append(opts, skills.ForAgent(skills.Agent(installAgent)))
			}
			if len(installReplace) > 0 {
				opts = append(opts, skills.Replace(installReplace...))
			}
			var results []skills.InstallResult
			var installErr error
			if pathChanged {
				if strings.TrimSpace(installPath) == "" {
					return fmt.Errorf("--path cannot be empty")
				}
				result, err := skills.InstallToPath(skills.Agent(installAgent), installPath, mode, opts...)
				results = []skills.InstallResult{result}
				installErr = err
			} else {
				results, installErr = skills.Install(mode, opts...)
			}

			// formatSkills formats skill names with the correct invocation prefix per agent
			// Claude uses /skill-name, Codex uses $skill-name, omp uses /skill:skill-name
			formatSkills := func(agent skills.Agent, skillNames []string) string {
				prefix := "/"
				switch agent {
				case skills.AgentCodex:
					prefix = "$"
				case skills.AgentOmp:
					prefix = "/skill:"
				}
				formatted := make([]string, len(skillNames))
				for i, name := range skillNames {
					formatted[i] = prefix + name
				}
				return strings.Join(formatted, ", ")
			}

			anyInstalled := false
			var kept []string
			var installedAgents []skills.Agent
			for _, result := range results {
				for _, name := range result.Kept {
					kept = append(kept, string(result.Agent)+" "+name)
				}
				if result.Skipped {
					if result.SkipReason != "" {
						fmt.Printf("%s: skipped (%s: %s)\n", result.Agent, result.ConfigDir, result.SkipReason)
					} else {
						fmt.Printf("%s: skipped (no %s directory)\n", result.Agent, result.ConfigDir)
					}
					continue
				}

				if len(result.Installed) > 0 {
					anyInstalled = true
					installedAgents = append(installedAgents, result.Agent)
					fmt.Printf("%s: installed %s\n", result.Agent, formatSkills(result.Agent, result.Installed))
				}
				if len(result.Updated) > 0 {
					anyInstalled = true
					if len(result.Installed) == 0 {
						installedAgents = append(installedAgents, result.Agent)
					}
					fmt.Printf("%s: updated %s\n", result.Agent, formatSkills(result.Agent, result.Updated))
				}
			}

			if !anyInstalled && installErr == nil && len(kept) == 0 {
				fmt.Println("\nNo agents found. Create a supported agent configuration directory first, then run this command.")
			} else if anyInstalled {
				fmt.Println("\nSkills installed! Try:")
				for _, agent := range installedAgents {
					switch agent {
					case skills.AgentClaude:
						fmt.Println("  Claude Code: /roborev-review, /roborev-review-branch, /roborev-design-review, /roborev-design-review-branch, /roborev-fix, /roborev-respond")
					case skills.AgentCodex:
						fmt.Println("  Codex: $roborev-review, $roborev-review-branch, $roborev-design-review, $roborev-design-review-branch, $roborev-fix, $roborev-respond")
					case skills.AgentDroid:
						fmt.Println("  Factory Droid: /roborev-review, /roborev-review-branch, /roborev-design-review, /roborev-design-review-branch, /roborev-lookahead-review, /roborev-lookahead-review-branch, /roborev-fix, /roborev-respond")
					case skills.AgentGrok:
						fmt.Println("  Grok Build: /roborev-review, /roborev-review-branch, /roborev-design-review, /roborev-design-review-branch, /roborev-lookahead-review, /roborev-lookahead-review-branch, /roborev-fix, /roborev-refine, /roborev-respond")
					case skills.AgentOmp:
						fmt.Println("  omp: /skill:roborev-review, /skill:roborev-fix, /skill:roborev-respond, /skill:roborev-snooze")
					default:
						fmt.Printf("  %s: /roborev-review, /roborev-fix, /roborev-respond, /roborev-snooze\n", agent)
					}
				}
			}

			retry := "roborev skills install"
			if pathChanged {
				retry += " --path " + setupArg(installPath)
			}
			if agentChanged {
				retry += " --agent " + setupArg(installAgent)
			}
			if mode != nil {
				retry += fmt.Sprintf(" --mcp=%t", *mode)
			}
			return keptSkillsError(installErr, kept, retry, !pathChanged && !agentChanged)
		},
	}

	installCmd.Flags().StringArrayVar(&installReplace, "replace", nil, "replace the named skill (repeat for each skill)")
	installCmd.Flags().BoolVar(&installMCP, "mcp", false, "use MCP tools in skills; --mcp=false selects CLI mode")
	installCmd.Flags().StringVar(&installPath, "path", "", "install directly into this final skills directory")
	installCmd.Flags().StringVar(&installAgent, "agent", string(skills.AgentClaude), "install skills for one agent (claude, codex, droid, grok, copilot, cursor, gemini, hermes, omp, qwen, or zcode)")

	updateCmd := &cobra.Command{
		Use:   "update",
		Args:  cobra.NoArgs,
		Short: "Update roborev skills for agents that have them installed",
		Long: `Update roborev skills only for agents that already have them installed.

Unlike 'install', this command does NOT install skills for new agents -
it only updates existing installations. Used by 'roborev update'.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			var mode *bool
			if cmd.Flags().Changed("mcp") {
				mode = &updateMCP
			}
			if len(updateReplace) > 0 && updateAgent == "" {
				return fmt.Errorf("--replace requires --agent")
			}
			if cmd.Flags().Changed("agent") {
				if err := validateSkillSelection(skills.Agent(updateAgent), updateReplace); err != nil {
					return err
				}
			}
			var opts []skills.Option
			if updateAgent != "" {
				opts = append(opts, skills.ForAgent(skills.Agent(updateAgent)))
			}
			if len(updateReplace) > 0 {
				opts = append(opts, skills.Replace(updateReplace...))
			}
			results, err := skills.Update(mode, opts...)
			if len(results) == 0 {
				if err != nil {
					return err
				}
				fmt.Println("No skills to update (none installed)")
				return nil
			}

			var kept []string
			for _, result := range results {
				for _, name := range result.Kept {
					kept = append(kept, string(result.Agent)+" "+name)
				}
				if len(result.Updated) > 0 {
					fmt.Printf("%s: updated %d skill(s)\n", result.Agent, len(result.Updated))
				}
				if len(result.Installed) > 0 {
					// This can happen if user had one skill but not the other
					fmt.Printf("%s: installed %d skill(s)\n", result.Agent, len(result.Installed))
				}
			}

			retry := "roborev skills update"
			if updateAgent != "" {
				retry += " --agent " + setupArg(updateAgent)
			}
			if mode != nil {
				retry += fmt.Sprintf(" --mcp=%t", *mode)
			}
			return keptSkillsError(err, kept, retry, updateAgent == "")
		},
	}

	updateCmd.Flags().StringVar(&updateAgent, "agent", "", "update skills for one agent")
	updateCmd.Flags().StringArrayVar(&updateReplace, "replace", nil, "replace the named skill (repeat for each skill)")
	updateCmd.Flags().BoolVar(&updateMCP, "mcp", false, "select MCP mode; omitted preserves the installed mode")
	cmd.AddCommand(installCmd)
	cmd.AddCommand(updateCmd)
	return cmd
}

func keptSkillsError(err error, kept []string, retry string, allAgents bool) error {
	if len(kept) == 0 {
		return err
	}
	err = errors.Join(err, fmt.Errorf("kept skills that differ from this release (edited or older)"))
	hint := fmt.Sprintf("kept %s; replace a named skill with %s", strings.Join(kept, ", "), replacementHints(kept, retry, allAgents))

	return withHint(err, hint)
}

func replaceHints(kept []string, retry string) string {
	var hints []string
	for _, entry := range kept {
		name := entry[strings.LastIndex(entry, " ")+1:]
		hints = append(hints, "'"+retry+" --replace "+name+"'")
	}
	return strings.Join(hints, " or ")
}

func replacementHints(kept []string, retry string, allAgents bool) string {
	if !allAgents {
		return replaceHints(kept, retry)
	}
	var hints []string
	for _, entry := range kept {
		agent, name, ok := strings.Cut(entry, " ")
		if ok {
			hints = append(hints, "'"+retry+" --agent "+agent+" --replace "+name+"'")
		}
	}
	return strings.Join(hints, " or ")
}

func validateSkillSelection(agent skills.Agent, names []string) error {
	available, err := skills.ListSkills()
	if err != nil {
		return err
	}
	foundAgent := false
	for _, skill := range available {
		if slices.Contains(skill.SupportedAgents, agent) {
			foundAgent = true
			break
		}
	}
	if !foundAgent {
		return fmt.Errorf("unsupported agent %q (expected a supported hook agent)", agent)
	}
	for _, name := range names {
		found := false
		for _, skill := range available {
			if skill.DirName == name && slices.Contains(skill.SupportedAgents, agent) {
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("unknown skill %q for agent %s", name, agent)
		}
	}
	return nil
}
