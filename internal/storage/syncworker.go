package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"uuid"

	"github.com/cenkalti/backoff/v7"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"golang.org/x/sync/semaphore"

	"go.kenn.io/roborev/internal/config"
)

const healthInterval = 10 * time.Second

func syncConnectMessage(err error) string {
	if schemaErr, ok := errors.AsType[*pgSchemaTooNewError](err); ok {
		return schemaErr.Error()
	}
	// pgx returns this as untyped text when sslmode requires TLS.
	if strings.Contains(err.Error(), "server refused TLS connection") {
		return "PostgreSQL server does not support TLS; enable it or relax sslmode"
	}
	switch syncFailureReason(err) {
	case "auth":
		return "PostgreSQL authentication or permission denied"
	case "network":
		return "PostgreSQL is unreachable"
	case "timeout":
		return "PostgreSQL connection timed out"
	default:
		return "sync connection failed; see daemon log"
	}
}

// SyncWorker handles background synchronization between SQLite and PostgreSQL
type SyncWorker struct {
	db                        *DB
	cfg                       config.SyncConfig
	pgPool                    *PgPool
	connectMessage            string
	pgReachable               bool
	healthCheckedAt           time.Time
	healthPinging             bool
	healthCtx                 context.Context //nolint:containedctx // owns probes for the current pool's lifetime
	healthCancel              context.CancelFunc
	stopCh                    chan struct{}
	doneCh                    chan struct{}
	readyCh                   <-chan struct{}
	mu                        sync.Mutex          // protects running, pgPool, health state, and callbacks
	syncMu                    *semaphore.Weighted // queues sync operations in arrival order
	connectMu                 sync.Mutex          // serializes connect operations
	backfillSem               *semaphore.Weighted // serializes background startup backfills with ctx cancellation
	backfillStop              context.Context     //nolint:containedctx // startup backfill lifetime until shutdown drain; protected by mu and replaced by Start and ResumeStartupBackfills
	backfillStopCancel        context.CancelFunc  // protected by mu; cancels backfillStop on shutdown drain
	activeBackfills           atomic.Int32        // in-flight startup backfills
	workerCtx                 context.Context     //nolint:containedctx // SyncWorker run lifetime; protected by mu and canceled on Stop
	backfillResumeWG          sync.WaitGroup      // tracks resumed startup backfills; joined in run() before closing doneCh
	sourceMachineIDBackfilled atomic.Bool
	repoIdentitiesBackfilled  atomic.Bool
	running                   bool
	skipInitialSync           bool  // when true, skip the immediate doSync on connect
	working                   bool  // protected by syncMu; requires a completed push and pull
	passError                 error // protected by syncMu; remote errors swallowed during push
	onSyncFailed              func(string)
	afterPullWrite            func()
	afterPull                 func()
	pullWrote                 bool // protected by syncMu
	afterReviewPush           func([]string)
}

// SetOnSyncFailed registers a callback for the first failure of each outage.
func (w *SyncWorker) SetOnSyncFailed(fn func(string)) {
	w.mu.Lock()
	w.onSyncFailed = fn
	w.mu.Unlock()
}

// SetReadySignal delays background startup backfills and connections until ch
// closes, preventing background SQLite writes from contending with synchronous
// daemon startup writes before readiness.
func (w *SyncWorker) SetReadySignal(ch <-chan struct{}) {
	w.mu.Lock()
	w.readyCh = ch
	w.mu.Unlock()
}

// CancelStartupBackfills interrupts any in-flight background startup backfill
// so shutdown drain writes do not wait behind a long SQLite update, while
// leaving the sync worker and its PostgreSQL pool open for FinalPush.
func (w *SyncWorker) CancelStartupBackfills() {
	w.mu.Lock()
	cancel := w.backfillStopCancel
	w.mu.Unlock()
	cancel()
}

// HasActiveStartupBackfills reports whether a background startup backfill is
// currently in flight.
func (w *SyncWorker) HasActiveStartupBackfills() bool {
	return w.activeBackfills.Load() > 0
}

// ResumeStartupBackfills re-enables unfinished startup backfills when shutdown
// preparation fails and the daemon continues serving.
func (w *SyncWorker) ResumeStartupBackfills() {
	w.mu.Lock()
	w.resetBackfillStopLocked()
	running := w.running
	ctx := w.workerCtx
	if running && ctx != nil && (!w.sourceMachineIDBackfilled.Load() || !w.repoIdentitiesBackfilled.Load()) {
		w.backfillResumeWG.Go(func() {
			w.ensureStartupBackfills(ctx)
		})
	}
	w.mu.Unlock()
}

// resetBackfillStopLocked replaces a canceled backfill stop context so new
// startup backfills can run again. The caller holds mu.
func (w *SyncWorker) resetBackfillStopLocked() {
	if w.backfillStop.Err() != nil {
		w.backfillStop, w.backfillStopCancel = context.WithCancel(context.Background())
	}
}

// withBackfillCancel derives a startup backfill context that
// CancelStartupBackfills also cancels, and counts it as in flight until the
// returned cleanup runs. After CancelStartupBackfills it returns a canceled
// context until Start or ResumeStartupBackfills.
func (w *SyncWorker) withBackfillCancel(ctx context.Context) (context.Context, func()) {
	w.mu.Lock()
	stop := w.backfillStop
	w.mu.Unlock()
	bfCtx, cancel := context.WithCancel(ctx)
	if stop.Err() != nil {
		cancel()
		return bfCtx, func() {}
	}
	stopAfter := context.AfterFunc(stop, cancel)
	w.activeBackfills.Add(1)
	return bfCtx, func() {
		stopAfter()
		cancel()
		w.activeBackfills.Add(-1)
	}
}

// observeFailure records a pass that stopped before completing push and pull.
// A source failure already saved in the pass still reports when the pass
// stops for another reason.
func (w *SyncWorker) observeFailure(err error) {
	if !reportableSyncError(err) {
		err = w.passError
	}
	if !reportableSyncError(err) || !w.working {
		return
	}
	w.working = false
	w.mu.Lock()
	fn := w.onSyncFailed
	w.mu.Unlock()
	if fn != nil {
		fn(syncFailureReason(err))
	}
}

// observePass records a completed push and pull. Rejected rows still show
// that PostgreSQL answered, so only swallowed source failures count.
func (w *SyncWorker) observePass() {
	if reportableSyncError(w.passError) {
		w.observeFailure(w.passError)
		return
	}
	w.working = true
}

func reportableSyncError(err error) bool {
	_, remote := errors.AsType[*syncSourceError](err)
	return remote && !syncDataError(err) && !errors.Is(err, errReviewAttemptPending)
}

// syncSourceError distinguishes PostgreSQL operations from local SQLite work.
type syncSourceError struct{ err error }

func (e *syncSourceError) Error() string { return e.err.Error() }
func (e *syncSourceError) Unwrap() error { return e.err }

func syncDataError(err error) bool {
	if errors.Is(err, errSyncRowRejected) {
		return true
	}
	pgErr, ok := errors.AsType[*pgconn.PgError](err)
	return ok && (strings.HasPrefix(pgErr.Code, "22") || strings.HasPrefix(pgErr.Code, "23"))
}

func syncFailureReason(err error) string {
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok {
		switch {
		case strings.HasPrefix(pgErr.Code, "28") || pgErr.Code == "42501":
			return "auth"
		case strings.HasPrefix(pgErr.Code, "08") || strings.HasPrefix(pgErr.Code, "57P") || pgErr.Code == "53300":
			return "network"
		}
	}
	var netErr net.Error
	if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout()) {
		return "timeout"
	}
	if netErr != nil || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, net.ErrClosed) || errors.Is(err, pgconn.ErrConnClosed) {
		return "network"
	}
	return "other"
}

