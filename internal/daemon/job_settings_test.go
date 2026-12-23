package daemon

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/prompt"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

func TestCIReviewJobKeepsItsSettingsWhenTheDefaultBranchMoves(t *testing.T) {
	assert := assert.New(t)
	repo := testutil.NewGitRepo(t)
	old := repo.CommitFile(".roborev.toml", "exclude_patterns = [\"old\"]\n[review]\nbinary_evidence = true\n", "old")
	job := &storage.ReviewJob{JobType: storage.JobTypeRange, Source: storage.JobSourceCI, CIBaseBranch: "main"}
	cfg := config.DefaultConfig()

	ctx := config.RememberDefaultBranchConfigs(t.Context())
	first, err := loadCIRepoConfigContext(ctx, repo.Path())
	require.NoError(t, err)
	repo.CommitFile(".roborev.toml", "exclude_patterns = [\"new\"]\n[review]\nbinary_evidence = false\n", "new")
	repo.CommitFile("REVIEW.md", "New guidelines.\n", "guidelines")

	again, err := loadCIRepoConfigContext(ctx, repo.Path())
	require.NoError(t, err)
	assert.Equal(first, again)
	settings, err := reviewJobSettings(ctx, job, repo.Path(), cfg)
	require.NoError(t, err)
	assert.True(settings.BinaryEvidence)
	next, err := reviewJobSettings(config.RememberDefaultBranchConfigs(t.Context()), job, repo.Path(), cfg)
	require.NoError(t, err)
	assert.False(next.BinaryEvidence, "the next job uses the new settings")
	assert.NotContains(prompt.LoadGuidelines(ctx, repo.Path()), "New guidelines")
	assert.Contains(prompt.LoadGuidelines(t.Context(), repo.Path()), "New guidelines")
	assert.Equal(old, first.Ref, "templates are read from the commit that the settings came from")
	assert.Equal([]string{"old"}, config.ResolveExcludePatterns(ctx, repo.Path(), nil, ""))
}
