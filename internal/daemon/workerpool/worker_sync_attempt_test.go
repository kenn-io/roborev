package workerpool

import (
	"context"
	"encoding/json/jsontext"
	"io"
	"sync"
	"testing"
	"testing/synctest"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon/jobtest"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/pgsync"
	"go.kenn.io/roborev/internal/testutil"
)

func TestSyncReplacementStopsBlockedWorker(t *testing.T) {
	t.Parallel()
	tc := newWorkerTestContext(t, 1)
	cfg := config.DefaultConfig()
	cfg.AutoClosePassingReviews = true
	tc.reconfigurePool(cfg)
	_, events := tc.Broadcaster.Subscribe("")
	started, canceled, release, finished := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
	var once sync.Once
	releaseAgent := func() { once.Do(func() { close(release) }) }
	t.Cleanup(func() { releaseAgent(); <-finished })
	const agentName = "sync-replaced-worker"
	agent.RegisterForTest(t, &agent.FakeAgent{
		NameStr: agentName,
		ReviewFn: func(ctx context.Context, _, _, _ string, _ io.Writer) (string, error) {
			close(started)
			select {
			case <-ctx.Done():
				close(canceled)
			case <-release:
			}
			<-release
			// An adapter can still return a successful result while unwinding.
			return string(testutil.ReviewFixtureJSON("No issues found.")), nil
		},
	})
	job := tc.createAndClaimJobWithAgent(t, testutil.GetHeadSHA(t, tc.TmpDir), jobtest.TestWorkerID, agentName)
	go func() { defer close(finished); tc.Pool.ProcessJob(jobtest.TestWorkerID, job) }()
	<-started
	remote := pgsync.PulledJob{
		UUID: *job.UUID, SourceMachineID: uuid.New(), GitRef: job.GitRef,
		Agent: "remote-agent", JobType: job.JobType, Status: "done", Prompt: "newer prompt",
		EnqueuedAt: job.EnqueuedAt.Add(time.Hour), UpdatedAt: time.Now(),
	}
	require.NoError(t, pgsync.UpsertPulledJob(tc.DB, remote, tc.Repo.ID, job.CommitID))
	require.NoError(t, pgsync.UpsertPulledReview(tc.DB, pgsync.PulledReview{
		UUID: uuid.New(), JobUUID: remote.UUID, Agent: remote.Agent,
		JobPrompt: remote.Prompt, JobEnqueuedAt: remote.EnqueuedAt, JobSourceMachineID: remote.SourceMachineID,
		StructuredOutput: jsontext.Value(`{"schema_version":2,"summary":"Newer failure.","verdict":"fail","findings":[{"severity":"high","problem":"Missing record.","fix":"Keep the record.","location":null}]}`),
		CreatedAt:        time.Now(), UpdatedAt: time.Now(), UpdatedByMachineID: remote.SourceMachineID,
	}))
	// The worker executes real Git and SQLite I/O outside virtual time.
	assert.True(t, jobtest.WaitForUpdateSignal(canceled, time.Second), "sync must cancel the displaced worker")
	releaseAgent()
	<-finished
	current, err := tc.DB.GetJobByID(job.ID)
	require.NoError(t, err)
	assert.Equal(t, "newer prompt", current.Prompt)
	review, err := tc.DB.GetReviewByJobID(job.ID)
	require.NoError(t, err)
	assert.False(t, review.Closed, "an obsolete passing result must not close the newer failure")
	assert.Equal(t, "Newer failure.", review.StructuredOutput["summary"])
	for len(events) > 0 {
		event := <-events
		assert.NotContains(t, []string{"review.completed", "review.closed", "review.canceled"}, event.Type)
	}
	rerun, _, err := tc.DB.EnqueueRerunJob(t.Context(), job.ID, storage.EnqueueOpts{
		RepoID: job.RepoID, CommitID: job.CommitIDValue(), GitRef: job.GitRef, Agent: job.Agent,
	}, uuid.Nil(), nil)
	require.NoError(t, err)
	assert.NotEqual(t, job.ID, rerun.ID)
}

func TestCanceledClaimDoesNotStartAgent(t *testing.T) {
	t.Parallel()
	tc := newWorkerTestContext(t, 1)
	_, events := tc.Broadcaster.Subscribe("")
	invoked := false
	const name = "canceled-before-registration"
	agent.RegisterForTest(t, &agent.FakeAgent{
		NameStr: name,
		ReviewFn: func(context.Context, string, string, string, io.Writer) (string, error) {
			invoked = true
			return string(testutil.ReviewFixtureJSON("No issues found.")), nil
		},
	})
	job := tc.createAndClaimJobWithAgent(t, testutil.GetHeadSHA(t, tc.TmpDir), jobtest.TestWorkerID, name)
	require.NoError(t, tc.DB.CancelJob(job.ID))
	tc.Pool.ProcessJob(jobtest.TestWorkerID, job)
	assert.False(t, invoked)
	current, err := tc.DB.GetJobByID(job.ID)
	require.NoError(t, err)
	assert.Empty(t, current.WorkerID)
	assert.Equal(t, storage.JobStatusCanceled, current.Status)
	require.Len(t, events, 1)
	assert.Equal(t, "review.canceled", (<-events).Type)
}