// SetAfterPullWrite registers a callback for successfully committed local
// canonical writes made by the pull path. The callback may be replaced or
// cleared while the worker is running.
func (w *SyncWorker) SetAfterPullWrite(fn func()) {
	w.mu.Lock()
	w.afterPullWrite = fn
	w.mu.Unlock()
}

func (w *SyncWorker) notifyAfterPullWrite() {
	w.pullWrote = true
	w.mu.Lock()
	fn := w.afterPullWrite
	w.mu.Unlock()
	if fn != nil {
		fn()
	}
}

// SetAfterPull registers one callback after a pull that changed local rows.
// The callback runs after the sync operation releases its lock, including
// when a later row failed to import.
func (w *SyncWorker) SetAfterPull(fn func()) {
	w.mu.Lock()
	w.afterPull = fn
	w.mu.Unlock()
}

func (w *SyncWorker) finishSync() {
	wrote := w.pullWrote
	w.syncMu.Release(1)
	w.mu.Lock()
	fn := w.afterPull
	w.mu.Unlock()
	if wrote && fn != nil {
		fn()
	}
}

// SetAfterReviewPush registers a callback that receives the UUIDs of reviews
// this worker has just pushed to PostgreSQL.
func (w *SyncWorker) SetAfterReviewPush(fn func(reviewUUIDs []string)) {
	w.mu.Lock()
	w.afterReviewPush = fn
	w.mu.Unlock()
}

func (w *SyncWorker) notifyAfterReviewPush(reviewUUIDs []string) {
	w.mu.Lock()
	fn := w.afterReviewPush
	w.mu.Unlock()
	if fn != nil && len(reviewUUIDs) > 0 {
		fn(reviewUUIDs)
	}
}

// errSyncDisconnected reports that the worker has no PostgreSQL connection.
var errSyncDisconnected = errors.New("sync database not connected")

func (w *SyncWorker) currentPool() (*PgPool, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.pgPool == nil {
		return nil, errSyncDisconnected
	}
	return w.pgPool, nil
}

// LookupSearchVectors reads shared review-search vectors from the sync database.
func (w *SyncWorker) LookupSearchVectors(
	ctx context.Context, space string, keys []SearchVectorKey,
) (map[SearchVectorKey][]SearchVectorChunk, error) {
	pool, err := w.currentPool()
	if err != nil {
		return nil, err
	}
	return pool.LookupSearchVectors(ctx, space, keys)
}

// PublishSearchVectors shares one review's search vectors through the sync database.
func (w *SyncWorker) PublishSearchVectors(
	ctx context.Context, space string, key SearchVectorKey, chunks []SearchVectorChunk,
) (bool, error) {
	pool, err := w.currentPool()
	if err == nil {
		var published bool
		published, err = pool.PublishSearchVectors(ctx, space, key, chunks)
		if err == nil {
			return published, nil
		}
	}

	// The retry must survive cancellation of the publication attempt.
	_, queueErr := w.db.ExecContext(context.WithoutCancel(ctx),
		`INSERT INTO search_changes(job_id) SELECT job_id FROM reviews WHERE uuid = ?`,
		key.ReviewUUID,
	)
	return false, errors.Join(err, queueErr)
}

// NewSyncWorker creates a new sync worker
func NewSyncWorker(db *DB, cfg config.SyncConfig) *SyncWorker {
	// Startup backfills have no caller context; Stop and shutdown drain end
	// them through workerCtx and CancelStartupBackfills.
	backfillStop, backfillStopCancel := context.WithCancel(context.Background())
	return &SyncWorker{
		db:                 db,
		cfg:                cfg,
		stopCh:             make(chan struct{}),
		doneCh:             make(chan struct{}),
		syncMu:             semaphore.NewWeighted(1),
		backfillSem:        semaphore.NewWeighted(1),
		backfillStop:       backfillStop,
		backfillStopCancel: backfillStopCancel,
	}
}

// SetSkipInitialSync disables the immediate doSync that normally
// runs right after connecting. Must be called before Start().
func (w *SyncWorker) SetSkipInitialSync(skip bool) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.running {
		return fmt.Errorf("cannot set skipInitialSync after Start()")
	}
	w.skipInitialSync = skip
	return nil
}

// Start begins the sync worker in a background goroutine.
// The worker can be stopped with Stop() and restarted with Start().
func (w *SyncWorker) Start() error {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.running {
		return fmt.Errorf("sync worker already running")
	}

	if !w.cfg.Enabled {
		return fmt.Errorf("sync is not enabled in config")
	}

	// Parse sync interval
	interval, err := time.ParseDuration(w.cfg.Interval)
	if err != nil || interval <= 0 {
		interval = time.Hour // Default
	}

	// Parse connect timeout
	connectTimeout, err := time.ParseDuration(w.cfg.ConnectTimeout)
	if err != nil || connectTimeout <= 0 {
		connectTimeout = 5 * time.Second // Default
	}

	// Reinitialize channels for Start→Stop→Start cycles
	stopCh := make(chan struct{})
	doneCh := make(chan struct{})
	w.stopCh = stopCh
	w.doneCh = doneCh

	w.running = true
	w.resetBackfillStopLocked()
	// Snapshot skipInitialSync under lock so the goroutine reads
	// an immutable copy — no race with a hypothetical late setter.
	skipSync := w.skipInitialSync
	// Pass channels as parameters to avoid data races if Start() is called
	// again while the goroutine is still running (which shouldn't happen,
	// but this makes it safe regardless)
	go w.run(stopCh, doneCh, interval, connectTimeout, skipSync)
	return nil
}

func (w *SyncWorker) lockSync() {
	// Acquire cannot fail with a background context.
	_ = w.syncMu.Acquire(context.Background(), 1)
}

// Stop gracefully stops the sync worker
func (w *SyncWorker) Stop() {
	w.mu.Lock()
	if !w.running {
		w.mu.Unlock()
		return
	}
	// Capture channels and set running=false while holding lock.
	// This prevents races with concurrent Start() which could reinitialize
	// the channels after we unlock but before we close them.
	stopCh := w.stopCh
	doneCh := w.doneCh
	w.running = false
	w.mu.Unlock()

	close(stopCh)
	<-doneCh

	// Acquire syncMu to wait for any in-flight SyncNow or FinalPush to complete
	// before closing the pool
	w.lockSync()
	defer w.syncMu.Release(1)

	w.mu.Lock()
	pool := w.closePool()
	w.mu.Unlock()
	if pool != nil {
		pool.Close()
	}
}

// SyncStats contains statistics from a sync operation
type SyncStats struct {
	PushedJobs      int
	PushedReviews   int
	PushedResponses int
	PulledJobs      int
	PulledReviews   int
	PulledResponses int
}

// FinalPush performs a push-only sync for graceful shutdown.
// This ensures all local changes are pushed before the daemon exits.
// Loops until all pending items are synced (not just one batch).
// Does not pull changes since we're shutting down.
func (w *SyncWorker) FinalPush() error {
	w.mu.Lock()
	pool := w.pgPool
	w.mu.Unlock()

	if pool == nil {
		return nil // Not connected, nothing to push
	}

	w.lockSync()
	defer w.syncMu.Release(1)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	// Loop until all pending items are pushed
	var totalJobs, totalReviews, totalResponses int
	cur := pushCursor{}
	for {
		stats, err := w.pushChangesWithStats(ctx, pool, &cur)
		if err != nil {
			return fmt.Errorf("final push: %w", err)
		}

		totalJobs += stats.Jobs
		totalReviews += stats.Reviews
		totalResponses += stats.Responses

		// If no items were pushed this round, we're done
		if stats.Jobs == 0 && stats.Reviews == 0 && stats.Responses == 0 {
			break
		}
	}

	if totalJobs > 0 || totalReviews > 0 || totalResponses > 0 {
		log.Printf("Sync: final push completed (%d jobs, %d reviews, %d responses)",
			totalJobs, totalReviews, totalResponses)
	}

	return nil
}

