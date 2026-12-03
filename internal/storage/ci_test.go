package storage

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testAgent  = "codex"
	testReview = "security"
)

func mustEnqueueReviewJob(t *testing.T, db *DB, repoID int64, gitRef, agent, reviewType string) *ReviewJob {
	t.Helper()
	job, err := db.EnqueueJob(EnqueueOpts{
		RepoID: repoID, GitRef: gitRef, Agent: agent, ReviewType: reviewType,
	})
	require.NoError(t, err, "EnqueueJob")
	return job
}

func TestCancelJobWithError(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	defer db.Close()

	repo, err := db.GetOrCreateRepo("/tmp/test-cancel-err")
	require.NoError(t, err)

	t.Run("sets error on cancel", func(t *testing.T) {
		job := mustEnqueueReviewJob(t, db, repo.ID, "a..b", testAgent, testReview)
		err := db.CancelJobWithError(job.ID, "timeout: posted early")
		require.NoError(t, err)

		updated, err := db.GetJobByID(job.ID)
		require.NoError(t, err)
		assert.Equal(t, JobStatusCanceled, updated.Status)
		assert.Equal(t, "timeout: posted early", updated.Error)
	})

	t.Run("returns ErrNoRows for terminal job", func(t *testing.T) {
		job := mustEnqueueReviewJob(t, db, repo.ID, "a..b", testAgent, testReview)
		setJobStatus(t, db, job.ID, JobStatusDone)

		err := db.CancelJobWithError(job.ID, "timeout: posted early")
		require.ErrorIs(t, err, sql.ErrNoRows)
	})
}
