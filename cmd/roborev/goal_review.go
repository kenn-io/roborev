package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"

	"github.com/spf13/cobra"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon"
	"go.kenn.io/roborev/internal/goalreview"
	"go.kenn.io/roborev/internal/kata"
	"go.kenn.io/roborev/internal/prompt"
	"go.kenn.io/roborev/internal/storage"
	roborevclient "go.kenn.io/roborev/pkg/client"
)

// goalReviewRunner keeps CLI flow tests independent of an installed agent CLI.
type goalReviewRunner func(context.Context, agent.Agent, string, goalreview.Snapshot, prompt.SnapshotResult, io.Writer) ([]goalreview.Finding, error)

func runGoalReview(cmd *cobra.Command, root string, options goalreview.AgentOptions, local, wait, quiet, all bool, spec, plan *string) error {
	return runGoalReviewWithRunner(cmd, root, options, local, wait, quiet, all, spec, plan, goalreview.RunPrepared)
}

func runGoalReviewWithRunner(cmd *cobra.Command, root string, options goalreview.AgentOptions, local, wait, quiet, all bool, spec, plan *string, runner goalReviewRunner) error {
	if !local {
		if err := ensureDaemon(); err != nil {
			return err
		}
		ep := getDaemonEndpoint()
		req := daemon.EnqueueRequest{RepoPath: root, ReviewType: config.ReviewTypeGoal, Agent: options.Agent, Model: options.Model, Provider: options.Provider, Reasoning: options.Reasoning, SpecFile: spec, PlanFile: plan}
		finding := cmd.Flags().Lookup("kata-finding")
		var resp *http.Response
		if finding != nil && finding.Changed {
			selector := finding.Value.String()
			if _, _, err := goalreview.ParseFindingRef(selector); err != nil {
				return err
			}
			findingReq := daemon.GoalFindingRequest{EnqueueRequest: req, KataFinding: &selector}
			snapshotID, err := previewGoalFinding(cmd, ep, findingReq, quiet)
			if err != nil {
				return err
			}
			if flag := cmd.Flags().Lookup("kata-finding-preview"); flag != nil && flag.Value.String() == "true" {
				return nil
			}
			findingReq.KataFindingSnapshotID = snapshotID
			data, err := json.Marshal(findingReq)
			if err != nil {
				return err
			}
			resp, err = ep.APIClient(0).SubmitGoalFindingRaw(cmd.Context(), nil, roborevclient.WithBody(data))
			if err != nil {
				return err
			}
		} else {
			data, err := json.Marshal(req)
			if err != nil {
				return err
			}
			resp, err = ep.APIClient(0).EnqueueJobRaw(cmd.Context(), nil, roborevclient.WithBody(data))
			if err != nil {
				return err
			}
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusCreated {
			body, _ := io.ReadAll(resp.Body)
			return fmt.Errorf("goal review failed: %s", formatDaemonErrorBody(body, resp.Status))
		}
		var job storage.ReviewJob
		if err := json.NewDecoder(resp.Body).Decode(&job); err != nil {
			return err
		}
		if !quiet {
			cmd.Println(describeEnqueue(job, 0, false))
		}
		if wait {
			return silenceIfExit(cmd, waitForJob(cmd, ep, job.ID, quiet, all))
		}
		return nil
	}
	cfg, err := loadClientConfig()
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
	findings, err := runner(cmd.Context(), a, root, snapshot, prepared, io.Discard)
	if err != nil {
		return err
	}
	if !quiet {
		cmd.Println(goalreview.Render(findings))
	}
	if len(findings) > 0 {
		return silenceIfExit(cmd, &exitError{code: 1})
	}
	return nil
}
