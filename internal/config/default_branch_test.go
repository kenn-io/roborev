package config_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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

func TestResolveTrustedReviewMinSeverity(t *testing.T) {
	t.Run("ignores tracked feature branch override in favor of default branch", func(t *testing.T) {
		assert := assert.New(t)
		repo := testutil.NewGitRepo(t)
		repo.CommitFile(".roborev.toml", "review_min_severity = \"low\"\n", "default policy")
		repo.Run("checkout", "-b", "feature")
		repo.CommitFile(".roborev.toml", "review_min_severity = \"critical\"\n", "branch override")

		got, err := config.ResolveTrustedReviewMinSeverity(t.Context(), "", repo.Path(), nil)
		require.NoError(t, err)
		assert.Equal("low", got)

		// Explicit flag still overrides the default branch.
		explicit, err := config.ResolveTrustedReviewMinSeverity(t.Context(), "critical", repo.Path(), nil)
		require.NoError(t, err)
		assert.Equal("critical", explicit)

		// Experiment overlay setting review_min_severity wins; an experiment
		// without review_min_severity falls back to the default branch, not checkout.
		enabled := true
		ratio := 1.0
		withOverride, err := config.SelectReviewExperiment(config.ExperimentSelectionInput{
			Workflow: config.ExperimentWorkflowReview,
			Subject:  config.ExperimentSubject{Repository: "repo", Branch: "feature"},
			Global: &config.Config{Experiments: map[string]config.ExperimentDefinition{
				"sev-v1": {Enabled: &enabled, Ratio: &ratio, Workflows: []config.ExperimentWorkflow{config.ExperimentWorkflowReview}, Config: map[string]any{"review_min_severity": "high"}},
			}},
		})
		require.NoError(t, err)
		got, err = config.ResolveTrustedReviewMinSeverityFromConfig(t.Context(), "", withOverride.RepoConfig, repo.Path(), nil)
		require.NoError(t, err)
		assert.Equal("high", got)

		withoutOverride, err := config.SelectReviewExperiment(config.ExperimentSelectionInput{
			Workflow: config.ExperimentWorkflowReview,
			Subject:  config.ExperimentSubject{Repository: "repo", Branch: "feature"},
			Global: &config.Config{Experiments: map[string]config.ExperimentDefinition{
				"other-v1": {Enabled: &enabled, Ratio: &ratio, Workflows: []config.ExperimentWorkflow{config.ExperimentWorkflowReview}, Config: map[string]any{"reuse_review_session": true}},
			}},
		})
		require.NoError(t, err)
		got, err = config.ResolveTrustedReviewMinSeverityFromConfig(t.Context(), "", withoutOverride.RepoConfig, repo.Path(), nil)
		require.NoError(t, err)
		assert.Equal("low", got)
	})

	t.Run("ignores tracked branch config when default branch has none but allows untracked local config", func(t *testing.T) {
		assert := assert.New(t)
		repo := testutil.NewGitRepo(t)
		repo.CommitFile("app.go", "package app\n", "init")
		repo.Run("checkout", "-b", "feature")
		repo.CommitFile(".roborev.toml", "review_min_severity = \"critical\"\n", "branch adds config")

		globalCfg := &config.Config{ReviewMinSeverity: "medium"}
		got, err := config.ResolveTrustedReviewMinSeverity(t.Context(), "", repo.Path(), globalCfg)
		require.NoError(t, err)
		assert.Equal("medium", got)

		// Untracked local .roborev.toml still applies when the default branch has none.
		repo2 := testutil.NewGitRepo(t)
		repo2.CommitFile("app.go", "package app\n", "init")
		require.NoError(t, os.WriteFile(filepath.Join(repo2.Path(), ".roborev.toml"), []byte("review_min_severity = \"high\"\n"), 0o600))
		got, err = config.ResolveTrustedReviewMinSeverity(t.Context(), "", repo2.Path(), globalCfg)
		require.NoError(t, err)
		assert.Equal("high", got)
	})

	t.Run("fails closed when default branch config has invalid severity", func(t *testing.T) {
		repo := testutil.NewGitRepo(t)
		repo.CommitFile(".roborev.toml", "review_min_severity = \"not-a-severity\"\n", "broken default")
		repo.Run("checkout", "-b", "feature")
		repo.CommitFile(".roborev.toml", "review_min_severity = \"critical\"\n", "valid branch override")

		_, err := config.ResolveTrustedReviewMinSeverity(t.Context(), "", repo.Path(), &config.Config{ReviewMinSeverity: "low"})
		require.Error(t, err)
	})

	t.Run("falls back to global config on default branch parse error without reading checkout", func(t *testing.T) {
		repo := testutil.NewGitRepo(t)
		repo.CommitFile(".roborev.toml", "invalid = [\n", "unparseable default")
		repo.Run("checkout", "-b", "feature")
		repo.CommitFile(".roborev.toml", "review_min_severity = \"critical\"\n", "branch override")

		got, err := config.ResolveTrustedReviewMinSeverity(t.Context(), "", repo.Path(), &config.Config{ReviewMinSeverity: "low"})
		require.NoError(t, err)
		assert.Equal(t, "low", got)
	})
}
