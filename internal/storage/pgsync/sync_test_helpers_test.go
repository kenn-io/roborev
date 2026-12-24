package pgsync

import (
	"fmt"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/storagetest"
	"go.kenn.io/roborev/internal/testutil"
)

func createSyncJobs(t *testing.T, db *storage.DB, repoID int64, count int) []*storage.ReviewJob {
	t.Helper()
	jobs := make([]*storage.ReviewJob, count)
	for i := range jobs {
		job := storagetest.MustEnqueuePromptJob(t, db, storage.EnqueueOpts{RepoID: repoID, GitRef: fmt.Sprintf("%040x", i), Agent: "test"})
		claimed := storagetest.ClaimJob(t, db, "worker")
		require.NotNil(t, claimed)
		require.Equal(t, job.ID, claimed.ID)
		jobs[i] = job
	}
	return jobs
}

func createSyncHistory(t *testing.T, db *storage.DB, repoID int64, count int) []*storage.ReviewJob {
	t.Helper()
	jobs := createSyncJobs(t, db, repoID, count)
	for i := range jobs {
		index := count - 1 - i
		require.NoError(t, testutil.CompleteReviewFixture(db, jobs[index].ID, "test", "prompt", "Review result."))
	}
	return jobs
}

func storedJobEnqueuedAt(t *testing.T, db *storage.DB, jobID int64) time.Time {
	t.Helper()
	job, err := db.GetJobByID(jobID)
	require.NoError(t, err)
	return job.EnqueuedAt
}

func storedJobSourceMachineID(t *testing.T, db *storage.DB, jobID int64) uuid.UUID {
	t.Helper()
	var owner uuid.UUID
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT source_machine_id FROM review_jobs WHERE id = ?`, jobID).Scan(&owner))
	return owner
}
