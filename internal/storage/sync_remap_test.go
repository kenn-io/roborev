package storage

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRemapJobGitRef_RunningJob(t *testing.T) {
	t.Parallel()
	// Running jobs must be skipped by remap: the worker has already
	// built the prompt with the old SHA, so updating git_ref would
	// create a mismatch between the stored prompt and the ref.
	db := openTestDB(t)

	repo := createRepo(t, db, "/tmp/test-remap-running")
	commit := createCommit(t, db, repo.ID, "running-oldsha")

	job, err := db.EnqueueJob(EnqueueOpts{
		RepoID:   repo.ID,
		CommitID: commit.ID,
		GitRef:   "running-oldsha",
		Agent:    "test",
		PatchID:  "patchRUN",
	})
	require.NoError(t, err, "EnqueueJob: %v")

	// Set job to running
	setJobStatus(t, db, job.ID, JobStatusRunning)

	// Remap should skip running jobs
	newCommit := createCommit(t, db, repo.ID, "running-newsha")
	n, err := db.RemapJobGitRef(
		repo.ID, "running-oldsha", "running-newsha",
		"patchRUN", newCommit.ID,
	)
	require.NoError(t, err, "RemapJobGitRef: %v")

	assert.Equal(t, 0, n)

	got, err := db.GetJobByID(job.ID)
	require.NoError(t, err, "GetJobByID: %v")

	assert.Equal(t, "running-oldsha", got.GitRef,

		"running job git_ref should be unchanged, got %q",
		got.GitRef)

	assert.Equal(t, JobStatusRunning, got.Status)
}

func TestRemapJob_RunningJob(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)

	repo := createRepo(t, db, "/tmp/test-remap-job-running")
	commit := createCommit(t, db, repo.ID, "rjrun-oldsha")

	job, err := db.EnqueueJob(EnqueueOpts{
		RepoID:   repo.ID,
		CommitID: commit.ID,
		GitRef:   "rjrun-oldsha",
		Agent:    "test",
		PatchID:  "patchRJRUN",
	})
	require.NoError(t, err, "EnqueueJob: %v")

	setJobStatus(t, db, job.ID, JobStatusRunning)

	n, running, err := db.RemapJob(
		repo.ID, "rjrun-oldsha", "rjrun-newsha",
		"patchRJRUN", "author", "subject", time.Now(),
	)
	require.NoError(t, err, "RemapJob: %v")

	assert.Equal(t, 0, n)
	assert.Equal(t, []int64{job.ID}, running)

	got, err := db.GetJobByID(job.ID)
	require.NoError(t, err, "GetJobByID: %v")

	assert.Equal(t, "rjrun-oldsha", got.GitRef)
	assert.Equal(t, JobStatusRunning, got.Status)
}

func TestRemapSkipsIdenticalSHA(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	db := openTestDB(t)

	repo := createRepo(t, db, "/tmp/test-remap-identical-sha")
	commit := createCommit(t, db, repo.ID, "same-sha")

	job, err := db.EnqueueJob(EnqueueOpts{
		RepoID:   repo.ID,
		CommitID: commit.ID,
		GitRef:   "same-sha",
		Agent:    "test",
		PatchID:  "patchSAME",
	})
	require.NoError(t, err)
	setJobStatus(t, db, job.ID, JobStatusDone)
	_, err = db.ExecContext(t.Context(), `UPDATE review_jobs SET synced_at = '2026-06-01 10:00:00' WHERE id = ?`, job.ID)
	require.NoError(t, err)

	n, err := db.RemapJobGitRef(repo.ID, "same-sha", "same-sha", "patchSAME", commit.ID)
	require.NoError(t, err)
	assert.Zero(n)

	n, running, err := db.RemapJob(repo.ID, "same-sha", "same-sha", "patchSAME", "author", "subject", time.Now())
	require.NoError(t, err)
	assert.Zero(n)
	assert.Empty(running)

	var remappedLocally bool
	var syncedAt string
	require.NoError(t, db.QueryRowContext(t.Context(),
		`SELECT remapped_locally, COALESCE(synced_at, '') FROM review_jobs WHERE id = ?`, job.ID).
		Scan(&remappedLocally, &syncedAt))
	assert.False(remappedLocally, "identical-SHA remap must not set remapped_locally")
	assert.Equal("2026-06-01 10:00:00", syncedAt, "identical-SHA remap must not clear synced_at")
}
