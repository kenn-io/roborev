package cistore

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/storagetest"
	"go.kenn.io/roborev/internal/testutil"
)

const (
	testAgent  = "codex"
	testReview = "security"
)

func mustEnqueueReviewJob(t *testing.T, db *storage.DB, repoID int64, gitRef, agent, reviewType string) *storage.ReviewJob {
	t.Helper()
	job, err := db.EnqueueJob(storage.EnqueueOpts{
		RepoID: repoID, GitRef: gitRef, Agent: agent, ReviewType: reviewType,
	})
	require.NoError(t, err, "EnqueueJob")
	return job
}

func TestCancelJobWithError(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)

	repo, err := db.GetOrCreateRepo("/tmp/test-cancel-err")
	require.NoError(t, err)

	t.Run("sets error on cancel", func(t *testing.T) {
		job := mustEnqueueReviewJob(t, db, repo.ID, "a..b", testAgent, testReview)
		err := CancelJobWithError(db, job.ID, "timeout: posted early")
		require.NoError(t, err)

		updated, err := db.GetJobByID(job.ID)
		require.NoError(t, err)
		assert.Equal(t, storage.JobStatusCanceled, updated.Status)
		assert.Equal(t, "timeout: posted early", updated.Error)
	})

	t.Run("returns ErrNoRows for terminal job", func(t *testing.T) {
		job := mustEnqueueReviewJob(t, db, repo.ID, "a..b", testAgent, testReview)
		storagetest.SetJobStatus(t, db, job.ID, storage.JobStatusDone)

		err := CancelJobWithError(db, job.ID, "timeout: posted early")
		require.ErrorIs(t, err, sql.ErrNoRows)
	})
}
