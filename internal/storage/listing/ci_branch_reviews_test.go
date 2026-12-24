package listing

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/storagetest"
	"go.kenn.io/roborev/internal/testutil"
)

func TestCreateCIBranchReviewRunReviewsACommitOnce(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	db := testutil.OpenTestDB(t)

	repo := storagetest.CreateRepo(t, db, "/tmp/ci-branch-review-once")
	members := []storage.EnqueueOpts{{RepoID: repo.ID, GitRef: "parent..landed", Agent: "test"}}
	synthesis := storage.EnqueueOpts{RepoID: repo.ID, GitRef: "parent..landed", Agent: "test"}

	created, synth, err := storage.CreateCIBranchReviewRun(t.Context(), db, "o/r", "main", "landed", members, synthesis)
	require.NoError(t, err)
	require.True(t, created)
	assert.Equal(storage.JobSourceCIBranch, synth.Source)

	again, _, err := storage.CreateCIBranchReviewRun(t.Context(), db, "o/r", "main", "landed", members, synthesis)
	require.NoError(t, err)
	assert.False(again, "a second poll of the same commit must not queue another review")

	jobs, err := ListJobs(db, "", "", 100, 0)
	require.NoError(t, err)
	assert.Len(jobs, 2, "one member and one synthesis job")
	for _, job := range jobs {
		assert.Equal(storage.JobSourceCIBranch, job.Source)
	}

	cursor, err := storage.GetCIBranchCursor(t.Context(), db, "o/r")
	require.NoError(t, err)
	require.NotNil(t, cursor)
	assert.Equal("landed", cursor.HeadSHA)

	review, err := storage.GetCIBranchReviewBySynthesisJobID(t.Context(), db, synth.ID)
	require.NoError(t, err)
	require.NotNil(t, review)
	assert.Equal("landed", review.SHA)
}

func TestRerunEarlierCIBranchReviewRun(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	db := testutil.OpenTestDB(t)

	repo := storagetest.CreateRepo(t, db, "/tmp/ci-branch-review-earlier-run")
	_, original, err := storage.CreateCIBranchReviewRun(t.Context(), db, "o/r", "main", "landed",
		[]storage.EnqueueOpts{{RepoID: repo.ID, GitRef: "parent..landed", Agent: "test"}},
		storage.EnqueueOpts{RepoID: repo.ID, GitRef: "parent..landed", Agent: "test"})
	require.NoError(t, err)
	finishRun(t, db, original)
	storagetest.PublishBranchResult(t, db, "error", "Review failed")
	second := storagetest.RerunBranchReview(t, db, repo.ID, original.ID)
	finishRun(t, db, second)
	require.NoError(t, storage.SetCIBranchReviewFinalStatus(t.Context(), db, *storagetest.MustBranchReview(t, db), "error", "Review failed"))
	// Rerunning the current run replaces it before its result is published.
	latest := storagetest.RerunBranchReview(t, db, repo.ID, second.ID)
	finishRun(t, db, latest)
	require.NoError(t, storage.SetCIBranchReviewFinalStatus(t.Context(), db, *storagetest.MustBranchReview(t, db), "success", "No issues found"))
	queued := countJobs(t, db)

	_, err = storagetest.TryRerunBranchReview(db, repo.ID, original.ID)
	require.ErrorIs(t, err, storage.ErrCIPanelActive, "an earlier run cannot take over while the latest result is unpublished")
	assert.Equal(queued, countJobs(t, db), "a rejected rerun queues no jobs")
	review := storagetest.MustBranchReview(t, db)
	require.NotNil(t, review.SynthesisJobID)
	assert.Equal(latest.ID, *review.SynthesisJobID, "the latest run still owns the commit status")
	assert.Equal("success", review.FinalState, "the latest result still waits to be published")

	storagetest.PublishBranchResult(t, db, "success", "No issues found")
	again := storagetest.RerunBranchReview(t, db, repo.ID, original.ID)
	review = storagetest.MustBranchReview(t, db)
	require.NotNil(t, review.SynthesisJobID)
	assert.Equal(again.ID, *review.SynthesisJobID, "a published review can be rerun from any of its runs")
	require.NotNil(t, review.PanelRunUUID)
	assert.Equal(*again.PanelRunUUID, *review.PanelRunUUID)
	assert.Empty(review.FinalState)
}

// finishRun marks every job of synth's panel run done, as the worker does.
func finishRun(t *testing.T, db *storage.DB, synth *storage.ReviewJob) {
	t.Helper()
	require.NotNil(t, synth.PanelRunUUID)
	_, err := db.ExecContext(t.Context(), `UPDATE review_jobs SET status = 'done' WHERE panel_run_uuid = ?`,
		*synth.PanelRunUUID)
	require.NoError(t, err)
}

func countJobs(t *testing.T, db *storage.DB) int {
	t.Helper()
	jobs, err := ListJobs(db, "", "", 1000, 0)
	require.NoError(t, err)
	return len(jobs)
}
