package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/searchindex"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testenv"
)

func TestServerStartDoesNotBlockOnWorktreeCleanupOrSearchOpen(t *testing.T) {
	assert := assert.New(t)
	testenv.SetDataDir(t)

	staleDir := filepath.Join(ciWorktreeParentDir(), "sample-repo", ciWorktreePrefix+"42-stale")
	require.NoError(t, os.MkdirAll(staleDir, 0o755))

	cleanupStarted := make(chan struct{})
	releaseCleanup := make(chan struct{})
	origRemove := removeStaleCIWorktreeFn
	removeStaleCIWorktreeFn = func(ctx context.Context, dir string) error {
		assert.Equal(staleDir, dir)
		close(cleanupStarted)
		select {
		case <-releaseCleanup:
			return os.RemoveAll(dir)
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	t.Cleanup(func() { removeStaleCIWorktreeFn = origRemove })

	dbPath := filepath.Join(t.TempDir(), "reviews.db")
	db, err := storage.OpenWithOptions(dbPath, storage.OpenOptions{DeferMaintenance: true})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })

	searchOpenStarted := make(chan struct{})
	releaseSearchOpen := make(chan struct{})
	reconciler := searchindex.NewReconciler(db, nil, nil, searchindex.ReconcilerConfig{
		OpenIndex: func(ctx context.Context) (*searchindex.Index, error) {
			close(searchOpenStarted)
			select {
			case <-releaseSearchOpen:
				return searchindex.Open(ctx, searchindex.PathFor(dbPath))
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		},
		SweepInterval: time.Hour,
	})
	searchService := searchindex.NewService(db, nil, nil, reconciler)
	t.Cleanup(func() { require.NoError(t, reconciler.CloseIndex(nil)) })

	cfg := config.DefaultConfig()
	cfg.ServerAddr = "127.0.0.1:0"
	cfg.Web.Enabled = false
	cfg.Cost.Endpoint = "https://usage.example.test/{session_id}"
	server := NewServer(db, cfg, "", WithSearch(searchService, reconciler))

	maintStarted := make(chan struct{})
	releaseMaint := make(chan struct{})
	server.startupMaintenanceFn = func(ctx context.Context) error {
		close(maintStarted)
		select {
		case <-releaseMaint:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	telemetryStarted := make(chan struct{})
	releaseTelemetry := make(chan struct{})
	var telemetryOnce atomic.Bool
	server.SetTelemetry(&fakeTelemetryClient{
		enabled: true,
		onCapture: func(string) {
			if telemetryOnce.CompareAndSwap(false, true) {
				close(telemetryStarted)
				<-releaseTelemetry
			}
		},
	})
	t.Cleanup(func() {
		select {
		case <-releaseTelemetry:
		default:
			close(releaseTelemetry)
		}
	})

	errCh := make(chan error, 1)
	go func() { errCh <- server.Start(t.Context()) }()

	// Server must publish runtime and signal ready while stale CI worktree
	// cleanup, search sidecar opening, deferred maintenance, and startup
	// telemetry remain blocked.
	var startErr error
	ready := false
	select {
	case <-server.readyCh:
		ready = true
	case startErr = <-errCh:
	case <-time.After(5 * time.Second):
	}
	require.NoError(t, startErr)
	require.True(t, ready, "server startup blocked on background work")

	info, err := ReadRuntime()
	require.NoError(t, err)
	assert.Equal(os.Getpid(), info.PID)

	// All four background tasks must start after readiness without blocking it.
	waitStarted := func(ch <-chan struct{}, name string) {
		t.Helper()
		began := false
		select {
		case <-ch:
			began = true
		case <-time.After(5 * time.Second):
		}
		require.True(t, began, "%s did not start", name)
	}
	waitStarted(cleanupStarted, "stale CI worktree cleanup")
	waitStarted(searchOpenStarted, "search sidecar open")
	waitStarted(maintStarted, "deferred startup maintenance")
	waitStarted(telemetryStarted, "startup telemetry")

	// Health reports ready while search sidecar initialization degrades healthy.
	healthResp := executeHealthCheck(t.Context(), server, http.MethodGet)
	require.Equal(t, http.StatusOK, healthResp.Code)
	health := decodeHealthStatus(t, healthResp)
	assert.True(health.Ready)
	assert.False(health.Healthy, "initializing search sidecar must degrade overall health")
	assert.Contains(health.Components, storage.ComponentHealth{
		Name:    "search",
		Healthy: false,
		Message: searchindex.ReasonIndexInitializing,
	})

	// Search returns 503 while the sidecar is still initializing.
	ep := DaemonEndpoint{Network: info.Network, Address: info.Address}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ep.BaseURL()+"/api/search?q=needle", nil)
	require.NoError(t, err)
	resp, err := ep.HTTPClient(5 * time.Second).Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(http.StatusServiceUnavailable, resp.StatusCode)
	var problem map[string]any
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&problem))
	assert.Equal(searchindex.ReasonIndexInitializing, problem["detail"])

	// Unblock the telemetry client (Capture takes no context), then Stop
	// cancels all remaining context-aware background tasks and returns cleanly.
	close(releaseTelemetry)
	stopTestServer(t, server, errCh)
}

