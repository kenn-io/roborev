package main

import (
	"context"
	"encoding/json/jsontext"
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/kit/pathenv"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/config"
)

// smokeSchema is the strict-mode JSON Schema that check-agents sends to agents
// whose reviews run through ReviewWithSchema.
var smokeSchema = jsontext.Value(
	`{"type":"object","additionalProperties":false,"required":["ok"],` +
		`"properties":{"ok":{"type":"boolean"}}}`)

const smokePadding = "// padding line\n"

// applyDaemonAgentSettings launches agents with the daemon's permissions and
// sandbox settings, and returns a func that restores the previous ones.
func applyDaemonAgentSettings(cfg *config.Config) func() {
	unsafe, sandboxDisabled := agent.AllowUnsafeAgents(), agent.CodexSandboxDisabled()
	agent.SetAllowUnsafeAgents(cfg.AllowUnsafeAgents != nil && *cfg.AllowUnsafeAgents)
	agent.SetCodexSandboxDisabled(cfg.DisableCodexSandbox)
	return func() {
		agent.SetAllowUnsafeAgents(unsafe)
		agent.SetCodexSandboxDisabled(sandboxDisabled)
	}
}

func checkAgentsCmd() *cobra.Command {
	var (
		timeoutSecs int
		agentFilter string
		largePrompt bool
	)

	cmd := &cobra.Command{
		Use:   "check-agents",
		Short: "Check which agents are available and responding",
		Long: `Check which agents are installed and can produce output.

For each agent found on PATH, runs a short smoke-test prompt with a timeout
to verify the agent is actually functional. Agents with structured output are
checked through the JSON Schema mode their reviews use.

Examples:
  roborev check-agents                  # Check all agents
  roborev check-agents --agent codex    # Check only codex
  roborev check-agents --timeout 30     # 30 second timeout per agent
  roborev check-agents --large-prompt   # Test with 33KB+ prompt (Windows limit check)`,
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := loadClientConfig()
			if err != nil {
				return fmt.Errorf("load global config: %w", err)
			}

			defer applyDaemonAgentSettings(cfg)()

			repoCfg, repoPath, err := loadCommandRepoConfig(cmd)
			if err != nil {
				return fmt.Errorf("load repo config: %w", err)
			}

			names := agent.AvailableNamesFromConfig(repoCfg, cfg)

			timeout := time.Duration(timeoutSecs) * time.Second
			smokePrompt := "Respond with exactly: OK"
			schemaPrompt := "Respond with ok set to true."
			if largePrompt {
				padding := strings.Repeat(smokePadding, 2200)
				smokePrompt = "Respond with exactly: OK\n" + padding
				schemaPrompt = "Respond with ok set to true.\n" + padding
			}

			var passed, failed, skipped int

			for _, name := range names {
				if name == "test" {
					continue
				}
				if agentFilter != "" && name != agentFilter {
					continue
				}

				a, err := agent.GetAvailableExactWithConfigFromConfig(repoCfg, name, cfg)
				if err != nil {
					fmt.Printf("  - %-14s %s\n", name, err)
					skipped++
					continue
				}

				a = applyCodexReviewSettings(a, repoPath, cfg)

				cmdName := ""
				if ca, ok := a.(agent.CommandAgent); ok {
					cmdName = ca.CommandName()
				}

				path, _ := pathenv.LookPath(cmdName)
				fmt.Printf("  ? %-14s %s (%s) ... ", name, cmdName, path)

				ctx, cancel := context.WithTimeout(cmd.Context(), timeout)
				var result string
				if sa, ok := agent.AsStructuredReviewAgent(a); ok {
					var doc jsontext.Value
					doc, err = sa.ReviewWithSchema(
						ctx, repoPath, "HEAD", schemaPrompt, smokeSchema, nil)
					result = string(doc)
				} else {
					result, err = a.Review(ctx, repoPath, "HEAD", smokePrompt, nil)
				}
				cancel()

				if err != nil {
					fmt.Printf("FAIL\n")
					// Indent each line of the error for readability
					for line := range strings.SplitSeq(err.Error(), "\n") {
						line = strings.TrimSpace(line)
						if line != "" {
							fmt.Printf("    %s\n", line)
						}
					}
					failed++
				} else if strings.TrimSpace(result) == "" {
					fmt.Printf("FAIL (empty response)\n")
					failed++
				} else {
					fmt.Printf("OK (%d bytes)\n", len(result))
					passed++
				}
			}

			fmt.Printf("\n%d passed, %d failed, %d skipped\n", passed, failed, skipped)
			if failed > 0 {
				return fmt.Errorf("%d agent(s) failed health check", failed)
			}
			return nil
		},
	}

	cmd.Flags().IntVar(&timeoutSecs, "timeout", 60, "timeout in seconds per agent")
	cmd.Flags().StringVar(&agentFilter, "agent", "", "check only this agent")
	cmd.Flags().BoolVar(&largePrompt, "large-prompt", false,
		"use a 33KB+ prompt to test Windows command-line limits")

	return cmd
}
