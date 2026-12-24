package main

import (
	"context"
	"fmt"
	"strings"

	"github.com/spf13/cobra"
	gitrepo "go.kenn.io/kit/git/repo"
	gitworktree "go.kenn.io/kit/git/worktree"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/git"
	"go.kenn.io/roborev/internal/prompt"
	"go.kenn.io/roborev/internal/storage"
)

// refineReviewIncludes tests whether a re-review covers the last implemented fix.
func refineReviewIncludes(ctx context.Context, repoPath string, review *storage.Review, sha string) bool {
	if review.Job == nil {
		return false
	}
	endpoint, ok := refinePlanReviewEndpoint(review.Job.GitRef)
	if !ok {
		return false
	}
	resolved, err := resolveReviewEndpoint(ctx, repoPath, endpoint)
	if err != nil {
		return false
	}
	if sha == resolved {
		return true // usually the re-review of exactly this fix
	}
	includes, err := gitrepo.IsAncestor(ctx, repoPath, sha, resolved)
	return err == nil && includes
}

// resolveReviewEndpoint is Git's rev-parse without a process for a full commit ID,
// which reviews almost always hold.
func resolveReviewEndpoint(ctx context.Context, repoPath, endpoint string) (string, error) {
	resolved, err := git.ResolveSHAsCtx(ctx, repoPath, []string{endpoint})
	if err != nil {
		return "", err
	}
	if resolved[endpoint] == "" {
		return "", fmt.Errorf("unknown revision %q", endpoint)
	}
	return resolved[endpoint], nil
}

// runRefinePlanOnly takes one snapshot without closing or queueing reviews.
// Other branches are analyzed in detached worktrees, never checked out here.
func runRefinePlanOnly(cmd *cobra.Command, opts refineOptions) error {
	ctx := cmd.Context()
	repoPath, err := gitrepo.Root(ctx, ".")
	if err != nil {
		return err
	}
	var mergeBase string
	if opts.allBranches {
		if git.IsRebaseInProgress(repoPath) || !git.IsWorkingTreeClean(repoPath) {
			return fmt.Errorf("planning requires a clean working tree without a rebase")
		}
	} else {
		repoPath, _, _, mergeBase, err = validateRefineContext(ctx, repoPath, opts.since, opts.branch)
		if err != nil {
			return err
		}
	}
	cfg, err := loadClientConfig()
	if err != nil {
		return err
	}
	var reasoning, minSev string
	if !opts.allBranches {
		if err := config.ValidateRepoConfig(repoPath); err != nil {
			return err
		}
		reasoning, err = config.ResolveRefineReasoning(opts.reasoning, repoPath, cfg)
		if err != nil {
			return err
		}
		minSev, err = config.ResolveRefineMinSeverity(opts.minSeverity, repoPath, cfg)
		if err != nil {
			return err
		}
	}
	if err := ensureDaemon(); err != nil {
		return err
	}
	agent.SetAnthropicAPIKey(cfg.AnthropicAPIKey)
	// Select by commit ancestry below; recorded branch names can outlive a rename.
	jobs, err := queryRefineFailures(ctx, repoPath, "")
	if err != nil {
		return err
	}
	if len(jobs) == 0 {
		cmd.Println("No failed reviews to plan.")
		return nil
	}
	if !opts.newestFirst {
		for i, j := 0, len(jobs)-1; i < j; i, j = i+1, j-1 {
			jobs[i], jobs[j] = jobs[j], jobs[i]
		}
	}
	failed := make(map[string]bool)
	planned := 0
	for _, job := range jobs {
		target := "HEAD"
		if opts.allBranches {
			target, err = refineBranchTarget(ctx, repoPath, job)
			if err != nil {
				return err
			}
			if target == "" {
				continue
			}
		} else {
			include, err := inRefinePlanRange(ctx, repoPath, mergeBase, job)
			if err != nil {
				return err
			}
			if !include {
				continue
			}
		}
		review, e := fetchReview(ctx, getDaemonEndpoint().BaseURL(), job.ID)
		if e != nil {
			return e
		}
		review.Job = &job
		commitID, lookupRef := job.LegacyCommentLookupTarget()
		comments, e := fetchComments(ctx, getDaemonEndpoint().BaseURL(), job.ID, commitID, lookupRef)
		if e != nil {
			return e
		}
		e = planRefineReviewAtTarget(ctx, cmd, repoPath, target, opts, cfg, reasoning, minSev, job, review, comments, failed)
		if e != nil {
			return e
		}
		planned++
	}
	if planned == 0 {
		cmd.Println("No failed reviews to plan.")
	}
	return nil
}

