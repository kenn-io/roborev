package daemon

import (
	"context"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon/cipoll"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/pgsync"
	"go.kenn.io/roborev/internal/testutil"
)

func TestRecoveryHoldGateBlocksMutationsAllowsReadsAndClearHold(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)
	cfg := config.DefaultConfig()
	srv := NewServer(db, cfg, "")

	// Persist hold directly (simulating --sync-recovery-hold or restart).
	require.NoError(t, db.SetSyncRecoveryHold(t.Context(), true))

	// Mutating requests across surfaces are rejected with 409 Conflict.
	for _, tc := range []struct {
		method string
		path   string
		body   []byte
	}{
		{http.MethodPost, "/api/review/close", []byte(`{"job_id":1,"closed":true}`)},
		{http.MethodPost, "/api/comment", []byte(`{"job_id":1,"commenter":"u","comment":"hi"}`)},
		{http.MethodPost, "/api/enqueue", []byte(`{"repo_path":"/tmp/x","git_ref":"HEAD"}`)},
		{http.MethodPost, "/api/sync/now", nil},
		{http.MethodPut, "/api/ui/settings", []byte(`{}`)},
	} {
		rr := serveHuma(t, srv, tc.method, tc.path, tc.body)
		assert.Equal(t, http.StatusConflict, rr.Code, "%s %s should be rejected while recovery hold is active", tc.method, tc.path)
		assert.Contains(t, rr.Body.String(), "sync recovery hold")
	}

	// Read-only endpoints and read-only batch POST remain allowed.
	assert.Equal(t, http.StatusOK, serveHuma(t, srv, http.MethodGet, "/api/status", nil).Code)
	assert.Equal(t, http.StatusOK, serveHuma(t, srv, http.MethodGet, "/api/jobs", nil).Code)
	assert.Equal(t, http.StatusOK, serveHuma(t, srv, http.MethodPost, "/api/jobs/batch", []byte(`{"job_ids":[999999]}`)).Code)

	// Prepare and recover return 503 when sync is disabled.
	assert.Equal(t, http.StatusServiceUnavailable, serveHuma(t, srv, http.MethodPost, "/api/sync/recover/prepare", nil).Code)
	assert.Equal(t, http.StatusServiceUnavailable, serveHuma(t, srv, http.MethodPost, "/api/sync/recover", []byte(`{"target_database_id":"11111111-1111-1111-1111-111111111111","preview_digest":"abc"}`)).Code)

	// Clear-hold works even when syncWorker is nil and clears SQLite + gate.
	clearRR := serveHuma(t, srv, http.MethodPost, "/api/sync/recover/clear-hold", nil)
	require.Equal(t, http.StatusOK, clearRR.Code)
	var clearResp daemonapi.SyncRecoverClearHoldResponse
	require.NoError(t, json.Unmarshal(clearRR.Body.Bytes(), &clearResp))
	assert.True(t, clearResp.Cleared)

	held, err := db.IsSyncRecoveryHold()
	require.NoError(t, err)
	assert.False(t, held)

	// Second clear-hold is idempotent and reports cleared=false.
	clearRR2 := serveHuma(t, srv, http.MethodPost, "/api/sync/recover/clear-hold", nil)
	require.Equal(t, http.StatusOK, clearRR2.Code)
	var clearResp2 daemonapi.SyncRecoverClearHoldResponse
	require.NoError(t, json.Unmarshal(clearRR2.Body.Bytes(), &clearResp2))
	assert.False(t, clearResp2.Cleared)

	// Mutating route is no longer blocked with 409 (now hits normal handler validation/404).
	afterRR := serveHuma(t, srv, http.MethodPost, "/api/review/close", []byte(`{"job_id":999999,"closed":true}`))
	assert.NotEqual(t, http.StatusConflict, afterRR.Code)
}

