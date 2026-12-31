package workerpool

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"io"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon/daemontest"
	"go.kenn.io/roborev/internal/daemon/jobtest"
	reviewpkg "go.kenn.io/roborev/internal/review"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

func TestHandleUpdateInterruptionRequeuesAttemptWithoutRetry(t *testing.T) {
	tc := newWorkerTestContext(t, 1)
	job := tc.createAndClaimJob(t, "update-interrupt", "worker-update")

	tc.Pool.InterruptJobsForUpdate([]int64{job.ID})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	requeued := tc.Pool.HandleUpdateInterruption(ctx, "worker-update", job)

	assert.True(t, requeued)
	stored := tc.assertJobStatus(t, job.ID, storage.JobStatusQueued)
	assert.Equal(t, 0, stored.RetryCount)
	assert.Empty(t, stored.WorkerID)
	assert.Nil(t, stored.StartedAt)
}

func TestHandleUpdateInterruptionRequeuesTargetBeforeContextCancellation(t *testing.T) {
	tc := newWorkerTestContext(t, 1)
	job := tc.createAndClaimJob(t, "update-target-before-cancel", "worker-update")
	tc.Pool.InterruptJobsForUpdate([]int64{job.ID})

	handled := tc.Pool.HandleUpdateInterruption(
		t.Context(), "worker-update", job,
	)

	assert.True(t, handled)
	stored := tc.assertJobStatus(t, job.ID, storage.JobStatusQueued)
	assert.Equal(t, 0, stored.RetryCount)
}

func TestHandleUpdateInterruptionDoesNotOverrideUserCancel(t *testing.T) {
	tc := newWorkerTestContext(t, 1)
	job := tc.createAndClaimJob(t, "update-user-cancel", "worker-update")

	tc.Pool.InterruptJobsForUpdate([]int64{job.ID})
	require.NoError(t, tc.DB.CancelJob(job.ID))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	requeued := tc.Pool.HandleUpdateInterruption(ctx, "worker-update", job)

	assert.False(t, requeued)
	tc.assertJobStatus(t, job.ID, storage.JobStatusCanceled)
}

func TestHandleUpdateInterruptionSuppressesSideEffectsWhenRequeueFails(t *testing.T) {
	tc := newWorkerTestContext(t, 1)
	job := tc.createAndClaimJob(t, "update-requeue-failure", "worker-update")
	tc.Pool.InterruptJobsForUpdate([]int64{job.ID})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.NoError(t, tc.DB.Close())

	handled := tc.Pool.HandleUpdateInterruption(ctx, "worker-update", job)

	assert.True(t, handled)
}

func TestRegisterRunningJobCancelsUpdateTarget(t *testing.T) {
	tc := newWorkerTestContext(t, 1)
	job := tc.createAndClaimJob(t, "update-register-race", "worker-update")
	canceled := make(chan struct{})

	tc.Pool.InterruptJobsForUpdate([]int64{job.ID})
	tc.Pool.RegisterRunningJob(job.ID, func() { close(canceled) }, time.Time{}, nil)

	require.True(t, jobtest.WaitForUpdateSignal(canceled, time.Second),
		"update target was not canceled during registration")
}

func TestUpdateInterruptionSuppressesCancellationSideEffects(t *testing.T) {
	t.Parallel()
	tc := newWorkerTestContext(t, 1)
	started := make(chan struct{})
	agentName := "update-interrupt-agent"
	agent.RegisterForTest(t, &agent.FakeAgent{
		NameStr: agentName,
		ReviewFn: func(ctx context.Context, _, _, _ string, _ io.Writer) (string, error) {
			close(started)
			<-ctx.Done()
			return "", ctx.Err()
		},
	})

	sha := tc.GitRepo.CommitFile("update.txt", "update\n", "update side effects")
	job := tc.createAndClaimJobWithAgent(t, sha, "worker-update", agentName)
	_, events := tc.Broadcaster.Subscribe("")
	done := make(chan struct{})
	go func() {
		defer close(done)
		tc.Pool.ProcessJob("worker-update", job)
	}()

	require.True(t, jobtest.WaitForUpdateSignal(started, jobtest.WorkerStartTimeout), "agent did not start")
	tc.Pool.InterruptJobsForUpdate([]int64{job.ID})
	require.True(t, jobtest.WaitForUpdateSignal(done, 5*time.Second), "worker did not unwind")

	stored := tc.assertJobStatus(t, job.ID, storage.JobStatusQueued)
	assert.Equal(t, 0, stored.RetryCount)
	for {
		select {
		case event := <-events:
			assert.NotContains(t, []string{"review.canceled", "review.failed", "review.completed"}, event.Type)
		default:
			return
		}
	}
}