func TestCanceledWaitingClaimKeepsCallerEventOwnership(t *testing.T) {
	t.Parallel()
	tc := newWorkerTestContext(t, 1)
	_, events := tc.Broadcaster.Subscribe("")
	job := tc.createAndClaimJob(t, testutil.GetHeadSHA(t, tc.TmpDir), "old-worker")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	release, err := tc.DB.StartJobAttempt(ctx, job, "old-worker", cancel)
	require.NoError(t, err)
	tc.Pool.RegisterRunningJob(job.ID, cancel, time.Time{}, nil)
	changed, err := tc.DB.FailoverJobToTarget(t.Context(), job.ID, "old-worker", "backup", "", "", "")
	require.NoError(t, err)
	require.True(t, changed)
	next, err := tc.DB.ClaimJob("new-worker")
	require.NoError(t, err)
	require.NotNil(t, next)
	require.NoError(t, tc.DB.CancelJob(job.ID))
	require.True(t, tc.Pool.CancelJobForCaller(job.ID, true))
	tc.Pool.finishRunningJob(t.Context(), "old-worker", job.ID)
	release()
	tc.Pool.ProcessJob("new-worker", next)
	assert.Empty(t, events, "the caller already emitted the cancellation event")
	current, err := tc.DB.GetJobByID(job.ID)
	require.NoError(t, err)
	assert.Empty(t, current.WorkerID)
	var invoked bool
	require.NoError(t, tc.DB.QueryRowContext(t.Context(), `SELECT agent_invoked FROM review_jobs WHERE id = ?`, job.ID).Scan(&invoked))
	assert.False(t, invoked)
}

func TestRejectedWaitingClaimReleasesCanceledOwnership(t *testing.T) {
	t.Parallel()
	tc := newWorkerTestContext(t, 1)
	job := tc.createAndClaimJob(t, testutil.GetHeadSHA(t, tc.TmpDir), "old-worker")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	release, err := tc.DB.StartJobAttempt(ctx, job, "old-worker", cancel)
	require.NoError(t, err)
	tc.Pool.RegisterRunningJob(job.ID, cancel, time.Time{}, nil)
	changed, err := tc.DB.FailoverJobToTarget(t.Context(), job.ID, "old-worker", "backup", "", "", "")
	require.NoError(t, err)
	require.True(t, changed)
	next, err := tc.DB.ClaimJob("new-worker")
	require.NoError(t, err)
	require.NotNil(t, next)
	require.NoError(t, pgsync.UpsertPulledJob(tc.DB, pgsync.PulledJob{
		UUID: *job.UUID, SourceMachineID: uuid.New(), GitRef: job.GitRef,
		Agent: "test", JobType: job.JobType, Status: "canceled",
		EnqueuedAt: job.EnqueuedAt.Add(time.Hour), UpdatedAt: time.Now(),
	}, job.RepoID, job.CommitID))
	tc.Pool.finishRunningJob(t.Context(), "old-worker", job.ID)
	release()
	tc.Pool.ProcessJob("new-worker", next)
	current, err := tc.DB.GetJobByID(job.ID)
	require.NoError(t, err)
	assert.Equal(t, storage.JobStatusCanceled, current.Status)
	assert.Empty(t, current.WorkerID)
	rerun, _, err := tc.DB.EnqueueRerunJob(t.Context(), job.ID, storage.EnqueueOpts{
		RepoID: job.RepoID, CommitID: job.CommitIDValue(), GitRef: job.GitRef, Agent: job.Agent,
	}, uuid.Nil(), nil)
	require.NoError(t, err)
	assert.NotEqual(t, job.ID, rerun.ID)
}

