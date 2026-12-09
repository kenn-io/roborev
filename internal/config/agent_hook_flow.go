package config

import (
	"context"
	"strings"

	gitrepo "go.kenn.io/kit/git/repo"
)

// AgentHookReviewFlow pairs an optional repository review flow with its source
// branch ref. An empty Ref means the flow came from the working tree.
type AgentHookReviewFlow struct {
	Text string
	Ref  string
}

// LoadAgentHookReviewFlow loads agent_hook.review_flow from the default
// branch's .roborev.toml, falling back to the filesystem config when no
// default branch resolves or it has no .roborev.toml. Errors reading or
// parsing the default branch config never fall back to disk.
func LoadAgentHookReviewFlow(ctx context.Context, repoPath string) (AgentHookReviewFlow, error) {
	if defaultBranch, err := gitrepo.DefaultBranch(ctx, repoPath); err == nil && defaultBranch != "" {
		cfg, err := LoadRepoConfigFromRef(repoPath, defaultBranch)
		if err != nil {
			return AgentHookReviewFlow{Ref: defaultBranch}, err
		}
		if cfg != nil {
			return AgentHookReviewFlow{Text: strings.TrimSpace(cfg.AgentHook.ReviewFlow), Ref: defaultBranch}, nil
		}
	}
	if err := ctx.Err(); err != nil {
		return AgentHookReviewFlow{}, err
	}
	cfg, err := LoadRepoConfig(repoPath)
	if err != nil || cfg == nil {
		return AgentHookReviewFlow{}, err
	}
	return AgentHookReviewFlow{Text: strings.TrimSpace(cfg.AgentHook.ReviewFlow)}, nil
}