func TestHealthReadyNotBlockedByInitialCIPollOrDisconnectedSync(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		assert := assert.New(t)
		h := newCIPollerHarness(t, "https://github.com/acme/api.git")
		h.Cfg.DefaultAgent = "test"
		h.Cfg.CI.Repos = []string{"acme/api"}
		h.Cfg.Cost.Endpoint = "https://usage.example.test/{session_id}"
		h.Poller.repoResolver.canonicalRepoFn = nil

		releasePoll := make(chan struct{})
		h.Poller.listOpenPRsFn = func(ctx context.Context, _ string) ([]ghPR, error) {
			select {
			case <-releasePoll:
				return nil, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}

		server := newServerWithLogs(h.DB, h.Cfg, "", newTestErrorLog(), newTestActivityLog())

		syncWorker := storage.NewSyncWorker(h.DB, config.SyncConfig{
			Enabled:        true,
			Interval:       "1h",
			ConnectTimeout: "1s",
		})
		server.SetSyncWorker(syncWorker)
		server.SetCIPoller(h.Poller)
		require.NoError(t, h.Poller.Start())
		t.Cleanup(func() { require.NoError(t, server.Close()) })
		synctest.Wait()

		health := decodeHealthStatus(t, executeHealthCheck(t.Context(), server, http.MethodGet))
		assert.True(health.Ready, "initial CI poll and unconnected sync must not mark daemon unready")
		assert.False(health.Healthy, "health still reflects pending initial poll and unconnected sync")
		assert.Contains(health.Components, storage.ComponentHealth{
			Name: "ci", Healthy: false, Message: "waiting for initial poll",
		})
		assert.Contains(health.Components, storage.ComponentHealth{
			Name: "sync", Healthy: false, Message: "not running",
		})

		close(releasePoll)
		synctest.Wait()

		health = decodeHealthStatus(t, executeHealthCheck(t.Context(), server, http.MethodGet))
		assert.True(health.Ready)
		assert.Contains(health.Components, storage.ComponentHealth{
			Name: "ci", Healthy: true, Message: "running",
		})
	})
}