func TestUpdateInterruptionDoesNotReleasePanelSynthesis(t *testing.T) {
	t.Parallel()
	tc := newWorkerTestContext(t, 1)
	started := make(chan struct{})
	agentName := "update-panel-interrupt-agent"
	agent.RegisterForTest(t, &agent.FakeAgent{
		NameStr: agentName,
		ReviewFn: func(ctx context.Context, _, _, _ string, _ io.Writer) (string, error) {
			close(started)
			<-ctx.Done()
			return "", ctx.Err()
		},
	})

	runUUID, _, _ := enqueuePanelRun(t, tc, "update-panel", []jobtest.MemberSpec{
		{Name: "member", Agent: agentName},
	})
	job := claimNext(t, tc)
	done := make(chan struct{})
	t.Cleanup(func() {
		tc.Pool.InterruptJobsForUpdate([]int64{job.ID})
		require.True(t, jobtest.WaitForUpdateSignal(done, 30*time.Second), "panel member did not stop during cleanup")
	})
	go func() {
		defer close(done)
		tc.Pool.ProcessJob(jobtest.TestWorkerID, job)
	}()

	require.True(t, jobtest.WaitForUpdateSignal(started, jobtest.WorkerStartTimeout), "panel member did not start")
	tc.Pool.InterruptJobsForUpdate([]int64{job.ID})
	require.True(t, jobtest.WaitForUpdateSignal(done, 5*time.Second), "panel member did not unwind")

	tc.assertJobStatus(t, job.ID, storage.JobStatusQueued)
	synthesis, err := tc.DB.GetSynthesisJob(runUUID)
	require.NoError(t, err)
	assert.True(t, synthesis.ClaimBlocked)
}

func TestUserCancelWinsUpdateInterruptionRace(t *testing.T) {
	t.Parallel()
	tc := newWorkerTestContext(t, 1)
	started := make(chan struct{})
	cancelObserved := make(chan struct{})
	releaseAgent := make(chan struct{})
	agentName := "update-user-cancel-agent"
	agent.RegisterForTest(t, &agent.FakeAgent{
		NameStr: agentName,
		ReviewFn: func(ctx context.Context, _, _, _ string, _ io.Writer) (string, error) {
			close(started)
			<-ctx.Done()
			close(cancelObserved)
			<-releaseAgent
			return "", ctx.Err()
		},
	})

	runUUID, _, _ := enqueuePanelRun(t, tc, "update-user-cancel-panel", []jobtest.MemberSpec{
		{Name: "member", Agent: agentName},
	})
	job := claimNext(t, tc)
	_, events := tc.Broadcaster.Subscribe("")
	done := make(chan struct{})
	go func() {
		defer close(done)
		tc.Pool.ProcessJob(jobtest.TestWorkerID, job)
	}()
	require.True(t, jobtest.WaitForUpdateSignal(started, jobtest.WorkerStartTimeout), "panel member did not start")

	tc.Pool.InterruptJobsForUpdate([]int64{job.ID})
	require.True(t, jobtest.WaitForUpdateSignal(cancelObserved, 5*time.Second), "agent did not observe interruption")
	require.NoError(t, tc.DB.CancelJob(job.ID))
	require.True(t, tc.Pool.CancelJob(job.ID))
	close(releaseAgent)
	require.True(t, jobtest.WaitForUpdateSignal(done, 5*time.Second), "panel member did not unwind")

	tc.assertJobStatus(t, job.ID, storage.JobStatusCanceled)
	synthesis, err := tc.DB.GetSynthesisJob(runUUID)
	require.NoError(t, err)
	assert.False(t, synthesis.ClaimBlocked)
	canceledEvents := 0
	for {
		select {
		case event := <-events:
			if event.Type == "review.canceled" && event.JobID == job.ID {
				canceledEvents++
			}
		default:
			assert.Equal(t, 1, canceledEvents)
			return
		}
	}
}