// SyncProgress reports progress during a sync operation
type SyncProgress struct {
	Phase      string // "push" or "pull"
	BatchNum   int
	BatchJobs  int
	BatchRevs  int
	BatchResps int
	TotalJobs  int
	TotalRevs  int
	TotalResps int
}

// SyncNow triggers an immediate sync cycle and returns statistics.
// Returns an error if the worker is not running or not connected.
// Loops until all pending items are pushed (not just one batch).
func (w *SyncWorker) SyncNow() (*SyncStats, error) {
	return w.SyncNowWithProgress(nil)
}

// SyncNowWithProgress is like SyncNow but calls progressFn after each batch.
// If not connected, attempts to connect first.
func (w *SyncWorker) SyncNowWithProgress(progressFn func(SyncProgress) bool) (*SyncStats, error) {
	w.mu.Lock()
	if !w.running {
		w.mu.Unlock()
		return nil, fmt.Errorf("sync worker not running")
	}
	pool := w.pgPool
	w.mu.Unlock()

	// If not connected, attempt to connect now
	if pool == nil {
		connectTimeout := 30 * time.Second
		if _, err := w.connect(connectTimeout); err != nil {
			// Log full error server-side, return generic error to caller
			// (connection errors may contain credentials or host details)
			log.Printf("Sync: connection failed: %v", err)
			return nil, fmt.Errorf("failed to connect to PostgreSQL")
		}
		// Re-check running state and get pool under lock
		// (Stop may have been called during connect)
		w.mu.Lock()
		if !w.running {
			// Worker was stopped during connect - close pool and abort
			pool = w.closePool()
			w.mu.Unlock()
			if pool != nil {
				pool.Close()
			}
			return nil, fmt.Errorf("sync worker stopped during connect")
		}
		pool = w.pgPool
		w.mu.Unlock()
		if pool == nil {
			return nil, fmt.Errorf("connection succeeded but pool is nil")
		}
		log.Printf("Sync: connected to PostgreSQL (triggered by sync now)")
	}

	w.lockSync()
	w.pullWrote = false
	defer w.finishSync()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	w.passError = nil
	stats := &SyncStats{}

	// Backfill missing source_machine_id before pushing. Repo identities need
	// git remote lookups that can stall, so only the periodic loop retries them.
	w.ensureSourceMachineIDBackfill(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	// Push local changes (limited batches to ensure pull still runs)
	// Cap at 20 batches (500 items at 25/batch) to prevent infinite push loops
	// if new jobs keep arriving during sync.
	const maxPushBatches = 20
	batchNum := 0
	cur := pushCursor{}
	for batchNum < maxPushBatches {
		pushed, err := w.pushChangesWithStats(ctx, pool, &cur)
		if err != nil {
			w.observeFailure(err)
			return nil, fmt.Errorf("push: %w", err)
		}
		stats.PushedJobs += pushed.Jobs
		stats.PushedReviews += pushed.Reviews
		stats.PushedResponses += pushed.Responses

		// If nothing was pushed, we're done with push phase
		if pushed.Jobs == 0 && pushed.Reviews == 0 && pushed.Responses == 0 {
			break
		}

		batchNum++
		log.Printf("Sync: batch %d - pushed %d jobs, %d reviews, %d responses (total: %d/%d/%d)",
			batchNum, pushed.Jobs, pushed.Reviews, pushed.Responses,
			stats.PushedJobs, stats.PushedReviews, stats.PushedResponses)

		if progressFn != nil {
			if !progressFn(SyncProgress{
				Phase:      "push",
				BatchNum:   batchNum,
				BatchJobs:  pushed.Jobs,
				BatchRevs:  pushed.Reviews,
				BatchResps: pushed.Responses,
				TotalJobs:  stats.PushedJobs,
				TotalRevs:  stats.PushedReviews,
				TotalResps: stats.PushedResponses,
			}) {
				w.observeFailure(nil)
				return stats, nil
			}
		}
	}
	if batchNum == maxPushBatches {
		log.Printf("Sync: reached max push batches (%d), proceeding to pull", maxPushBatches)
	}

	// Pull remote changes
	pulled, err := w.pullChangesWithStats(ctx, pool)
	if err != nil {
		w.observeFailure(err)
		return nil, fmt.Errorf("pull: %w", err)
	}
	w.observePass()
	stats.PulledJobs = pulled.Jobs
	stats.PulledReviews = pulled.Reviews
	stats.PulledResponses = pulled.Responses

	if progressFn != nil && (pulled.Jobs > 0 || pulled.Reviews > 0 || pulled.Responses > 0) {
		if !progressFn(SyncProgress{
			Phase:      "pull",
			TotalJobs:  pulled.Jobs,
			TotalRevs:  pulled.Reviews,
			TotalResps: pulled.Responses,
		}) {
			return stats, nil
		}
	}

	if stats.PushedJobs > 0 || stats.PushedReviews > 0 || stats.PushedResponses > 0 ||
		stats.PulledJobs > 0 || stats.PulledReviews > 0 || stats.PulledResponses > 0 {
		log.Printf("Sync: complete - pushed %d/%d/%d, pulled %d/%d/%d",
			stats.PushedJobs, stats.PushedReviews, stats.PushedResponses,
			stats.PulledJobs, stats.PulledReviews, stats.PulledResponses)
	}

	return stats, nil
}

// pushPullStats tracks counts for push/pull operations
type pushPullStats struct {
	Jobs      int
	Reviews   int
	Responses int
}

// run is the main sync loop
func (w *SyncWorker) run(stopCh, doneCh chan struct{}, interval, connectTimeout time.Duration, skipInitialSync bool) {
	defer close(doneCh)

	ctx, cancel := context.WithCancel(context.Background())
	w.mu.Lock()
	w.workerCtx = ctx
	w.mu.Unlock()
	cancelDone := make(chan struct{})
	go func() {
		defer close(cancelDone)
		select {
		case <-stopCh:
			cancel()
		case <-ctx.Done():
		}
	}()
	defer func() {
		cancel()
		<-cancelDone
		w.mu.Lock()
		if w.workerCtx == ctx {
			w.workerCtx = nil
		}
		w.mu.Unlock()
		w.backfillResumeWG.Wait()
	}()

	w.mu.Lock()
	readyCh := w.readyCh
	w.mu.Unlock()
	if readyCh != nil {
		select {
		case <-readyCh:
		case <-ctx.Done():
			return
		}
	}

	w.ensureStartupBackfills(ctx)
	if ctx.Err() != nil {
		return
	}

	for {
		policy := backoff.NewExponentialBackOff()
		policy.InitialInterval = time.Second
		policy.MaxInterval = 5 * time.Minute
		policy.Multiplier = 2
		newConn, err := backoff.Retry(ctx, func() (bool, error) {
			select {
			case <-stopCh:
				return false, backoff.Permanent(context.Canceled)
			default:
			}
			return w.connect(connectTimeout)
		}, backoff.WithBackOff(policy), backoff.WithMaxTries(0), backoff.WithMaxElapsedTime(0),
			backoff.WithNotify(func(err error, delay time.Duration) {
				log.Printf("Sync: connection failed: %v (retry in %v)", err, delay)
			}))
		if err != nil {
			return
		}
		if newConn {
			log.Printf("Sync: connected to PostgreSQL")
		}

		// Run sync loop until disconnection or stop
		// Only do initial sync if we made the connection (not if SyncNow connected for us)
		// and skipInitialSync is not set
		w.syncLoop(ctx, stopCh, interval, newConn && !skipInitialSync)

		// If we get here, we disconnected - try to reconnect
		w.mu.Lock()
		pool := w.closePool()
		w.mu.Unlock()
		if pool != nil {
			pool.Close()
		}
	}
}

// ensureStartupBackfills runs local sync backfills inside the background
// worker so daemon startup never blocks on full-table updates or per-repo git
// remote subprocesses. Repos skipped on timeout remain eligible for retry on
// subsequent periodic sync cycles.
func (w *SyncWorker) ensureStartupBackfills(ctx context.Context) {
	if w.db == nil || ctx.Err() != nil {
		return
	}
	if w.sourceMachineIDBackfilled.Load() && w.repoIdentitiesBackfilled.Load() {
		return
	}
	bfCtx, cleanup := w.withBackfillCancel(ctx)
	defer cleanup()
	if err := w.backfillSem.Acquire(bfCtx, 1); err != nil {
		return
	}
	defer w.backfillSem.Release(1)
	w.runStartupBackfillsLocked(bfCtx)
}

func (w *SyncWorker) ensureSourceMachineIDBackfill(ctx context.Context) {
	if w.db == nil || w.sourceMachineIDBackfilled.Load() || ctx.Err() != nil {
		return
	}
	bfCtx, cleanup := w.withBackfillCancel(ctx)
	defer cleanup()
	w.backfillSourceMachineID(bfCtx)
}

// backfillSourceMachineID runs the source-machine backfill under a context
// that withBackfillCancel already derived.
func (w *SyncWorker) backfillSourceMachineID(bfCtx context.Context) {
	if w.sourceMachineIDBackfilled.Load() || bfCtx.Err() != nil {
		return
	}
	if err := w.db.BackfillSourceMachineIDContext(bfCtx); err != nil {
		if bfCtx.Err() == nil {
			log.Printf("Warning: failed to backfill source_machine_id: %v", err)
		}
		return
	}
	w.sourceMachineIDBackfilled.Store(true)
}

func (w *SyncWorker) runStartupBackfillsLocked(ctx context.Context) {
	w.backfillSourceMachineID(ctx)
	if ctx.Err() != nil || w.repoIdentitiesBackfilled.Load() {
		return
	}
	count, skipped, err := w.db.backfillRepoIdentitiesContext(ctx)
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("Warning: failed to backfill repo identities: %v", err)
		}
		return
	}
	if count > 0 {
		log.Printf("Backfilled %d repo identities from git remotes", count)
	}
	if skipped == 0 && ctx.Err() == nil {
		w.repoIdentitiesBackfilled.Store(true)
	}
}