func TestCIPollerStartDoesNotBlockOnStartupAttemptRepair(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newCIPollerHarness(t, "https://github.com/acme/api.git")
		h.Cfg.CI.Repos = []string{"acme/api"}
		h.Poller.repoResolver.canonicalRepoFn = nil

		repairStarted := make(chan struct{})
		releaseRepair := make(chan struct{})
		h.Poller.startupRepairFn = func(ctx context.Context) {
			close(repairStarted)
			select {
			case <-releaseRepair:
			case <-ctx.Done():
				return
			}
			h.Poller.rearmAndWakeStartupAttempts(ctx)
		}

		pollStarted := make(chan struct{})
		releasePoll := make(chan struct{})
		h.Poller.listOpenPRsFn = func(ctx context.Context, _ string) ([]ghPR, error) {
			close(pollStarted)
			select {
			case <-releasePoll:
				return nil, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}

		// Seed a deferred transient attempt in the future so startup repair wakes it.
		nowStr := time.Now().UTC().Format(time.RFC3339)
		_, err := h.DB.ExecContext(t.Context(), `
			INSERT INTO ci_pr_review_attempts
				(github_repo, pr_number, head_sha, attempt, state, last_error_class, first_attempt_at, next_attempt_at, updated_at)
			VALUES ('acme/api', 9, 'sha9', 1, 'deferred', 'transient', ?, ?, ?)
		`, nowStr, time.Now().Add(time.Hour).UTC().Format(time.RFC3339), nowStr)
		require.NoError(t, err)

		// Start must return while startupRepairFn is still blocked on releaseRepair.
		require.NoError(t, h.Poller.Start())
		t.Cleanup(h.Poller.Stop)

		<-repairStarted
		synctest.Wait()
		pollBeganEarly := false
		select {
		case <-pollStarted:
			pollBeganEarly = true
		default:
		}
		assert.False(t, pollBeganEarly, "initial poll started before startup attempt repair completed")

		close(releaseRepair)
		<-pollStarted
		attempt, err := h.DB.GetReviewAttempt("acme/api", 9, "sha9")
		require.NoError(t, err)
		require.NotNil(t, attempt)
		require.NotNil(t, attempt.NextAttemptAt)
		assert.False(t, attempt.NextAttemptAt.After(time.Now().UTC()),
			"run goroutine must wake deferred transient attempts before the initial poll")

		close(releasePoll)
		synctest.Wait()
	})
}

func TestRunStartupMaintenanceRetriesTransientError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server, _, _ := newTestServer(t)
		var attempts atomic.Int32
		server.startupMaintenanceFn = func(context.Context) error {
			if attempts.Add(1) < 3 {
				return errors.New("database is locked")
			}
			return nil
		}

		server.runStartupMaintenance(t.Context())
		assert.Equal(t, int32(3), attempts.Load())
	})
}

