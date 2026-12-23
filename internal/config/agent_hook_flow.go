package config

import (
	"context"
	"strings"
	"sync"

	gitrepo "go.kenn.io/kit/git/repo"
)

// AgentHookReviewFlow pairs an optional repository review flow with its source
// branch ref. An empty Ref means the flow came from the working tree.
type AgentHookReviewFlow struct {
	Text string
	Ref  string
	// ActOnFirstFailedReview is agent_hook.act_on_first_failed_review.
	ActOnFirstFailedReview bool
}

// LoadAgentHookReviewFlow loads agent_hook.review_flow from the default
// branch's .roborev.toml, falling back to the filesystem config when no
// default branch resolves or it has no .roborev.toml. Errors reading or
// parsing the default branch config never fall back to disk.
func LoadAgentHookReviewFlow(ctx context.Context, repoPath string) (AgentHookReviewFlow, error) {
	flow, err := defaultBranchHookFlow(ctx, repoPath)
	if err != nil || flow.Ref != "" {
		return flow, err
	}
	return localHookFlow(ctx, repoPath)
}

func defaultBranchHookFlow(ctx context.Context, repoPath string) (AgentHookReviewFlow, error) {
	if defaultBranch, err := gitrepo.DefaultBranch(ctx, repoPath); err == nil && defaultBranch != "" {
		cfg, err := LoadRepoConfigFromRef(repoPath, defaultBranch)
		if err != nil {
			return AgentHookReviewFlow{Ref: defaultBranch}, err
		}
		if cfg != nil {
			return AgentHookReviewFlow{
				Text:                   strings.TrimSpace(cfg.AgentHook.ReviewFlow),
				Ref:                    defaultBranch,
				ActOnFirstFailedReview: cfg.AgentHook.ActOnFirstFailedReview,
			}, nil
		}
	}
	return AgentHookReviewFlow{}, nil
}

func localHookFlow(ctx context.Context, repoPath string) (AgentHookReviewFlow, error) {
	if err := ctx.Err(); err != nil {
		return AgentHookReviewFlow{}, err
	}
	cfg, err := LoadRepoConfig(repoPath)
	if err != nil || cfg == nil {
		return AgentHookReviewFlow{}, err
	}
	return AgentHookReviewFlow{
		Text:                   strings.TrimSpace(cfg.AgentHook.ReviewFlow),
		ActOnFirstFailedReview: cfg.AgentHook.ActOnFirstFailedReview,
	}, nil
}

// AgentHookActsOnFirstFailedReview reports whether the repository asks the hook
// to act on its first failed review. Such a repository reviews every commit at
// once, so a review is queued for the hook to wait on. A settings load error
// reports false and leaves the user's batching in place.
func AgentHookActsOnFirstFailedReview(repoPath string) bool {
	flow, err := LoadAgentHookReviewFlow(context.Background(), repoPath)
	return err == nil && flow.ActOnFirstFailedReview
}

// RefineRangeReviewCheck reports whether a pending fix might have a range
// review. Reuse the default branch policy for this run, but reread local
// settings after each fix, including the fallback when no policy exists.
func RefineRangeReviewCheck(ctx context.Context, repoPath string) func() bool {
	defaultFlow := sync.OnceValues(func() (AgentHookReviewFlow, error) {
		return defaultBranchHookFlow(ctx, repoPath)
	})
	return func() bool {
		flow, err := defaultFlow()
		if err == nil && flow.Ref == "" {
			flow, err = localHookFlow(ctx, repoPath)
		}
		if err == nil && flow.ActOnFirstFailedReview {
			return true
		}
		period, err := postCommitQuietPeriod(repoPath)
		size, _ := postCommitBatchSize(repoPath)
		return err != nil || period > 0 || size >= 2 || ResolvePostCommitReview(repoPath) == "branch"
	}
}
