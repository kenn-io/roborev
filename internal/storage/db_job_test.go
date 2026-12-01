package storage

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"path/filepath"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type jobEnv struct {
	db     *DB
	repo   *Repo
	commit *Commit
	job    *ReviewJob
}

func setupJobEnv(
	t *testing.T, repoPath, gitRef string,
) jobEnv {
	t.Helper()
	db := openTestDB(t)
	t.Cleanup(func() { db.Close() })

	repo, commit, job := createJobChain(t, db, repoPath, gitRef)
	return jobEnv{
		db:     db,
		repo:   repo,
		commit: commit,
		job:    job,
	}
}

func TestJobLifecycle(t *testing.T) {
	t.Parallel()
	env := setupJobEnv(t, "/tmp/test-repo", "abc123")

	assert.Equal(t, JobStatusQueued, env.job.Status)

	// Claim job
	claimed := claimJob(t, env.db, "worker-1")
	assert.Equal(t, claimed.ID, env.job.ID)
	assert.Equal(t, JobStatusRunning, claimed.Status)

	// Claim again should return nil (no more jobs)
	claimed2, err := env.db.ClaimJob("worker-2")
	require.NoError(t, err, "ClaimJob (second) failed")
	assert.Nil(t, claimed2)

	// Complete job
	require.NoError(t, completeReviewFixture(env.db,
		env.job.ID, "codex", "test prompt", "test output",
	), "CompleteJob failed")

	// Verify job status
	updatedJob, err := env.db.GetJobByID(env.job.ID)
	require.NoError(t, err, "GetJobByID failed")

	assert.Equal(t, JobStatusDone, updatedJob.Status)
}

func TestGetJobByIDRejectsInvalidUUID(t *testing.T) {
	t.Parallel()
	env := setupJobEnv(t, "/tmp/invalid-job-uuid", "invalid-uuid")
	_, err := env.db.ExecContext(t.Context(), `UPDATE review_jobs SET uuid = 'not-a-uuid' WHERE id = ?`, env.job.ID)
	require.NoError(t, err)

	_, err = env.db.GetJobByID(env.job.ID)
	require.Error(t, err)
}

func TestCompleteJobResultStoresCanonicalReview(t *testing.T) {
	t.Parallel()
	env := setupJobEnv(t, "/tmp/structured-verdict", "structured123")
	claimed := claimJob(t, env.db, "worker-1")
	require.NotNil(t, claimed)

	structured := []byte(`{"schema_version":1,"summary":"Misleading summary.","findings":[]}`)
	require.NoError(t, env.db.CompleteJobResult(
		env.job.ID, "codex", ReviewCompletion{
			Output:           "No issues found.",
			Verdict:          VerdictFail,
			StructuredOutput: structured,
		}))
	var verdict sql.NullInt64
	var storedStructured string
	require.NoError(t, env.db.QueryRowContext(t.Context(),
		`SELECT verdict_bool, structured_output FROM reviews WHERE job_id = ?`, env.job.ID,
	).Scan(&verdict, &storedStructured))
	assert.Equal(t, sql.NullInt64{Int64: 0, Valid: true}, verdict)
	assert.JSONEq(t, string(structured), storedStructured)
}

func TestCompleteJobTaskOutputLeavesVerdictNull(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	t.Cleanup(func() { db.Close() })
	repo := createRepo(t, db, "/tmp/task-verdict")

	job, err := db.EnqueueJob(EnqueueOpts{
		RepoID: repo.ID, GitRef: "prompt", Agent: "test",
		Prompt: "count the exported symbols", JobType: JobTypeTask,
	})
	require.NoError(t, err)
	claimJob(t, db, "worker-1")
	require.NoError(t, completeReviewFixture(db, job.ID, "test", "prompt", "The code has issues."))

	var verdict sql.NullInt64
	require.NoError(t, db.QueryRowContext(t.Context(),
		`SELECT verdict_bool FROM reviews WHERE job_id = ?`, job.ID,
	).Scan(&verdict))
	assert.False(t, verdict.Valid, "task output must not carry a parsed verdict")
}

func TestCompleteJobUnreadableOutputLeavesVerdictNull(t *testing.T) {
	t.Parallel()
	env := setupJobEnv(t, "/tmp/unknown-verdict", "unknown123")
	claimJob(t, env.db, "worker-1")

	require.NoError(t, completeReviewFixture(env.db,
		env.job.ID, "codex", "prompt", "I am unable to read the diff file because it is ignored by configured ignore patterns.",
	))

	var verdict sql.NullInt64
	require.NoError(t, env.db.QueryRowContext(t.Context(),
		`SELECT verdict_bool FROM reviews WHERE job_id = ?`, env.job.ID,
	).Scan(&verdict))
	assert.False(t, verdict.Valid)
	reviewRow, err := env.db.GetReviewByJobID(env.job.ID)
	require.NoError(t, err)
	assert.Nil(t, reviewRow.Job.Verdict)
}

func TestCompleteJobResultRejectsInvalidStructuredOutput(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		raw  jsontext.Value
	}{
		{name: "malformed JSON", raw: jsontext.Value(`{"schema_version":1`)},
		{name: "missing version", raw: jsontext.Value(`{"summary":"Done.","findings":[]}`)},
		{name: "unsupported version", raw: jsontext.Value(`{"schema_version":2,"summary":"Done.","findings":[]}`)},
		{name: "missing findings", raw: jsontext.Value(`{"schema_version":1,"summary":"Done."}`)},
		{name: "missing required location", raw: jsontext.Value(`{"schema_version":1,"summary":"Done.","findings":[{"severity":"low","problem":"Problem.","fix":"Fix."}]}`)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := setupJobEnv(t, "/tmp/invalid-structured-output", "structured-invalid")
			claimed := claimJob(t, env.db, "worker-1")
			require.NotNil(t, claimed)

			err := env.db.CompleteJobResult(
				env.job.ID, "codex", ReviewCompletion{
					Output:           "No issues found.",
					StructuredOutput: tt.raw,
				})

			require.ErrorContains(t, err, "validate structured review output")

			updatedJob, err := env.db.GetJobByID(env.job.ID)
			require.NoError(t, err)
			assert.Equal(t, JobStatusRunning, updatedJob.Status)
		})
	}
}

func TestClaimJobOrdersMixedEnqueueTimestampFormats(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	defer db.Close()
	_, jobs := seedJobs(t, db, "/tmp/mixed-enqueue-order", 2)

	_, err := db.ExecContext(t.Context(),
		`UPDATE review_jobs SET enqueued_at = ? WHERE id = ?`,
		"2026-08-14T08:00:00Z", jobs[0].ID,
	)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(),
		`UPDATE review_jobs SET enqueued_at = ? WHERE id = ?`,
		"2026-08-14 09:00:00", jobs[1].ID,
	)
	require.NoError(t, err)

	claimed, err := db.ClaimJob("mixed-timestamp-worker")
	require.NoError(t, err)
	require.NotNil(t, claimed)
	assert.Equal(t, jobs[0].ID, claimed.ID)
}

func TestClaimJobPersistsPreciseAttemptStart(t *testing.T) {
	t.Parallel()
	env := setupJobEnv(t, "/tmp/precise-attempt-start", "precise-start")

	claimed, err := env.db.ClaimJob("precise-start-worker")
	require.NoError(t, err)
	require.NotNil(t, claimed)
	var startedAt string
	require.NoError(t, env.db.QueryRowContext(t.Context(),
		`SELECT started_at FROM review_jobs WHERE id = ?`, claimed.ID,
	).Scan(&startedAt))

	assert.Regexp(t, `\.\d{9}Z$`, startedAt)
}

func TestClaimJobReturnsClaimedRowWhenWorkerHasNewerOrphan(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	db := openTestDB(t)
	defer db.Close()
	_, jobs := seedJobs(t, db, "/tmp/claim-newer-orphan", 2)
	orphan, err := db.ClaimJob("worker-0")
	require.NoError(t, err)
	require.NotNil(t, orphan)
	require.Equal(t, jobs[0].ID, orphan.ID)
	// A clock rollback leaves the orphan with a later start than the next claim.
	_, err = db.ExecContext(t.Context(),
		`UPDATE review_jobs SET started_at = ? WHERE id = ?`,
		preciseTimestampAt(time.Now().Add(time.Hour)), orphan.ID,
	)
	require.NoError(t, err)

	claimed, err := db.ClaimJob("worker-0")
	require.NoError(t, err)
	require.NotNil(t, claimed)

	assert.Equal(jobs[1].ID, claimed.ID)
	var startedAt string
	require.NoError(t, db.QueryRowContext(t.Context(),
		`SELECT started_at FROM review_jobs WHERE id = ?`, claimed.ID,
	).Scan(&startedAt))
	assert.Equal(startedAt, claimed.StartedAtRaw)
}

func TestClaimJobRollsBackWhenHydrationFails(t *testing.T) {
	t.Parallel()
	env := setupJobEnv(t, "/tmp/claim-hydration-rollback", "claim-hydration-rollback")
	_, err := env.db.ExecContext(t.Context(), `UPDATE review_jobs SET panel_member_index = ? WHERE id = ?`, "invalid", env.job.ID)
	require.NoError(t, err)

	claimed, err := env.db.ClaimJob("worker-hydration-rollback")
	require.Error(t, err)
	assert.Nil(t, claimed)

	var status string
	require.NoError(t, env.db.QueryRowContext(t.Context(), `SELECT status FROM review_jobs WHERE id = ?`, env.job.ID).Scan(&status))
	assert.Equal(t, string(JobStatusQueued), status)
}

func TestClaimJobCancellationBeforeCommitRollsBack(t *testing.T) { //nolint:paralleltest // assigns claimJobBeforeCommitForTest, which every ClaimJob reads
	env := setupJobEnv(t, "/tmp/claim-cancel-before-commit", "claim-cancel-before-commit")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	commitStarted := make(chan struct{})
	releaseCommit := make(chan struct{})
	var releaseOnce sync.Once
	release := func() {
		releaseOnce.Do(func() { close(releaseCommit) })
	}
	previousHook := claimJobBeforeCommitForTest
	claimJobBeforeCommitForTest = func() {
		close(commitStarted)
		<-releaseCommit
	}
	t.Cleanup(func() {
		release()
		claimJobBeforeCommitForTest = previousHook
	})

	resultCh := make(chan struct {
		job *ReviewJob
		err error
	}, 1)
	go func() {
		job, err := env.db.ClaimJobContext(ctx, "worker-cancel-before-commit")
		resultCh <- struct {
			job *ReviewJob
			err error
		}{job: job, err: err}
	}()

	<-commitStarted
	cancel()
	release()
	result := <-resultCh

	require.ErrorIs(t, result.err, context.Canceled)
	assert.Nil(t, result.job)
	var status string
	require.NoError(t, env.db.QueryRowContext(t.Context(),
		`SELECT status FROM review_jobs WHERE id = ?`, env.job.ID,
	).Scan(&status))
	assert.Equal(t, string(JobStatusQueued), status)
}

func TestClaimJobRetriesAfterBusyTransactionTimeout(t *testing.T) {
	t.Parallel()
	env := setupJobEnv(t, "/tmp/claim-busy-retry", "claim-busy-retry")
	lockConn, err := env.db.Conn(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, lockConn.Close()) })
	_, err = lockConn.ExecContext(t.Context(), "BEGIN IMMEDIATE")
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	resultCh := make(chan struct {
		job *ReviewJob
		err error
	}, 1)
	go func() {
		job, err := env.db.ClaimJobContext(ctx, "worker-busy-retry")
		resultCh <- struct {
			job *ReviewJob
			err error
		}{job: job, err: err}
	}()

	time.Sleep(claimJobBusyAttemptTimeout + 100*time.Millisecond) //nolint:kennlint // sleeptest: holds a SQLite file lock while the claim sleeps in the busy handler
	var status string
	require.NoError(t, env.db.QueryRowContext(t.Context(),
		`SELECT status FROM review_jobs WHERE id = ?`, env.job.ID,
	).Scan(&status))
	assert.Equal(t, string(JobStatusQueued), status)
	_, err = lockConn.ExecContext(t.Context(), "COMMIT")
	require.NoError(t, err)
	result := <-resultCh

	require.NoError(t, result.err)
	require.NotNil(t, result.job)
	assert.Equal(t, env.job.ID, result.job.ID)
}

func TestClaimJobWithEmptyQueueSkipsWriteLock(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	lockConn, err := db.Conn(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, lockConn.Close()) })
	_, err = lockConn.ExecContext(t.Context(), "BEGIN IMMEDIATE")
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = lockConn.ExecContext(context.WithoutCancel(t.Context()), "ROLLBACK") })

	// Another writer holds the lock. With nothing queued, an idle worker's
	// claim must not queue behind it; a claim that waited would hit this
	// deadline and fail.
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	job, err := db.ClaimJobContext(ctx, "idle-worker")
	require.NoError(t, err)
	assert.Nil(t, job)
}

func TestClaimJobSkipsWriteLockWhileQueuedJobWaitsForRetry(t *testing.T) {
	t.Parallel()
	env := setupJobEnv(t, "/tmp/claim-retry-wait", "claim-retry-wait")
	_, err := env.db.ExecContext(t.Context(),
		`UPDATE review_jobs SET retry_not_before = ? WHERE id = ?`,
		preciseTimestampAt(time.Now().Add(time.Hour)), env.job.ID)
	require.NoError(t, err)
	lockConn, err := env.db.Conn(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, lockConn.Close()) })
	_, err = lockConn.ExecContext(t.Context(), "BEGIN IMMEDIATE")
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = lockConn.ExecContext(context.WithoutCancel(t.Context()), "ROLLBACK") })

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	job, err := env.db.ClaimJobContext(ctx, "idle-worker")
	require.NoError(t, err)
	assert.Nil(t, job)
}

func TestJobFailure(t *testing.T) {
	t.Parallel()
	env := setupJobEnv(t, "/tmp/test-repo", "def456")
	claimJob(t, env.db, "worker-1")

	// Fail the job
	_, err := env.db.FailJob(env.job.ID, "", "test error message")
	require.NoError(t, err, "FailJob failed")

	updatedJob, err := env.db.GetJobByID(env.job.ID)
	require.NoError(t, err, "GetJobByID failed")

	assert.Equal(t, JobStatusFailed, updatedJob.Status)
	assert.Equal(t, "test error message", updatedJob.Error)
}