func TestClearHoldWhenInactiveDoesNotResetRunningJob(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)
	cfg := config.DefaultConfig()
	srv := NewServer(db, cfg, "")

	repo, err := db.GetOrCreateRepo(t.TempDir(), "https://example.com/org/clear-hold-noop.git")
	require.NoError(t, err)
	job, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: repo.ID, GitRef: "abc123", Agent: "test"})
	require.NoError(t, err)
	claimed, err := db.ClaimJob("worker-1")
	require.NoError(t, err)
	require.NotNil(t, claimed)
	require.Equal(t, job.ID, claimed.ID)

	// Clearing when no recovery hold is active must be a pure no-op and must
	// not reset running jobs back to queued (which would allow double-claiming).
	rr := serveHuma(t, srv, http.MethodPost, "/api/sync/recover/clear-hold", nil)
	require.Equal(t, http.StatusOK, rr.Code)
	var resp daemonapi.SyncRecoverClearHoldResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp))
	assert.False(t, resp.Cleared)

	got, err := db.GetJobByID(job.ID)
	require.NoError(t, err)
	assert.Equal(t, storage.JobStatusRunning, got.Status)

	secondClaim, err := db.ClaimJob("worker-2")
	require.NoError(t, err)
	assert.Nil(t, secondClaim, "a second worker must not be able to claim the already-running job")
}

func TestClearHoldPreservesActiveWorkerJobAndResetsStartupStaleJob(t *testing.T) {
	t.Parallel()

	t.Run("canceling recovery while a worker runs and clearing hold never resets the running job", func(t *testing.T) {
		t.Parallel()
		db := testutil.OpenTestDB(t)
		cfg := config.DefaultConfig()
		srv := NewServer(db, cfg, "")
		srv.syncWorker = pgsync.NewSyncWorker(db, config.SyncConfig{})

		repo, err := db.GetOrCreateRepo(t.TempDir(), "https://example.com/org/cancel-recovery-running.git")
		require.NoError(t, err)
		job, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: repo.ID, GitRef: "live123", Agent: "test"})
		require.NoError(t, err)
		claimed, err := db.ClaimJob("worker-1")
		require.NoError(t, err)
		require.NotNil(t, claimed)
		require.Equal(t, job.ID, claimed.ID)

		// Mark worker-1 as actively running the claimed job in this daemon's pool.
		srv.workerPool.RunningJobsMu.Lock()
		srv.workerPool.WorkerJobs["worker-1"] = job.ID
		srv.workerPool.RunningJobsMu.Unlock()

		synctest.Test(t, func(t *testing.T) {
			// Start recovery preparation; it persists the hold and blocks waiting for worker-1.
			prepCtx, cancelPrep := context.WithCancel(t.Context())
			prepDone := make(chan int, 1)
			go func() {
				req := httptest.NewRequestWithContext(prepCtx, http.MethodPost, "/api/sync/recover/prepare", nil)
				rr := serve(srv, req)
				prepDone <- rr.Code
			}()
			synctest.Wait()

			// Hold is now active while prepare is still waiting for worker-1.
			held, err := db.IsSyncRecoveryHold()
			require.NoError(t, err)
			require.True(t, held)
			assert.Empty(t, prepDone, "prepare must wait while worker-1 is still running")

			// Cancel prepare while worker-1 is still running, then run --clear-hold.
			cancelPrep()
			assert.Equal(t, http.StatusServiceUnavailable, <-prepDone)
		})

		clearRR := serveHuma(t, srv, http.MethodPost, "/api/sync/recover/clear-hold", nil)
		require.Equal(t, http.StatusOK, clearRR.Code)
		var clearResp daemonapi.SyncRecoverClearHoldResponse
		require.NoError(t, json.Unmarshal(clearRR.Body.Bytes(), &clearResp))
		assert.True(t, clearResp.Cleared)

		held, err := db.IsSyncRecoveryHold()
		require.NoError(t, err)
		assert.False(t, held)

		// Worker-1's running job must remain running and unclaimable by another worker.
		got, err := db.GetJobByID(job.ID)
		require.NoError(t, err)
		assert.Equal(t, storage.JobStatusRunning, got.Status)

		secondClaim, err := db.ClaimJob("worker-2")
		require.NoError(t, err)
		assert.Nil(t, secondClaim, "a second worker must not claim a job still owned by worker-1")
	})

	t.Run("startup hold resets leftover stale job before releasing hold only once", func(t *testing.T) {
		t.Parallel()
		db := testutil.OpenTestDB(t)
		cfg := config.DefaultConfig()

		repo, err := db.GetOrCreateRepo(t.TempDir(), "https://example.com/org/startup-stale.git")
		require.NoError(t, err)
		staleJob, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: repo.ID, GitRef: "stale123", Agent: "test"})
		require.NoError(t, err)
		claimed, err := db.ClaimJob("dead-daemon-worker")
		require.NoError(t, err)
		require.NotNil(t, claimed)
		require.Equal(t, staleJob.ID, claimed.ID)

		// Persist recovery hold before server starts (simulating --sync-recovery-hold).
		require.NoError(t, db.SetSyncRecoveryHold(t.Context(), true))
		srv := NewServer(db, cfg, "")

		// Clearing the startup hold resets the leftover stale job before releasing the hold.
		clearRR := serveHuma(t, srv, http.MethodPost, "/api/sync/recover/clear-hold", nil)
		require.Equal(t, http.StatusOK, clearRR.Code)
		var clearResp daemonapi.SyncRecoverClearHoldResponse
		require.NoError(t, json.Unmarshal(clearRR.Body.Bytes(), &clearResp))
		assert.True(t, clearResp.Cleared)

		gotStale, err := db.GetJobByID(staleJob.ID)
		require.NoError(t, err)
		assert.Equal(t, storage.JobStatusQueued, gotStale.Status)

		// A worker in this daemon now claims the job. A later hold + clear-hold must not reset it.
		reclaimed, err := db.ClaimJob("live-worker-1")
		require.NoError(t, err)
		require.NotNil(t, reclaimed)
		require.Equal(t, staleJob.ID, reclaimed.ID)

		require.NoError(t, db.SetSyncRecoveryHold(t.Context(), true))
		clearRR2 := serveHuma(t, srv, http.MethodPost, "/api/sync/recover/clear-hold", nil)
		require.Equal(t, http.StatusOK, clearRR2.Code)

		gotLive, err := db.GetJobByID(staleJob.ID)
		require.NoError(t, err)
		assert.Equal(t, storage.JobStatusRunning, gotLive.Status)
		secondClaim, err := db.ClaimJob("live-worker-2")
		require.NoError(t, err)
		assert.Nil(t, secondClaim)
	})
}

