package config

import (
	"cmp"
	"context"
	"strings"
	"sync"

	gitrepo "go.kenn.io/kit/git/repo"

	"go.kenn.io/roborev/internal/git"
)

// DefaultBranchConfig is a repository's .roborev.toml on its default branch.
type DefaultBranchConfig struct {
	Ref    string         // full name of a fetched branch; empty without a default branch
	Commit string         // the branch's commit, set when a review job remembers this
	Config *RepoConfig    // nil when the branch has no .roborev.toml
	Raw    map[string]any // Config as written, with explicit zero values
	Err    error          // why the branch's .roborev.toml could not be read
}

// FilesRef is where to read files that belong to this configuration, such as
// templates and REVIEW.md. Within a review job it is the remembered commit, so
// the files match the configuration even after the branch moves.
func (d DefaultBranchConfig) FilesRef() string { return cmp.Or(d.Commit, d.Ref) }

type defaultBranchConfigsKey struct{}

type defaultBranchConfigs struct {
	mu     sync.Mutex
	byRepo map[string]DefaultBranchConfig
}

// RememberDefaultBranchConfigs returns a context under which
// LoadDefaultBranchConfig reads each repository once. A review job uses it: its
// steps each need this configuration, and every read starts several Git
// processes. An uncommitted .roborev.toml is still read each time.
func RememberDefaultBranchConfigs(ctx context.Context) context.Context {
	return context.WithValue(ctx, defaultBranchConfigsKey{},
		&defaultBranchConfigs{byRepo: map[string]DefaultBranchConfig{}})
}

// AssumeNoDefaultBranch is RememberDefaultBranchConfigs for tests whose
// repository is an empty folder: it answers for repoPath without asking Git.
func AssumeNoDefaultBranch(ctx context.Context, repoPath string) context.Context {
	return context.WithValue(ctx, defaultBranchConfigsKey{},
		&defaultBranchConfigs{byRepo: map[string]DefaultBranchConfig{repoPath: {}}})
}

// LoadDefaultBranchConfig finds the default branch and reads its .roborev.toml.
// Callers must not change the returned Config or Raw.
func LoadDefaultBranchConfig(ctx context.Context, repoPath string) DefaultBranchConfig {
	remembered, _ := ctx.Value(defaultBranchConfigsKey{}).(*defaultBranchConfigs)
	if remembered == nil {
		return readDefaultBranchConfig(ctx, repoPath, false)
	}
	remembered.mu.Lock()
	defer remembered.mu.Unlock()
	if found, ok := remembered.byRepo[repoPath]; ok {
		return found
	}
	loaded := readDefaultBranchConfig(ctx, repoPath, true)
	// A failure may be temporary, and a canceled lookup says nothing about the
	// repository. Only parse and experiment config errors stay true for the same commit.
	if loaded.Ref != "" && (loaded.Err == nil || IsConfigParseError(loaded.Err) || IsExperimentConfigError(loaded.Err)) {
		remembered.byRepo[repoPath] = loaded
	}
	return loaded
}

func readDefaultBranchConfig(ctx context.Context, repoPath string, pinCommit bool) DefaultBranchConfig {
	branch, err := gitrepo.DefaultBranch(ctx, repoPath)
	if err != nil {
		return DefaultBranchConfig{}
	}
	// Git resolves origin/<branch> to a local branch of that name first. The
	// full name keeps such a branch from supplying the configuration.
	if strings.HasPrefix(branch, "origin/") {
		branch = "refs/remotes/" + branch
	}
	found := DefaultBranchConfig{Ref: branch}
	if pinCommit {
		if found.Commit, found.Err = git.ResolveSHACtx(ctx, repoPath, branch+"^{commit}"); found.Err != nil {
			return found
		}
	}
	found.Config, found.Raw, found.Err = LoadRepoConfigFromRefWithRaw(ctx, repoPath, found.FilesRef())
	return found
}