// connect establishes the PostgreSQL connection.
// Serialized by connectMu to prevent concurrent connection attempts.
// Returns (true, nil) if a new connection was made, (false, nil) if already connected.
func (w *SyncWorker) connect(timeout time.Duration) (_ bool, connectErr error) {
	w.connectMu.Lock()
	defer w.connectMu.Unlock()
	defer func() {
		if connectErr != nil {
			w.mu.Lock()
			w.connectMessage = syncConnectMessage(connectErr)
			w.mu.Unlock()
		}
	}()

	// Check if already connected (another goroutine may have connected while we waited)
	w.mu.Lock()
	if w.pgPool != nil {
		w.mu.Unlock()
		return false, nil
	}
	w.mu.Unlock()

	url := w.cfg.PostgresURLExpanded()
	if url == "" {
		return false, fmt.Errorf("postgres_url not configured")
	}

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	cfg := DefaultPgPoolConfig()
	cfg.ConnectTimeout = timeout

	pool, err := NewPgPool(ctx, url, cfg)
	if err != nil {
		return false, err
	}

	// Ensure schema exists
	if err := pool.EnsureSchema(ctx); err != nil {
		pool.Close()
		return false, fmt.Errorf("ensure schema: %w", err)
	}

	// Check if this is a new/different Postgres database
	dbID, err := pool.GetDatabaseID(ctx)
	if err != nil {
		pool.Close()
		return false, fmt.Errorf("get database ID: %w", err)
	}
	dbIDText := dbID.String() //nolint:forbidigo // sync_state TEXT value boundary.

	lastTargetID, err := w.db.GetSyncState(SyncStateSyncTargetID)
	if err != nil {
		pool.Close()
		return false, fmt.Errorf("get sync target ID: %w", err)
	}

	if lastTargetID != "" && lastTargetID != dbIDText {
		// Different database - clear all synced_at and pull cursors for full re-sync
		oldID, newID := lastTargetID, dbIDText
		if len(oldID) > 8 {
			oldID = oldID[:8]
		}
		if len(newID) > 8 {
			newID = newID[:8]
		}
		log.Printf("Sync: detected new Postgres database (was %s, now %s), clearing sync state for full re-sync", oldID, newID)
		if err := w.db.ClearAllSyncedAt(); err != nil {
			pool.Close()
			return false, fmt.Errorf("clear synced_at: %w", err)
		}
		// Also clear pull cursors so we pull all data from the new database
		for _, key := range []string{
			SyncStateLastJobCursor,
			SyncStateLastExperimentAssignmentCursor,
			SyncStateLastReviewCursor,
			SyncStateLastResponseID,
		} {
			if err := w.db.SetSyncState(key, ""); err != nil {
				pool.Close()
				return false, fmt.Errorf("clear %s: %w", key, err)
			}
		}
	}

	// Update the sync target ID
	if err := w.db.SetSyncState(SyncStateSyncTargetID, dbIDText); err != nil {
		pool.Close()
		return false, fmt.Errorf("set sync target ID: %w", err)
	}

	// Register this machine
	machineID, err := w.db.GetMachineID()
	if err != nil {
		pool.Close()
		return false, fmt.Errorf("get machine ID: %w", err)
	}

	if err := pool.RegisterMachine(ctx, machineID, w.cfg.MachineName); err != nil {
		pool.Close()
		return false, fmt.Errorf("register machine: %w", err)
	}

	w.mu.Lock()
	w.pgPool = pool
	w.connectMessage = ""
	w.pgReachable = true
	w.healthCheckedAt = time.Now()
	// The pool outlives this connection attempt and owns its health probes.
	w.healthCtx, w.healthCancel = context.WithCancel(context.Background())
	w.mu.Unlock()

	return true, nil
}

// closePool requires w.mu to be held. Close the returned pool after unlocking.
func (w *SyncWorker) closePool() *PgPool {
	if w.healthCancel != nil {
		w.healthCancel()
		w.healthCancel = nil
	}
	pool := w.pgPool
	w.pgPool = nil
	return pool
}

func (w *SyncWorker) pingPool(ctx context.Context, pool *PgPool) error {
	pingCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	err := pool.Ping(pingCtx)
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.pgPool == pool {
		w.pgReachable = err == nil
		w.healthCheckedAt = time.Now()
	}
	return err
}

func (w *SyncWorker) checkHealth(ctx context.Context, pool *PgPool) {
	_ = w.pingPool(ctx, pool)
	w.mu.Lock()
	defer w.mu.Unlock()
	w.healthPinging = false
}

