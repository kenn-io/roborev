package reports

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/listing"
	"go.kenn.io/roborev/internal/storage/storagetest"
	"go.kenn.io/roborev/internal/testutil"
)

func TestRepoReviewCountsMatchExport(t *testing.T) {
	t.Parallel()
	db, repo := storagetest.SetupDBAndRepo(t, "review-counts")
	empty, err := db.GetOrCreateRepo("/empty-review-counts")
	require.NoError(t, err)
	commit := storagetest.CreateCommit(t, db, repo.ID, "failed-review")
	failed := storagetest.EnqueueJob(t, db, repo.ID, commit.ID, commit.SHA)
	storagetest.ClaimJob(t, db, "worker")
	_, err = db.FailJob(failed.ID, "worker", "agent error")
	require.NoError(t, err)
	commit = storagetest.CreateCommit(t, db, repo.ID, "queued-review")
	storagetest.EnqueueJob(t, db, repo.ID, commit.ID, commit.SHA)
	panel := storagetest.TestUUID("review-count-panel")
	for i, name := range []string{"one", "two", "three"} {
		seedPanelExportJob(t, db, repo.ID, panel, "member", name, i, "codex", "", "2026-06-29 00:00:01", "No issues found.")
	}
	seedPanelExportJob(t, db, repo.ID, panel, "synthesis", "", 0, "codex", "", "2026-06-29 00:00:02", "No issues found.")
	compact, err := db.EnqueueJob(storage.EnqueueOpts{
		RepoID:  repo.ID,
		Agent:   "codex",
		GitRef:  "compact",
		JobType: storage.JobTypeCompact,
		Prompt:  "Verify consolidated findings",
	})
	require.NoError(t, err)
	markExportJobRunning(t, db, compact.ID)
	require.NoError(t, db.CompleteJobResult(compact.ID, "codex", storage.ReviewCompletion{
		StructuredOutput: testutil.ReviewFixtureJSON("Medium: Remaining finding."),
	}))

	repos, _, err := listing.ListReposWithReviewCounts(db, storage.WithRepoReviewCounts())
	require.NoError(t, err)
	require.Len(t, repos, 2)
	counts := make(map[string]int)
	for _, r := range repos {
		require.NotNil(t, r.ReviewCount)
		counts[r.RootPath] = *r.ReviewCount
	}
	assert.Equal(t, map[string]int{repo.RootPath: 2, empty.RootPath: 0}, counts)
	stats, err := listing.GetRepoStats(db, repo.ID)
	require.NoError(t, err)
	require.NotNil(t, stats.ReviewCounts)
	assert.Equal(t, 2, stats.OpenReviews)
	assert.Equal(t, 0, stats.ClosedReviews)
	assert.Equal(t, 1, stats.PassedReviews)
	assert.Equal(t, 1, stats.FailedReviews)
	page, err := ExportReviews(db, ExportReviewsOptions{Profile: ExportProfileMetadata, Repo: repo.Name, Limit: 10})
	require.NoError(t, err)
	assert.Len(t, page.Reviews, counts[repo.RootPath])
}