func TestFailJobOwnerScoped(t *testing.T) {
	t.Parallel()
	env := setupJobEnv(t, "/tmp/test-repo", "fail-owner")
	claimJob(t, env.db, "worker-1")

	// Wrong worker should not be able to fail the job
	updated, err := env.db.FailJob(env.job.ID, "worker-2", "stale fail")
	require.NoError(t, err, "FailJob with wrong worker failed")

	assert.False(t, updated)

	// Job should still be running
	j, err := env.db.GetJobByID(env.job.ID)
	require.NoError(t, err, "GetJobByID failed")

	assert.Equal(t, JobStatusRunning, j.Status)

	// Correct worker should succeed
	updated, err = env.db.FailJob(env.job.ID, "worker-1", "legit fail")
	require.NoError(t, err, "FailJob with correct worker failed")

	assert.True(t, updated)

	j, err = env.db.GetJobByID(env.job.ID)
	require.NoError(t, err, "GetJobByID failed")

	assert.Equal(t, JobStatusFailed, j.Status)
	assert.Equal(t, "legit fail", j.Error)
}

func TestFailJobAttemptGuard(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	env := setupJobEnv(t, "/tmp/test-repo", "fail-attempt")
	job, err := env.db.ClaimJob("worker-a")
	require.NoError(t, err)
	require.NotNil(t, job)
	for _, attempt := range []struct {
		name      string
		workerID  string
		startedAt string
	}{
		{name: "wrong worker", workerID: "worker-b", startedAt: job.StartedAtRaw},
		{name: "wrong attempt", workerID: job.WorkerID, startedAt: "2000-01-01T00:00:00Z"},
	} {
		t.Run(attempt.name, func(t *testing.T) {
			updated, err := env.db.FailJobAttempt(t.Context(), job.ID, attempt.workerID, attempt.startedAt, "failed attempt")
			require.NoError(t, err)
			require.False(t, updated)
		})
	}
	updated, err := env.db.FailJobAttempt(t.Context(), job.ID, job.WorkerID, job.StartedAtRaw, "failed attempt")
	require.NoError(t, err)
	assert.True(updated)
	failed, err := env.db.GetJobByID(job.ID)
	require.NoError(t, err)
	assert.Equal(JobStatusFailed, failed.Status)
	assert.Equal("failed attempt", failed.Error)
	assert.NotNil(failed.FinishedAt)
	updated, err = env.db.FailJobAttempt(t.Context(), job.ID, job.WorkerID, job.StartedAtRaw, "second failure")
	require.NoError(t, err)
	assert.False(updated)
}

func TestListRunningAttemptsOnlyReturnsLocalClaims(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	defer db.Close()
	_, jobs := seedJobs(t, db, "/tmp/running-attempts", 3)
	claimed, err := db.ClaimJob("worker-a")
	require.NoError(t, err)
	require.NotNil(t, claimed)
	require.Equal(t, jobs[0].ID, claimed.ID)
	_, err = db.ExecContext(t.Context(),
		`UPDATE review_jobs SET status = 'running', worker_id = NULL WHERE id = ?`, jobs[1].ID,
	)
	require.NoError(t, err)

	attempts, err := db.ListRunningAttemptsContext(t.Context())
	require.NoError(t, err)

	assert.Equal(t, []RunningAttempt{{JobID: claimed.ID, WorkerID: "worker-a"}}, attempts)
}

func TestRecoveryDatabaseCallsHonorCanceledContext(t *testing.T) {
	t.Parallel()
	env := setupJobEnv(t, "/tmp/test-repo", "canceled-recovery")
	job, err := env.db.ClaimJob("worker-a")
	require.NoError(t, err)
	require.NotNil(t, job)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = env.db.ListRunningAttemptsContext(ctx)
	require.ErrorIs(t, err, context.Canceled)
	_, err = env.db.GetJobByIDContext(ctx, job.ID)
	require.ErrorIs(t, err, context.Canceled)
	_, err = env.db.FailJobAttempt(ctx, job.ID, job.WorkerID, job.StartedAtRaw, "canceled failure")
	require.ErrorIs(t, err, context.Canceled)
	_, err = env.db.ListStuckPanelRunsContext(ctx)
	require.ErrorIs(t, err, context.Canceled)
	err = env.db.MaybeReleasePanelSynthesisContext(ctx, *job.UUID)
	require.ErrorIs(t, err, context.Canceled)
	_, err = env.db.getExperimentAssignmentsContext(ctx, ReviewUnitJob, *job.UUID)
	require.ErrorIs(t, err, context.Canceled)
	current, err := env.db.GetJobByID(job.ID)
	require.NoError(t, err)
	assert.Equal(t, JobStatusRunning, current.Status)
}

func TestRetryJobOwnerScoped(t *testing.T) {
	t.Parallel()
	env := setupJobEnv(t, "/tmp/test-repo", "retry-owner")
	claimJob(t, env.db, "worker-1")

	// Wrong worker should not be able to retry the job
	retried, err := env.db.RetryJob(env.job.ID, "worker-2", 3, 0)
	require.NoError(t, err, "RetryJob with wrong worker failed")

	assert.False(t, retried)

	// Job should still be running (not requeued)
	j, err := env.db.GetJobByID(env.job.ID)
	require.NoError(t, err, "GetJobByID failed")

	assert.Equal(t, JobStatusRunning, j.Status)

	// Correct worker should succeed
	retried, err = env.db.RetryJob(env.job.ID, "worker-1", 3, 0)
	require.NoError(t, err, "RetryJob with correct worker failed")

	assert.True(t, retried)

	j, err = env.db.GetJobByID(env.job.ID)
	require.NoError(t, err, "GetJobByID failed")

	assert.Equal(t, JobStatusQueued, j.Status)
}

func TestRequeueUpdateInterruptedJobResetsAttemptWithoutRetry(t *testing.T) {
	t.Parallel()
	env := setupJobEnv(t, "/tmp/update-requeue", "update-requeue-sha")
	claimed, err := env.db.ClaimJob("worker-A")
	require.NoError(t, err)
	require.Equal(t, env.job.ID, claimed.ID)
	require.NoError(t, env.db.MarkJobAgentInvoked(
		env.job.ID, "worker-A", "test-agent run",
	))
	require.NoError(t, env.db.SaveJobSessionID(
		env.job.ID, "worker-A", "session-1",
	))
	_, err = env.db.ExecContext(t.Context(),
		`UPDATE review_jobs SET resume_source_job_uuid = ? WHERE id = ?`,
		"source-job-uuid", env.job.ID,
	)
	require.NoError(t, err)
	require.NoError(t, env.db.SaveJobTokenUsage(
		env.job.ID,
		"session-1",
		`{"cost_usd":1.25,"has_cost":true}`,
	))

	requeued, err := env.db.RequeueUpdateInterruptedJob(
		env.job.ID, "worker-A",
	)
	require.NoError(t, err)
	assert.True(t, requeued)

	got, err := env.db.GetJobByID(env.job.ID)
	require.NoError(t, err)
	assert.Equal(t, JobStatusQueued, got.Status)
	assert.Equal(t, 0, got.RetryCount)
	assert.Empty(t, got.WorkerID)
	assert.Nil(t, got.StartedAt)
	assert.Empty(t, got.SessionID)
	assert.Empty(t, got.ResumeSourceJobUUID)
	assert.Empty(t, got.TokenUsage)
	assert.Empty(t, got.CommandLine)
	assert.False(t, getJobAgentInvoked(t, env.db, env.job.ID))
}

func TestRequeueUpdateInterruptedJobKeepsRebuttalSession(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	repo := createRepo(t, db, t.TempDir())
	job, err := db.EnqueueJob(EnqueueOpts{
		RepoID: repo.ID, Agent: "test", JobType: JobTypeTask, Prompt: "task",
		Source: JobSourceRebuttal, SessionID: "original-session",
	})
	require.NoError(t, err)
	claimed, err := db.ClaimJob("worker-A")
	require.NoError(t, err)
	require.Equal(t, job.ID, claimed.ID)
	require.NoError(t, db.SaveJobTokenUsage(job.ID, "original-session", `{"cost_usd":1.25,"has_cost":true}`))

	requeued, err := db.RequeueUpdateInterruptedJob(job.ID, "worker-A")
	require.NoError(t, err)
	require.True(t, requeued)

	got, err := db.GetJobByID(job.ID)
	require.NoError(t, err)
	assert.Equal(t, JobStatusQueued, got.Status)
	assert.Zero(t, got.RetryCount)
	assert.Equal(t, "original-session", got.SessionID)
	assert.Empty(t, got.TokenUsage)
}

func TestRequeueUpdateInterruptedJobScopesCurrentAttempt(t *testing.T) {
	t.Parallel()
	env := setupJobEnv(t, "/tmp/update-requeue-owner", "update-owner-sha")
	_, err := env.db.ClaimJob("worker-A")
	require.NoError(t, err)

	requeued, err := env.db.RequeueUpdateInterruptedJob(
		env.job.ID, "worker-B",
	)
	require.NoError(t, err)
	assert.False(t, requeued)

	require.NoError(t, env.db.CancelJob(env.job.ID))
	requeued, err = env.db.RequeueUpdateInterruptedJob(
		env.job.ID, "worker-A",
	)
	require.NoError(t, err)
	assert.False(t, requeued)

	got, err := env.db.GetJobByID(env.job.ID)
	require.NoError(t, err)
	assert.Equal(t, JobStatusCanceled, got.Status)
}

func TestRunningJobIDsAndTargetedCount(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	_, jobs := seedJobs(t, db, "/tmp/update-running-ids", 3)

	first, err := db.ClaimJob("worker-A")
	require.NoError(t, err)
	second, err := db.ClaimJob("worker-B")
	require.NoError(t, err)

	ids, err := db.ListRunningJobIDs()
	require.NoError(t, err)
	assert.Equal(t, []int64{first.ID, second.ID}, ids)

	count, err := db.CountRunningJobsByID([]int64{
		first.ID, second.ID, jobs[2].ID,
	})
	require.NoError(t, err)
	assert.Equal(t, 2, count)

	require.NoError(t, db.CancelJob(first.ID))
	count, err = db.CountRunningJobsByID(ids)
	require.NoError(t, err)
	assert.Equal(t, 1, count)
}

func TestReviewOperations(t *testing.T) {
	t.Parallel()
	env := setupJobEnv(t, "/tmp/test-repo", "rev123")
	claimJob(t, env.db, "worker-1")
	require.NoError(t, completeReviewFixture(env.db,
		env.job.ID, "codex", "the prompt", "the review output",
	), "CompleteJob failed")

	// Get review by commit SHA
	review, err := env.db.GetReviewByCommitSHA("rev123")
	require.NoError(t, err, "GetReviewByCommitSHA failed")

	assert.Contains(t, review.Output, "the review output")
	assert.Equal(t, "codex", review.Agent)
}

func TestReviewVerdictComputation(t *testing.T) {
	t.Parallel()
	t.Run("verdict populated when output exists and no error", func(t *testing.T) {
		env := setupJobEnv(t, "/tmp/test-repo", "verdict-pass")
		_, err := env.db.ClaimJob("worker-1")
		require.NoError(t, err)
		require.NoError(t, completeReviewFixture(env.db,
			env.job.ID, "codex", "the prompt",
			"No issues found. The code looks good.",
		))

		review, err := env.db.GetReviewByJobID(env.job.ID)
		require.NoError(t, err, "GetReviewByJobID failed")

		assert.NotNil(t, review.Job.Verdict)
		assert.Equal(t, "P", *review.Job.Verdict)
	})

	t.Run("verdict nil when job has error", func(t *testing.T) {
		env := setupJobEnv(t, "/tmp/test-repo", "verdict-error")
		_, err := env.db.ClaimJob("worker-1")
		require.NoError(t, err)
		_, err = env.db.FailJob(
			env.job.ID, "", "API rate limit exceeded",
		)
		require.NoError(t, err)

		// Manually insert a passing review to simulate edge case; only the
		// job's error may remove its verdict.
		_, err = env.db.ExecContext(t.Context(),
			`INSERT INTO reviews (job_id, agent, output, structured_output, verdict_bool) VALUES (?, 'codex', '', ?, 1)`,
			env.job.ID, string(reviewFixtureJSON("No issues found.")),
		)
		require.NoError(t, err, "Failed to insert review")

		review, err := env.db.GetReviewByJobID(env.job.ID)
		require.NoError(t, err, "GetReviewByJobID failed")

		assert.Nil(t, review.Job.Verdict)
	})

	t.Run("GetReviewByCommitSHA also respects verdict guard", func(t *testing.T) {
		env := setupJobEnv(t, "/tmp/test-repo", "verdict-sha")
		_, err := env.db.ClaimJob("worker-1")
		require.NoError(t, err)
		require.NoError(t, completeReviewFixture(env.db,
			env.job.ID, "codex", "the prompt", "No issues found.",
		))

		review, err := env.db.GetReviewByCommitSHA("verdict-sha")
		require.NoError(t, err, "GetReviewByCommitSHA failed")

		assert.NotNil(t, review.Job.Verdict)
		assert.Equal(t, "P", *review.Job.Verdict)
	})
}

func TestResponseOperations(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	defer db.Close()

	repo, _ := db.GetOrCreateRepo("/tmp/test-repo")
	commit, _ := db.GetOrCreateCommit(repo.ID, "resp123", "Author", "Subject", time.Now())

	// Add comment
	resp, err := db.AddComment(commit.ID, "test-user", "LGTM!")
	require.NoError(t, err, "AddComment failed: %v")

	assert.Equal(t, "LGTM!", resp.Response)

	// Get comments
	comments, err := db.GetCommentsForCommit(commit.ID)
	require.NoError(t, err, "GetCommentsForCommit failed: %v")

	assert.Len(t, comments, 1)
}

func TestMarkReviewClosed(t *testing.T) {
	t.Parallel()
	env := setupJobEnv(t, "/tmp/test-repo", "addr123")
	_, err := env.db.ClaimJob("worker-1")
	require.NoError(t, err)
	require.NoError(t, completeReviewFixture(env.db,
		env.job.ID, "codex", "prompt", "output",
	))

	// Get the review
	review, err := env.db.GetReviewByJobID(env.job.ID)
	require.NoError(t, err, "GetReviewByJobID failed")

	// Initially not closed
	assert.False(t, review.Closed)

	// Mark as closed
	err = env.db.MarkReviewClosed(review.ID, true)
	require.NoError(t, err, "MarkReviewClosed failed")

	// Verify it's closed
	updated, err := env.db.GetReviewByID(review.ID)
	require.NoError(t, err)
	assert.True(t, updated.Closed, "Review should be closed after MarkReviewClosed(true)")

	// Mark as open
	err = env.db.MarkReviewClosed(review.ID, false)
	require.NoError(t, err, "MarkReviewClosed(false) failed")

	updated2, err := env.db.GetReviewByID(review.ID)
	require.NoError(t, err)
	assert.False(t, updated2.Closed, "Review should not be closed after MarkReviewClosed(false)")
}

func TestMarkReviewClosedNotFound(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	defer db.Close()

	// Try to mark a non-existent review
	err := db.MarkReviewClosed(999999, true)
	require.Error(t, err)

	// Should be sql.ErrNoRows
	require.ErrorIs(t, err, sql.ErrNoRows)
}