// syncLoop runs the periodic sync until stop or disconnection
// doInitialSync controls whether to sync immediately on entry (only when we made the connection)
func (w *SyncWorker) syncLoop(ctx context.Context, stopCh <-chan struct{}, interval time.Duration, doInitialSync bool) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	if pool, err := w.currentPool(); err == nil {
		maintCtx, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			_, _ = backoff.Retry(maintCtx, func() (struct{}, error) {
				passCtx, passCancel := context.WithTimeout(maintCtx, syncPassTimeout)
				defer passCancel()
				return struct{}{}, pool.legacyMaintenancePass(passCtx)
			}, backoff.WithBackOff(backoff.NewConstantBackOff(interval)), backoff.WithMaxElapsedTime(0),
				backoff.WithNotify(func(err error, _ time.Duration) {
					log.Printf("Sync: historical review maintenance paused: %v", err)
				}))
		}()
		defer func() {
			cancel()
			<-done
		}()
	}

	// Do initial sync immediately only if we made the connection
	// (if SyncNow connected, it will handle its own sync)
	if doInitialSync {
		cur := pushCursor{}
		if !initialSync(ctx, &cur, func() error {
			return w.syncPass(syncPassTimeout, &cur)
		}, func() error {
			return w.probeCurrentPool(ctx)
		}) {
			return
		}
	}

	for {
		select {
		case <-stopCh:
			return
		case <-ticker.C:
			w.ensureStartupBackfills(ctx)
			if ctx.Err() != nil {
				return
			}
			if err := w.doSync(); err != nil {
				log.Printf("Sync: error: %v", err)
				// Check if connection is still alive - grab pool under lock
				w.mu.Lock()
				pool := w.pgPool
				w.mu.Unlock()
				if pool != nil {
					// The sync loop owns this probe outside any request lifetime.
					if err := w.pingPool(context.Background(), pool); err != nil {
						return // Connection lost, exit to reconnect
					}
				}
			}
		}
	}
}

const syncPassTimeout = 5 * time.Minute

func (w *SyncWorker) probeCurrentPool(ctx context.Context) error {
	pool, err := w.currentPool()
	if err != nil {
		return err
	}
	return w.pingPool(ctx, pool)
}

var errSyncPassDeadline = errors.New("sync pass deadline exceeded")

// initialSync resumes timed-out passes using the rows acknowledged by earlier passes.
// Three deadline passes without cursor progress return to the periodic schedule.
func initialSync(ctx context.Context, cur *pushCursor, syncPass func() error, probe func() error) bool {
	stalled := 0
	connected, err := backoff.Retry(ctx, func() (bool, error) {
		if ctx.Err() != nil {
			return false, nil
		}
		prevJob, prevReview := cur.job, cur.reviewJob
		err := syncPass()
		if err == nil {
			return true, nil
		}
		log.Printf("Sync: error: %v", err)
		if !errors.Is(err, errSyncPassDeadline) {
			return true, nil
		}
		if ctx.Err() != nil || probe() != nil {
			return false, nil
		}
		if cur.job != prevJob || cur.reviewJob != prevReview {
			stalled = 0
		} else {
			stalled++
			if stalled == 3 {
				return true, nil
			}
		}
		return true, err
	}, backoff.WithBackOff(backoff.NewConstantBackOff(time.Second)), backoff.WithMaxElapsedTime(0))
	return err == nil && connected
}

// doSync performs a single sync cycle (push then pull)
// Loops until all pending items are pushed.
func (w *SyncWorker) doSync() error {
	return w.syncPass(syncPassTimeout, &pushCursor{})
}

func (w *SyncWorker) syncPass(timeout time.Duration, cur *pushCursor) error {
	w.mu.Lock()
	pool := w.pgPool
	w.mu.Unlock()

	if pool == nil {
		return fmt.Errorf("not connected")
	}

	w.lockSync()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	// Push all local changes to PostgreSQL (loop until no more pending)
	var totalJobs, totalReviews, totalResponses int
	failed := false
	for {
		w.passError = nil
		prevJob, prevReview := cur.job, cur.reviewJob
		stats, err := w.pushChangesWithStats(ctx, pool, cur)
		if err == nil {
			err = ctx.Err()
		}
		w.observeFailure(err)
		batchFailed := reportableSyncError(w.passError)
		failed = failed || batchFailed
		w.syncMu.Release(1)
		if err != nil {
			cur.job, cur.reviewJob = prevJob, prevReview // replay the interrupted batch
			return fmt.Errorf("push: %w", classifySyncDeadline(ctx, err))
		}
		if stats.Jobs == 0 && stats.Reviews == 0 && stats.Responses == 0 && (cur.job == prevJob || batchFailed) {
			break
		}
		totalJobs += stats.Jobs
		totalReviews += stats.Reviews
		totalResponses += stats.Responses
		log.Printf("Sync: pushed %d jobs, %d reviews, %d responses (total: %d/%d/%d)",
			stats.Jobs, stats.Reviews, stats.Responses, totalJobs, totalReviews, totalResponses)
		w.lockSync()
	}

	// Pull remote changes from PostgreSQL
	w.lockSync()
	w.pullWrote = false
	w.passError = nil
	defer w.finishSync()
	if err := w.pullChanges(ctx, pool); err != nil {
		w.observeFailure(err)
		return fmt.Errorf("pull: %w", err)
	}

	if !failed {
		w.observePass()
	}
	return nil
}

// Backfill only metadata verified by the machine that created the job.
func (w *SyncWorker) backfillJobIdentitySources(ctx context.Context, pool *PgPool) error {
	progress, err := w.db.GetOrCreateSyncStateValue(jobIdentitySourceBackfill, func() (string, error) { return "0:", nil })
	if err != nil {
		return err
	}
	generation, cursor, ok := strings.Cut(progress, ":")
	if !ok {
		return fmt.Errorf("invalid job identity source backfill state")
	}
	if cursor == "done" {
		return nil
	}
	var after int64
	if cursor != "" {
		after, err = strconv.ParseInt(cursor, 10, 64)
		if err != nil {
			return err
		}
	}
	machineID, err := w.db.GetMachineID()
	if err != nil {
		return err
	}
	for {
		rows, err := w.db.QueryContext(ctx, `SELECT j.id, j.uuid, r.identity, r.identity_source
			FROM review_jobs j JOIN repos r ON r.id = j.repo_id
			WHERE j.id > ? AND j.source_machine_id = ? AND j.synced_at IS NOT NULL
			AND j.uuid IS NOT NULL AND r.identity_source != '' AND r.root_path != r.identity
			ORDER BY j.id LIMIT ?`, after, machineID, syncBatchSize)
		if err != nil {
			return err
		}
		type jobSource struct {
			id               int64
			uuid             uuid.UUID
			identity, source string
		}
		var jobs []jobSource
		for rows.Next() {
			var j jobSource
			if err := rows.Scan(&j.id, &j.uuid, &j.identity, &j.source); err != nil {
				rows.Close()
				return err
			}
			jobs = append(jobs, j)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		if len(jobs) == 0 {
			_, err := w.db.ExecContext(ctx, `UPDATE sync_state SET value = ? WHERE key = ? AND value = ?`, generation+":done", jobIdentitySourceBackfill, progress)
			return err
		}
		batch := &pgx.Batch{}
		for _, j := range jobs {
			batch.Queue(`UPDATE review_jobs j SET repo_identity_source = $1
				FROM repos r WHERE j.repo_id = r.id AND r.identity = $2 AND j.uuid = $3
				AND j.source_machine_id = $4 AND j.repo_identity_source IS NULL`, j.source, j.identity, j.uuid, machineID)
		}
		results := pool.pool.SendBatch(ctx, batch)
		for _, j := range jobs {
			_, err := results.Exec()
			if err != nil {
				_ = results.Close()
				return err
			}
			after = j.id
		}
		if err := results.Close(); err != nil {
			return err
		}
		next := generation + ":" + strconv.FormatInt(after, 10)
		result, err := w.db.ExecContext(ctx, `UPDATE sync_state SET value = ? WHERE key = ? AND value = ?`, next, jobIdentitySourceBackfill, progress)
		if err != nil {
			return err
		}
		changed, err := result.RowsAffected()
		if err != nil || changed == 0 {
			return err
		}
		progress = next
	}
}

func classifySyncDeadline(ctx context.Context, err error) error {
	if errors.Is(err, context.DeadlineExceeded) && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return errors.Join(errSyncPassDeadline, err)
	}
	return err
}

