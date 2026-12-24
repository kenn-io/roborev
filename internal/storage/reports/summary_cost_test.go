package reports

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/storagetest"
	"go.kenn.io/roborev/internal/testutil"
)

func TestGetSummaryIncludesCost(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	db := testutil.OpenTestDB(t)

	repo := storagetest.CreateRepo(t, db, "/tmp/summary-cost")
	commit := storagetest.CreateCommit(t, db, repo.ID, "sum-sha")
	job := storagetest.EnqueueJob(t, db, repo.ID, commit.ID, "sum-sha")
	storagetest.SetJobStatus(t, db, job.ID, storage.JobStatusDone)
	storagetest.SeedCost(t, db, job.ID, `{"cost_usd":0.42,"has_cost":true}`)

	// Priced, eligible job enqueued before the window. It must be excluded by
	// Since; if Since propagation were dropped, it would inflate the totals.
	old := storagetest.EnqueueJob(t, db, repo.ID, storagetest.CreateCommit(t, db, repo.ID, "old-sha").ID, "old-sha")
	storagetest.SetJobStatus(t, db, old.ID, storage.JobStatusDone)
	_, err := db.ExecContext(t.Context(), `UPDATE review_jobs SET enqueued_at = datetime('now','-48 hours') WHERE id = ?`, old.ID)
	require.NoError(t, err)
	storagetest.SeedCost(t, db, old.ID, `{"cost_usd":9.99,"has_cost":true}`)

	s, err := GetSummary(db, SummaryOptions{
		RepoPath: repo.RootPath,
		Since:    time.Now().Add(-24 * time.Hour),
	})
	require.NoError(t, err)
	assert.Equal(1, s.Cost.JobsTotal)
	assert.Equal(1, s.Cost.JobsWithCost)
	assert.InDelta(0.42, s.Cost.TotalUSD, 0.0001)
	assert.True(s.Cost.Complete)
}