func TestUpdateInterruptionPreemptsQuotaCooldown(t *testing.T) {
	tc := newWorkerTestContext(t, 1)
	job := tc.createAndClaimJobWithAgent(t, "update-quota", "worker-update", "codex")
	tc.Pool.InterruptJobsForUpdate([]int64{job.ID})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	tc.Pool.FailOrRetryAgentContext(
		ctx, "worker-update", job, "codex", "quota exceeded",
	)

	tc.assertJobStatus(t, job.ID, storage.JobStatusQueued)
	assert.False(t, tc.Pool.isAgentCoolingDown("codex"))
}

func TestUpdateInterruptionPreemptsClassifierTerminalPath(t *testing.T) {
	tc := newWorkerTestContext(t, 1)
	job := tc.createAndClaimJob(t, "update-classifier", "worker-update")
	tc.Pool.InterruptJobsForUpdate([]int64{job.ID})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	tc.Pool.completeClassifyAsSkipContext(
		ctx, "worker-update", job, "classifier failed", "provider error",
	)

	tc.assertJobStatus(t, job.ID, storage.JobStatusQueued)
}

func TestUpdateInterruptionPreemptsClassifierBackup(t *testing.T) {
	t.Parallel()
	tc := newWorkerTestContext(t, 1)
	started := make(chan struct{})
	backupInvoked := make(chan struct{}, 1)
	primaryName := "update-classifier-primary"
	backupName := "update-classifier-backup"
	agent.RegisterForTest(t, &jobtest.FakeSchemaAgent{
		NameValue: primaryName,
		ClassifyFn: func(ctx context.Context) (jsontext.Value, error) {
			close(started)
			<-ctx.Done()
			return nil, ctx.Err()
		},
	})
	agent.RegisterForTest(t, &jobtest.FakeSchemaAgent{
		NameValue: backupName,
		ClassifyFn: func(context.Context) (jsontext.Value, error) {
			backupInvoked <- struct{}{}
			return []byte(`{"design_review":false,"reason":"backup"}`), nil
		},
	})
	cfg := config.DefaultConfig()
	cfg.ClassifyAgent = primaryName
	cfg.ClassifyBackupAgent = backupName
	tc.Pool.CfgGetter = daemontest.NewStaticConfig(cfg)
	jobID, err := tc.DB.EnqueueAutoDesignJob(storage.EnqueueOpts{
		RepoID:      tc.Repo.ID,
		GitRef:      "update-classifier-backup",
		Agent:       storage.AutoDesignAgentSentinel,
		JobType:     storage.JobTypeClassify,
		ReviewType:  "design",
		DiffContent: "+diff\n",
		Prompt:      "subject",
	})
	require.NoError(t, err)
	job, err := tc.DB.ClaimJob(jobtest.TestWorkerID)
	require.NoError(t, err)
	require.NotNil(t, job)
	require.Equal(t, jobID, job.ID)
	done := make(chan struct{})
	go func() {
		defer close(done)
		tc.Pool.ProcessJob(jobtest.TestWorkerID, job)
	}()

	require.True(t, jobtest.WaitForUpdateSignal(started, jobtest.WorkerStartTimeout))
	tc.Pool.InterruptJobsForUpdate([]int64{job.ID})
	require.True(t, jobtest.WaitForUpdateSignal(done, 5*time.Second))

	tc.assertJobStatus(t, job.ID, storage.JobStatusQueued)
	// ProcessJob has returned, so any backup attempt has already sent.
	assert.Empty(t, backupInvoked)
}

func TestUpdateInterruptionPreemptsSynthesisCompletion(t *testing.T) {
	tc := newWorkerTestContext(t, 1)
	job := tc.createAndClaimJob(t, "update-synthesis", "worker-update")
	tc.Pool.InterruptJobsForUpdate([]int64{job.ID})

	// A valid result would complete the job, so only the interruption can
	// requeue it, and that must not use up a retry.
	tc.Pool.completeSynthesisContext("worker-update", job, synthesisResult{
		review: reviewpkg.ReviewResult{
			Agent: "test", Output: "No issues found.", Verdict: storage.VerdictPass,
			StructuredOutput: testutil.ReviewFixtureJSON("No issues found."),
		},
	})

	tc.assertJobStatus(t, job.ID, storage.JobStatusQueued)
	stored, err := tc.DB.GetJobByID(job.ID)
	require.NoError(t, err)
	assert.Zero(t, stored.RetryCount)
	_, err = tc.DB.GetReviewByJobID(job.ID)
	require.ErrorIs(t, err, sql.ErrNoRows)
}