// syncBatchSize controls how many items are pushed per batch.
// Smaller batches mean more frequent commits and better progress visibility.
const syncBatchSize = 25

// defaultSyncCursorLookback re-reads a timestamp overlap to avoid missing rows
// whose transaction becomes visible after a newer timestamp has advanced the
// local cursor. PostgreSQL NOW() is transaction-start time, so visible rows can
// arrive behind the cursor when a transaction commits late.
const defaultSyncCursorLookback = 5 * time.Minute

const syncCursorLookbackEnv = "ROBOREV_SYNC_CURSOR_LOOKBACK"

type pgCommitKey struct {
	repoID int64
	sha    string
}

// pushCursor lasts one push pass, or the initial passes that resume one another.
// Earlier rows that change or fail retry on the next scheduled pass.
type pushCursor struct {
	job, reviewJob int64
	repoIDs        map[string]int64 // 0 marks a repository PostgreSQL rejected
	commitIDs      map[pgCommitKey]int64
}

func (cur *pushCursor) advanceReviews(reviews []SyncableReview, throughJobID int64) {
	if len(reviews) < syncBatchSize {
		// The query examined the whole range, including jobs without reviews.
		cur.reviewJob = throughJobID
	} else {
		cur.reviewJob = reviews[len(reviews)-1].JobID
	}
}

// pushChangesWithStats pushes local changes and returns statistics
func (w *SyncWorker) pushChangesWithStats(ctx context.Context, pool *PgPool, cur *pushCursor) (pushPullStats, error) {
	stats := pushPullStats{}

	if err := w.backfillJobIdentitySources(ctx, pool); err != nil {
		return stats, fmt.Errorf("backfill job identity sources: %w", err)
	}

	machineID, err := w.db.GetMachineID()
	if err != nil {
		return stats, fmt.Errorf("get machine ID: %w", err)
	}
	definitions, err := w.db.GetExperimentDefinitionsToSync(machineID)
	if err != nil {
		return stats, fmt.Errorf("get experiment definitions to sync: %w", err)
	}
	for _, definition := range definitions {
		if err := pool.UpsertExperimentDefinition(ctx, definition); err != nil {
			return stats, fmt.Errorf("push experiment definition %s: %w", definition.ExperimentID, &syncSourceError{err})
		}
		if err := w.db.MarkExperimentDefinitionSynced(definition.ExperimentID); err != nil {
			return stats, fmt.Errorf("mark experiment definition synced: %w", err)
		}
	}

	// Push jobs - need to resolve repo/commit IDs first, then batch insert
	jobs, err := w.db.jobsToSync(machineID, cur.job, syncBatchSize)
	if err != nil {
		return stats, fmt.Errorf("get jobs to sync: %w", err)
	}

	if len(jobs) > 0 {
		cur.job = jobs[len(jobs)-1].ID
		preparedJobs := w.prepareJobs(ctx, pool, cur, jobs)

		// Batch insert jobs
		if len(preparedJobs) > 0 {
			success, err := pool.BatchUpsertJobs(ctx, preparedJobs)
			if err != nil {
				if !syncDataError(err) || w.passError == nil {
					w.passError = &syncSourceError{err}
				}
				log.Printf("Sync: batch upsert jobs error: %v", err)
			}

			// Only mark successfully synced jobs. Carry each job's pushed
			// snapshot so MarkJobsSynced skips rows changed since (a token-usage
			// capture that lands after the job went terminal, or an attempt reset
			// in the same second).
			var syncedMarks []JobSyncMark
			for i, ok := range success {
				if ok {
					syncedMarks = append(syncedMarks, NewJobSyncMark(preparedJobs[i].Job))
					stats.Jobs++
				}
			}
			if len(syncedMarks) > 0 {
				if err := w.db.MarkJobsSynced(syncedMarks); err != nil {
					log.Printf("Sync: failed to mark jobs synced: %v", err)
				}
			}
		}
	}

	assignments, err := w.db.GetExperimentAssignmentsToSync(machineID)
	if err != nil {
		return stats, fmt.Errorf("get experiment assignments to sync: %w", err)
	}
	for _, assignment := range assignments {
		if err := pool.UpsertExperimentAssignment(ctx, assignment); err != nil {
			return stats, fmt.Errorf("push experiment assignment %s/%s: %w",
				assignment.ReviewUnitKind, assignment.ReviewUnitUUID, &syncSourceError{err})
		}
		if err := w.db.MarkExperimentAssignmentSynced(assignment); err != nil {
			return stats, fmt.Errorf("mark experiment assignment synced: %w", err)
		}
	}

	// Push reviews - batch operation
	// Keep edited reviews of higher, already-synced jobs from moving the
	// cursor past jobs that will upload later in this pass.
	throughJobID := int64(math.MaxInt64)
	if len(jobs) == syncBatchSize {
		throughJobID = cur.job
	}
	reviews, err := w.db.reviewsToSync(machineID, cur.reviewJob, throughJobID, syncBatchSize)
	if err != nil {
		return stats, fmt.Errorf("get reviews to sync: %w", err)
	}

	cur.advanceReviews(reviews, throughJobID)
	if len(reviews) > 0 {
		success, err := pool.BatchUpsertReviews(ctx, reviews)
		if err != nil {
			return stats, fmt.Errorf("batch upsert reviews: %w", &syncSourceError{err})
		}

		// Only mark successfully synced reviews
		var syncedReviews []SyncableReview
		var syncedReviewUUIDs []string
		for i, ok := range success {
			if ok {
				syncedReviews = append(syncedReviews, reviews[i])
				syncedReviewUUIDs = append(syncedReviewUUIDs, reviews[i].UUID.String()) //nolint:forbidigo // search sidecar keys reviews by TEXT UUID
				stats.Reviews++
			}
		}
		if len(syncedReviews) > 0 {
			if err := w.db.MarkReviewsSynced(syncedReviews); err != nil {
				log.Printf("Sync: failed to mark reviews synced: %v", err)
			}
		}
		w.notifyAfterReviewPush(syncedReviewUUIDs)
	}

	// Push comments - batch operation
	responses, err := w.db.GetCommentsToSync(machineID, syncBatchSize)
	if err != nil {
		return stats, fmt.Errorf("get comments to sync: %w", err)
	}

	if len(responses) > 0 {
		success, err := pool.BatchInsertResponses(ctx, responses)
		if err != nil {
			if !syncDataError(err) || w.passError == nil {
				w.passError = &syncSourceError{err}
			}
			log.Printf("Sync: batch insert responses error: %v", err)
		}

		// Only mark successfully synced responses
		var syncedResponseIDs []int64
		for i, ok := range success {
			if ok {
				syncedResponseIDs = append(syncedResponseIDs, responses[i].ID)
				stats.Responses++
			}
		}
		if len(syncedResponseIDs) > 0 {
			if err := w.db.MarkCommentsSynced(syncedResponseIDs); err != nil {
				log.Printf("Sync: failed to mark comments synced: %v", err)
			}
		}
	}

	return stats, nil
}

