package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/spf13/cobra"
	gitrepo "go.kenn.io/kit/git/repo"

	"go.kenn.io/roborev/cmd/roborev/cli"
	"go.kenn.io/roborev/cmd/roborev/lifecycle"
	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/git"
	"go.kenn.io/roborev/internal/prompt"
)

type planningStateError struct {
	reason string
}

func (e *planningStateError) Error() string { return e.reason }

// agentCallTimeout gives planning and implementation agent calls the same deadline.
const agentCallTimeout = time.Hour

func withAgentCallTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, agentCallTimeout)
}

// planFix validates and stores a read-only plan before any foreground edits.
// When opts.classify reports a quota or session limit, the error is an
// *agentLimitError.
func planFix(ctx context.Context, cmd *cobra.Command, repoPath string, tracker *fixSessionTracker, planningPrompt, implementationPrompt string, jobIDs []int64, opts fixOptions, cfg *config.Config) (string, error) {
	planned, err := planFixAtRevision(ctx, cmd, repoPath, "HEAD", tracker.base, planningPrompt, implementationPrompt, jobIDs, opts, cfg, func() agent.Agent { return tracker.failover(ctx, opts, cmd.ErrOrStderr()) })
	if err != nil && opts.classify != nil {
		cls := opts.classify(agent.CanonicalName(tracker.base.Name()), err.Error())
		if cls.Kind == agent.LimitKindQuota || cls.Kind == agent.LimitKindSession {
			return "", &agentLimitError{Classification: cls}
		}
	}
	return planned, err
}

func planFixAtRevision(ctx context.Context, cmd *cobra.Command, repoPath, ref string, a agent.Agent, planningPrompt, implementationPrompt string, jobIDs []int64, opts fixOptions, cfg *config.Config, failover func() agent.Agent) (string, error) {
	head, err := gitrepo.Resolve(ctx, repoPath, "HEAD")
	if err != nil {
		return "", fmt.Errorf("resolve planning revision: %w", err)
	}
	branch := gitrepo.CurrentBranch(ctx, repoPath)
	dirty, err := git.GetDirtyFilesChangedCtx(ctx, repoPath)
	if err != nil {
		return "", err
	}
	if len(dirty) > 0 {
		return "", &planningStateError{reason: "planned fixes require a clean working tree; commit or stash changes first"}
	}
	if !opts.quiet {
		cmd.Printf("Planning fix for jobs %s...\n", formatJobIDs(jobIDs))
	}
	planningHead, err := gitrepo.Resolve(ctx, repoPath, ref)
	if err != nil {
		return "", err
	}
	planCtx, cancelPlan := withAgentCallTimeout(ctx)
	plan, planErr := agent.RunPlan(planCtx, a, repoPath, planningHead, planningPrompt, io.Discard, func(path, text string) (string, func(), error) {
		prepared, err := prompt.NewBuilderWithConfig(nil, cfg).ForRepo(repoPath, 0).Prepare(text, prompt.SnapshotTarget{RepoPath: path, ConfigRepoPath: repoPath})
		return prepared.Prompt, prepared.Cleanup, err
	})
	cancelPlan()
	// Validate the caller even when planning fails: refine may retry the error.
	after, err := gitrepo.Resolve(ctx, repoPath, "HEAD")
	if err != nil {
		return "", err
	}
	dirty, err = git.GetDirtyFilesChangedCtx(ctx, repoPath)
	if err != nil {
		return "", err
	}
	if len(dirty) > 0 || after != head || gitrepo.CurrentBranch(ctx, repoPath) != branch {
		return "", &planningStateError{reason: "working tree or HEAD changed during planning; refusing to implement"}
	}
	if errors.Is(planErr, agent.ErrPlanningAgent) && failover != nil {
		if backup := failover(); backup != nil {
			if !opts.quiet {
				reportAgentSwitch(cmd.OutOrStdout(), a.Name(), planErr, backup.Name())
			}
			return planFixAtRevision(ctx, cmd, repoPath, planningHead, backup, planningPrompt, implementationPrompt, jobIDs, opts, cfg, nil)
		}
	}
	if planErr != nil {
		return "", planErr
	}
	for _, jobID := range jobIDs {
		if err := addJobResponse(ctx, lifecycle.GetDaemonEndpoint().BaseURL(), jobID, "roborev-plan", "## Plan\n\n"+plan); err != nil {
			return "", fmt.Errorf("store plan for job %d: %w", jobID, err)
		}
	}
	if opts.planOnly || !opts.quiet {
		fmt.Fprintf(cmd.OutOrStdout(), "\nPlan for jobs %s:\n%s\n\n", formatJobIDs(jobIDs), cli.SanitizeExcerpt(plan))
	}
	implementationPrompt = prompt.WithFixPlan(implementationPrompt, plan)
	return implementationPrompt, nil
}

func batchPlanningContext(ctx context.Context, repoPath string, entries []prompt.FixBatchEntry) string {
	var findings strings.Builder
	for _, entry := range entries {
		review := *entry.Review
		review.Job = entry.Job
		fmt.Fprintf(&findings, "## Job %d\n\n%s\n\n", entry.JobID, prompt.FixPlanReviewContext(ctx, repoPath, &review))
		attempts, comments, plans := prompt.SplitResponses(entry.Comments)
		findings.WriteString(prompt.FormatPlans(plans))
		findings.WriteString(prompt.FormatToolAttempts(attempts))
		findings.WriteString(prompt.FormatUserComments(comments))
		findings.WriteString(prompt.FormatKataDiscussionSection(entry.KataDiscussion))
	}
	return findings.String()
}