func TestRecoveryHoldGateWaitInFlightDrainsActiveMutation(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		gate := newRecoveryHoldGate(nil)

		entered := make(chan struct{})
		release := make(chan struct{})
		handler := gate.wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			close(entered)
			<-release
			w.WriteHeader(http.StatusOK)
		}))

		inFlightDone := make(chan int, 1)
		go func() {
			rr := httptest.NewRecorder()
			handler.ServeHTTP(rr, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/review/close", nil))
			inFlightDone <- rr.Code
		}()

		<-entered
		gate.setHeld(true)

		// A new mutating request arriving while draining gets 409 immediately.
		blockedRR := httptest.NewRecorder()
		handler.ServeHTTP(blockedRR, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/review/close", nil))
		assert.Equal(t, http.StatusConflict, blockedRR.Code)

		// waitInFlight stays blocked while the active mutation is still running.
		waitDone := make(chan error, 1)
		go func() {
			waitDone <- gate.waitInFlight(t.Context())
		}()
		synctest.Wait()
		assert.Empty(t, waitDone, "waitInFlight returned before active mutation finished")

		close(release)
		assert.Equal(t, http.StatusOK, <-inFlightDone)
		require.NoError(t, <-waitDone)
	})
}

func TestCIPollerRespectsRecoveryHoldAndWaitIdle(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)
	cfg := config.DefaultConfig()
	cfg.CI.Enabled = true
	cfg.CI.Repos = []string{"owner/repo"}
	srv := NewServer(db, cfg, "")
	poller := cipoll.NewCIPoller(db, srv.ConfigWatcher(), srv.Broadcaster())

	pollEntered := make(chan struct{})
	pollRelease := make(chan struct{})
	poller.ListOpenPRsFn = func(ctx context.Context, ghRepo string) ([]cipoll.GhPR, error) {
		close(pollEntered)
		<-pollRelease
		return nil, nil
	}

	pollDone := make(chan struct{})
	go func() {
		defer close(pollDone)
		poller.Poll(t.Context())
	}()

	<-pollEntered

	// Canceled context returns immediately while Poll is still active.
	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, poller.WaitIdle(canceledCtx), context.Canceled)

	waitDone := make(chan error, 1)
	go func() {
		waitDone <- poller.WaitIdle(t.Context())
	}()

	close(pollRelease)
	<-pollDone
	require.NoError(t, <-waitDone)

	// Once sync_recovery_hold is set, Poll returns without calling ListOpenPRsFn.
	require.NoError(t, db.SetSyncRecoveryHold(t.Context(), true))
	called := false
	poller.ListOpenPRsFn = func(ctx context.Context, ghRepo string) ([]cipoll.GhPR, error) {
		called = true
		return nil, nil
	}
	poller.Poll(t.Context())
	assert.False(t, called, "CI poller must not poll repositories while recovery hold is active")
}