func TestMarkReviewClosedByJobID(t *testing.T) {
	t.Parallel()
	env := setupJobEnv(t, "/tmp/test-repo", "jobaddr123")
	_, err := env.db.ClaimJob("worker-1")
	require.NoError(t, err)
	require.NoError(t, completeReviewFixture(env.db,
		env.job.ID, "codex", "prompt", "output",
	))

	// Get the review to verify initial state
	review, err := env.db.GetReviewByJobID(env.job.ID)
	require.NoError(t, err, "GetReviewByJobID failed")

	// Initially not closed
	assert.False(t, review.Closed)

	// Mark as closed using job ID
	err = env.db.MarkReviewClosedByJobID(env.job.ID, true)
	require.NoError(t, err, "MarkReviewClosedByJobID failed")

	// Verify it's closed
	updated, err := env.db.GetReviewByJobID(env.job.ID)
	require.NoError(t, err)
	assert.True(t, updated.Closed, "Review should be closed after MarkReviewClosedByJobID(true)")

	// Mark as open using job ID
	err = env.db.MarkReviewClosedByJobID(env.job.ID, false)
	require.NoError(t, err, "MarkReviewClosedByJobID(false) failed")

	updated2, err := env.db.GetReviewByJobID(env.job.ID)
	require.NoError(t, err)
	assert.False(t, updated2.Closed, "Review should not be closed after MarkReviewClosedByJobID(false)")
}

func TestMarkReviewClosedByJobIDNotFound(t *testing.T) {
	t.Parallel()
	env := setupJobEnv(t, "/tmp/test-repo", "jobaddr-missing")

	// Try to mark a non-existent job
	err := env.db.MarkReviewClosedByJobID(999999, true)
	require.Error(t, err)

	// Should be sql.ErrNoRows
	require.ErrorIs(t, err, sql.ErrNoRows)
}

func TestRetryJob(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	defer db.Close()

	_, _, job := createJobChain(t, db, "/tmp/test-repo", "retry123")

	// Claim the job (makes it running)
	claimJob(t, db, "worker-1")

	// A prior attempt's agent_invoked marker must not survive the retry: it
	// gates cost eligibility, so a stale marker could miscount a re-attempt
	// that fails before selecting an agent.
	require.NoError(t, db.MarkJobAgentInvoked(job.ID, "worker-1", "codex review retry123"))
	_, err := db.ExecContext(t.Context(),
		`UPDATE review_jobs SET session_id = ?, resume_source_job_uuid = ? WHERE id = ?`,
		"session-before-retry", "source-before-retry", job.ID,
	)
	require.NoError(t, err)

	// Retry should succeed (retry_count: 0 -> 1)
	retried, err := db.RetryJob(job.ID, "", 3, 0)
	require.NoError(t, err, "RetryJob failed: %v")

	assert.True(t, retried)

	// Verify job is queued with retry_count=1 and the agent-ran marker cleared
	updatedJob, _ := db.GetJobByID(job.ID)
	assert.Equal(t, JobStatusQueued, updatedJob.Status)
	assert.Empty(t, updatedJob.SessionID)
	assert.Empty(t, updatedJob.ResumeSourceJobUUID)
	assert.Empty(t, updatedJob.CommandLine, "retry clears the prior attempt's command line")
	assert.False(t, getJobAgentInvoked(t, db, job.ID), "retry clears the agent_invoked marker")
	count, _ := db.GetJobRetryCount(job.ID)
	assert.Equal(t, 1, count)

	// Claim again and retry twice more (retry_count: 1->2, 2->3)
	_, _ = db.ClaimJob("worker-1")
	db.RetryJob(job.ID, "", 3, 0) // retry_count becomes 2
	_, _ = db.ClaimJob("worker-1")
	db.RetryJob(job.ID, "", 3, 0) // retry_count becomes 3

	count, _ = db.GetJobRetryCount(job.ID)
	assert.Equal(t, 3, count)

	// Claim again - next retry should fail (at max)
	_, _ = db.ClaimJob("worker-1")
	retried, err = db.RetryJob(job.ID, "", 3, 0)
	require.NoError(t, err, "RetryJob at max failed: %v")

	assert.False(t, retried)

	// Job should still be running (retry didn't happen)
	updatedJob, _ = db.GetJobByID(job.ID)
	assert.Equal(t, JobStatusRunning, updatedJob.Status)
}

func TestRetryJobOnlyWorksForRunning(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	defer db.Close()

	_, _, job := createJobChain(t, db, "/tmp/test-repo", "retry-status")

	// Try to retry a queued job (should fail - not running)
	retried, err := db.RetryJob(job.ID, "", 3, 0)
	require.NoError(t, err, "RetryJob on queued job failed: %v")

	assert.False(t, retried)

	// Claim, complete, then try retry (should fail - job is done)
	_, _ = db.ClaimJob("worker-1")
	completeReviewFixture(db, job.ID, "codex", "p", "o")

	retried, err = db.RetryJob(job.ID, "", 3, 0)
	require.NoError(t, err, "RetryJob on done job failed: %v")

	assert.False(t, retried)
}

func TestRetryJobBackoffDefersClaim(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	defer db.Close()

	_, _, job := createJobChain(t, db, "/tmp/test-repo", "retry-backoff")
	claimJob(t, db, "worker-1")

	// Long backoff so the test isn't racing the wall clock — we only
	// check that ClaimJob refuses to return jobs whose retry_not_before
	// hasn't elapsed.
	retried, err := db.RetryJob(job.ID, "worker-1", 3, time.Hour)
	require.NoError(t, err)
	require.True(t, retried)

	skipped, err := db.ClaimJob("worker-2")
	require.NoError(t, err)
	assert.Nil(t, skipped, "ClaimJob must not return jobs still in their retry backoff window")

	// Once the gate is in the past, the same job is claimable. Set the
	// column directly instead of sleeping a real backoff — we're testing
	// the predicate, not the clock.
	past := preciseTimestampAt(time.Now().Add(-time.Minute))
	_, err = db.ExecContext(t.Context(), `UPDATE review_jobs SET retry_not_before = ? WHERE id = ?`, past, job.ID)
	require.NoError(t, err)

	claimed, err := db.ClaimJob("worker-2")
	require.NoError(t, err)
	require.NotNil(t, claimed)
	assert.Equal(t, job.ID, claimed.ID)
}