func TestServerStartDelaysSyncAndCIWritesUntilReady(t *testing.T) {
	assert := assert.New(t)
	testenv.SetDataDir(t)

	dbPath := filepath.Join(t.TempDir(), "reviews.db")
	db, err := storage.OpenWithOptions(dbPath, storage.OpenOptions{DeferMaintenance: true})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })

	repo, err := db.GetOrCreateRepo(t.TempDir())
	require.NoError(t, err)
	job, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: repo.ID, GitRef: "ready-gate", Agent: "test"})
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `UPDATE review_jobs SET source_machine_id = NULL WHERE id = ?`, job.ID)
	require.NoError(t, err)

	cfg := config.DefaultConfig()
	cfg.ServerAddr = "127.0.0.1:0"
	cfg.Web.Enabled = false
	cfg.Cost.Endpoint = "https://usage.example.test/{session_id}"
	cfg.CI.Enabled = true
	cfg.CI.Repos = []string{"acme/api"}

	server := NewServer(db, cfg, "")

	// Hold an exclusive SQLite write transaction inside startupMaintenanceFn to
	// confirm synchronous startup writes and readiness complete before it runs.
	maintHoldingWrite := make(chan struct{})
	releaseMaintWrite := make(chan struct{})
	server.startupMaintenanceFn = func(ctx context.Context) error {
		tx, txErr := db.BeginTx(ctx, nil)
		if txErr != nil {
			return txErr
		}
		defer func() { _ = tx.Rollback() }()
		close(maintHoldingWrite)
		select {
		case <-releaseMaintWrite:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	syncWorker := storage.NewSyncWorker(db, config.SyncConfig{
		Enabled:        true,
		Interval:       "1h",
		ConnectTimeout: "1s",
	})
	server.SetSyncWorker(syncWorker)
	syncWorker.SetReadySignal(server.Ready())
	require.NoError(t, syncWorker.Start())

	ciPoller := NewCIPoller(db, server.ConfigWatcher(), server.Broadcaster())
	var repairObservedReady atomic.Bool
	repairEntered := make(chan struct{})
	ciPoller.startupRepairFn = func(context.Context) {
		select {
		case <-server.Ready():
			repairObservedReady.Store(true)
		default:
		}
		close(repairEntered)
	}
	ciPoller.listOpenPRsFn = func(ctx context.Context, _ string) ([]ghPR, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	server.SetCIPoller(ciPoller)
	ciPoller.SetReadySignal(server.Ready())
	require.NoError(t, ciPoller.Start())

	// Neither CI startup repair nor sync backfill may run before Server.Start publishes readiness.
	repairRanEarly := false
	select {
	case <-repairEntered:
		repairRanEarly = true
	default:
	}
	assert.False(repairRanEarly, "CI startup repair ran before server readiness")
	var earlyMachineID any
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT source_machine_id FROM review_jobs WHERE id = ?`, job.ID).Scan(&earlyMachineID))
	assert.Nil(earlyMachineID, "sync backfill ran before server readiness")

	errCh := make(chan error, 1)
	go func() { errCh <- server.Start(t.Context()) }()

	ready := false
	var startErr error
	select {
	case <-server.Ready():
		ready = true
	case startErr = <-errCh:
	case <-time.After(5 * time.Second):
	}
	require.NoError(t, startErr)
	require.True(t, ready, "server did not reach ready state")

	waitChan := func(ch <-chan struct{}, label string) {
		t.Helper()
		ok := false
		select {
		case <-ch:
			ok = true
		case <-time.After(5 * time.Second):
		}
		require.True(t, ok, "%s did not happen after readiness", label)
	}
	waitChan(maintHoldingWrite, "deferred maintenance write tx")
	waitChan(repairEntered, "CI startup repair")
	assert.True(repairObservedReady.Load(), "CI startup repair must wait for Server.Ready()")

	close(releaseMaintWrite)
	// Wall-clock wait: sync worker backfills SQLite in a background goroutine after readiness.
	require.Eventually(t, func() bool {
		var backfilled any
		err := db.QueryRowContext(t.Context(), `SELECT source_machine_id FROM review_jobs WHERE id = ?`, job.ID).Scan(&backfilled)
		return err == nil && backfilled != nil
	}, 5*time.Second, time.Millisecond)

	stopTestServer(t, server, errCh)
}

func TestServerStopOnServeErrorCancelsCIPollerBeforeWaitingStartupTasks(t *testing.T) {
	testenv.SetDataDir(t)

	h := newCIPollerHarness(t, "https://github.com/acme/api.git")
	h.Cfg.CI.Repos = []string{"acme/api"}
	h.Poller.repoResolver.canonicalRepoFn = nil

	// Simulate a stalled CI fetch holding a git metadata lock until its context
	// is canceled, while stale worktree cleanup waits on that lock ignoring ctx.
	lockHeld := make(chan struct{})
	lockReleased := make(chan struct{})
	h.Poller.startupRepairFn = func(context.Context) {}
	h.Poller.listOpenPRsFn = func(ctx context.Context, _ string) ([]ghPR, error) {
		close(lockHeld)
		<-ctx.Done()
		close(lockReleased)
		return nil, ctx.Err()
	}

	cleanupWaiting := make(chan struct{})
	origRemove := removeStaleCIWorktreeFn
	removeStaleCIWorktreeFn = func(_ context.Context, _ string) error {
		close(cleanupWaiting)
		<-lockReleased
		return nil
	}
	t.Cleanup(func() { removeStaleCIWorktreeFn = origRemove })

	server := newServerWithLogs(h.DB, h.Cfg, "", newTestErrorLog(), newTestActivityLog())
	server.startupMaintenanceFn = func(context.Context) error { return nil }
	server.SetCIPoller(h.Poller)
	require.NoError(t, h.Poller.Start())
	server.workerPool.Start()
	server.startBackgroundStartupTasks(t.Context(), h.Cfg, []staleCIWorktreeCandidate{{path: "/tmp/stale-ci-worktree"}})

	waitChan := func(ch <-chan struct{}, label string) {
		t.Helper()
		ok := false
		select {
		case <-ch:
			ok = true
		case <-time.After(5 * time.Second):
		}
		require.True(t, ok, "%s did not start", label)
	}
	waitChan(lockHeld, "CI poll holding metadata lock")
	waitChan(cleanupWaiting, "stale worktree cleanup waiting on metadata lock")

	// stopOnServeError must cancel CI polling before waiting on background
	// startup tasks, otherwise cleanupWaiting deadlocks forever on lockReleased.
	done := make(chan struct{})
	go func() {
		defer close(done)
		server.stopOnServeError()
	}()
	waitChan(done, "stopOnServeError completion")
	require.NoError(t, server.Close())
}

func TestShutdownCancelsStartupMaintenanceBeforeDrainWrite(t *testing.T) {
	testenv.SetDataDir(t)

	dbPath := filepath.Join(t.TempDir(), "reviews.db")
	db, err := storage.OpenWithOptions(dbPath, storage.OpenOptions{DeferMaintenance: true})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })

	cfg := config.DefaultConfig()
	cfg.ServerAddr = "127.0.0.1:0"
	cfg.Web.Enabled = false
	cfg.Cost.Endpoint = "https://usage.example.test/{session_id}"
	server := NewServer(db, cfg, "")

	// Hold the SQLite write gate in deferred startup maintenance until ctx is canceled.
	maintHoldingWrite := make(chan struct{})
	server.startupMaintenanceFn = func(ctx context.Context) error {
		tx, txErr := db.BeginTx(ctx, nil)
		if txErr != nil {
			return txErr
		}
		defer func() { _ = tx.Rollback() }()
		close(maintHoldingWrite)
		<-ctx.Done()
		return ctx.Err()
	}

	errCh := make(chan error, 1)
	go func() { errCh <- server.Start(t.Context()) }()

	ready := false
	select {
	case <-server.Ready():
		ready = true
	case startErr := <-errCh:
		require.NoError(t, startErr)
	case <-time.After(5 * time.Second):
	}
	require.True(t, ready, "server did not reach ready state")

	holding := false
	select {
	case <-maintHoldingWrite:
		holding = true
	case <-time.After(5 * time.Second):
	}
	require.True(t, holding, "startup maintenance did not acquire write lock")

	// /api/shutdown must cancel background startup maintenance before writing
	// shutdown_draining so it succeeds promptly rather than timing out on SQLite.
	out, err := server.humaShutdown(t.Context(), &struct{}{})
	require.NoError(t, err)
	assert.Equal(t, "shutting down", out.Body.Status)

	stopTestServer(t, server, errCh)
}

func TestHealthSearchOpenFailureDegradesHealthyWithoutBlockingReady(t *testing.T) {
	assert := assert.New(t)
	testenv.SetDataDir(t)

	dbPath := filepath.Join(t.TempDir(), "reviews.db")
	db, err := storage.Open(dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })

	var attempts atomic.Int32
	failedOnce := make(chan struct{})
	allowOpen := make(chan struct{})
	reconciler := searchindex.NewReconciler(db, nil, nil, searchindex.ReconcilerConfig{
		OpenIndex: func(ctx context.Context) (*searchindex.Index, error) {
			if attempts.Add(1) == 1 {
				close(failedOnce)
				return nil, errors.New("permission denied opening search sidecar")
			}
			select {
			case <-allowOpen:
				return searchindex.Open(ctx, searchindex.PathFor(dbPath))
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		},
		MinBackoff:    time.Millisecond,
		MaxBackoff:    time.Millisecond,
		SweepInterval: time.Hour,
	})
	service := searchindex.NewService(db, nil, nil, reconciler)
	t.Cleanup(func() { require.NoError(t, reconciler.CloseIndex(nil)) })

	cfg := config.DefaultConfig()
	cfg.DefaultAgent = "test"
	cfg.Cost.Endpoint = "https://usage.example.test/{session_id}"
	server := newServerWithLogs(db, cfg, "", newTestErrorLog(), newTestActivityLog())
	server.search = service
	server.searchReconciler = reconciler
	server.startSearch(t.Context())
	t.Cleanup(func() { require.NoError(t, server.Close()) })

	// Wait for the initial open failure to be observed in health.
	failed := false
	select {
	case <-failedOnce:
		failed = true
	case <-time.After(5 * time.Second):
	}
	require.True(t, failed, "reconciler did not attempt sidecar open")

	// Wall-clock wait: reconciler records open failure in background goroutine.
	require.Eventually(t, func() bool {
		return reconciler.Health().IndexOpenFailed
	}, 5*time.Second, time.Millisecond)

	health := decodeHealthStatus(t, executeHealthCheck(t.Context(), server, http.MethodGet))
	assert.True(health.Ready, "search open failure must not block daemon readiness")
	assert.False(health.Healthy, "search open failure must degrade overall daemon health")
	assert.Contains(health.Components, storage.ComponentHealth{
		Name:    "search",
		Healthy: false,
		Message: searchindex.ReasonIndexUnavailable,
	})

	// Once sidecar opening succeeds on retry, overall health recovers even with
	// optional semantic search unconfigured.
	close(allowOpen)
	// Wall-clock wait: reconciler opens real SQLite sidecar on disk.
	require.Eventually(t, func() bool {
		return !reconciler.Health().IndexPending
	}, 5*time.Second, time.Millisecond)

	health = decodeHealthStatus(t, executeHealthCheck(t.Context(), server, http.MethodGet))
	assert.True(health.Ready)
	assert.True(health.Healthy)
	assert.False(hasComponent(health.Components, "search"))
}

func TestShutdownCancelsCIStartupRepairBeforeDrainWrite(t *testing.T) {
	testenv.SetDataDir(t)

	dbPath := filepath.Join(t.TempDir(), "reviews.db")
	db, err := storage.Open(dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })

	cfg := config.DefaultConfig()
	cfg.ServerAddr = "127.0.0.1:0"
	cfg.Web.Enabled = false
	cfg.Cost.Endpoint = "https://usage.example.test/{session_id}"
	cfg.CI.Enabled = true
	cfg.CI.Repos = []string{"org/repo"}
	server := NewServer(db, cfg, "")

	// Hold the SQLite write gate inside CI poller startup repair until ctx is canceled.
	repairHoldingWrite := make(chan struct{})
	repairExited := make(chan struct{})
	var pollCalled atomic.Bool
	ciPoller := NewCIPoller(db, server.ConfigWatcher(), server.Broadcaster())
	ciPoller.startupRepairFn = func(ctx context.Context) {
		defer close(repairExited)
		tx, txErr := db.BeginTx(ctx, nil)
		if txErr != nil {
			return
		}
		defer func() { _ = tx.Rollback() }()
		close(repairHoldingWrite)
		<-ctx.Done()
	}
	ciPoller.listOpenPRsFn = func(ctx context.Context, _ string) ([]ghPR, error) {
		pollCalled.Store(true)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	server.SetCIPoller(ciPoller)
	ciPoller.SetReadySignal(server.Ready())
	require.NoError(t, ciPoller.Start())

	errCh := make(chan error, 1)
	go func() { errCh <- server.Start(t.Context()) }()

	ready := false
	select {
	case <-server.Ready():
		ready = true
	case startErr := <-errCh:
		require.NoError(t, startErr)
	case <-time.After(5 * time.Second):
	}
	require.True(t, ready, "server did not reach ready state")

	holding := false
	select {
	case <-repairHoldingWrite:
		holding = true
	case <-time.After(5 * time.Second):
	}
	require.True(t, holding, "CI startup repair did not acquire SQLite write lock")

	// /api/shutdown must cancel CI startup repair before writing shutdown_draining
	// so shutdown succeeds promptly while leaving the completion listener active
	// until Stop drains workers.
	out, err := server.humaShutdown(t.Context(), &struct{}{})
	require.NoError(t, err)
	assert.Equal(t, "shutting down", out.Body.Status)

	// Confirm startup repair exited without starting polling while the
	// completion listener stays alive for draining workers until Stop runs.
	repaired := false
	select {
	case <-repairExited:
		repaired = true
	case <-time.After(5 * time.Second):
	}
	assert.True(t, repaired, "CI startup repair must exit promptly when canceled for shutdown")
	assert.False(t, pollCalled.Load(), "CI poller must not begin polling after startup repair is canceled for shutdown")
	eventListenerStopped := false
	select {
	case <-server.ciPoller.eventDoneCh:
		eventListenerStopped = true
	default:
	}
	assert.False(t, eventListenerStopped, "CI completion listener must remain active during shutdown drain")

	stopTestServer(t, server, errCh)
}

func TestFailedInterruptShutdownResumesUnfinishedStartupWork(t *testing.T) {
	testenv.SetDataDir(t)
	ctx := t.Context()

	dbPath := filepath.Join(t.TempDir(), "reviews.db")
	db, err := storage.OpenWithOptions(dbPath, storage.OpenOptions{DeferMaintenance: true})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })

	repo, err := db.GetOrCreateRepo(t.TempDir(), "https://example.com/team/resume-startup.git")
	require.NoError(t, err)
	job, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: repo.ID, GitRef: "resume-head", Agent: "test"})
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `UPDATE review_jobs SET source_machine_id = NULL WHERE id = ?`, job.ID)
	require.NoError(t, err)

	cfg := config.DefaultConfig()
	cfg.ServerAddr = "127.0.0.1:0"
	cfg.Web.Enabled = false
	cfg.Cost.Endpoint = "https://usage.example.test/{session_id}"
	cfg.CI.Enabled = true
	cfg.CI.Repos = []string{"org/repo"}
	server := NewServer(db, cfg, "")

	var maintAttempts atomic.Int32
	maintFirstEntered := make(chan struct{})
	maintResumedCompleted := make(chan struct{})
	server.startupMaintenanceFn = func(mctx context.Context) error {
		if maintAttempts.Add(1) == 1 {
			close(maintFirstEntered)
			<-mctx.Done()
			return mctx.Err()
		}
		close(maintResumedCompleted)
		return nil
	}

	var repairAttempts atomic.Int32
	repairFirstEntered := make(chan struct{})
	pollEntered := make(chan struct{})
	ciPoller := NewCIPoller(db, server.ConfigWatcher(), server.Broadcaster())
	ciPoller.startupRepairFn = func(rctx context.Context) {
		if repairAttempts.Add(1) == 1 {
			tx, txErr := db.BeginTx(rctx, nil)
			if txErr != nil {
				return
			}
			defer func() { _ = tx.Rollback() }()
			close(repairFirstEntered)
			<-rctx.Done()
			return
		}
	}
	var pollOnce atomic.Bool
	ciPoller.listOpenPRsFn = func(pctx context.Context, _ string) ([]ghPR, error) {
		if pollOnce.CompareAndSwap(false, true) {
			close(pollEntered)
		}
		<-pctx.Done()
		return nil, pctx.Err()
	}
	server.SetCIPoller(ciPoller)
	ciPoller.SetReadySignal(server.Ready())
	require.NoError(t, ciPoller.Start())

	syncWorker := storage.NewSyncWorker(db, config.SyncConfig{
		Enabled:        true,
		Interval:       "1h",
		ConnectTimeout: "1s",
	})
	server.SetSyncWorker(syncWorker)
	syncWorker.SetReadySignal(server.Ready())

	errCh := make(chan error, 1)
	go func() { errCh <- server.Start(ctx) }()

	waitChan := func(ch <-chan struct{}, label string) {
		t.Helper()
		ok := false
		select {
		case <-ch:
			ok = true
		case <-time.After(5 * time.Second):
		}
		require.True(t, ok, "%s did not happen", label)
	}
	waitChan(server.Ready(), "server readiness")
	waitChan(maintFirstEntered, "initial startup maintenance")
	waitChan(repairFirstEntered, "initial CI startup repair")

	// Start syncWorker only after ciPoller holds the SQLite write gate so the
	// first sync backfill parks on the write gate, gets canceled while
	// source_machine_id is still NULL, and must be recovered by ResumeStartupBackfills.
	require.NoError(t, syncWorker.Start())
	// Wall-clock wait: sync worker enters ensureStartupBackfills and parks behind ciPoller's SQLite tx.
	require.Eventually(t, syncWorker.HasActiveStartupBackfills, 5*time.Second, time.Millisecond)
	var beforeMachineID any
	require.NoError(t, db.QueryRowContext(ctx, `SELECT source_machine_id FROM review_jobs WHERE id = ?`, job.ID).Scan(&beforeMachineID))
	require.Nil(t, beforeMachineID, "source_machine_id must still be NULL before failed shutdown cancels sync backfill")

	canceledCtx, cancelReq := context.WithCancel(ctx)
	cancelReq()
	err = server.InterruptShutdown(canceledCtx)
	require.ErrorIs(t, err, context.Canceled)

	waitChan(maintResumedCompleted, "resumed startup maintenance")
	waitChan(pollEntered, "resumed CI polling after repair")

	// Wall-clock wait: resumed sync worker backfills source_machine_id in background.
	require.Eventually(t, func() bool {
		var machineID any
		qErr := db.QueryRowContext(ctx, `SELECT source_machine_id FROM review_jobs WHERE id = ?`, job.ID).Scan(&machineID)
		return qErr == nil && machineID != nil
	}, 5*time.Second, time.Millisecond)

	stopTestServer(t, server, errCh)
}

func TestHumaExportReviewsReturns503WhileArchivedRestorationPending(t *testing.T) {
	testenv.SetDataDir(t)
	ctx := t.Context()

	dbPath := filepath.Join(t.TempDir(), "reviews.db")
	setupDB, err := storage.Open(dbPath)
	require.NoError(t, err)
	repo, err := setupDB.GetOrCreateRepo(t.TempDir())
	require.NoError(t, err)
	job, err := setupDB.EnqueueJob(storage.EnqueueOpts{RepoID: repo.ID, GitRef: "export-503", Agent: "test"})
	require.NoError(t, err)
	_, err = setupDB.ExecContext(ctx, `UPDATE review_jobs SET status = 'done' WHERE id = ?`, job.ID)
	require.NoError(t, err)
	_, err = setupDB.ExecContext(ctx, `
		INSERT INTO legacy_reviews (job_id, agent, output, created_at, closed, verdict_bool, structured_output, uuid, migration_error, resolved_at)
		VALUES (?, 'test', 'Archived prose.', datetime('now'), 0, 1, NULL, '00000000-0000-4000-8000-000000000503', 'unstructured', NULL)
	`, job.ID)
	require.NoError(t, err)
	_, err = setupDB.ExecContext(ctx, `DELETE FROM sync_state WHERE key = ?`, storage.SyncStateHistoricalReviewsMigrated)
	require.NoError(t, err)
	require.NoError(t, setupDB.Close())

	deferred, err := storage.OpenWithOptions(dbPath, storage.OpenOptions{DeferMaintenance: true})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, deferred.Close()) })

	cfg := config.DefaultConfig()
	cfg.Web.Enabled = false
	server := newServerWithLogs(deferred, cfg, "", newTestErrorLog(), newTestActivityLog())
	t.Cleanup(func() { require.NoError(t, server.Close()) })

	_, err = server.humaExportReviews(ctx, &ExportReviewsInput{})
	require.Error(t, err)
	var statusErr interface{ GetStatus() int }
	require.ErrorAs(t, err, &statusErr)
	assert.Equal(t, http.StatusServiceUnavailable, statusErr.GetStatus())
}
