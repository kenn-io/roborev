package workerpool

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon/reviewplan"
	"go.kenn.io/roborev/internal/prompt"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

func TestCIReviewJobKeepsItsSettingsWhenTheDefaultBranchMoves(t *testing.T) {
	assert := assert.New(t)
	repo := testutil.NewGitRepo(t)
	repo.CommitFile("REVIEW.md", "Old guidelines.\n", "guidelines")
	repo.CommitFile(".roborev.toml", "exclude_patterns = [\"old\"]\n[review]\nbinary_evidence = true\n", "old")
	job := &storage.ReviewJob{JobType: storage.JobTypeRange, Source: storage.JobSourceCI, CIBaseBranch: "main"}
	cfg := config.DefaultConfig()

	ctx := config.RememberDefaultBranchConfigs(t.Context())
	first, err := reviewplan.LoadCIRepoConfigContext(ctx, repo.Path())
	require.NoError(t, err)
	repo.CommitFile(".roborev.toml", "exclude_patterns = [\"new\"]\n[review]\nbinary_evidence = false\n", "new")
	repo.CommitFile("REVIEW.md", "New guidelines.\n", "guidelines")

	again, err := reviewplan.LoadCIRepoConfigContext(ctx, repo.Path())
	require.NoError(t, err)
	assert.Equal(first, again)
	settings, err := ReviewJobSettings(ctx, job, repo.Path(), cfg)
	require.NoError(t, err)
	assert.True(settings.BinaryEvidence)
	next, err := ReviewJobSettings(config.RememberDefaultBranchConfigs(t.Context()), job, repo.Path(), cfg)
	require.NoError(t, err)
	assert.False(next.BinaryEvidence, "the next job uses the new settings")
	assert.Equal("Old guidelines.", strings.TrimSpace(prompt.LoadGuidelines(ctx, repo.Path())))
	assert.Equal("New guidelines.", strings.TrimSpace(prompt.LoadGuidelines(t.Context(), repo.Path())))
	assert.Equal([]string{"old"}, config.ResolveExcludePatterns(ctx, repo.Path(), nil, ""))
}

func TestCIReviewJobUsesTheTemplateThatBelongsToItsSettings(t *testing.T) {
	tc := newWorkerTestContext(t, 1)
	repo := tc.GitRepo
	setRubric := func(file, text string) {
		repo.CommitFiles(map[string]string{
			file:            text,
			".roborev.toml": "[review.types.custom]\ntemplate = \"" + file + "\"\n",
		}, "Set the rubric")
	}
	setRubric("old.md", "Old rubric.")
	// The reviewed commit is unrelated, so the rubric can only come from the template.
	reviewed := repo.CommitFile("code.txt", "code\n", "Add code")
	branch := repo.Run("branch", "--show-current")
	job := &storage.ReviewJob{
		RepoID: tc.Repo.ID, JobType: storage.JobTypeReview, Source: storage.JobSourceCI,
		CIBaseBranch: branch, ReviewType: "custom", GitRef: reviewed,
	}
	cfg := config.DefaultConfig()
	build := func(ctx context.Context) string {
		builder, err := tc.Pool.promptBuilderForJob(ctx, preparedJobCheckout{promptRepoPath: tc.TmpDir}, job, cfg)
		require.NoError(t, err)
		built, err := builder.BuildResultWithAdditionalContext(job.GitRef, 0, "test", job.ReviewType, "", "")
		require.NoError(t, err)
		return built.Prompt
	}

	ctx := config.RememberDefaultBranchConfigs(t.Context())
	_, err := ReviewJobSettings(ctx, job, tc.TmpDir, cfg)
	require.NoError(t, err)
	repo.Run("rm", "-q", "old.md")
	setRubric("new.md", "New rubric.")

	running := build(ctx)
	assert.Contains(t, running, "Old rubric.")
	assert.NotContains(t, running, "New rubric.")
	assert.Contains(t, build(t.Context()), "New rubric.", "the next job uses the new template")
}