// Match mergeBase..HEAD, including side branches merged after the base.
func inRefinePlanRange(ctx context.Context, repoPath, mergeBase string, job storage.ReviewJob) (bool, error) {
	var endpoint string
	if job.Source == storage.JobSourceCIBranch {
		var err error
		endpoint, err = defaultReviewEndpoint(ctx, repoPath, job)
		if err != nil || endpoint == "" {
			return false, err
		}
	} else {
		var ok bool
		endpoint, ok = refinePlanReviewEndpoint(job.GitRef)
		if !ok {
			return false, nil
		}
	}
	sha, err := git.ResolveCommitCtx(ctx, repoPath, endpoint)
	if err != nil {
		return false, nil
	}
	inBase, err := gitrepo.IsAncestor(ctx, repoPath, sha, mergeBase)
	if err != nil || inBase {
		return false, err
	}
	return gitrepo.IsAncestor(ctx, repoPath, sha, "HEAD")
}

func planRefineReviewAtTarget(
	ctx context.Context,
	cmd *cobra.Command,
	repoPath, target string,
	opts refineOptions,
	cfg *config.Config,
	reasoning, minSeverity string,
	job storage.ReviewJob,
	review *storage.Review,
	comments []storage.Response,
	failed map[string]bool,
) (err error) {
	planningRepoPath := repoPath
	if opts.allBranches {
		worktree, createErr := gitworktree.Create(ctx, repoPath, target, gitworktree.Options{
			Prefix: "roborev-refine-plan-context-",
		})
		if createErr != nil {
			return fmt.Errorf("create target branch planning context: %w", createErr)
		}
		planningRepoPath = worktree.Dir
		defer func() {
			if closeErr := worktree.Close(context.Background()); closeErr != nil && err == nil {
				err = fmt.Errorf("close target branch planning context: %w", closeErr)
			}
		}()

		if err := config.ValidateRepoConfig(planningRepoPath); err != nil {
			return err
		}
		reasoning, err = config.ResolveRefineReasoning(opts.reasoning, planningRepoPath, cfg)
		if err != nil {
			return err
		}
		minSeverity, err = config.ResolveRefineMinSeverity(opts.minSeverity, planningRepoPath, cfg)
		if err != nil {
			return err
		}
	}

	resolution, err := agent.ResolveWorkflowConfig(opts.agentName, planningRepoPath, cfg, "refine", reasoning)
	if err != nil {
		return err
	}
	a, err := selectRefineAgent(
		planningRepoPath, cfg, resolution.PreferredAgent,
		agent.ParseReasoningLevel(reasoning), resolution.BackupAgent,
	)
	if err != nil {
		return err
	}
	a, _ = applyModelForAgent(
		a, resolution.PreferredAgent, resolution.BackupAgent,
		opts.model, planningRepoPath, cfg, "refine", reasoning,
	)
	failover := func() agent.Agent {
		backup := foregroundBackup(ctx, cmd.ErrOrStderr(), resolution, a.Name())
		if backup != nil {
			failed[a.Name()] = true
		}
		return backup
	}
	if failed[a.Name()] {
		if backup := failover(); backup != nil {
			a = backup
		}
	}
	kataDiscussion := fetchKataDiscussionPromptForJob(ctx, getDaemonEndpoint().BaseURL(), &job, review)
	planningPrompt, err := prompt.NewBuilderWithConfig(nil, cfg).
		ForRepo(planningRepoPath, 0).
		WithPlanSkillRoot(repoPath).
		WithKataDiscussion(kataDiscussion).
		BuildPlanPrompt(review, comments, minSeverity)
	if err != nil {
		return err
	}
	_, err = planFixAtRevision(
		ctx, cmd, planningRepoPath, target, a, planningPrompt, "", []int64{job.ID},
		fixOptions{planOnly: true, quiet: opts.quiet}, cfg, failover,
	)
	return err
}

// refineBranchTarget returns the local tip only if it contains the reviewed
// commit or range endpoint. Another clone may have different local branches.
func refineBranchTarget(ctx context.Context, repoPath string, job storage.ReviewJob) (string, error) {
	endpoint, ok := refinePlanReviewEndpoint(job.GitRef)
	if job.Branch == "" || !ok {
		return "", nil
	}
	target, err := gitrepo.Resolve(ctx, repoPath, "refs/heads/"+job.Branch)
	if err != nil {
		return "", nil
	}
	sha, err := git.ResolveCommitCtx(ctx, repoPath, endpoint)
	if err != nil {
		return "", nil
	}
	contains, err := gitrepo.IsAncestor(ctx, repoPath, sha, target)
	if err != nil || !contains {
		return "", err
	}
	return target, nil
}

func refinePlanReviewEndpoint(gitRef string) (string, bool) {
	gitRef = strings.TrimSpace(gitRef)
	if _, endpoint, ok := strings.Cut(gitRef, "..."); ok {
		gitRef = endpoint
	} else if _, endpoint, ok := strings.Cut(gitRef, ".."); ok {
		gitRef = endpoint
	}
	return gitRef, gitRef != ""
}
