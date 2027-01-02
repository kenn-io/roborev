package storage

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestSaveJobTokenUsageIgnoresStaleSession guards the late-write race: a
// delayed token-usage fetch from a completed attempt must not stamp its cost
// onto the row after a rerun cleared it and a new attempt took over under a
// different session.
func TestSaveJobTokenUsageIgnoresStaleSession(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	db := openTestDB(t)

	repo := createRepo(t, db, "/tmp/cost-stale-session")
	commit := createCommit(t, db, repo.ID, "stale-sha")
	job := enqueueJob(t, db, repo.ID, commit.ID, "stale-sha")

	// Attempt A runs under "sess-A" and is retried (clearing session_id +
	// token_usage), then a new attempt claims it under "sess-B".
	claimJob(t, db, "worker-1")
	require.NoError(t, db.SaveJobSessionID(job.ID, "worker-1", "sess-A"))
	require.NoError(t, db.SaveJobTokenUsage(
		job.ID, "sess-A", `{"cost_usd":5.00,"has_cost":true}`))

	retried, err := db.RetryJob(job.ID, "worker-1", 3, 0)
	require.NoError(t, err)
	require.True(t, retried)
	setJobSession(t, db, job.ID, "sess-B")

	// Attempt A's delayed usage fetch finally writes back, keyed by the old
	// session. It must not land.
	require.NoError(t, db.SaveJobTokenUsage(
		job.ID, "sess-A", `{"cost_usd":5.00,"has_cost":true}`))
	reloaded, err := db.GetJobByID(job.ID)
	require.NoError(t, err)
	assert.Empty(reloaded.TokenUsage, "stale write from the prior session is ignored")

	// A write under the current session still updates.
	require.NoError(t, db.SaveJobTokenUsage(
		job.ID, "sess-B", `{"cost_usd":1.00,"has_cost":true}`))
	reloaded, err = db.GetJobByID(job.ID)
	require.NoError(t, err)
	assert.Contains(reloaded.TokenUsage, "1.00", "current-session write lands")
}

// TestResetStaleJobsClearsAttemptDataAndPreservesRebuttalSession verifies
// restart recovery clears prior attempt metadata while retaining a rebuttal's
// session.
func TestResetStaleJobsClearsAttemptDataAndPreservesRebuttalSession(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	db := openTestDB(t)

	repo := createRepo(t, db, "/tmp/reset-stale")
	commit := createCommit(t, db, repo.ID, "reset-sha")
	job := enqueueJob(t, db, repo.ID, commit.ID, "reset-sha")
	canceled := enqueueJob(
		t, db, repo.ID, createCommit(t, db, repo.ID, "reset-canceled-sha").ID,
		"reset-canceled-sha",
	)
	_, err := db.ExecContext(t.Context(), `
		UPDATE review_jobs
		SET status = 'canceled', worker_id = 'stale-canceled-worker'
		WHERE id = ?
	`, canceled.ID)
	require.NoError(t, err)

	// A running job that already carries a session id, the agent_invoked marker,
	// and a cost (e.g. from a late write that landed on the running re-attempt).
	setJobStatus(t, db, job.ID, JobStatusRunning)
	setJobSession(t, db, job.ID, "sess-stale")
	setJobAgentInvoked(t, db, job.ID)
	require.NoError(t, db.SaveJobTokenUsage(
		job.ID, "sess-stale", `{"cost_usd":3.00,"has_cost":true}`))

	rebuttal, err := db.EnqueueJob(EnqueueOpts{RepoID: repo.ID, Agent: "test", JobType: JobTypeTask, Prompt: "task", Source: JobSourceRebuttal, SessionID: "original-session"})
	require.NoError(t, err)
	setJobStatus(t, db, rebuttal.ID, JobStatusRunning)

	require.NoError(t, db.ResetStaleJobs())

	reloaded, err := db.GetJobByID(job.ID)
	require.NoError(t, err)
	assert.Equal(JobStatusQueued, reloaded.Status, "running job requeued")
	assert.Empty(reloaded.SessionID, "non-rebuttal session id cleared on restart recovery")
	assert.Empty(reloaded.TokenUsage, "stale cost cleared on restart recovery")
	assert.Empty(reloaded.CommandLine, "stale command line cleared on restart recovery")
	assert.False(getJobAgentInvoked(t, db, job.ID),
		"stale agent-ran marker cleared on restart recovery")
	reloadedRebuttal, err := db.GetJobByID(rebuttal.ID)
	require.NoError(t, err)
	assert.Equal(JobStatusQueued, reloadedRebuttal.Status)
	assert.Equal("original-session", reloadedRebuttal.SessionID)
	var resumed int
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT session_resumed FROM review_jobs WHERE id = ?`, rebuttal.ID).Scan(&resumed))
	assert.Equal(1, resumed)

	reloadedCanceled, err := db.GetJobByID(canceled.ID)
	require.NoError(t, err)
	assert.Empty(reloadedCanceled.WorkerID,
		"terminal worker ownership cleared on restart recovery")
}
