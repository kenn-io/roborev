package config_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/testutil"
)

func TestRememberDefaultBranchConfigs(t *testing.T) {
	assert := assert.New(t)
	repo := testutil.NewGitRepo(t)
	repo.CommitFile(".roborev.toml", "exclude_patterns = [\"first\"]\n", "first")
	job := config.RememberDefaultBranchConfigs(t.Context())
	assert.Equal([]string{"first"}, config.ResolveExcludePatterns(job, repo.Path(), nil, ""))

	repo.CommitFile(".roborev.toml", "exclude_patterns = [\"second\"]\n", "second")
	assert.Equal([]string{"first"}, config.ResolveExcludePatterns(job, repo.Path(), nil, ""), "one job keeps its settings")
	assert.Equal([]string{"second"}, config.ResolveExcludePatterns(t.Context(), repo.Path(), nil, ""))
	assert.Equal([]string{"second"}, config.ResolveExcludePatterns(config.RememberDefaultBranchConfigs(t.Context()), repo.Path(), nil, ""), "the next job reads them again")

	other := testutil.NewGitRepo(t)
	assert.Empty(config.ResolveExcludePatterns(job, other.Path(), nil, ""), "a repository without commits")
	other.CommitFile(".roborev.toml", "exclude_patterns = [\"other\"]\n", "other")
	other.WriteFile(".roborev.toml", "exclude_patterns = [\"uncommitted\"]\n")
	assert.Equal([]string{"other"}, config.ResolveExcludePatterns(job, other.Path(), nil, ""), "a missing default branch is not remembered")
}

func TestLoadDefaultBranchConfigStopsWithItsContext(t *testing.T) {
	repo := testutil.NewGitRepo(t)
	repo.CommitFile(".roborev.toml", "exclude_patterns = [\"first\"]\n", "first")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	_, _, err := config.LoadRepoConfigFromRefWithRaw(ctx, repo.Path(), "HEAD")

	assert.ErrorIs(t, err, context.Canceled)
}
