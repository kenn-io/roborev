package config

import (
	"context"
	"strings"
	"sync"

	gitrepo "go.kenn.io/kit/git/repo"
)

// DefaultBranchConfig is a repository's .roborev.toml on its default branch.
type DefaultBranchConfig struct {
	Ref    string         // full name of a fetched branch; empty without a default branch
	Config *RepoConfig    // nil when the branch has no .roborev.toml
	Raw    map[string]any // Config as written, with explicit zero values
	Err    error          // why the branch's .roborev.toml could not be read
}

type defaultBranchConfigsKey struct{}

type defaultBranchConfigs struct {
	mu     sync.Mutex
	byRepo map[string]DefaultBranchConfig
}

// RememberDefaultBranchConfigs returns a context under which
// LoadDefaultBranchConfig reads each repository once. A review job uses it: its
// steps each need this configuration, and every read starts several Git
// processes. It covers only the committed .roborev.toml. REVIEW.md and an
// uncommitted .roborev.toml are still read each time.
func RememberDefaultBranchConfigs(ctx context.Context) context.Context {
	return context.WithValue(ctx, defaultBranchConfigsKey{},
		&defaultBranchConfigs{byRepo: map[string]DefaultBranchConfig{}})
}

// LoadDefaultBranchConfig finds the default branch and reads its .roborev.toml.
// Callers must not change the returned Config or Raw.
func LoadDefaultBranchConfig(ctx context.Context, repoPath string) DefaultBranchConfig {
	remembered, _ := ctx.Value(defaultBranchConfigsKey{}).(*defaultBranchConfigs)
	if remembered == nil {
		return readDefaultBranchConfig(ctx, repoPath)
	}
	remembered.mu.Lock()
	defer remembered.mu.Unlock()
	if found, ok := remembered.byRepo[repoPath]; ok {
		return found
	}
	loaded := readDefaultBranchConfig(ctx, repoPath)
	// A failure may be temporary, and a canceled lookup says nothing about the
	// repository. Only a parse error stays true for the same commit.
	if loaded.Ref != "" && (loaded.Err == nil || IsConfigParseError(loaded.Err)) {
		remembered.byRepo[repoPath] = loaded
	}
	return loaded
}

func readDefaultBranchConfig(ctx context.Context, repoPath string) DefaultBranchConfig {
	branch, err := gitrepo.DefaultBranch(ctx, repoPath)
	if err != nil {
		return DefaultBranchConfig{}
	}
	// Git resolves origin/<branch> to a local branch of that name first. The
	// full name keeps such a branch from supplying the configuration.
	if strings.HasPrefix(branch, "origin/") {
		branch = "refs/remotes/" + branch
	}
	cfg, raw, err := LoadRepoConfigFromRefWithRaw(repoPath, branch)
	return DefaultBranchConfig{Ref: branch, Config: cfg, Raw: raw, Err: err}
}
