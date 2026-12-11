package config

import (
	"context"
	"strings"

	gitrepo "go.kenn.io/kit/git/repo"

	"go.kenn.io/roborev/internal/git"
)

// AgentHookReviewFlow pairs an optional repository review flow with its source
// branch ref. An empty Ref means the flow came from the working tree.
type AgentHookReviewFlow struct {
	Text string
	Ref  string
}

// AgentHookSettings holds a repository's agent_hook table with the branch ref
// it was read from. An empty Ref means the table came from the working tree.
type AgentHookSettings struct {
	RepoAgentHookConfig
	Ref string
}

// LoadAgentHookSettings loads the agent_hook table from the default branch's
// .roborev.toml, falling back to the filesystem config when no default branch
// resolves or it has no .roborev.toml. Errors reading or parsing the default
// branch config never fall back to disk. A path inside a worktree reads the
// worktree root's config.
func LoadAgentHookSettings(ctx context.Context, repoPath string) (AgentHookSettings, error) {
	if root, err := git.GetRepoRootCtx(ctx, repoPath); err == nil && root != "" {
		repoPath = root
	}
	if defaultBranch, err := gitrepo.DefaultBranch(ctx, repoPath); err == nil && defaultBranch != "" {
		cfg, err := LoadRepoConfigFromRef(repoPath, defaultBranch)
		if err != nil {
			return AgentHookSettings{Ref: defaultBranch}, err
		}
		if cfg != nil {
			return AgentHookSettings{RepoAgentHookConfig: cfg.AgentHook, Ref: defaultBranch}, nil
		}
	}
	if err := ctx.Err(); err != nil {
		return AgentHookSettings{}, err
	}
	cfg, err := LoadRepoConfig(repoPath)
	if err != nil || cfg == nil {
		return AgentHookSettings{}, err
	}
	return AgentHookSettings{RepoAgentHookConfig: cfg.AgentHook}, nil
}

// LoadAgentHookReviewFlow loads agent_hook.review_flow the way
// LoadAgentHookSettings loads the table.
func LoadAgentHookReviewFlow(ctx context.Context, repoPath string) (AgentHookReviewFlow, error) {
	s, err := LoadAgentHookSettings(ctx, repoPath)
	return AgentHookReviewFlow{Text: strings.TrimSpace(s.ReviewFlow), Ref: s.Ref}, err
}

// AgentHookActsOnFirstFailedReview reports whether the repository asks the hook
// to act on its first failed review. Such a repository reviews every commit at
// once, so a review is queued for the hook to wait on. A settings load error
// reports false and leaves the user's batching in place.
func AgentHookActsOnFirstFailedReview(repoPath string) bool {
	s, err := LoadAgentHookSettings(context.Background(), repoPath)
	return err == nil && s.ActOnFirstFailedReview
}
