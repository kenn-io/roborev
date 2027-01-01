package review

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"

	"github.com/spf13/cobra"

	"go.kenn.io/roborev/cmd/roborev/cli"
	"go.kenn.io/roborev/cmd/roborev/lifecycle"
	"go.kenn.io/roborev/cmd/roborev/session"
	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/agent/launch"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/goalreview"
	"go.kenn.io/roborev/internal/kata"
	"go.kenn.io/roborev/internal/prompt"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/streamfmt"
	roborevclient "go.kenn.io/roborev/pkg/client"
)

// goalReviewRunner keeps CLI flow tests independent of an installed agent CLI.
type goalReviewRunner func(context.Context, agent.Agent, string, goalreview.Snapshot, prompt.SnapshotResult, io.Writer) ([]goalreview.Finding, error)

func runGoalReview(cmd *cobra.Command, root string, options goalreview.AgentOptions, local, wait, quiet, all bool, spec, plan *string) error {
	return runGoalReviewWithRunner(cmd, root, options, local, wait, quiet, all, spec, plan, goalreview.RunPrepared)
}

func runGoalReviewWithRunner(cmd *cobra.Command, root string, options goalreview.AgentOptions, local, wait, quiet, all bool, spec, plan *string, runner goalReviewRunner) error {
	if !local {
		if err := lifecycle.EnsureDaemon(); err != nil {
			return err
		}
		ep := lifecycle.GetDaemonEndpoint()
		data, err := json.Marshal(daemonapi.EnqueueRequest{RepoPath: root, ReviewType: config.ReviewTypeGoal, Agent: options.Agent, Model: options.Model, Provider: options.Provider, Reasoning: options.Reasoning, SpecFile: spec, PlanFile: plan})
		if err != nil {
			return err
		}
		resp, err := ep.APIClient(0).EnqueueJobRaw(cmd.Context(), nil, roborevclient.WithBody(data))
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusCreated {
			body, _ := io.ReadAll(resp.Body)
			return fmt.Errorf("goal review failed: %s", body)
		}
		var job storage.ReviewJob
		if err := json.NewDecoder(resp.Body).Decode(&job); err != nil {
			return err
		}
		if !quiet {
			cmd.Println(describeEnqueue(job, 0, false))
		}
		if wait {
			return cli.SilenceIfExit(cmd, session.WaitForJob(cmd, ep, job.ID, quiet, all))
		}
		return nil
	}
	cfg, err := cli.LoadConfig()
	if err != nil {
		return err
	}
	agent.SetAnthropicAPIKey(cfg.AnthropicAPIKey)
	repo, err := config.LoadRepoConfig(root)
	if err != nil {
		return err
	}
	selection, err := goalreview.Select(repo, spec, plan)
	if err != nil {
		return err
	}
	snapshot, err := goalreview.Capture(cmd.Context(), root, selection, kata.NewFromConfig(root, cfg))
	if err != nil {
		return err
	}
	prepared, err := prompt.NewBuilderWithConfig(nil, cfg).ForRepo(root, 0).Prepare(
		goalreview.BuildPrompt(snapshot),
		prompt.SnapshotTarget{RepoPath: root, ConfigRepoPath: root},
	)
	if err != nil {
		return err
	}
	if prepared.Cleanup != nil {
		defer prepared.Cleanup()
	}
	a, _, err := goalreview.ResolveAgent(root, cfg, options)
	if err != nil {
		return err
	}
	runCtx := launch.WithEnvAllowlist(cmd.Context(), cfg.AgentEnvAllowlist)
	findings, err := runner(runCtx, a, root, snapshot, prepared, io.Discard)
	if err != nil {
		return err
	}
	if !quiet {
		fmt.Fprintln(cmd.OutOrStdout(), streamfmt.SanitizeBlock(goalreview.Render(findings)))
	}
	if len(findings) > 0 {
		return cli.SilenceIfExit(cmd, &cli.ExitError{Code: 1})
	}
	return nil
}