// prepareJobs resolves PostgreSQL repo and commit IDs. The cursor remembers each
// result, so a replayed batch skips lookups that already answered.
func (w *SyncWorker) prepareJobs(ctx context.Context, pool *PgPool, cur *pushCursor, jobs []SyncableJob) []JobWithPgIDs {
	if cur.repoIDs == nil {
		cur.repoIDs = make(map[string]int64)
		cur.commitIDs = make(map[pgCommitKey]int64)
	}
	var commits []commitLookup
	pending := make(map[pgCommitKey]bool)
	for _, j := range jobs {
		if j.RepoIdentity == "" {
			log.Printf("Sync: job %s has no repo identity, skipping", j.UUID)
			continue
		}
		repoID, ok := cur.repoIDs[j.RepoIdentity]
		if !ok {
			var err error
			repoID, err = pool.GetOrCreateRepo(ctx, j.RepoIdentity)
			if err != nil {
				if !syncDataError(err) || w.passError == nil {
					w.passError = &syncSourceError{err}
				}
				if syncDataError(err) {
					cur.repoIDs[j.RepoIdentity] = 0
				}
				log.Printf("Sync: failed to get/create repo for job %s: %v", j.UUID, err)
				continue
			}
			cur.repoIDs[j.RepoIdentity] = repoID
		}
		key := pgCommitKey{repoID, j.CommitSHA}
		if repoID != 0 && j.CommitSHA != "" && !pending[key] {
			if _, ok := cur.commitIDs[key]; !ok {
				commits = append(commits, commitLookup{repoID, j.CommitSHA, j.CommitAuthor, j.CommitSubject, j.CommitTimestamp})
				pending[key] = true
			}
		}
	}
	ids, success, err := pool.GetOrCreateCommits(ctx, commits)
	if err != nil {
		if !syncDataError(err) || w.passError == nil {
			w.passError = &syncSourceError{err}
		}
		log.Printf("Sync: commit lookups failed: %v", err)
	}
	for i, c := range commits {
		if success[i] {
			cur.commitIDs[pgCommitKey{c.repoID, c.sha}] = ids[i]
		}
	}
	var prepared []JobWithPgIDs
	for _, j := range jobs {
		repoID := cur.repoIDs[j.RepoIdentity]
		if repoID == 0 {
			continue
		}
		var commitID *int64
		if j.CommitSHA != "" {
			id, ok := cur.commitIDs[pgCommitKey{repoID, j.CommitSHA}]
			if !ok {
				log.Printf("Sync: failed to get/create commit for job %s", j.UUID)
				continue
			}
			commitID = &id
		}
		prepared = append(prepared, JobWithPgIDs{Job: j, PgRepoID: repoID, PgCommitID: commitID})
	}
	return prepared
}

// pullChanges pulls remote changes from PostgreSQL
func (w *SyncWorker) pullChanges(ctx context.Context, pool *PgPool) error {
	_, err := w.pullChangesWithStats(ctx, pool)
	return err
}

// pullChangesWithStats pulls remote changes and returns statistics
func (w *SyncWorker) pullChangesWithStats(ctx context.Context, pool *PgPool) (pushPullStats, error) {
	stats := pushPullStats{}

	machineID, err := w.db.GetMachineID()
	if err != nil {
		return stats, fmt.Errorf("get machine ID: %w", err)
	}

	definitions, err := pool.PullExperimentDefinitions(ctx, machineID)
	if err != nil {
		return stats, fmt.Errorf("pull experiment definitions: %w", &syncSourceError{err})
	}
	for _, definition := range definitions {
		if err := w.db.UpsertPulledExperimentDefinition(definition); err != nil {
			return stats, fmt.Errorf("store experiment definition %s: %w", definition.ExperimentID, err)
		}
	}

	session, err := w.db.newPullSession(ctx)
	if err != nil {
		return stats, err
	}
	defer session.close()
	session.notify = w.notifyAfterPullWrite

	// Pull jobs
	jobCursor, err := w.db.GetSyncState(SyncStateLastJobCursor)
	if err != nil {
		return stats, fmt.Errorf("get job cursor: %w", err)
	}
	jobQueryCursor := rewindTimestampIDCursor(jobCursor, syncCursorLookback())
	maxJobCursor := jobCursor

	for {
		jobs, newCursor, err := pool.PullJobs(ctx, machineID, jobQueryCursor, 100)
		if err != nil {
			return stats, fmt.Errorf("pull jobs: %w", &syncSourceError{err})
		}
		if len(jobs) == 0 {
			break
		}

		for _, j := range jobs {
			if err := w.pullJob(ctx, session, j); err != nil {
				// Don't advance cursor if any upsert fails - we'll retry next sync
				return stats, fmt.Errorf("pull job %s: %w", j.UUID, err)
			}
			stats.Jobs++
		}

		if err := session.commit(ctx); err != nil {
			return stats, fmt.Errorf("save jobs: %w", err)
		}

		jobQueryCursor = newCursor
		maxJobCursor = maxTimestampIDCursor(maxJobCursor, newCursor)
		if err := w.db.SetSyncState(SyncStateLastJobCursor, maxJobCursor); err != nil {
			return stats, fmt.Errorf("save job cursor: %w", err)
		}

		if len(jobs) < 100 {
			break
		}
	}

	assignmentCursor, err := w.db.GetSyncState(SyncStateLastExperimentAssignmentCursor)
	if err != nil {
		return stats, fmt.Errorf("get experiment assignment cursor: %w", err)
	}
	assignmentQueryCursor := rewindTimestampIDCursor(assignmentCursor, syncCursorLookback())
	maxAssignmentCursor := assignmentCursor
	for {
		assignments, newCursor, err := pool.PullExperimentAssignments(
			ctx, machineID, assignmentQueryCursor, 100,
		)
		if err != nil {
			return stats, fmt.Errorf("pull experiment assignments: %w", &syncSourceError{err})
		}
		if len(assignments) == 0 {
			break
		}
		for _, assignment := range assignments {
			if err := w.db.UpsertPulledExperimentAssignment(assignment); err != nil {
				return stats, fmt.Errorf("store experiment assignment %s/%s: %w",
					assignment.ReviewUnitKind, assignment.ReviewUnitUUID, err)
			}
		}
		assignmentQueryCursor = newCursor
		maxAssignmentCursor = maxTimestampIDCursor(maxAssignmentCursor, newCursor)
		if err := w.db.SetSyncState(
			SyncStateLastExperimentAssignmentCursor, maxAssignmentCursor,
		); err != nil {
			return stats, fmt.Errorf("save experiment assignment cursor: %w", err)
		}
		if len(assignments) < 100 {
			break
		}
	}

	// Pull reviews - only for jobs we have locally.
	// Note: knownJobUUIDs is fetched AFTER pulling all jobs above, so it includes
	// any jobs we just pulled in this sync cycle.
	reviewCursor, err := w.db.GetSyncState(SyncStateLastReviewCursor)
	if err != nil {
		return stats, fmt.Errorf("get review cursor: %w", err)
	}
	reviewQueryCursor := rewindTimestampIDCursor(reviewCursor, syncCursorLookback())
	maxReviewCursor := reviewCursor

	knownJobUUIDs, err := w.db.GetKnownJobUUIDs()
	if err != nil {
		return stats, fmt.Errorf("get known job UUIDs: %w", err)
	}

	for {
		reviews, newCursor, err := pool.PullReviews(ctx, machineID, knownJobUUIDs, reviewQueryCursor, 100)
		if err != nil {
			return stats, fmt.Errorf("pull reviews: %w", &syncSourceError{err})
		}
		if len(reviews) == 0 {
			break
		}

		for _, r := range reviews {
			if err := w.pullReview(ctx, session, r); err != nil {
				// Don't advance cursor if any upsert fails - we'll retry next sync
				return stats, fmt.Errorf("pull review %s: %w", r.UUID, err)
			}
			stats.Reviews++
		}

		if err := session.commit(ctx); err != nil {
			return stats, fmt.Errorf("save reviews: %w", err)
		}

		reviewQueryCursor = newCursor
		maxReviewCursor = maxTimestampIDCursor(maxReviewCursor, newCursor)
		if err := w.db.SetSyncState(SyncStateLastReviewCursor, maxReviewCursor); err != nil {
			return stats, fmt.Errorf("save review cursor: %w", err)
		}

		if len(reviews) < 100 {
			break
		}
	}

	// Pull responses
	responseIDStr, err := w.db.GetSyncState(SyncStateLastResponseID)
	if err != nil {
		return stats, fmt.Errorf("get response cursor: %w", err)
	}
	responseQueryCursor := rewindResponseCursor(responseIDStr, syncCursorLookback())
	maxResponseCursor := responseCursorForMax(responseIDStr)

	for {
		responses, newCursor, err := pool.PullResponses(ctx, machineID, responseQueryCursor, 100)
		if err != nil {
			return stats, fmt.Errorf("pull responses: %w", &syncSourceError{err})
		}
		if len(responses) == 0 {
			break
		}

		for _, r := range responses {
			pr := PulledResponse{
				UUID:            r.UUID,
				JobUUID:         r.JobUUID,
				Responder:       r.Responder,
				Response:        r.Response,
				Source:          r.Source,
				SourceMachineID: r.SourceMachineID,
				CreatedAt:       r.CreatedAt,
			}
			if err := w.pullResponse(ctx, session, pr); err != nil {
				// Don't advance cursor if any upsert fails - we'll retry next sync
				return stats, fmt.Errorf("pull response %s: %w", r.UUID, err)
			}
			stats.Responses++
		}

		if err := session.commit(ctx); err != nil {
			return stats, fmt.Errorf("save comments: %w", err)
		}

		responseQueryCursor = newCursor
		maxResponseCursor = maxTimestampIDCursor(maxResponseCursor, newCursor)
		if err := w.db.SetSyncState(SyncStateLastResponseID, maxResponseCursor); err != nil {
			return stats, fmt.Errorf("save response cursor: %w", err)
		}

		if len(responses) < 100 {
			break
		}
	}

	if stats.Jobs > 0 || stats.Reviews > 0 || stats.Responses > 0 {
		log.Printf("Sync: pulled %d jobs, %d reviews, %d responses", stats.Jobs, stats.Reviews, stats.Responses)
	}

	return stats, nil
}

