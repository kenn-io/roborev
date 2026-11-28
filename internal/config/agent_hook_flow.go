package config

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	gitcmd "go.kenn.io/kit/git/cmd"
	gitrepo "go.kenn.io/kit/git/repo"
	"gonum.org/v1/gonum/graph/formats/dot"
)

// AgentHookReviewFlow pairs an optional valid flow with its trusted source.
// An empty Ref identifies the working tree fallback.
type AgentHookReviewFlow struct{ Text, Ref string }

func AgentHookFlowValue(value any) (string, error) {
	if value == nil {
		return "", nil
	}
	flow, ok := value.(string)
	if !ok {
		return "", fmt.Errorf("agent_hook.review_flow must be a string")
	}
	flow = strings.TrimSpace(strings.ReplaceAll(flow, "\r\n", "\n"))
	if flow == "" {
		return "", nil
	}
	parsed, err := dot.ParseString(flow)
	if err != nil {
		return "", fmt.Errorf("agent_hook.review_flow: %w", err)
	}
	if len(parsed.Graphs) != 1 {
		return "", fmt.Errorf("agent_hook.review_flow must be one DOT graph")
	}
	return flow, nil
}

func ResolveDefaultBranchRevision(ctx context.Context, repoPath string) (ref, revision string, err error) {
	if err := ctx.Err(); err != nil {
		return "", "", err
	}
	ref, err = gitrepo.DefaultBranch(ctx, repoPath)
	if err := ctx.Err(); err != nil {
		return "", "", err
	}
	if err != nil || ref == "" {
		return "", "", nil
	}

	// Fully qualify before resolving: a local branch named origin/main must
	// not shadow the remote default branch. Pin readers to the commit.
	fullRef := "refs/heads/" + ref
	if strings.HasPrefix(ref, "origin/") {
		remoteHead, err := gitcmd.New().Output(ctx, repoPath, "symbolic-ref", "refs/remotes/origin/HEAD")
		if err := ctx.Err(); err != nil {
			return "", "", err
		}
		if err != nil {
			return ref, "", err
		}
		remoteHeadRef := strings.TrimSpace(string(remoteHead))
		switch remoteHeadRef {
		case "refs/remotes/" + ref:
			fullRef = remoteHeadRef
		case "refs/remotes/origin/" + ref:
			// DefaultBranch found a local branch with an origin/ prefix.
		default:
			return ref, "", fmt.Errorf("origin/HEAD changed while resolving default branch %q", ref)
		}
	}
	if err := ctx.Err(); err != nil {
		return "", "", err
	}
	out, err := gitcmd.New().Output(ctx, repoPath, "rev-parse", "--verify", fullRef+"^{commit}")
	if err := ctx.Err(); err != nil {
		return "", "", err
	}
	if err != nil {
		return ref, "", err
	}
	return ref, strings.TrimSpace(string(out)), nil
}

// LoadAgentHookReviewFlow never falls back after an error in trusted config.
func LoadAgentHookReviewFlow(ctx context.Context, repoPath string) (AgentHookReviewFlow, error) {
	if strings.TrimSpace(repoPath) == "" {
		return AgentHookReviewFlow{}, nil
	}
	ref, revision, err := ResolveDefaultBranchRevision(ctx, repoPath)
	if err != nil {
		return AgentHookReviewFlow{Ref: ref}, err
	}
	var cfg *RepoConfig
	if ref != "" {
		cfg, _, err = loadRepoConfigFromRefWithRawContext(ctx, repoPath, revision)
		if err != nil {
			return AgentHookReviewFlow{Ref: ref}, err
		}
	}
	result := AgentHookReviewFlow{Ref: ref}
	if cfg == nil {
		result.Ref = ""
		cfg, _, err = loadRepoConfigWithRawPath(filepath.Join(repoPath, ".roborev.toml"))
		if err != nil {
			return result, err
		}
	}
	if ctx.Err() != nil {
		return AgentHookReviewFlow{}, ctx.Err()
	}
	if cfg != nil {
		result.Text, err = AgentHookFlowValue(cfg.AgentHook.ReviewFlow)
	}
	return result, err
}