func TestWaitingClaimTimeoutCleansOnlyItsOwnClaim(t *testing.T) {
	t.Parallel()
	for _, canceled := range []bool{false, true} {
		t.Run(map[bool]string{false: "running", true: "canceled"}[canceled], func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				tc := newWorkerTestContext(t, 1)
				job := tc.createAndClaimJob(t, testutil.GetHeadSHA(t, tc.TmpDir), "old-worker")
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				release, err := tc.DB.StartJobAttempt(ctx, job, "old-worker", cancel)
				require.NoError(t, err)
				defer release()
				tc.Pool.RegisterRunningJob(job.ID, cancel, time.Time{}, nil)
				changed, err := tc.DB.FailoverJobToTarget(t.Context(), job.ID, "old-worker", "backup", "", "", "")
				require.NoError(t, err)
				require.True(t, changed)
				next, err := tc.DB.ClaimJob("new-worker")
				require.NoError(t, err)
				require.NotNil(t, next)
				if canceled {
					require.NoError(t, tc.DB.CancelJob(job.ID))
				}
				// Virtual time expires the new claim while the old one still
				// owns its output and cancellation registration.
				tc.Pool.ProcessJob("new-worker", next)
				current, err := tc.DB.GetJobByID(job.ID)
				require.NoError(t, err)
				assert.Empty(t, current.WorkerID)
				if canceled {
					assert.Equal(t, storage.JobStatusCanceled, current.Status)
				} else {
					assert.Equal(t, storage.JobStatusQueued, current.Status)
					retries, err := tc.DB.GetJobRetryCount(job.ID)
					require.NoError(t, err)
					assert.Equal(t, 1, retries)
				}
				assert.True(t, tc.Pool.CancelJob(job.ID), "the previous handler must remain registered")
				require.ErrorIs(t, ctx.Err(), context.Canceled)
				tc.Pool.finishRunningJob(t.Context(), "old-worker", job.ID)
			})
		})
	}
}

func TestWorkerCanceledEventIncludesRubric(t *testing.T) {
	t.Parallel()
	tc := newWorkerTestContext(t, 1)
	_, events := tc.Broadcaster.Subscribe("")
	job := tc.createAndClaimJob(t, testutil.GetHeadSHA(t, tc.TmpDir), jobtest.TestWorkerID)
	job.ReviewType = "custom"
	digest := "1234567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef"
	job.RubricSHA256 = &digest
	tc.Pool.finishCanceledAttempt(jobtest.TestWorkerID, job, job.Agent, "")
	require.Len(t, events, 1)
	event := <-events
	assert.Equal(t, "review.canceled", event.Type)
	assert.Equal(t, "custom", event.ReviewType)
	assert.Equal(t, &digest, event.RubricSHA256)
}

func TestSavePromptOrFinishCanceledClaimEmitsWorkerEvent(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name        string
		callerOwned bool
		wantEvents  int
	}{
		{name: "caller owns event", callerOwned: true},
		{name: "worker owns event", wantEvents: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				tc := newWorkerTestContext(t, 1)
				_, events := tc.Broadcaster.Subscribe("")
				job := tc.createAndClaimJob(t, testutil.GetHeadSHA(t, tc.TmpDir), jobtest.TestWorkerID)
				require.NoError(t, tc.DB.CancelJob(job.ID))
				ctx, cancel := context.WithCancel(t.Context())
				tc.Pool.RegisterRunningJob(job.ID, cancel, time.Time{}, nil)
				done := make(chan struct{})
				var continued bool
				go func() {
					defer close(done)
					continued = tc.Pool.savePromptOrFinish(ctx, jobtest.TestWorkerID, job, "prompt", nil, "")
				}()
				defer func() { cancel(); <-done }()
				// The database cancellation precedes delivery to the registered worker.
				synctest.Wait()
				returned := false
				select {
				case <-done:
					returned = true
				default:
				}
				assert.False(t, returned, "worker must wait for cancellation delivery")
				assert.Empty(t, events, "worker must not emit before ownership is decided")
				assert.True(t, tc.Pool.CancelJobForCaller(job.ID, tt.callerOwned))
				<-done
				assert.False(t, continued)
				require.Len(t, events, tt.wantEvents)
				if tt.wantEvents > 0 {
					assert.Equal(t, "review.canceled", (<-events).Type)
				}
			})
		})
	}
	for _, tt := range []struct {
		name        string
		ctxCanceled bool
		replaced    bool
		wantEvents  int
	}{
		{name: "canceled row canceled context", ctxCanceled: true, wantEvents: 1},
		{name: "replaced claim", replaced: true, wantEvents: 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			tc := newWorkerTestContext(t, 1)
			_, events := tc.Broadcaster.Subscribe("")
			job := tc.createAndClaimJob(t, testutil.GetHeadSHA(t, tc.TmpDir), jobtest.TestWorkerID)
			if tt.replaced {
				changed, err := tc.DB.FailoverJobToTarget(t.Context(), job.ID, jobtest.TestWorkerID, "backup", "", "", "")
				require.NoError(t, err)
				require.True(t, changed)
				next, err := tc.DB.ClaimJob("new-worker")
				require.NoError(t, err)
				require.NotNil(t, next)
			}
			// The poller cancels an expired panel member in the database
			// before the worker reaches the prompt save.
			require.NoError(t, tc.DB.CancelJob(job.ID))
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tt.ctxCanceled || tt.replaced {
				cancel()
			}
			assert.False(t, tc.Pool.savePromptOrFinish(ctx, jobtest.TestWorkerID, job, "prompt", nil, ""))
			require.Len(t, events, tt.wantEvents)
			if tt.wantEvents > 0 {
				assert.Equal(t, "review.canceled", (<-events).Type)
			}
		})
	}
}