func rewindTimestampIDCursor(cursor string, lookback time.Duration) string {
	if cursor == "" || lookback <= 0 {
		return cursor
	}
	cursorTime, cursorID, ok := parseTimestampIDCursor(cursor)
	if !ok {
		return cursor
	}
	return formatTimestampIDCursor(cursorTime.Add(-lookback), cursorID)
}

func syncCursorLookback() time.Duration {
	raw := os.Getenv(syncCursorLookbackEnv)
	if raw == "" {
		return defaultSyncCursorLookback
	}
	lookback, err := time.ParseDuration(raw)
	if err != nil || lookback < 0 {
		return defaultSyncCursorLookback
	}
	return lookback
}

func rewindResponseCursor(cursor string, lookback time.Duration) string {
	if cursor == "" {
		return ""
	}
	if _, _, ok := parseTimestampIDCursor(cursor); !ok {
		// Older versions stored response cursors as an ID only. Re-read from
		// the beginning once so lower-ID late commits are not stranded.
		return ""
	}
	return rewindTimestampIDCursor(cursor, lookback)
}

func responseCursorForMax(cursor string) string {
	if _, _, ok := parseTimestampIDCursor(cursor); ok {
		return cursor
	}
	return ""
}

func maxTimestampIDCursor(a, b string) string {
	if a == "" {
		return b
	}
	if b == "" {
		return a
	}
	aTime, aID, aOK := parseTimestampIDCursor(a)
	bTime, bID, bOK := parseTimestampIDCursor(b)
	if !aOK {
		return b
	}
	if !bOK {
		return a
	}
	if bTime.After(aTime) || (bTime.Equal(aTime) && bID > aID) {
		return b
	}
	return a
}

func parseTimestampIDCursor(cursor string) (time.Time, int64, bool) {
	var ts string
	var id int64
	if _, err := fmt.Sscanf(cursor, "%s %d", &ts, &id); err != nil {
		return time.Time{}, 0, false
	}
	cursorTime, err := time.Parse(time.RFC3339Nano, ts)
	if err != nil {
		return time.Time{}, 0, false
	}
	return cursorTime, id, true
}

func formatTimestampIDCursor(cursorTime time.Time, cursorID int64) string {
	return fmt.Sprintf("%s %d", cursorTime.Format(time.RFC3339Nano), cursorID)
}

// pullJob inserts a pulled job into SQLite, creating repo/commit as needed
func (w *SyncWorker) pullJob(ctx context.Context, s *pullSession, j PulledJob) error {
	if err := s.begin(ctx, true); err != nil {
		return err
	}
	// Existing jobs keep their repository when checkout matches change.
	var repoID int64
	var repoChanged bool
	err := s.queryRow(ctx, `SELECT repo_id FROM review_jobs WHERE uuid = ?`, j.UUID).Scan(&repoID)
	if errors.Is(err, sql.ErrNoRows) {
		repoID, repoChanged, err = s.getOrCreateRepoByIdentity(ctx, j.RepoIdentity, j.RepoIdentitySource)
	}
	if err != nil {
		return s.finishRow(ctx, false, fmt.Errorf("get or create repo: %w", err))
	}
	s.changed = s.changed || repoChanged

	// Get or create commit if we have one
	var commitID *int64
	if j.CommitSHA != "" {
		id, changed, err := s.getOrCreateCommitByRepoAndSHA(ctx, repoID, j.CommitSHA, j.CommitAuthor, j.CommitSubject, j.CommitTimestamp)
		if err != nil {
			return s.finishRow(ctx, false, fmt.Errorf("get or create commit: %w", err))
		}
		commitID = &id
		s.changed = s.changed || changed
	}

	changed, err := s.upsertPulledJob(ctx, j, repoID, commitID)
	return s.finishRow(ctx, changed, err)
}

func (w *SyncWorker) pullReview(ctx context.Context, s *pullSession, review PulledReview) error {
	if err := s.begin(ctx, false); err != nil {
		return err
	}
	changed, err := s.upsertPulledReview(ctx, review)
	return s.finishRow(ctx, changed, err)
}

func (w *SyncWorker) pullResponse(ctx context.Context, s *pullSession, response PulledResponse) error {
	if err := s.begin(ctx, false); err != nil {
		return err
	}
	changed, err := s.upsertPulledResponse(ctx, response)
	return s.finishRow(ctx, changed, err)
}

// HealthCheck returns the health status of the sync worker
func (w *SyncWorker) HealthCheck() (healthy bool, message string) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if !w.running {
		return false, "not running"
	}

	if w.pgPool == nil {
		if w.connectMessage != "" {
			return false, "not connected: " + w.connectMessage
		}
		return false, "not connected"
	}

	if !w.healthPinging && time.Since(w.healthCheckedAt) >= healthInterval {
		w.healthPinging = true
		go w.checkHealth(w.healthCtx, w.pgPool)
	}

	if !w.pgReachable {
		return false, "connection lost"
	}

	return true, "connected"
}
