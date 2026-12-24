package reports

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
)

func TestRepoReviewCountsMatchExport(t *testing.T) {
	t.Parallel()
	db, repo := setupDBAndRepo(t, "review-counts")
	empty, err := db.GetOrCreateRepo("/empty-review-counts")
	require.NoError(t, err)
	commit := createCommit(t, db, repo.ID, "failed-review")
	failed := enqueueJob(t, db, repo.ID, commit.ID, commit.SHA)
	claimJob(t, db, "worker")
	_, err = db.FailJob(failed.ID, "worker", "agent error")
	require.NoError(t, err)
	commit = createCommit(t, db, repo.ID, "queued-review")
	enqueueJob(t, db, repo.ID, commit.ID, commit.SHA)
	panel := testUUID("review-count-panel")
	for i, name := range []string{"one", "two", "three"} {
		seedPanelExportJob(t, db, repo.ID, panel, "member", name, i, "codex", "", "2026-06-29 00:00:01", "No issues found.")
	}
	seedPanelExportJob(t, db, repo.ID, panel, "synthesis", "", 0, "codex", "", "2026-06-29 00:00:02", "No issues found.")

	repos, _, err := db.ListReposWithReviewCounts(storage.WithRepoReviewCounts())
	require.NoError(t, err)
	require.Len(t, repos, 2)
	counts := make(map[string]int)
	for _, r := range repos {
		require.NotNil(t, r.ReviewCount)
		counts[r.RootPath] = *r.ReviewCount
	}
	assert.Equal(t, map[string]int{repo.RootPath: 1, empty.RootPath: 0}, counts)
	stats, err := db.GetRepoStats(repo.ID)
	require.NoError(t, err)
	require.NotNil(t, stats.ReviewCounts)
	assert.Equal(t, 1, stats.OpenReviews)
	assert.Equal(t, 0, stats.ClosedReviews)
	page, err := ExportReviews(db, ExportReviewsOptions{Profile: ExportProfileMetadata, Repo: repo.Name, Limit: 10})
	require.NoError(t, err)
	assert.Len(t, page.Reviews, counts[repo.RootPath])
}