func TestRetryJobZeroBackoffLeavesNotBeforeNull(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	defer db.Close()

	_, _, job := createJobChain(t, db, "/tmp/test-repo", "retry-no-backoff")
	claimJob(t, db, "worker-1")

	retried, err := db.RetryJob(job.ID, "worker-1", 3, 0)
	require.NoError(t, err)
	require.True(t, retried)

	var stored sql.NullString
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT retry_not_before FROM review_jobs WHERE id = ?`, job.ID).Scan(&stored))
	assert.False(t, stored.Valid, "zero backoff should leave retry_not_before NULL")

	claimed, err := db.ClaimJob("worker-2")
	require.NoError(t, err)
	require.NotNil(t, claimed)
	assert.Equal(t, job.ID, claimed.ID)
}

func TestFailoverJob(t *testing.T) {
	t.Parallel()
	t.Run("succeeds with backup agent", func(t *testing.T) {
		db := openTestDB(t)
		defer db.Close()

		repo := createRepo(t, db, "/tmp/failover-repo")
		commit := createCommit(t, db, repo.ID, "fo-abc123")

		job, err := db.EnqueueJob(EnqueueOpts{
			RepoID:   repo.ID,
			CommitID: commit.ID,
			GitRef:   "fo-abc123",
			Agent:    "primary",
		})
		require.NoError(t, err, "EnqueueJob: %v")

		// Claim to make it running
		claimJob(t, db, "worker-1")
		require.NoError(t, db.MarkJobAgentInvoked(job.ID, "worker-1", "primary review fo-abc123"))
		_, err = db.ExecContext(t.Context(),
			`UPDATE review_jobs SET session_id = ?, resume_source_job_uuid = ? WHERE id = ?`,
			"session-before-failover", "source-before-failover", job.ID,
		)
		require.NoError(t, err)

		// Failover should succeed
		ok, err := db.FailoverJob(job.ID, "worker-1", "backup", "")
		require.NoError(t, err, "FailoverJob: %v")

		assert.True(t, ok)

		// Verify: agent swapped, retry_count reset, status queued, marker cleared
		updated, err := db.GetJobByID(job.ID)
		require.NoError(t, err, "GetJobByID: %v")

		assert.Equal(t, "backup", updated.Agent)
		assert.Equal(t, JobStatusQueued, updated.Status)
		assert.Empty(t, updated.SessionID)
		assert.Empty(t, updated.ResumeSourceJobUUID)
		assert.Empty(t, updated.CommandLine, "failover clears the prior agent's command line")
		assert.False(t, getJobAgentInvoked(t, db, job.ID), "failover clears the agent_invoked marker")
		count, _ := db.GetJobRetryCount(job.ID)
		assert.Equal(t, 0, count)
	})

	t.Run("clears retry_not_before on failover", func(t *testing.T) {
		// Switching agents resets the retry path, so any prior backoff
		// gate left by RetryJob should be cleared. Otherwise the new
		// agent can't even be claimed until the old gate expires.
		db := openTestDB(t)
		defer db.Close()

		_, _, job := createJobChain(t, db, "/tmp/failover-backoff", "fo-backoff")
		claimJob(t, db, "worker-1")

		// Stamp a far-future retry_not_before to simulate a job that
		// hit its retry backoff right before failover took over.
		future := time.Now().Add(30 * time.Second).Format(time.RFC3339)
		_, err := db.ExecContext(t.Context(), `UPDATE review_jobs SET retry_not_before = ? WHERE id = ?`, future, job.ID)
		require.NoError(t, err)

		ok, err := db.FailoverJob(job.ID, "worker-1", "backup", "")
		require.NoError(t, err)
		require.True(t, ok)

		claimed, err := db.ClaimJob("worker-2")
		require.NoError(t, err)
		require.NotNil(t, claimed, "failover should clear retry_not_before so the new agent is claimable")
		assert.Equal(t, "backup", claimed.Agent)
	})

	t.Run("clears model on failover", func(t *testing.T) {
		db := openTestDB(t)
		defer db.Close()

		repo := createRepo(t, db, "/tmp/failover-model")
		commit := createCommit(t, db, repo.ID, "fo-model")

		job, err := db.EnqueueJob(EnqueueOpts{
			RepoID:   repo.ID,
			CommitID: commit.ID,
			GitRef:   "fo-model",
			Agent:    "primary",
			Model:    "o3-mini",
		})
		require.NoError(t, err, "EnqueueJob: %v")

		assert.Equal(t, "o3-mini", job.Model)

		claimJob(t, db, "worker-1")

		ok, err := db.FailoverJob(job.ID, "worker-1", "backup", "")
		require.NoError(t, err, "FailoverJob: %v")

		assert.True(t, ok)

		updated, err := db.GetJobByID(job.ID)
		require.NoError(t, err, "GetJobByID: %v")

		assert.Empty(t, updated.Model)
	})

	t.Run("sets backup model on failover", func(t *testing.T) {
		db := openTestDB(t)
		defer db.Close()

		repo := createRepo(t, db, "/tmp/failover-bmodel")
		commit := createCommit(t, db, repo.ID, "fo-bmodel")

		job, err := db.EnqueueJob(EnqueueOpts{
			RepoID:   repo.ID,
			CommitID: commit.ID,
			GitRef:   "fo-bmodel",
			Agent:    "primary",
			Model:    "o3-mini",
		})
		require.NoError(t, err, "EnqueueJob: %v")

		claimJob(t, db, "worker-1")

		ok, err := db.FailoverJob(job.ID, "worker-1", "backup", "claude-sonnet")
		require.NoError(t, err, "FailoverJob: %v")

		assert.True(t, ok)

		updated, err := db.GetJobByID(job.ID)
		require.NoError(t, err, "GetJobByID: %v")

		assert.Equal(t, "claude-sonnet", updated.Model)
		assert.Equal(t, "backup", updated.Agent)
	})

	t.Run("fails with empty backup agent", func(t *testing.T) {
		db := openTestDB(t)
		defer db.Close()

		_, _, job := createJobChain(t, db, "/tmp/failover-nobackup", "fo-no-backup")
		claimJob(t, db, "worker-1")

		ok, err := db.FailoverJob(job.ID, "worker-1", "", "")
		require.NoError(t, err, "FailoverJob: %v")

		assert.False(t, ok)
	})

	t.Run("fails when backup equals agent", func(t *testing.T) {
		db := openTestDB(t)
		defer db.Close()

		repo := createRepo(t, db, "/tmp/failover-same")
		commit := createCommit(t, db, repo.ID, "fo-same123")

		job, err := db.EnqueueJob(EnqueueOpts{
			RepoID:   repo.ID,
			CommitID: commit.ID,
			GitRef:   "fo-same123",
			Agent:    "codex",
		})
		require.NoError(t, err, "EnqueueJob: %v")

		claimJob(t, db, "worker-1")

		ok, err := db.FailoverJob(job.ID, "worker-1", "codex", "")
		require.NoError(t, err, "FailoverJob: %v")

		assert.False(t, ok, "Expected failover to return false when backup == agent")
	})

	t.Run("fails when not running", func(t *testing.T) {
		db := openTestDB(t)
		defer db.Close()

		repo := createRepo(t, db, "/tmp/failover-queued")
		commit := createCommit(t, db, repo.ID, "fo-queued")

		// Job is queued (not claimed/running)
		job, err := db.EnqueueJob(EnqueueOpts{
			RepoID:   repo.ID,
			CommitID: commit.ID,
			GitRef:   "fo-queued",
			Agent:    "primary",
		})
		require.NoError(t, err, "EnqueueJob: %v")

		ok, err := db.FailoverJob(job.ID, "worker-1", "backup", "")
		require.NoError(t, err, "FailoverJob: %v")

		assert.False(t, ok)
	})

	t.Run("second failover with same backup is no-op", func(t *testing.T) {
		db := openTestDB(t)
		defer db.Close()

		repo := createRepo(t, db, "/tmp/failover-double")
		commit := createCommit(t, db, repo.ID, "fo-double")

		job, err := db.EnqueueJob(EnqueueOpts{
			RepoID:   repo.ID,
			CommitID: commit.ID,
			GitRef:   "fo-double",
			Agent:    "primary",
		})
		require.NoError(t, err, "EnqueueJob: %v")

		claimJob(t, db, "worker-1")

		// First failover: primary -> backup
		db.FailoverJob(job.ID, "worker-1", "backup", "")

		// Reclaim, now agent is "backup"
		claimJob(t, db, "worker-1")

		// Second failover with same backup agent should fail (agent == backup)
		ok, err := db.FailoverJob(job.ID, "worker-1", "backup", "")
		require.NoError(t, err, "FailoverJob second attempt: %v")

		assert.False(t, ok, "Expected second failover to return false (agent already is backup)")
	})

	t.Run("fails when wrong worker", func(t *testing.T) {
		db := openTestDB(t)
		defer db.Close()

		repo := createRepo(t, db, "/tmp/failover-wrongworker")
		commit := createCommit(t, db, repo.ID, "fo-wrongw")

		job, err := db.EnqueueJob(EnqueueOpts{
			RepoID:   repo.ID,
			CommitID: commit.ID,
			GitRef:   "fo-wrongw",
			Agent:    "primary",
		})
		require.NoError(t, err, "EnqueueJob: %v")

		claimJob(t, db, "worker-1")

		// A different worker should not be able to failover this job
		ok, err := db.FailoverJob(job.ID, "worker-2", "backup", "")
		require.NoError(t, err, "FailoverJob: %v")

		assert.False(t, ok)

		// Verify original agent is unchanged
		updated, err := db.GetJobByID(job.ID)
		require.NoError(t, err, "GetJobByID: %v")

		assert.Equal(t, "primary", updated.Agent)
	})
}

func TestCancelJob(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	defer db.Close()

	t.Run("cancel queued job", func(t *testing.T) {
		_, _, job := createJobChain(t, db, "/tmp/test-repo", "cancel-queued")

		err := db.CancelJob(job.ID)
		require.NoError(t, err, "CancelJob failed: %v")

		updated, _ := db.GetJobByID(job.ID)
		assert.Equal(t, JobStatusCanceled, updated.Status)
	})

	t.Run("cancel running job", func(t *testing.T) {
		_, _, job := createJobChain(t, db, "/tmp/test-repo", "cancel-running")
		db.ClaimJob("worker-1")

		err := db.CancelJob(job.ID)
		require.NoError(t, err, "CancelJob failed: %v")

		updated, _ := db.GetJobByID(job.ID)
		assert.Equal(t, JobStatusCanceled, updated.Status)
	})

	t.Run("cancel done job fails", func(t *testing.T) {
		_, _, job := createJobChain(t, db, "/tmp/test-repo", "cancel-done")
		db.ClaimJob("worker-1")
		completeReviewFixture(db, job.ID, "codex", "prompt", "output")

		err := db.CancelJob(job.ID)
		require.ErrorIs(t, err, sql.ErrNoRows)
	})

	t.Run("cancel failed job fails", func(t *testing.T) {
		_, _, job := createJobChain(t, db, "/tmp/test-repo", "cancel-failed")
		db.ClaimJob("worker-1")
		db.FailJob(job.ID, "", "some error")

		err := db.CancelJob(job.ID)
		require.ErrorIs(t, err, sql.ErrNoRows)
	})

	t.Run("complete respects canceled status", func(t *testing.T) {
		_, _, job := createJobChain(t, db, "/tmp/test-repo", "complete-canceled")
		db.ClaimJob("worker-1")
		db.CancelJob(job.ID)

		// CompleteJob should not overwrite canceled status
		completeReviewFixture(db, job.ID, "codex", "prompt", "output")

		updated, _ := db.GetJobByID(job.ID)
		assert.Equal(t, JobStatusCanceled, updated.Status)

		// Verify no review was inserted (should get sql.ErrNoRows)
		_, err := db.GetReviewByJobID(job.ID)
		require.Error(t, err)
		require.ErrorIs(t, err, sql.ErrNoRows, "expected no rows error, got: %v", err)
	})

	t.Run("fail respects canceled status", func(t *testing.T) {
		_, _, job := createJobChain(t, db, "/tmp/test-repo", "fail-canceled")
		db.ClaimJob("worker-1")
		db.CancelJob(job.ID)

		// FailJob should not overwrite canceled status
		db.FailJob(job.ID, "", "some error")

		updated, _ := db.GetJobByID(job.ID)
		assert.Equal(t, JobStatusCanceled, updated.Status)
	})

	t.Run("canceled jobs counted correctly", func(t *testing.T) {
		// Create and cancel a new job
		_, _, job := createJobChain(t, db, "/tmp/test-repo", "cancel-count")
		db.CancelJob(job.ID)

		_, _, _, _, canceled, _, _, _, err := db.GetJobCounts()
		require.NoError(t, err, "GetJobCounts failed: %v")

		assert.GreaterOrEqual(t, canceled, 1)
	})
}

func TestMarkJobApplied(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	defer db.Close()

	repo, _ := db.GetOrCreateRepo("/tmp/test-repo")
	commit, _ := db.GetOrCreateCommit(repo.ID, "applied-test", "A", "S", time.Now())

	t.Run("mark done fix job as applied", func(t *testing.T) {
		job, _ := db.EnqueueJob(EnqueueOpts{RepoID: repo.ID, CommitID: commit.ID, GitRef: "applied-test", Agent: "codex", JobType: JobTypeFix, ParentJobID: 1})
		db.ClaimJob("worker-1")
		completeReviewFixture(db, job.ID, "codex", "prompt", "output")

		err := db.MarkJobApplied(job.ID)
		require.NoError(t, err, "MarkJobApplied failed: %v")

		updated, _ := db.GetJobByID(job.ID)
		assert.Equal(t, JobStatusApplied, updated.Status)
	})

	t.Run("mark non-done job fails", func(t *testing.T) {
		job, _ := db.EnqueueJob(EnqueueOpts{RepoID: repo.ID, CommitID: commit.ID, GitRef: "applied-test-q", Agent: "codex", JobType: JobTypeFix, ParentJobID: 1})

		err := db.MarkJobApplied(job.ID)
		require.Error(t, err)
	})

	t.Run("mark applied job again fails", func(t *testing.T) {
		job, _ := db.EnqueueJob(EnqueueOpts{RepoID: repo.ID, CommitID: commit.ID, GitRef: "applied-test-2", Agent: "codex", JobType: JobTypeFix, ParentJobID: 1})
		db.ClaimJob("worker-1")
		completeReviewFixture(db, job.ID, "codex", "prompt", "output")
		db.MarkJobApplied(job.ID)

		err := db.MarkJobApplied(job.ID)
		require.Error(t, err)
	})

	t.Run("mark non-fix job fails", func(t *testing.T) {
		job, _ := db.EnqueueJob(EnqueueOpts{RepoID: repo.ID, CommitID: commit.ID, GitRef: "applied-review", Agent: "codex"})
		db.ClaimJob("worker-1")
		completeReviewFixture(db, job.ID, "codex", "prompt", "output")

		err := db.MarkJobApplied(job.ID)
		require.Error(t, err)
	})
}

func TestMarkJobRebased(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	defer db.Close()

	repo, _ := db.GetOrCreateRepo("/tmp/test-repo")
	commit, _ := db.GetOrCreateCommit(repo.ID, "rebased-test", "A", "S", time.Now())

	t.Run("mark done fix job as rebased", func(t *testing.T) {
		job, _ := db.EnqueueJob(EnqueueOpts{RepoID: repo.ID, CommitID: commit.ID, GitRef: "rebased-test", Agent: "codex", JobType: JobTypeFix, ParentJobID: 1})
		db.ClaimJob("worker-1")
		completeReviewFixture(db, job.ID, "codex", "prompt", "output")

		err := db.MarkJobRebased(job.ID)
		require.NoError(t, err, "MarkJobRebased failed: %v")

		updated, _ := db.GetJobByID(job.ID)
		assert.Equal(t, JobStatusRebased, updated.Status)
	})

	t.Run("mark non-done job fails", func(t *testing.T) {
		job, _ := db.EnqueueJob(EnqueueOpts{RepoID: repo.ID, CommitID: commit.ID, GitRef: "rebased-test-q", Agent: "codex", JobType: JobTypeFix, ParentJobID: 1})

		err := db.MarkJobRebased(job.ID)
		require.Error(t, err)
	})

	t.Run("mark non-fix job fails", func(t *testing.T) {
		job, _ := db.EnqueueJob(EnqueueOpts{RepoID: repo.ID, CommitID: commit.ID, GitRef: "rebased-review", Agent: "codex"})
		db.ClaimJob("worker-1")
		completeReviewFixture(db, job.ID, "codex", "prompt", "output")

		err := db.MarkJobRebased(job.ID)
		require.Error(t, err)
	})
}

func TestReenqueueJob(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	defer db.Close()

	t.Run("rerun failed job", func(t *testing.T) {
		_, _, job := createJobChain(t, db, "/tmp/test-repo", "rerun-failed")
		db.ClaimJob("worker-1")
		db.FailJob(job.ID, "", "some error")

		err := db.ReenqueueJob(job.ID, ReenqueueOpts{})
		require.NoError(t, err, "ReenqueueJob failed: %v")

		updated, _ := db.GetJobByID(job.ID)
		assert.Equal(t, JobStatusQueued, updated.Status)
		assert.Empty(t, updated.Error)
		assert.Nil(t, updated.StartedAt)
		assert.Nil(t, updated.FinishedAt)
	})

	t.Run("rerun canceled job", func(t *testing.T) {
		_, _, job := createJobChain(t, db, "/tmp/test-repo", "rerun-canceled")
		db.CancelJob(job.ID)

		err := db.ReenqueueJob(job.ID, ReenqueueOpts{})
		require.NoError(t, err, "ReenqueueJob failed: %v")

		updated, _ := db.GetJobByID(job.ID)
		assert.Equal(t, JobStatusQueued, updated.Status)
	})

	t.Run("rerun waits for a canceled worker to release ownership", func(t *testing.T) {
		isolatedDB := openTestDB(t)
		defer isolatedDB.Close()
		_, _, job := createJobChain(t, isolatedDB, "/tmp/test-repo", "rerun-canceled-running")
		claimed, err := isolatedDB.ClaimJob("worker-canceled-running")
		require.NoError(t, err)
		require.Equal(t, job.ID, claimed.ID)
		require.NoError(t, isolatedDB.CancelJob(job.ID))

		err = isolatedDB.ReenqueueJob(job.ID, ReenqueueOpts{})
		require.ErrorIs(t, err, sql.ErrNoRows)

		_, err = isolatedDB.ExecContext(t.Context(),
			`UPDATE review_jobs SET worker_id = NULL WHERE id = ?`,
			job.ID,
		)
		require.NoError(t, err)
		require.NoError(t, isolatedDB.ReenqueueJob(job.ID, ReenqueueOpts{}))
	})

	t.Run("rerun done job", func(t *testing.T) {
		_, _, job := createJobChain(t, db, "/tmp/test-repo", "rerun-done")
		// ClaimJob returns the claimed job; keep claiming until we get ours
		var claimed *ReviewJob
		for {
			claimed, _ = db.ClaimJob("worker-1")
			assert.NotNil(t, claimed)
			if claimed.ID == job.ID {
				break
			}
			// Complete other jobs to clear them
			completeReviewFixture(db, claimed.ID, "codex", "prompt", "output")
		}
		completeReviewFixture(db, job.ID, "codex", "prompt", "output")

		err := db.ReenqueueJob(job.ID, ReenqueueOpts{})
		require.NoError(t, err, "ReenqueueJob failed: %v")

		updated, _ := db.GetJobByID(job.ID)
		assert.Equal(t, JobStatusQueued, updated.Status)
	})

	t.Run("rerun resets enqueue time for the new attempt", func(t *testing.T) {
		isolatedDB := openTestDB(t)
		defer isolatedDB.Close()
		_, _, job := createJobChain(t, isolatedDB, "/tmp/test-repo", "rerun-enqueue-time")
		oldEnqueuedAt := time.Now().Add(-30 * 24 * time.Hour).UTC().Truncate(time.Second)
		_, err := isolatedDB.ExecContext(t.Context(),
			`UPDATE review_jobs SET status = 'done', enqueued_at = ? WHERE id = ?`,
			oldEnqueuedAt.Format(time.RFC3339), job.ID,
		)
		require.NoError(t, err)

		before := time.Now().Truncate(time.Second)
		require.NoError(t, isolatedDB.ReenqueueJob(job.ID, ReenqueueOpts{}))
		after := time.Now()
		updated, err := isolatedDB.GetJobByID(job.ID)
		require.NoError(t, err)
		assert.False(t, updated.EnqueuedAt.Before(before), "enqueued_at %v is before the rerun started at %v", updated.EnqueuedAt, before)
		assert.False(t, updated.EnqueuedAt.After(after), "enqueued_at %v is after the rerun returned at %v", updated.EnqueuedAt, after)

		var storedEnqueuedAt string
		err = isolatedDB.QueryRowContext(t.Context(),
			`SELECT enqueued_at FROM review_jobs WHERE id = ?`, job.ID,
		).Scan(&storedEnqueuedAt)
		require.NoError(t, err)
		_, err = time.Parse(time.RFC3339Nano, storedEnqueuedAt)
		assert.NoError(t, err)
	})

	t.Run("rerun queued job fails", func(t *testing.T) {
		_, _, job := createJobChain(t, db, "/tmp/test-repo", "rerun-queued")

		err := db.ReenqueueJob(job.ID, ReenqueueOpts{})
		require.Error(t, err)
	})

	t.Run("rerun running job fails", func(t *testing.T) {
		_, _, job := createJobChain(t, db, "/tmp/test-repo", "rerun-running")
		db.ClaimJob("worker-1")

		err := db.ReenqueueJob(job.ID, ReenqueueOpts{})
		require.Error(t, err)
	})

	t.Run("rerun nonexistent job fails", func(t *testing.T) {
		err := db.ReenqueueJob(99999, ReenqueueOpts{})
		require.Error(t, err)
	})

	t.Run("rerun updates effective model and preserves requested model", func(t *testing.T) {
		isolatedDB := openTestDB(t)
		defer isolatedDB.Close()

		repo := createRepo(t, isolatedDB, "/tmp/rerun-requested-model")
		commit := createCommit(t, isolatedDB, repo.ID, "rerun-requested-model-sha")

		job, err := isolatedDB.EnqueueJob(EnqueueOpts{
			RepoID:            repo.ID,
			CommitID:          commit.ID,
			GitRef:            "rerun-requested-model-sha",
			Agent:             "opencode",
			Model:             "minimax-m2.5-free",
			RequestedModel:    "minimax-m2.5-free",
			RequestedProvider: "anthropic",
			Provider:          "anthropic",
		})
		require.NoError(t, err)

		claimed, err := isolatedDB.ClaimJob("worker-1")
		require.NoError(t, err)
		require.NotNil(t, claimed)
		assert.Equal(t, job.ID, claimed.ID)
		require.NoError(t, completeReviewFixture(isolatedDB, job.ID, "opencode", "prompt", "output"))

		err = isolatedDB.ReenqueueJob(job.ID, ReenqueueOpts{Model: "openai/gpt-5", Provider: "openai"})
		require.NoError(t, err)

		updated, err := isolatedDB.GetJobByID(job.ID)
		require.NoError(t, err)
		assert.Equal(t, JobStatusQueued, updated.Status)
		assert.Equal(t, "openai/gpt-5", updated.Model)
		assert.Equal(t, "openai", updated.Provider)
		assert.Equal(t, "minimax-m2.5-free", updated.RequestedModel)
		assert.Equal(t, "anthropic", updated.RequestedProvider)
	})

	t.Run("rerun restores empty non-nullable experiment plan fields", func(t *testing.T) {
		isolatedDB := openTestDB(t)
		defer isolatedDB.Close()

		_, _, job := createJobChain(
			t, isolatedDB, "/tmp/rerun-empty-plan", "rerun-empty-plan",
		)
		claimed, err := isolatedDB.ClaimJob("worker-empty-plan")
		require.NoError(t, err)
		require.NotNil(t, claimed)
		require.Equal(t, job.ID, claimed.ID)
		require.NoError(t, completeReviewFixture(isolatedDB, job.ID, "codex", "prompt", "output"))

		err = isolatedDB.ReenqueueJob(job.ID, ReenqueueOpts{
			Agent: "codex", Reasoning: "high", RestorePlan: true,
		})
		require.NoError(t, err)

		updated, err := isolatedDB.GetJobByID(job.ID)
		require.NoError(t, err)
		assert.Equal(t, JobStatusQueued, updated.Status)
		assert.Equal(t, "high", updated.Reasoning)
		assert.Empty(t, updated.ReviewType)
		assert.Empty(t, updated.MinSeverity)
		assert.Empty(t, updated.BackupAgent)
		assert.Empty(t, updated.BackupModel)
	})

	t.Run("rerun preserves worktree_path", func(t *testing.T) {
		isolatedDB := openTestDB(t)
		defer isolatedDB.Close()

		repo := createRepo(t, isolatedDB, "/tmp/wt-preserve-repo")
		commit := createCommit(t, isolatedDB, repo.ID, "wt-preserve-sha")

		job, err := isolatedDB.EnqueueJob(EnqueueOpts{
			RepoID:       repo.ID,
			CommitID:     commit.ID,
			GitRef:       "wt-preserve-sha",
			Agent:        "test",
			WorktreePath: "/tmp/wt/feature-branch",
		})
		require.NoError(t, err)

		claimed, err := isolatedDB.ClaimJob("worker-1")
		require.NoError(t, err)
		require.NotNil(t, claimed)
		assert.Equal(t, job.ID, claimed.ID)

		err = completeReviewFixture(isolatedDB, job.ID, "test", "prompt", "output")
		require.NoError(t, err)

		err = isolatedDB.ReenqueueJob(job.ID, ReenqueueOpts{})
		require.NoError(t, err)

		updated, err := isolatedDB.GetJobByID(job.ID)
		require.NoError(t, err)
		assert.Equal(t, JobStatusQueued, updated.Status)
		assert.Equal(t, "/tmp/wt/feature-branch", updated.WorktreePath)
	})

	t.Run("rerun done job and complete again", func(t *testing.T) {
		// Use isolated database to avoid interference from other subtests
		isolatedDB := openTestDB(t)
		defer isolatedDB.Close()

		_, _, job := createJobChain(t, isolatedDB, "/tmp/isolated-repo", "rerun-complete-cycle")

		// First completion cycle
		claimed, _ := isolatedDB.ClaimJob("worker-1")
		assert.False(t, claimed == nil || claimed.ID != job.ID)
		err := completeReviewFixture(isolatedDB, job.ID, "codex", "first prompt", "first output")
		require.NoError(t, err, "First CompleteJob failed: %v")

		// Verify first review exists
		review1, err := isolatedDB.GetReviewByJobID(job.ID)
		require.NoError(t, err, "GetReviewByJobID failed after first complete: %v")

		assert.Contains(t, review1.Output, "first output")

		// Re-enqueue the done job
		err = isolatedDB.ReenqueueJob(job.ID, ReenqueueOpts{})
		require.NoError(t, err, "ReenqueueJob failed: %v")

		// Verify review was deleted
		_, err = isolatedDB.GetReviewByJobID(job.ID)
		require.Error(t, err, "Expected GetReviewByJobID to fail after re-enqueue (review should be deleted)")

		// Second completion cycle
		claimed, _ = isolatedDB.ClaimJob("worker-1")
		assert.False(t, claimed == nil || claimed.ID != job.ID)
		err = completeReviewFixture(isolatedDB, job.ID, "codex", "second prompt", "second output")
		require.NoError(t, err, "Second CompleteJob failed: %v")

		// Verify second review exists with new content
		review2, err := isolatedDB.GetReviewByJobID(job.ID)
		require.NoError(t, err, "GetReviewByJobID failed after second complete: %v")

		assert.Contains(t, review2.Output, "second output")
	})
}

func TestReenqueueJob_ClearsPrebuiltPrompt(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	defer db.Close()

	repo := createRepo(t, db, "/tmp/rerun-prebuilt")
	commit := createCommit(t, db, repo.ID, "rerun-prebuilt-sha")

	job, err := db.EnqueueJob(EnqueueOpts{
		RepoID:         repo.ID,
		CommitID:       commit.ID,
		GitRef:         "base..rerun-prebuilt-sha",
		Agent:          "test",
		Prompt:         "prebuilt review prompt with discussion context",
		PromptPrebuilt: true,
		JobType:        JobTypeRange,
	})
	require.NoError(t, err)
	assert.True(t, job.PromptPrebuilt)
	assert.Equal(t, "prebuilt review prompt with discussion context", job.Prompt)

	claimed, err := db.ClaimJob("worker-1")
	require.NoError(t, err)
	require.Equal(t, job.ID, claimed.ID)
	require.NoError(t, completeReviewFixture(db, job.ID, "test", job.Prompt, "review output"))

	err = db.ReenqueueJob(job.ID, ReenqueueOpts{})
	require.NoError(t, err)

	updated, err := db.GetJobByID(job.ID)
	require.NoError(t, err)
	assert.Equal(t, JobStatusQueued, updated.Status)
	assert.False(t, updated.PromptPrebuilt, "rerun should clear prompt_prebuilt")
	assert.Empty(t, updated.Prompt, "rerun should clear stored prompt")
}

func TestReenqueueJob_PreservesDirtyFiles(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	defer db.Close()

	repo := createRepo(t, db, "/tmp/rerun-dirty-files")
	job, err := db.EnqueueJob(EnqueueOpts{
		RepoID:     repo.ID,
		GitRef:     "dirty",
		Agent:      "test",
		JobType:    JobTypeDirty,
		DirtyFiles: []string{"frontend/package-lock.json"},
	})
	require.NoError(t, err)

	claimed, err := db.ClaimJob("worker-1")
	require.NoError(t, err)
	require.Equal(t, job.ID, claimed.ID)
	require.NoError(t, completeReviewFixture(db, job.ID, "test", "prompt", "review output"))

	err = db.ReenqueueJob(job.ID, ReenqueueOpts{})
	require.NoError(t, err)

	reclaimed, err := db.ClaimJob("worker-2")
	require.NoError(t, err)
	require.Equal(t, job.ID, reclaimed.ID)
	assert.Equal(t, []string{"frontend/package-lock.json"}, reclaimed.DirtyFiles)
	assert.Nil(t, reclaimed.DiffContent)
	assert.False(t, reclaimed.PromptPrebuilt)
}

func TestReenqueueJob_PreservesTaskPrompt(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	defer db.Close()

	repo := createRepo(t, db, "/tmp/rerun-task")
	taskPrompt := "analyze the codebase for unused exports"

	job, err := db.EnqueueJob(EnqueueOpts{
		RepoID:  repo.ID,
		GitRef:  "prompt",
		Agent:   "test",
		Prompt:  taskPrompt,
		JobType: JobTypeTask,
	})
	require.NoError(t, err)
	assert.Equal(t, taskPrompt, job.Prompt)

	claimed, err := db.ClaimJob("worker-1")
	require.NoError(t, err)
	require.Equal(t, job.ID, claimed.ID)
	require.NoError(t, completeReviewFixture(db, job.ID, "test", taskPrompt, "task output"))

	err = db.ReenqueueJob(job.ID, ReenqueueOpts{})
	require.NoError(t, err)

	updated, err := db.GetJobByID(job.ID)
	require.NoError(t, err)
	assert.Equal(t, JobStatusQueued, updated.Status)
	assert.Equal(t, taskPrompt, updated.Prompt, "rerun should preserve task prompt")
}

func TestEnqueueJobWithPatchID(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	defer db.Close()

	repo := createRepo(t, db, "/tmp/test-patch-id")
	commit := createCommit(t, db, repo.ID, "abc123")

	job, err := db.EnqueueJob(EnqueueOpts{
		RepoID:   repo.ID,
		CommitID: commit.ID,
		GitRef:   "abc123",
		Agent:    "test",
		PatchID:  "deadbeef1234",
	})
	require.NoError(t, err, "EnqueueJob: %v")

	assert.Equal(t, "deadbeef1234", job.PatchID)

	// Verify it round-trips through GetJobByID
	got, err := db.GetJobByID(job.ID)
	require.NoError(t, err, "GetJobByID: %v")

	assert.Equal(t, "deadbeef1234", got.PatchID)
}

func TestEnqueueJobWithCIBaseBranch(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	defer db.Close()

	repo := createRepo(t, db, "/tmp/test-ci-base-branch")
	commit := createCommit(t, db, repo.ID, "abc123")

	job, err := db.EnqueueJob(EnqueueOpts{
		RepoID:       repo.ID,
		CommitID:     commit.ID,
		GitRef:       "abc123",
		Branch:       "feat/x",
		Agent:        "test",
		CIBaseBranch: "main",
	})
	require.NoError(t, err)
	assert.Equal(t, "main", job.CIBaseBranch)
	assert.Equal(t, "feat/x", job.Branch)

	got, err := db.GetJobByID(job.ID)
	require.NoError(t, err)
	assert.Equal(t, "main", got.CIBaseBranch)
	assert.Equal(t, "feat/x", got.Branch)

	claimed, err := db.ClaimJob("worker-1")
	require.NoError(t, err)
	require.NotNil(t, claimed)
	assert.Equal(t, "main", claimed.CIBaseBranch, "ClaimJob must hydrate CIBaseBranch for event broadcasts")
}

func TestHookBranchPrefersCIBaseBranch(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "main", ReviewJob{Branch: "feat/x", CIBaseBranch: "main"}.HookBranch())
	assert.Equal(t, "main", ReviewJob{CIBaseBranch: "main"}.HookBranch())
	assert.Empty(t, ReviewJob{}.HookBranch())
}

func TestRemapJobGitRef(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	defer db.Close()

	repo := createRepo(t, db, "/tmp/test-remap")
	commit := createCommit(t, db, repo.ID, "oldsha")

	t.Run("remap updates matching jobs", func(t *testing.T) {
		job, err := db.EnqueueJob(EnqueueOpts{
			RepoID:   repo.ID,
			CommitID: commit.ID,
			GitRef:   "oldsha",
			Agent:    "test",
			PatchID:  "patchabc",
		})
		require.NoError(t, err, "EnqueueJob: %v")

		newCommit := createCommit(t, db, repo.ID, "newsha")
		n, err := db.RemapJobGitRef(repo.ID, "oldsha", "newsha", "patchabc", newCommit.ID)
		require.NoError(t, err, "RemapJobGitRef: %v")

		assert.Equal(t, 1, n)

		got, err := db.GetJobByID(job.ID)
		require.NoError(t, err, "GetJobByID: %v")

		assert.Equal(t, "newsha", got.GitRef)
	})

	t.Run("skips on patch_id mismatch", func(t *testing.T) {
		commit2 := createCommit(t, db, repo.ID, "sha2")
		_, err := db.EnqueueJob(EnqueueOpts{
			RepoID:   repo.ID,
			CommitID: commit2.ID,
			GitRef:   "sha2",
			Agent:    "test",
			PatchID:  "patch_original",
		})
		require.NoError(t, err, "EnqueueJob: %v")

		newCommit := createCommit(t, db, repo.ID, "sha2_new")
		n, err := db.RemapJobGitRef(repo.ID, "sha2", "sha2_new", "patch_different", newCommit.ID)
		require.NoError(t, err, "RemapJobGitRef: %v")

		assert.Equal(t, 0, n)
	})

	t.Run("returns 0 for no matches", func(t *testing.T) {
		newCommit := createCommit(t, db, repo.ID, "nonexistent_new")
		n, err := db.RemapJobGitRef(repo.ID, "nonexistent", "nonexistent_new", "patch", newCommit.ID)
		require.NoError(t, err, "RemapJobGitRef: %v")

		assert.Equal(t, 0, n)
	})
}

func TestSaveJobSessionID_StaleWorkerIgnored(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	defer db.Close()

	_, _, job := createJobChain(t, db, "/tmp/test-repo", "session-race")

	claimJob(t, db, "worker-A")

	err := db.SaveJobSessionID(job.ID, "worker-A", "session-A")
	require.NoError(t, err, "SaveJobSessionID (worker-A): %v", err)

	j, err := db.GetJobByID(job.ID)
	require.NoError(t, err, "GetJobByID after worker-A save: %v", err)
	assert.Equal(t, "session-A", j.SessionID)

	err = db.CancelJob(job.ID)
	require.NoError(t, err, "CancelJob: %v", err)
	released, err := db.ReleaseCanceledJob(job.ID, "worker-A")
	require.NoError(t, err, "ReleaseCanceledJob: %v", err)
	require.True(t, released)

	err = db.ReenqueueJob(job.ID, ReenqueueOpts{})
	require.NoError(t, err, "ReenqueueJob: %v", err)

	j, err = db.GetJobByID(job.ID)
	require.NoError(t, err, "GetJobByID after reenqueue: %v", err)
	assert.Empty(t, j.SessionID)

	claimJob(t, db, "worker-B")

	err = db.SaveJobSessionID(job.ID, "worker-A", "stale-session")
	require.NoError(t, err, "SaveJobSessionID (stale worker-A): %v", err)

	j, err = db.GetJobByID(job.ID)
	require.NoError(t, err, "GetJobByID after stale worker save: %v", err)
	assert.Empty(t, j.SessionID)

	err = db.SaveJobSessionID(job.ID, "worker-B", "session-B")
	require.NoError(t, err, "SaveJobSessionID (worker-B): %v", err)

	j, err = db.GetJobByID(job.ID)
	require.NoError(t, err, "GetJobByID after worker-B save: %v", err)
	assert.Equal(t, "session-B", j.SessionID)

	err = db.SaveJobSessionID(job.ID, "worker-B", "session-B2")
	require.NoError(t, err, "SaveJobSessionID (worker-B second): %v", err)

	j, err = db.GetJobByID(job.ID)
	require.NoError(t, err, "GetJobByID after worker-B second save: %v", err)
	assert.Equal(t, "session-B", j.SessionID)
}

func TestSaveJobSessionIDWithCLI_ReplacesSuccessfulResume(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	defer db.Close()

	_, _, job := createJobChain(t, db, "/tmp/test-repo", "session-resume-refresh")
	claimJob(t, db, "worker-A")
	source := testUUID("resumed-session-source")
	_, err := db.ExecContext(t.Context(), `
		UPDATE review_jobs
		SET session_id = ?, session_cli = ?, session_resumed = 1, resume_source_job_uuid = ?
		WHERE id = ?`,
		"inherited-session", "gemini", source.String(), job.ID,
	)
	require.NoError(t, err)

	readSession := func() (string, string, int, string) {
		t.Helper()
		var sessionID, sessionCLI, resumeSource sql.NullString
		var resumed int
		require.NoError(t, db.QueryRowContext(t.Context(), `
			SELECT session_id, session_cli, session_resumed, resume_source_job_uuid
			FROM review_jobs WHERE id = ?`, job.ID,
		).Scan(&sessionID, &sessionCLI, &resumed, &resumeSource))
		return sessionID.String, sessionCLI.String, resumed, resumeSource.String
	}

	require.NoError(t, db.SaveJobSessionIDWithCLI(job.ID, "worker-A", "inherited-session", "gemini"))
	sessionID, sessionCLI, resumed, resumeSource := readSession()
	assert.Equal(t, "inherited-session", sessionID)
	assert.Equal(t, "gemini", sessionCLI)
	assert.Equal(t, 1, resumed)
	assert.Equal(t, source.String(), resumeSource)

	require.NoError(t, db.SaveJobSessionIDWithCLI(job.ID, "worker-A", "fresh-session", "gemini"))
	sessionID, sessionCLI, resumed, resumeSource = readSession()
	assert.Equal(t, "fresh-session", sessionID)
	assert.Equal(t, "gemini", sessionCLI)
	assert.Zero(t, resumed)
	assert.Empty(t, resumeSource)
}

// TestMarkJobAgentInvoked_StaleWorkerIgnored verifies the agent-ran marker is
// scoped to the current attempt: a worker that calls MarkJobAgentInvoked after
// its attempt was canceled and re-claimed by another worker must not set the
// marker on the new attempt's row, which would wrongly make it cost-eligible.
func TestMarkJobAgentInvoked_StaleWorkerIgnored(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	db := openTestDB(t)
	defer db.Close()

	_, _, job := createJobChain(t, db, "/tmp/test-repo", "invoked-race")

	claimJob(t, db, "worker-A")
	require.NoError(t, db.MarkJobAgentInvoked(job.ID, "worker-A", "codex review x"),
		"MarkJobAgentInvoked (worker-A)")
	assert.True(getJobAgentInvoked(t, db, job.ID), "owning worker sets the marker")

	// Cancel + worker release + reenqueue hands the row to a new attempt and
	// clears the marker.
	require.NoError(t, db.CancelJob(job.ID), "CancelJob")
	released, err := db.ReleaseCanceledJob(job.ID, "worker-A")
	require.NoError(t, err, "ReleaseCanceledJob")
	require.True(t, released)
	require.NoError(t, db.ReenqueueJob(job.ID, ReenqueueOpts{}), "ReenqueueJob")
	assert.False(getJobAgentInvoked(t, db, job.ID), "reenqueue clears the marker")

	claimJob(t, db, "worker-B")

	// The stale worker-A write must not land on the row worker-B now owns.
	require.NoError(t, db.MarkJobAgentInvoked(job.ID, "worker-A", "stale review x"),
		"MarkJobAgentInvoked (stale worker-A)")
	assert.False(getJobAgentInvoked(t, db, job.ID),
		"stale worker does not set the marker on the new attempt")

	// The current owner can still set it.
	require.NoError(t, db.MarkJobAgentInvoked(job.ID, "worker-B", "codex review x"),
		"MarkJobAgentInvoked (worker-B)")
	assert.True(getJobAgentInvoked(t, db, job.ID), "current owner sets the marker")
}

func TestMinSeverityRoundTrip(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	db := openTestDB(t)
	t.Cleanup(func() { db.Close() })

	repo := createRepo(t, db, "/tmp/min-sev-test")
	commit := createCommit(t, db, repo.ID, "abc123")

	// Enqueue with min_severity set
	job, err := db.EnqueueJob(EnqueueOpts{
		RepoID:      repo.ID,
		CommitID:    commit.ID,
		GitRef:      "abc123",
		Agent:       "test",
		MinSeverity: "high",
	})
	require.NoError(t, err)
	assert.Equal("high", job.MinSeverity)

	// Claim preserves it
	claimed, err := db.ClaimJob("worker-1")
	require.NoError(t, err)
	require.NotNil(t, claimed)
	assert.Equal("high", claimed.MinSeverity)

	// GetJobByID preserves it
	got, err := db.GetJobByID(job.ID)
	require.NoError(t, err)
	assert.Equal("high", got.MinSeverity)

	// ListJobs preserves it
	jobs, err := db.ListJobs("", "", 0, 0)
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	assert.Equal("high", jobs[0].MinSeverity)

	// Empty MinSeverity round-trips as empty
	job2, err := db.EnqueueJob(EnqueueOpts{
		RepoID:   repo.ID,
		CommitID: commit.ID,
		GitRef:   "def456",
		Agent:    "test",
	})
	require.NoError(t, err)
	assert.Empty(job2.MinSeverity)
}

func TestMinSeverityNormalizesOnWrite(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	db := openTestDB(t)
	t.Cleanup(func() { db.Close() })

	repo := createRepo(t, db, "/tmp/min-sev-norm")
	commit := createCommit(t, db, repo.ID, "abc123")

	// Invalid value gets dropped to empty
	job, err := db.EnqueueJob(EnqueueOpts{
		RepoID:      repo.ID,
		CommitID:    commit.ID,
		GitRef:      "abc123",
		Agent:       "test",
		MinSeverity: "bogus",
	})
	require.NoError(t, err)
	assert.Empty(job.MinSeverity)
}

func TestReenqueueJob_AcceptsSkipped(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	defer db.Close()

	repoID := createRepo(t, db, "/tmp/repo-rerun-skipped").ID
	commitID := createCommit(t, db, repoID, "feed").ID

	res, err := db.ExecContext(t.Context(), `
		INSERT INTO review_jobs (repo_id, commit_id, git_ref, agent, status, review_type, skip_reason)
		VALUES (?, ?, 'feed', 'codex', 'skipped', 'design', 'trivial')
	`, repoID, commitID)
	require.NoError(t, err)
	jobID, err := res.LastInsertId()
	require.NoError(t, err)

	require.NoError(t, db.ReenqueueJob(jobID, ReenqueueOpts{}))

	j, err := db.GetJobByID(jobID)
	require.NoError(t, err)
	assert.Equal(t, JobStatusQueued, j.Status)
}

func seedRunningClassify(t *testing.T, db *DB, path, sha, workerID string) int64 {
	t.Helper()
	repo := createRepo(t, db, path)
	commit := createCommit(t, db, repo.ID, sha)
	var jobID int64
	require.NoError(t, db.QueryRowContext(t.Context(), `
		INSERT INTO review_jobs
		  (repo_id, commit_id, git_ref, agent, status, job_type, review_type, source, worker_id, started_at, enqueued_at, updated_at)
		VALUES (?, ?, ?, 'auto-design', 'running', 'classify', 'design', 'auto_design', ?, datetime('now'), datetime('now'), datetime('now'))
		RETURNING id
	`, repo.ID, commit.ID, sha, workerID).Scan(&jobID))
	return jobID
}

func TestPromoteClassifyToDesignReview_HappyPath(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	defer db.Close()

	jobID := seedRunningClassify(t, db, "/tmp/repo-promote", "abc", "w1")

	_, err := db.ExecContext(t.Context(), `UPDATE review_jobs SET error = ? WHERE id = ?`,
		"classifier retry: timeout", jobID)
	require.NoError(t, err)

	// The classifier attempt left a session id and the agent_invoked marker
	// behind. Both must clear on promotion so the design attempt captures a
	// fresh session (the token-usage write is session-scoped) and is not counted
	// as having run an agent until it actually selects one.
	setJobSession(t, db, jobID, "classify-sess")
	require.NoError(t, db.MarkJobAgentInvoked(jobID, "w1", "codex classify abc"))

	require.NoError(t, db.PromoteClassifyToDesignReview(jobID, "w1", "claude-code", ""))

	j, err := db.GetJobByID(jobID)
	require.NoError(t, err)
	assert.Equal(t, JobStatusQueued, j.Status)
	assert.Equal(t, "review", j.JobType)
	assert.Equal(t, "design", j.ReviewType)
	assert.Equal(t, "auto_design", j.Source)
	assert.Empty(t, j.WorkerID, "worker_id cleared so a new worker can claim")
	assert.Nil(t, j.StartedAt, "started_at cleared")
	assert.Empty(t, j.Error, "error cleared")
	assert.Empty(t, j.SessionID, "session id cleared so the design attempt captures a fresh one")
	assert.Empty(t, j.CommandLine, "command line cleared on promotion")
	assert.False(t, getJobAgentInvoked(t, db, jobID),
		"agent_invoked marker cleared so promotion is not counted as an agent run")
}

func TestPromoteClassifyToDesignReview_StaleWorkerNoOps(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	defer db.Close()

	jobID := seedRunningClassify(t, db, "/tmp/repo-promote-stale", "abc", "w1")

	err := db.PromoteClassifyToDesignReview(jobID, "w2", "claude-code", "")
	require.ErrorIs(t, err, sql.ErrNoRows)

	j, err := db.GetJobByID(jobID)
	require.NoError(t, err)
	assert.Equal(t, JobStatusRunning, j.Status, "row unchanged by stale worker")
	assert.Equal(t, "classify", j.JobType)
}

func TestPromoteClassifyToDesignReview_CanceledNoOps(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	defer db.Close()

	repo := createRepo(t, db, "/tmp/repo-promote-cancel")
	commit := createCommit(t, db, repo.ID, "abc")
	var jobID int64
	require.NoError(t, db.QueryRowContext(t.Context(), `
		INSERT INTO review_jobs
		  (repo_id, commit_id, git_ref, status, job_type, review_type, source, worker_id, enqueued_at, updated_at)
		VALUES (?, ?, 'abc', 'canceled', 'classify', 'design', 'auto_design', 'w1', datetime('now'), datetime('now'))
		RETURNING id
	`, repo.ID, commit.ID).Scan(&jobID))

	err := db.PromoteClassifyToDesignReview(jobID, "w1", "claude-code", "")
	require.ErrorIs(t, err, sql.ErrNoRows)
}

func TestMarkClassifyAsSkippedDesign_HappyPath(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	defer db.Close()

	jobID := seedRunningClassify(t, db, "/tmp/repo-skip", "abc", "w1")
	require.NoError(t, db.MarkClassifyAgentInvoked(
		jobID, "w1", "classifier-agent", "classifier-model", "classifier command",
	))
	require.NoError(t, db.MarkClassifyAsSkippedDesign(jobID, "w1", "trivial diff", ""))

	j, err := db.GetJobByID(jobID)
	require.NoError(t, err)
	assert.Equal(t, JobStatusSkipped, j.Status)
	assert.Equal(t, "review", j.JobType)
	assert.Equal(t, "trivial diff", j.SkipReason)
	assert.Empty(t, j.Error, "error column stays empty on clean 'no' verdict")
	assert.Equal(t, "classifier-agent", j.Agent)
	assert.Equal(t, "classifier-model", j.Model)
	assert.Equal(t, "classifier command", j.CommandLine)
	assert.True(t, getJobAgentInvoked(t, db, jobID))
}

func TestMarkClassifyAgentInvokedRejectsStaleWorker(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	defer db.Close()

	jobID := seedRunningClassify(t, db, "/tmp/repo-classifier-stale", "abc", "w1")
	before, err := db.GetJobByID(jobID)
	require.NoError(t, err)
	err = db.MarkClassifyAgentInvoked(
		jobID, "w2", "classifier-agent", "classifier-model", "classifier command",
	)
	require.ErrorIs(t, err, sql.ErrNoRows)

	job, err := db.GetJobByID(jobID)
	require.NoError(t, err)
	assert.Equal(t, before.Agent, job.Agent)
	assert.Equal(t, before.Model, job.Model)
	assert.False(t, getJobAgentInvoked(t, db, jobID))
}

func TestMarkClassifyAsSkippedDesign_WritesErrorOnFailure(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	defer db.Close()

	jobID := seedRunningClassify(t, db, "/tmp/repo-skip-err", "abc", "w1")
	require.NoError(t, db.MarkClassifyAsSkippedDesign(
		jobID, "w1", "classifier failed",
		"exec: /nix/store/abc/bin/claude: stderr=timeout after 30s",
	))

	j, err := db.GetJobByID(jobID)
	require.NoError(t, err)
	assert.Equal(t, JobStatusSkipped, j.Status)
	assert.Equal(t, "classifier failed", j.SkipReason)
	assert.Contains(t, j.Error, "timeout after 30s",
		"full error text must be persisted to job.error for operator debugging")
}

func TestMarkClassifyAsSkippedDesign_StaleWorkerNoOps(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	defer db.Close()

	jobID := seedRunningClassify(t, db, "/tmp/repo-skip-stale", "abc", "w1")

	err := db.MarkClassifyAsSkippedDesign(jobID, "w-other", "some reason", "")
	require.ErrorIs(t, err, sql.ErrNoRows)

	j, err := db.GetJobByID(jobID)
	require.NoError(t, err)
	assert.Equal(t, JobStatusRunning, j.Status)
	assert.Equal(t, "classify", j.JobType)
}

func TestMarkClassifyAsSkippedDesign_CanceledNoOps(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	defer db.Close()

	repo := createRepo(t, db, "/tmp/repo-skip-cancel")
	commit := createCommit(t, db, repo.ID, "abc")
	var jobID int64
	require.NoError(t, db.QueryRowContext(t.Context(), `
		INSERT INTO review_jobs
		  (repo_id, commit_id, git_ref, status, job_type, review_type, source, worker_id, enqueued_at, updated_at)
		VALUES (?, ?, 'abc', 'canceled', 'classify', 'design', 'auto_design', 'w1', datetime('now'), datetime('now'))
		RETURNING id
	`, repo.ID, commit.ID).Scan(&jobID))

	err := db.MarkClassifyAsSkippedDesign(jobID, "w1", "some reason", "")
	require.ErrorIs(t, err, sql.ErrNoRows)

	j, err := db.GetJobByID(jobID)
	require.NoError(t, err)
	assert.Equal(t, JobStatusCanceled, j.Status)
}

func TestInsertSkippedDesignJob_BasicAndDedup(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	defer db.Close()

	repo := createRepo(t, db, "/tmp/repo-skip-insert")
	commit := createCommit(t, db, repo.ID, "abc")

	require.NoError(t, db.InsertSkippedDesignJob(InsertSkippedDesignJobParams{
		RepoID:     repo.ID,
		CommitID:   commit.ID,
		GitRef:     "abc",
		SkipReason: "trivial",
	}))

	// Second insert is a no-op due to dedup index.
	require.NoError(t, db.InsertSkippedDesignJob(InsertSkippedDesignJobParams{
		RepoID:     repo.ID,
		CommitID:   commit.ID,
		GitRef:     "abc",
		SkipReason: "different reason",
	}))

	jobs, err := db.ListJobsByStatus(repo.ID, JobStatusSkipped)
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	assert.Equal(t, "design", jobs[0].ReviewType)
	assert.Equal(t, "trivial", jobs[0].SkipReason)
	assert.Equal(t, "auto_design", jobs[0].Source)
}

func TestEnqueueAutoDesignJob_BasicAndDedup(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	defer db.Close()

	repo := createRepo(t, db, "/tmp/repo-enq-auto")
	commit := createCommit(t, db, repo.ID, "abc")

	id1, err := db.EnqueueAutoDesignJob(EnqueueOpts{
		RepoID:     repo.ID,
		CommitID:   commit.ID,
		GitRef:     "abc",
		JobType:    JobTypeReview,
		ReviewType: "design",
	})
	require.NoError(t, err)
	assert.NotZero(t, id1)

	// Second enqueue is a no-op (returns 0).
	id2, err := db.EnqueueAutoDesignJob(EnqueueOpts{
		RepoID:     repo.ID,
		CommitID:   commit.ID,
		GitRef:     "abc",
		JobType:    JobTypeReview,
		ReviewType: "design",
	})
	require.NoError(t, err)
	assert.Zero(t, id2)
}

func TestHasAutoDesignSlotForCommit(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	defer db.Close()

	repoID := createRepo(t, db, "/tmp/repo-hasdesign").ID
	createCommit(t, db, repoID, "cafef00d")
	has, err := db.HasAutoDesignSlotForCommit(repoID, "cafef00d")
	require.NoError(t, err)
	assert.False(t, has)

	_, err = db.ExecContext(t.Context(),
		`INSERT INTO review_jobs (repo_id, commit_id, git_ref, status, review_type, source)
		 VALUES (?, (SELECT id FROM commits WHERE sha=?), ?, 'queued', 'design', 'auto_design')`,
		repoID, "cafef00d", "cafef00d")
	require.NoError(t, err)
	has, err = db.HasAutoDesignSlotForCommit(repoID, "cafef00d")
	require.NoError(t, err)
	assert.True(t, has)

	repoIDExplicit := createRepo(t, db, "/tmp/repo-hasdesign-explicit").ID
	createCommit(t, db, repoIDExplicit, "beef")
	_, err = db.ExecContext(t.Context(),
		`INSERT INTO review_jobs (repo_id, commit_id, git_ref, status, review_type)
		 VALUES (?, (SELECT id FROM commits WHERE sha=?), ?, 'queued', 'design')`,
		repoIDExplicit, "beef", "beef")
	require.NoError(t, err)
	has, err = db.HasAutoDesignSlotForCommit(repoIDExplicit, "beef")
	require.NoError(t, err)
	assert.False(t, has, "explicit source=NULL design rows must not count as slot-occupied")

	repoIDCls := createRepo(t, db, "/tmp/repo-hasdesign-cls").ID
	createCommit(t, db, repoIDCls, "abc")
	_, err = db.ExecContext(t.Context(),
		`INSERT INTO review_jobs (repo_id, commit_id, git_ref, status, job_type, review_type, source)
		 VALUES (?, (SELECT id FROM commits WHERE sha=?), ?, 'queued', 'classify', 'design', 'auto_design')`,
		repoIDCls, "abc", "abc")
	require.NoError(t, err)
	has, err = db.HasAutoDesignSlotForCommit(repoIDCls, "abc")
	require.NoError(t, err)
	assert.True(t, has, "queued classify job must count as slot-occupied")

	repoIDSk := createRepo(t, db, "/tmp/repo-hasdesign-skipped").ID
	createCommit(t, db, repoIDSk, "feed")
	_, err = db.ExecContext(t.Context(),
		`INSERT INTO review_jobs (repo_id, commit_id, git_ref, status, review_type, skip_reason, source)
		 VALUES (?, (SELECT id FROM commits WHERE sha=?), ?, 'skipped', 'design', 'trivial', 'auto_design')`,
		repoIDSk, "feed", "feed")
	require.NoError(t, err)
	has, err = db.HasAutoDesignSlotForCommit(repoIDSk, "feed")
	require.NoError(t, err)
	assert.True(t, has)
}

func TestHasAutoDesignSlotForCommit_CommitlessRowOccupiesByGitRef(t *testing.T) {
	t.Parallel()
	// When commit metadata lookup fails at dispatch time, an
	// auto_design row is inserted with commit_id=NULL. A later
	// dispatch that successfully resolves commit_id must still
	// see the slot as occupied — otherwise the same git_ref ends
	// up with two auto_design rows (the (NULL, ...) row and the
	// new (resolved_id, ...) row, allowed by the partial unique
	// index because NULL != NULL).
	db := openTestDB(t)
	defer db.Close()

	repoID := createRepo(t, db, "/tmp/repo-hasdesign-commitless").ID

	// Sanity: no row, no slot.
	has, err := db.HasAutoDesignSlotForCommit(repoID, "deadbeef")
	require.NoError(t, err)
	assert.False(t, has)

	// First dispatch: commit metadata unavailable, row inserted
	// without commit_id but with git_ref set.
	_, err = db.ExecContext(t.Context(),
		`INSERT INTO review_jobs (repo_id, commit_id, git_ref, status, job_type, review_type, source)
		 VALUES (?, NULL, ?, 'queued', 'classify', 'design', 'auto_design')`,
		repoID, "deadbeef")
	require.NoError(t, err)

	has, err = db.HasAutoDesignSlotForCommit(repoID, "deadbeef")
	require.NoError(t, err)
	assert.True(t, has,
		"commitless auto_design row must occupy the slot for its git_ref")

	// Different git_ref must not match (no false positive).
	has, err = db.HasAutoDesignSlotForCommit(repoID, "cafe")
	require.NoError(t, err)
	assert.False(t, has)
}

func TestGetJobCounts_IncludesSkipped(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	defer db.Close()

	repoID := createRepo(t, db, "/tmp/repo-counts").ID
	commitID := createCommit(t, db, repoID, "abc").ID

	_, err := db.ExecContext(t.Context(), `
		INSERT INTO review_jobs (repo_id, commit_id, git_ref, status, review_type, skip_reason)
		VALUES (?, ?, 'abc', 'skipped', 'design', 'trivial')
	`, repoID, commitID)
	require.NoError(t, err)

	queued, running, done, failed, canceled, applied, rebased, skipped, err := db.GetJobCounts()
	require.NoError(t, err)
	assert.Equal(t, 0, queued)
	assert.Equal(t, 0, running)
	assert.Equal(t, 0, done)
	assert.Equal(t, 0, failed)
	assert.Equal(t, 0, canceled)
	assert.Equal(t, 0, applied)
	assert.Equal(t, 0, rebased)
	assert.Equal(t, 1, skipped)
}

func TestBackupColumnsRoundTrip(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	db := openTestDB(t)
	t.Cleanup(func() { db.Close() })

	repo := createRepo(t, db, "/tmp/backup-rt")
	commit := createCommit(t, db, repo.ID, "abc123")

	job, err := db.EnqueueJob(EnqueueOpts{
		RepoID:      repo.ID,
		CommitID:    commit.ID,
		GitRef:      "abc123",
		Agent:       "test",
		JobType:     JobTypeReview,
		BackupAgent: "claude-code",
		BackupModel: "opus",
	})
	require.NoError(t, err)
	assert.Equal("claude-code", job.BackupAgent)
	assert.Equal("opus", job.BackupModel)

	got, err := db.GetJobByID(job.ID)
	require.NoError(t, err)
	assert.Equal("claude-code", got.BackupAgent)
	assert.Equal("opus", got.BackupModel)

	// ListJobs and ClaimJob build the same full ReviewJob and must round-trip too.
	jobs, err := db.ListJobs("", "", 0, 0)
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	assert.Equal("claude-code", jobs[0].BackupAgent)
	assert.Equal("opus", jobs[0].BackupModel)

	claimed := claimJob(t, db, "worker-1")
	assert.Equal("claude-code", claimed.BackupAgent)
	assert.Equal("opus", claimed.BackupModel)
}

func TestGetJobsToSyncIncludesBackupColumns(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	db := openTestDB(t)
	t.Cleanup(func() { db.Close() })
	machineID, err := db.GetMachineID()
	require.NoError(t, err)

	repo := createRepo(t, db, "/tmp/backup-sync")
	commit := createCommit(t, db, repo.ID, "abc123")
	job, err := db.EnqueueJob(EnqueueOpts{
		RepoID: repo.ID, CommitID: commit.ID, GitRef: "abc123", Agent: "test",
		JobType: JobTypeReview, BackupAgent: "gemini", BackupModel: "gemini-2.5-pro",
	})
	require.NoError(t, err)
	setStatus(t, db, job.ID, JobStatusDone)

	jobs, err := db.GetJobsToSync(machineID, 100)
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	assert.Equal("gemini", jobs[0].BackupAgent)
	assert.Equal("gemini-2.5-pro", jobs[0].BackupModel)
}

func TestUpsertPulledJobRoundTripsBackupColumns(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	db := openTestDB(t)
	t.Cleanup(func() { db.Close() })
	repo := createRepo(t, db, "/tmp/backup-pull")

	pulled := PulledJob{
		UUID:            testUUID("backup-uuid-1"),
		GitRef:          "abc123",
		Agent:           "test",
		Reasoning:       "thorough",
		JobType:         JobTypeReview,
		Status:          "done",
		EnqueuedAt:      time.Now(),
		UpdatedAt:       time.Now(),
		SourceMachineID: testUUID("remote-machine"),
		BackupAgent:     "copilot",
		BackupModel:     "gpt-5",
	}
	require.NoError(t, db.UpsertPulledJob(pulled, repo.ID, nil))

	var ba, bm string
	row := db.QueryRowContext(t.Context(),
		`SELECT COALESCE(backup_agent,''), COALESCE(backup_model,'') FROM review_jobs WHERE uuid = ?`, pulled.UUID,
	)
	require.NoError(t, row.Scan(&ba, &bm))
	assert.Equal("copilot", ba)
	assert.Equal("gpt-5", bm)
}

func TestClaimJobHydratesUUID(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	defer db.Close()
	_, _, enqueued := createJobChain(t, db, "/repo/uuid-hydration", "abc123")
	require.NotEmpty(t, enqueued.UUID, "enqueue must assign a job UUID")

	claimed := claimJob(t, db, "worker-1")
	assert.Equal(t, enqueued.ID, claimed.ID)
	assert.Equal(t, enqueued.UUID, claimed.UUID,
		"claimed job must carry the stored UUID so completion events keep UUID-based hook idempotency")
}

func TestEnqueuePostCommitJobDeduplicatesNonCanceled(t *testing.T) {
	t.Parallel()
	statuses := []JobStatus{
		JobStatusQueued,
		JobStatusRunning,
		JobStatusDone,
		JobStatusFailed,
		JobStatusApplied,
		JobStatusRebased,
		JobStatusSkipped,
	}

	for _, status := range statuses {
		t.Run(string(status), func(t *testing.T) {
			db := openTestDB(t)
			t.Cleanup(func() { require.NoError(t, db.Close()) })
			repo := createRepo(t, db, "/tmp/post-commit-"+string(status))
			commit := createCommit(t, db, repo.ID, "abc123")
			existing, err := db.EnqueueJob(EnqueueOpts{
				RepoID: repo.ID, CommitID: commit.ID, GitRef: "abc123", Agent: "test",
			})
			require.NoError(t, err)
			setStatus(t, db, existing.ID, status)

			job, duplicate, err := db.EnqueuePostCommitJob(t.Context(), EnqueueOpts{
				RepoID: repo.ID, CommitID: commit.ID, GitRef: "abc123", Agent: "test",
			})
			require.NoError(t, err)
			assert.Nil(t, job)
			assert.True(t, duplicate)

			var count int
			err = db.QueryRowContext(t.Context(), `
				SELECT COUNT(*) FROM review_jobs
				WHERE repo_id = ? AND git_ref = ? AND job_type = ?
			`, repo.ID, "abc123", JobTypeReview).Scan(&count)
			require.NoError(t, err)
			assert.Equal(t, 1, count)
		})
	}
}

func TestEnqueuePostCommitJobAllowsCanceledReplacement(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	repo := createRepo(t, db, "/tmp/post-commit-canceled")
	commit := createCommit(t, db, repo.ID, "abc123")
	existing, err := db.EnqueueJob(EnqueueOpts{
		RepoID: repo.ID, CommitID: commit.ID, GitRef: "abc123", Agent: "test",
	})
	require.NoError(t, err)
	setStatus(t, db, existing.ID, JobStatusCanceled)

	replacement, duplicate, err := db.EnqueuePostCommitJob(t.Context(), EnqueueOpts{
		RepoID: repo.ID, CommitID: commit.ID, GitRef: "abc123", Agent: "test",
	})
	require.NoError(t, err)
	require.NotNil(t, replacement)
	assert.False(t, duplicate)
	assert.Equal(t, JobSourcePostCommit, replacement.Source)

	again, duplicate, err := db.EnqueuePostCommitJob(t.Context(), EnqueueOpts{
		RepoID: repo.ID, CommitID: commit.ID, GitRef: "abc123", Agent: "test",
	})
	require.NoError(t, err)
	assert.Nil(t, again)
	assert.True(t, duplicate)
}

func TestEnqueuePostCommitJobAbandonedByCallerInsertsNothing(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		db := openTestDB(t)
		defer db.Close()
		repo := createRepo(t, db, "/tmp/post-commit-abandoned")
		commit := createCommit(t, db, repo.ID, "abc123")
		// The daemon creates its machine ID at startup; create it before the lock.
		_, err := db.GetMachineID()
		require.NoError(t, err)
		holder, err := db.BeginTx(t.Context(), nil)
		require.NoError(t, err)
		defer func() { _ = holder.Rollback() }()

		// The enqueue waits behind another writer, then the hook stops
		// waiting. It must give up rather than insert a review the hook
		// will request again on its next run.
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		go func() {
			_, _, err := db.EnqueuePostCommitJob(ctx, EnqueueOpts{
				RepoID: repo.ID, CommitID: commit.ID, GitRef: "abc123", Agent: "test",
			})
			done <- err
		}()
		synctest.Wait()
		cancel()
		require.ErrorIs(t, <-done, context.Canceled)

		require.NoError(t, holder.Rollback())
		var count int
		require.NoError(t, db.QueryRowContext(t.Context(),
			`SELECT COUNT(*) FROM review_jobs WHERE repo_id = ?`, repo.ID,
		).Scan(&count))
		assert.Zero(t, count)
	})
}

// Listings treat a non-NULL verdict_bool as proof that a non-empty review
// output exists (so they can skip reading the output column). An empty or
// unknown-verdict completion must therefore leave verdict_bool NULL, matching
// CompleteJob.
func TestCompleteFixJobLeavesVerdictNull(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		repo   string
		sha    string
		output string
	}{
		{
			name:   "empty output",
			repo:   "/tmp/fix-empty-output-repo",
			sha:    "fix123",
			output: "",
		},
		{
			name:   "unknown output",
			repo:   "/tmp/fix-unknown-output-repo",
			sha:    "fix456",
			output: "I am unable to read the diff file because it is ignored by configured ignore patterns.",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			db := openTestDB(t)
			defer db.Close()

			repo := createRepo(t, db, tt.repo)
			commit := createCommit(t, db, repo.ID, tt.sha)
			job := enqueueJob(t, db, repo.ID, commit.ID, tt.sha)
			claimJob(t, db, "w1")

			require.NoError(t, db.CompleteFixJob(job.ID, "codex", tt.output, "patch content"))

			var verdict sql.NullInt64
			require.NoError(t, db.QueryRowContext(t.Context(),
				`SELECT verdict_bool FROM reviews WHERE job_id = ?`, job.ID,
			).Scan(&verdict))
			assert.False(t, verdict.Valid)
		})
	}
}

func TestClaimableForegroundReviews(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	defer db.Close()
	repo := createRepo(t, db, t.TempDir())
	job, err := db.EnqueueJob(EnqueueOpts{RepoID: repo.ID, GitRef: "HEAD", Agent: "test", JobType: JobTypeReview, Source: JobSourceCI, ClaimBlocked: true})
	require.NoError(t, err)
	_, err = db.EnqueueJob(EnqueueOpts{RepoID: repo.ID, GitRef: "task", Agent: "test", JobType: JobTypeTask, Prompt: "task"})
	require.NoError(t, err)
	finished, err := db.EnqueueJob(EnqueueOpts{RepoID: repo.ID, GitRef: "finished", Agent: "test", JobType: JobTypeReview})
	require.NoError(t, err)
	require.NoError(t, db.CancelJob(finished.ID))
	eligible, err := db.ClaimableForegroundReviews(t.Context())
	require.NoError(t, err)
	assert.Zero(t, eligible)
	_, err = db.ExecContext(t.Context(), `UPDATE review_jobs SET claim_blocked = 0, retry_not_before = ? WHERE id = ?`, preciseTimestampAt(time.Now().Add(time.Hour)), job.ID)
	require.NoError(t, err)
	eligible, err = db.ClaimableForegroundReviews(t.Context())
	require.NoError(t, err)
	assert.Zero(t, eligible)
	_, err = db.ExecContext(t.Context(), `UPDATE review_jobs SET retry_not_before = NULL WHERE id = ?`, job.ID)
	require.NoError(t, err)
	require.NoError(t, db.SetQueuePaused(true))
	eligible, err = db.ClaimableForegroundReviews(t.Context())
	require.NoError(t, err)
	assert.Zero(t, eligible)
	require.NoError(t, db.SetQueuePaused(false))
	eligible, err = db.ClaimableForegroundReviews(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, eligible)
	_, err = db.EnqueueJob(EnqueueOpts{RepoID: repo.ID, GitRef: "second", Agent: "test", JobType: JobTypeReview})
	require.NoError(t, err)
	eligible, err = db.ClaimableForegroundReviews(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 2, eligible)

	t.Run("legacy review claims before older task and scheduled job", func(t *testing.T) {
		db, repo := setupDBAndRepo(t, "legacy-review-priority")
		commit := createCommit(t, db, repo.ID, "legacy-sha")
		_, err := db.EnqueueJob(EnqueueOpts{RepoID: repo.ID, GitRef: "refactor", Agent: "test", Prompt: "analysis", Source: JobSourceScheduled})
		require.NoError(t, err)
		task, err := db.EnqueueJob(EnqueueOpts{RepoID: repo.ID, GitRef: "task", Agent: "test", Prompt: "task", JobType: JobTypeTask})
		require.NoError(t, err)
		review, err := db.EnqueueJob(EnqueueOpts{RepoID: repo.ID, CommitID: commit.ID, GitRef: "legacy-sha", Agent: "test", JobType: JobTypeReview})
		require.NoError(t, err)
		_, err = db.ExecContext(t.Context(), `UPDATE review_jobs SET job_type = '' WHERE id = ?`, review.ID)
		require.NoError(t, err)
		eligible, err := db.ClaimableForegroundReviews(t.Context())
		require.NoError(t, err)
		assert.Equal(t, 1, eligible)
		claimed, err := db.ClaimJob("worker")
		require.NoError(t, err)
		require.NotNil(t, claimed)
		assert.Equal(t, review.ID, claimed.ID)
		claimed, err = db.ClaimJob("worker-2")
		require.NoError(t, err)
		require.NotNil(t, claimed)
		assert.Equal(t, task.ID, claimed.ID)
	})
}

func TestWaitForLimit(t *testing.T) {
	t.Parallel()
	env := setupJobEnv(t, "/tmp/test-repo", "limit-wait")
	claimJob(t, env.db, "worker-1")
	until := time.Now().Add(time.Hour)
	ok, err := env.db.RetryJobUntil(t.Context(), env.job.ID, "worker-1", 1, until, "quota: exhausted")
	require.NoError(t, err)
	require.True(t, ok)
	job, err := env.db.GetJobByID(env.job.ID)
	require.NoError(t, err)
	require.NotNil(t, job.RetryNotBefore)
	assert.WithinDuration(t, until, *job.RetryNotBefore, time.Second)
	assert.Equal(t, "quota: exhausted", job.Error)
	assert.Equal(t, 1, job.RetryCount)
	require.NotNil(t, job.LimitWaitSince)
	since := *job.LimitWaitSince
	claimed, err := env.db.ClaimJob("worker-1")
	require.NoError(t, err)
	assert.Nil(t, claimed)
	_, err = env.db.ExecContext(t.Context(), `UPDATE review_jobs SET retry_not_before = ? WHERE id = ?`, preciseTimestampAt(time.Now().Add(-time.Second)), job.ID)
	require.NoError(t, err)
	claimed = claimJob(t, env.db, "worker-1")
	assert.Empty(t, claimed.Error)
	assert.Equal(t, since, *claimed.LimitWaitSince)
	ok, err = env.db.RetryJobUntil(t.Context(), job.ID, "worker-1", 1, until, "quota: exhausted")
	require.NoError(t, err)
	assert.False(t, ok)
}

func TestReenqueueCanceledLimitWaitIsClaimable(t *testing.T) {
	t.Parallel()
	env := setupJobEnv(t, "/tmp/test-repo", "rerun-limit-wait")
	claimJob(t, env.db, "worker-1")
	waiting, err := env.db.RetryJobUntil(t.Context(), env.job.ID, "worker-1", 3, time.Now().Add(time.Hour), "quota: exhausted")
	require.NoError(t, err)
	require.True(t, waiting)
	require.NoError(t, env.db.CancelJob(env.job.ID))
	require.NoError(t, env.db.ReenqueueJob(env.job.ID, ReenqueueOpts{}))
	claimed, err := env.db.ClaimJob("worker-2")
	require.NoError(t, err)
	require.NotNil(t, claimed)
	assert.Equal(t, env.job.ID, claimed.ID)
	assert.Nil(t, claimed.LimitWaitSince)
}

func TestLimitWaitUntilAndQueueProgress(t *testing.T) {
	t.Parallel()
	env := setupJobEnv(t, "/tmp/test-repo", "waiting-review")
	_, err := env.db.ExecContext(t.Context(), `UPDATE review_jobs SET agent = 'claude-code' WHERE id = ?`, env.job.ID)
	require.NoError(t, err)
	claimJob(t, env.db, "worker-1")
	deadline := time.Now().Add(time.Hour)
	ok, err := env.db.RetryJobUntil(t.Context(), env.job.ID, "worker-1", 3, deadline, "quota: exhausted")
	require.NoError(t, err)
	require.True(t, ok)
	other, err := env.db.EnqueueJob(EnqueueOpts{RepoID: env.repo.ID, GitRef: "other-review", Agent: "codex"})
	require.NoError(t, err)
	claimed, err := env.db.ClaimJobContext(t.Context(), "worker-2")
	require.NoError(t, err)
	require.NotNil(t, claimed)
	assert.Equal(t, other.ID, claimed.ID)
	ok, err = env.db.RetryJobUntil(t.Context(), other.ID, "worker-2", 3, deadline.Add(3*time.Hour), "outage: exhausted")
	require.NoError(t, err)
	require.True(t, ok)
	later, err := env.db.EnqueueJob(EnqueueOpts{RepoID: env.repo.ID, GitRef: "later-review", Agent: "claude"})
	require.NoError(t, err)
	claimed, err = env.db.ClaimJobContext(t.Context(), "worker-3")
	require.NoError(t, err)
	require.NotNil(t, claimed)
	assert.Equal(t, later.ID, claimed.ID)
	ok, err = env.db.RetryJobUntil(t.Context(), later.ID, "worker-3", 3, deadline.Add(time.Hour), "quota: exhausted")
	require.NoError(t, err)
	require.True(t, ok)
	found, err := env.db.LimitWaitUntil(t.Context(), "claude", "quota: ")
	require.NoError(t, err)
	assert.WithinDuration(t, deadline.Add(time.Hour), found, time.Second)
	waiting, err := env.db.GetJobByID(env.job.ID)
	require.NoError(t, err)
	assert.Equal(t, 1, waiting.RetryCount)
	assert.WithinDuration(t, deadline, *waiting.RetryNotBefore, time.Second)
}

func TestLimitWaitSinceSurvivesSecondWaitAndReopen(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "reviews.db")
	db, err := Open(path)
	require.NoError(t, err)
	_, _, job := createJobChain(t, db, "/tmp/test-repo", "wait-reopen")
	claimJob(t, db, "worker")
	deadline := time.Now().Add(time.Hour)
	ok, err := db.RetryJobUntil(t.Context(), job.ID, "worker", 3, deadline, "quota: exhausted")
	require.NoError(t, err)
	require.True(t, ok)
	waiting, err := db.GetJobByID(job.ID)
	require.NoError(t, err)
	require.NotNil(t, waiting.LimitWaitSince)
	first := *waiting.LimitWaitSince
	_, err = db.ExecContext(t.Context(), `UPDATE review_jobs SET retry_not_before = ? WHERE id = ?`, preciseTimestampAt(time.Now().Add(-time.Minute)), job.ID)
	require.NoError(t, err)
	claimJob(t, db, "worker")
	ok, err = db.RetryJobUntil(t.Context(), job.ID, "worker", 3, deadline.Add(time.Hour), "quota: exhausted again")
	require.NoError(t, err)
	require.True(t, ok)
	require.NoError(t, db.Close())
	db, err = Open(path)
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	waiting, err = db.GetJobByID(job.ID)
	require.NoError(t, err)
	require.NotNil(t, waiting.LimitWaitSince)
	assert.Equal(t, first, *waiting.LimitWaitSince)
	assert.Equal(t, 2, waiting.RetryCount)
}

func TestCompletedWaitRemovesTimestamp(t *testing.T) {
	t.Parallel()
	env := setupJobEnv(t, "/tmp/test-repo", "complete-wait")
	claimJob(t, env.db, "worker")
	ok, err := env.db.RetryJobUntil(t.Context(), env.job.ID, "worker", 3, time.Now().Add(time.Hour), "quota: exhausted")
	require.NoError(t, err)
	require.True(t, ok)
	_, err = env.db.ExecContext(t.Context(), `UPDATE review_jobs SET retry_not_before = ? WHERE id = ?`, preciseTimestampAt(time.Now().Add(-time.Minute)), env.job.ID)
	require.NoError(t, err)
	claimJob(t, env.db, "worker")
	require.NoError(t, completeReviewFixture(env.db, env.job.ID, "test", "prompt", "output"))
	job, err := env.db.GetJobByID(env.job.ID)
	require.NoError(t, err)
	assert.Nil(t, job.LimitWaitSince)
}

func TestDeleteRepoRemovesWaitTimestamp(t *testing.T) {
	t.Parallel()
	env := setupJobEnv(t, "/tmp/test-repo", "delete-wait")
	claimJob(t, env.db, "worker")
	ok, err := env.db.RetryJobUntil(t.Context(), env.job.ID, "worker", 3, time.Now().Add(time.Hour), "quota: exhausted")
	require.NoError(t, err)
	require.True(t, ok)
	require.NoError(t, env.db.DeleteRepo(env.repo.ID, true))
	var count int
	require.NoError(t, env.db.QueryRowContext(t.Context(), `SELECT count(*) FROM sync_state WHERE key = ?`, "limit_wait_since:"+env.job.UUID.String()).Scan(&count))
	assert.Zero(t, count)
}

func TestFailedWaitRemovesTimestamp(t *testing.T) {
	t.Parallel()
	env := setupJobEnv(t, "/tmp/test-repo", "failed-wait")
	claimJob(t, env.db, "worker")
	ok, err := env.db.RetryJobUntil(t.Context(), env.job.ID, "worker", 3, time.Now().Add(time.Hour), "quota: exhausted")
	require.NoError(t, err)
	require.True(t, ok)
	_, err = env.db.ExecContext(t.Context(), `UPDATE review_jobs SET retry_not_before = ? WHERE id = ?`, preciseTimestampAt(time.Now().Add(-time.Minute)), env.job.ID)
	require.NoError(t, err)
	claimJob(t, env.db, "worker")
	ok, err = env.db.FailJob(env.job.ID, "worker", "quota: exhausted")
	require.NoError(t, err)
	require.True(t, ok)
	job, err := env.db.GetJobByID(env.job.ID)
	require.NoError(t, err)
	assert.Nil(t, job.LimitWaitSince)
}

func TestAgentLimitUntilKeepsLatestAcrossAliases(t *testing.T) {
	t.Parallel()
	env := setupJobEnv(t, "/tmp/test-repo", "provider-reset")
	later := time.Now().Add(2 * time.Hour)
	require.NoError(t, env.db.RecordAgentLimitUntil(t.Context(), "claude", later))
	require.NoError(t, env.db.RecordAgentLimitUntil(t.Context(), "claude-code", later.Add(-time.Hour)))
	got, err := env.db.LimitWaitUntil(t.Context(), "claude-code", "quota: ")
	require.NoError(t, err)
	assert.WithinDuration(t, later, got, time.Second)
	got, err = env.db.LimitWaitUntil(t.Context(), "codex", "quota: ")
	require.NoError(t, err)
	assert.True(t, got.IsZero())
	require.NoError(t, env.db.RecordAgentLimitUntil(t.Context(), "test", time.Now().Add(-time.Hour)))
	got, err = env.db.LimitWaitUntil(t.Context(), "test", "quota: ")
	require.NoError(t, err)
	assert.True(t, got.IsZero())
}
