package review

import (
	"context"
	"encoding/json/jsontext"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/spf13/cobra"
	"go.kenn.io/kit/pathenv"
	"go.kenn.io/kit/tui/termtext"

	"go.kenn.io/roborev/cmd/roborev/cli"
	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon/workerpool"
)

// smokeSchema is the strict-mode JSON Schema that check-agents sends to agents
// whose reviews run through ReviewWithSchema.
var smokeSchema = jsontext.Value(
	`{"type":"object","additionalProperties":false,"required":["ok"],` +
		`"properties":{"ok":{"type":"boolean"}}}`)

// checkCIReviewSandbox is replaced in tests, which cannot start the real sandbox.
var checkCIReviewSandbox = workerpool.CheckCIReviewSandbox

const smokePadding = "// padding line\n"

func CheckAgentsCmd() *cobra.Command {
	var (
		timeoutSecs int
		agentFilter string
		largePrompt bool
		sandboxed   bool
	)

	cmd := &cobra.Command{
		Use:   "check-agents",
		Short: "Check which agents are available and responding",
		Long: `Check which agents are installed and can produce output.

For each agent found on PATH, runs a short smoke-test prompt with a timeout
to verify the agent is actually functional. Agents with structured output are
checked through the JSON Schema mode their reviews use.

With --sandbox, checks only Codex, inside the sandbox that the CI poller uses
when ci.sandbox_reviews is on. Codex must run a command there and return its
output. The check makes a real model call with the default model.

Examples:
  roborev check-agents                  # Check all agents
  roborev check-agents --agent codex    # Check only codex
  roborev check-agents --timeout 30     # 30 second timeout per agent
  roborev check-agents --large-prompt   # Test with 33KB+ prompt (Windows limit check)
  roborev check-agents --sandbox        # Check Codex inside the CI review sandbox`,
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := cli.LoadConfig()
			if err != nil {
				return fmt.Errorf("load global config: %w", err)
			}

			repoCfg, repoPath, err := cli.LoadCommandRepoConfig(cmd)
			if err != nil {
				return fmt.Errorf("load repo config: %w", err)
			}

			agent.SetCodexSandboxDisabled(cfg.DisableCodexSandbox)
			if sandboxed {
				if agentFilter != "" && agent.CanonicalName(agentFilter) != "codex" {
					return fmt.Errorf("--sandbox checks only codex, not %s", agentFilter)
				}
				agentFilter = "codex"
			}
			names := agent.AvailableNamesFromConfig(repoCfg, cfg)
			names = slices.DeleteFunc(names, func(name string) bool { return name == "test" })
			if agentFilter != "" {
				name := agent.CanonicalName(agentFilter)
				if !slices.Contains(names, name) {
					return &agent.UnknownAgentError{Name: agentFilter, Known: names}
				}
				names = []string{name}
			}

			timeout := time.Duration(timeoutSecs) * time.Second
			smokePrompt := "Respond with exactly: OK"
			schemaPrompt := "Respond with ok set to true."
			if largePrompt {
				padding := strings.Repeat(smokePadding, 2200)
				smokePrompt = "Respond with exactly: OK\n" + padding
				schemaPrompt = "Respond with ok set to true.\n" + padding
			}

			var passed, failed, skipped int
			width := nameColumnWidth(names)

			for _, name := range names {
				a, err := agent.GetAvailableExactWithConfigFromConfig(repoCfg, name, cfg)
				if err != nil && sandboxed {
					return err
				}
				if err != nil {
					fmt.Printf("  - %s %s\n", padName(name, width), err)
					skipped++
					continue
				}

				a = cli.ApplyCodexReviewSettings(a, repoPath, cfg)

				cmdName := ""
				if ca, ok := a.(agent.CommandAgent); ok {
					cmdName = ca.CommandName()
				}

				path, _ := pathenv.LookPath(cmdName)
				fmt.Printf("  ? %s %s (%s) ... ", padName(name, width), cmdName, path)

				ctx, cancel := context.WithTimeout(cmd.Context(), timeout)
				var result string
				if sandboxed {
					// The check is about the host, so the repository it runs in must not choose the model.
					if model := config.ResolveModelFromConfig("", nil, cfg); model != "" {
						a = a.WithModel(model)
					}
					result, err = checkCIReviewSandbox(ctx, a, cfg.CI.CheckLogDir)
				} else if sa, ok := agent.AsStructuredReviewAgent(a); ok {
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
	cmd.Flags().BoolVar(&sandboxed, "sandbox", false,
		"check Codex inside the CI review sandbox (Linux only)")
	cmd.MarkFlagsMutuallyExclusive("sandbox", "large-prompt")

	return cmd
}

// nameColumnWidth is 14 terminal cells, widened to fit a selected name whose
// cells differ from its character count. A longer plain name pushes out only
// its own row.
func nameColumnWidth(names []string) int {
	width := 14
	for _, name := range names {
		if w := termtext.DisplayWidth(name); w != utf8.RuneCountInString(name) {
			width = max(width, w)
		}
	}
	return width
}

// padName pads an agent name to width terminal cells, so a wide name keeps the
// next column in line.
func padName(name string, width int) string {
	return name + strings.Repeat(" ", max(0, width-termtext.DisplayWidth(name)))
}
