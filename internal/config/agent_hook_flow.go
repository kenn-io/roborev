package config

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	gitcmd "go.kenn.io/kit/git/cmd"
	gitrepo "go.kenn.io/kit/git/repo"
)

// AgentHookReviewFlow pairs an optional flow with its trusted source.
// An empty Ref identifies the worktree fallback.
type AgentHookReviewFlow struct{ Text, Ref string }

// AgentHookRepoConfig is the repository config Agent Hook reminders trust.
type AgentHookRepoConfig struct {
	Config *RepoConfig
	// Ref names the default branch Config came from; empty when Config came
	// from the worktree's own .roborev.toml or no config exists.
	Ref string
	// ReadRef is the fully qualified default branch ref, set whenever one
	// resolves, so REVIEW.md can be read from the same trusted revision.
	ReadRef string
}

// AgentHookFlowValue returns the configured flow text. roborev does not check
// its DOT syntax; the agent reads the flow as written.
func AgentHookFlowValue(value any) (string, error) {
	if value == nil {
		return "", nil
	}
	flow, ok := value.(string)
	if !ok {
		return "", fmt.Errorf("agent_hook.review_flow must be a string")
	}
	return strings.TrimSpace(flow), nil
}

// resolveDefaultBranchRef returns the default branch name and its fully
// qualified ref, so a local branch named origin/main cannot shadow the
// remote default branch.
func resolveDefaultBranchRef(ctx context.Context, repoPath string) (ref, fullRef string, err error) {
	ref, err = gitrepo.DefaultBranch(ctx, repoPath)
	if err := ctx.Err(); err != nil {
		return "", "", err
	}
	if err != nil || ref == "" {
		return "", "", nil
	}
	if !strings.HasPrefix(ref, "origin/") {
		return ref, "refs/heads/" + ref, nil
	}
	remoteHead, err := gitcmd.New().Output(ctx, repoPath, "symbolic-ref", "refs/remotes/origin/HEAD")
	if err := ctx.Err(); err != nil {
		return "", "", err
	}
	if err != nil {
		return ref, "", err
	}
	switch remoteHeadRef := strings.TrimSpace(string(remoteHead)); remoteHeadRef {
	case "refs/remotes/" + ref:
		return ref, remoteHeadRef, nil
	case "refs/remotes/origin/" + ref:
		// DefaultBranch found a local branch with an origin/ prefix.
		return ref, "refs/heads/" + ref, nil
	default:
		return ref, "", fmt.Errorf("origin/HEAD changed while resolving default branch %q", ref)
	}
}

// LoadAgentHookRepoConfig reads config from the default branch, falling back
// to worktree/.roborev.toml only when that branch has no config or no default
// branch resolves. Unlike ordinary loading, a linked worktree never inherits
// the main checkout's config. An error on the default branch never falls
// back.
func LoadAgentHookRepoConfig(ctx context.Context, worktree string) (AgentHookRepoConfig, error) {
	ref, readRef, err := resolveDefaultBranchRef(ctx, worktree)
	if err != nil {
		return AgentHookRepoConfig{Ref: ref}, err
	}
	src, err := loadRepoConfigRefOrPath(ctx, worktree, readRef, filepath.Join(worktree, ".roborev.toml"))
	if err == nil {
		err = ctx.Err()
	}
	result := AgentHookRepoConfig{ReadRef: readRef}
	if src.Ref != "" {
		result.Ref = ref
	}
	if err != nil {
		return AgentHookRepoConfig{Ref: result.Ref}, err
	}
	result.Config = src.Config
	return result, nil
}

// LoadAgentHookReviewFlow loads agent_hook.review_flow from the config
// LoadAgentHookRepoConfig trusts.
func LoadAgentHookReviewFlow(ctx context.Context, worktree string) (AgentHookReviewFlow, error) {
	if strings.TrimSpace(worktree) == "" {
		return AgentHookReviewFlow{}, nil
	}
	src, err := LoadAgentHookRepoConfig(ctx, worktree)
	result := AgentHookReviewFlow{Ref: src.Ref}
	if err != nil || src.Config == nil {
		return result, err
	}
	result.Text, err = AgentHookFlowValue(src.Config.AgentHook.ReviewFlow)
	return result, err
}
