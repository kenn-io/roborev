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
