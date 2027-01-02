package pgsync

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
	"go.kenn.io/roborev/internal/storage"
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
	db                 *storage.DB
	cfg                config.SyncConfig
	pgPool             *PgPool
	instanceID         uuid.UUID
	duplicateMachineID atomic.Bool
	connectMessage     string
	pgReachable        bool
	healthCheckedAt    time.Time
	healthPinging      bool
	healthCtx          context.Context //nolint:containedctx // owns probes for the current pool's lifetime
	healthCancel       context.CancelFunc
	stopCh             chan struct{}
	doneCh             chan struct{}
	mu                 sync.Mutex          // protects running, pgPool, health state, and callbacks
	syncMu             *semaphore.Weighted // queues sync operations in arrival order
	connectMu          *semaphore.Weighted // serializes connect operations
	running            bool
	skipInitialSync    bool  // when true, skip the immediate doSync on connect
	working            bool  // protected by syncMu; requires a completed push and pull
	passError          error // protected by syncMu; remote errors swallowed during push
	resumeComments     int64 // protected by syncMu; comment scan after a capped manual push
	onSyncFailed       func(string)
	afterPullWrite     func()
	afterPull          func()
	pullWrote          bool // protected by syncMu
	sourcesChecked     bool // protected by syncMu
	afterReviewPush    func([]string)
}

// SetOnSyncFailed registers a callback for the first failure of each outage.
func (w *SyncWorker) SetOnSyncFailed(fn func(string)) {
	w.mu.Lock()
	w.onSyncFailed = fn
	w.mu.Unlock()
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
func NewSyncWorker(db *storage.DB, cfg config.SyncConfig) *SyncWorker {
	return &SyncWorker{
		db:         db,
		cfg:        cfg,
		instanceID: uuid.New(),
		stopCh:     make(chan struct{}),
		doneCh:     make(chan struct{}),
		syncMu:     semaphore.NewWeighted(1),
		connectMu:  semaphore.NewWeighted(1),
	}
}

func (w *SyncWorker) ensureInstanceID() uuid.UUID {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.instanceID == uuid.Nil() {
		w.instanceID = uuid.New()
	}
	return w.instanceID
}

// DuplicateMachineWarning returns a warning when PostgreSQL observed another
// active daemon syncing with this machine's machine_id within the last 24 hours.
func (w *SyncWorker) DuplicateMachineWarning() string {
	if !w.duplicateMachineID.Load() {
		return ""
	}
	return "another active daemon is syncing with the same machine ID; if you copied reviews.db to another machine, give each machine its own database or machine_id"
}

func (w *SyncWorker) touchMachineInstance(ctx context.Context, pool *PgPool) error {
	if w.db == nil {
		return nil
	}
	machineID, err := w.db.GetMachineID()
	if err != nil {
		return fmt.Errorf("get machine ID: %w", err)
	}
	dup, err := pool.TouchMachineInstance(ctx, machineID, w.cfg.MachineName, w.ensureInstanceID())
	if err != nil {
		return err
	}
	w.duplicateMachineID.Store(dup)
	return nil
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
	_ = w.stop(false)
}

// StopWithFinalPush interrupts background sync before flushing local changes.
func (w *SyncWorker) StopWithFinalPush() error {
	return w.stop(true)
}

func (w *SyncWorker) stop(push bool) error {
	w.mu.Lock()
	if !w.running {
		w.mu.Unlock()
		return nil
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
	var err error
	if push {
		err = w.FinalPush()
	}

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
	return err
}

// SyncStats contains statistics from a sync operation
type SyncStats struct {
	UploadsRemaining bool
	PushedJobs       int
	PushedReviews    int
	PushedResponses  int
	PulledJobs       int
	PulledReviews    int
	PulledResponses  int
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

	w.passError = nil

	// Loop until all pending items are pushed
	var totalJobs, totalReviews, totalResponses int
	cur := pushCursor{}
	for {
		prevJob, prevReview, prevComment, prevRefused := cur.job, cur.reviewJob, cur.comment, len(cur.refusedComments)
		stats, err := w.pushChangesWithStats(ctx, pool, &cur)
		if err != nil {
			return fmt.Errorf("final push: %w", err)
		}

		totalJobs += stats.Jobs
		totalReviews += stats.Reviews
		totalResponses += stats.Responses

		// If no items were pushed this round, we're done
		if stats.Jobs == 0 && stats.Reviews == 0 && stats.Responses == 0 && ((cur.job == prevJob && cur.reviewJob == prevReview && cur.comment == prevComment && len(cur.refusedComments) == prevRefused) || reportableSyncError(w.passError)) {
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
	return w.SyncNowWithProgress(context.Background(), nil)
}

// SyncNowWithProgress is like SyncNow but calls progressFn after each batch.
// If not connected, attempts to connect first.
func (w *SyncWorker) SyncNowWithProgress(parent context.Context, progressFn func(SyncProgress) bool) (*SyncStats, error) {
	pool, err := w.ensureConnected(parent, "sync now")
	if err != nil {
		return nil, err
	}

	if err := w.syncMu.Acquire(parent, 1); err != nil {
		return nil, err
	}
	w.pullWrote = false
	defer w.finishSync()

	ctx, cancel := context.WithTimeout(parent, 5*time.Minute)
	defer cancel()

	stats := &SyncStats{}
	if err := w.touchMachineInstance(ctx, pool); err != nil {
		if parent.Err() != nil {
			return nil, parent.Err()
		}
		log.Printf("Sync: warning: failed to update machine instance: %v", err)
	}

	batchNum := 0
	keepGoing, err := w.runManualSyncStepLocked(ctx, parent, pool, stats, &batchNum, progressFn, false, false)
	if err != nil {
		return nil, err
	}
	if !keepGoing {
		return stats, nil
	}
	if stats.PushedJobs > 0 || stats.PushedReviews > 0 || stats.PushedResponses > 0 ||
		stats.PulledJobs > 0 || stats.PulledReviews > 0 || stats.PulledResponses > 0 {
		log.Printf("Sync: complete - pushed %d/%d/%d, pulled %d/%d/%d",
			stats.PushedJobs, stats.PushedReviews, stats.PushedResponses,
			stats.PulledJobs, stats.PulledReviews, stats.PulledResponses)
	}
	return stats, nil
}

// PushAllCachedWithProgress first runs an ordinary sync so real local edits
// (such as reruns or closes/reopens on synced reviews) reach PostgreSQL, stops
// if that sync fails, and then inserts rows missing from PostgreSQL across all
// cached machines without modifying existing server rows. Only rows actually
// added in the second step are marked synced locally; skipped rows keep their
// local state.
// When expectedTargetID is non-empty, it verifies the connected PostgreSQL
// server still matches the previewed database ID before uploading.
func (w *SyncWorker) PushAllCachedWithProgress(parent context.Context, expectedTargetID string, progressFn func(SyncProgress) bool) (*SyncStats, error) {
	pool, err := w.ensureConnected(parent, "push-all")
	if err != nil {
		return nil, err
	}

	if err := w.syncMu.Acquire(parent, 1); err != nil {
		return nil, err
	}
	w.pullWrote = false
	defer w.finishSync()

	ctx, cancel := context.WithTimeout(parent, 5*time.Minute)
	defer cancel()

	dbID, err := pool.GetDatabaseID(ctx)
	if err != nil {
		return nil, fmt.Errorf("get target database ID: %w", err)
	}
	dbIDText := dbID.String() //nolint:forbidigo // sync_state TEXT value boundary.
	if expectedTargetID != "" && dbIDText != expectedTargetID {
		return nil, fmt.Errorf("PostgreSQL sync target changed since preview (expected %s, connected to %s); re-run 'roborev sync push-all' to preview the current server",
			shortDatabaseID(expectedTargetID), shortDatabaseID(dbIDText))
	}
	if err := w.reconcileTargetDatabaseID(dbIDText); err != nil {
		return nil, err
	}

	stats := &SyncStats{}
	if err := w.touchMachineInstance(ctx, pool); err != nil {
		if parent.Err() != nil {
			return nil, parent.Err()
		}
		log.Printf("Sync: warning: failed to update machine instance: %v", err)
	}

	batchNum := 0
	// Step 1: ordinary sync uploads real local edits before insert-only backfill.
	keepGoing, err := w.runManualSyncStepLocked(ctx, parent, pool, stats, &batchNum, progressFn, false, true)
	if err != nil {
		return nil, fmt.Errorf("ordinary sync before push-all failed: %w", err)
	}
	if !keepGoing {
		return stats, nil
	}

	// Step 2: insert-only backfill adds rows PostgreSQL lacks without modifying
	// existing rows; skipped rows keep their local synced_at state.
	keepGoing, err = w.runManualSyncStepLocked(ctx, parent, pool, stats, &batchNum, progressFn, true, true)
	if err != nil {
		return nil, err
	}
	if !keepGoing {
		return stats, nil
	}

	if stats.PushedJobs > 0 || stats.PushedReviews > 0 || stats.PushedResponses > 0 ||
		stats.PulledJobs > 0 || stats.PulledReviews > 0 || stats.PulledResponses > 0 {
		log.Printf("Sync: complete - pushed %d/%d/%d, pulled %d/%d/%d",
			stats.PushedJobs, stats.PushedReviews, stats.PushedResponses,
			stats.PulledJobs, stats.PulledReviews, stats.PulledResponses)
	}
	return stats, nil
}

// CrossMachinePushPreview connects to the configured PostgreSQL server first so
// any target database switch clears stale synced_at markers, then counts how
// many unsynced rows from other machines would be uploaded to that server.
func (w *SyncWorker) CrossMachinePushPreview(parent context.Context) (*CrossMachinePushPreview, error) {
	pool, err := w.ensureConnected(parent, "push-all preview")
	if err != nil {
		return nil, err
	}
	if err := w.syncMu.Acquire(parent, 1); err != nil {
		return nil, err
	}
	defer w.syncMu.Release(1)

	ctx, cancel := context.WithTimeout(parent, 30*time.Second)
	defer cancel()

	dbID, err := pool.GetDatabaseID(ctx)
	if err != nil {
		return nil, fmt.Errorf("get target database ID: %w", err)
	}
	dbIDText := dbID.String() //nolint:forbidigo // sync_state TEXT value boundary.
	if err := w.reconcileTargetDatabaseID(dbIDText); err != nil {
		return nil, err
	}

	machineID, err := w.db.GetMachineID()
	if err != nil {
		return nil, fmt.Errorf("get machine ID: %w", err)
	}
	preview, err := GetCrossMachinePushPreview(ctx, w.db, machineID)
	if err != nil {
		return nil, err
	}
	preview.TargetDatabaseID = dbIDText
	return preview, nil
}

func shortDatabaseID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

func (w *SyncWorker) ensureConnected(parent context.Context, trigger string) (*PgPool, error) {
	w.mu.Lock()
	if !w.running {
		w.mu.Unlock()
		return nil, fmt.Errorf("sync worker not running")
	}
	pool := w.pgPool
	w.mu.Unlock()

	if pool != nil {
		return pool, nil
	}

	connectTimeout := 30 * time.Second
	if _, err := w.connect(parent, connectTimeout); err != nil {
		if parent.Err() != nil {
			return nil, parent.Err()
		}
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
	log.Printf("Sync: connected to PostgreSQL (triggered by %s)", trigger)
	return pool, nil
}

func (w *SyncWorker) reconcileTargetDatabaseID(dbIDText string) error {
	lastTargetID, err := w.db.GetSyncState(SyncStateSyncTargetID)
	if err != nil {
		return fmt.Errorf("get sync target ID: %w", err)
	}
	if lastTargetID != "" && lastTargetID != dbIDText {
		log.Printf("Sync: detected new Postgres database (was %s, now %s), clearing sync state for full re-sync",
			shortDatabaseID(lastTargetID), shortDatabaseID(dbIDText))
		if err := ClearAllSyncedAt(w.db); err != nil {
			return fmt.Errorf("clear synced_at: %w", err)
		}
		for _, key := range []string{
			SyncStateLastJobCursor,
			SyncStateLastExperimentAssignmentCursor,
			SyncStateLastReviewCursor,
			SyncStateLastResponseID,
		} {
			if err := w.db.SetSyncState(key, ""); err != nil {
				return fmt.Errorf("clear %s: %w", key, err)
			}
		}
	}
	if lastTargetID != dbIDText {
		if err := w.db.SetSyncState(SyncStateSyncTargetID, dbIDText); err != nil {
			return fmt.Errorf("set sync target ID: %w", err)
		}
	}
	return nil
}

func (w *SyncWorker) runManualSyncStepLocked(
	ctx, parent context.Context,
	pool *PgPool,
	stats *SyncStats,
	batchNum *int,
	progressFn func(SyncProgress) bool,
	includeOtherMachines bool,
	unbounded bool,
) (bool, error) {
	w.passError = nil

	// Push local changes (limited batches for ordinary sync now so pull still runs).
	// Cap at 20 batches (500 items at 25/batch) to prevent infinite push loops
	// if new jobs keep arriving during sync.
	stepBatches := 0
	cur := pushCursor{
		comment:              w.resumeComments,
		includeOtherMachines: includeOtherMachines,
		unsentJobs:           make(map[int64]JobSyncMark),
		unsentReviews:        make(map[int64]string),
	}
	if unbounded {
		cur.comment = 0
	}
	resumedComments := cur.comment != 0
	if !unbounded {
		w.resumeComments = 0
	}
	batchLimit := maxPushBatches
	for unbounded || stepBatches < batchLimit {
		prevJob, prevReview, prevComment, prevRefused := cur.job, cur.reviewJob, cur.comment, len(cur.refusedComments)
		pushed, err := w.pushChangesWithStats(ctx, pool, &cur)
		if parent.Err() != nil {
			return false, parent.Err()
		}
		if err != nil {
			if reportableSyncError(w.passError) && reportableSyncError(err) {
				break
			}
			w.observeFailure(err)
			return false, fmt.Errorf("push: %w", err)
		}
		stats.PushedJobs += pushed.Jobs
		stats.PushedReviews += pushed.Reviews
		stats.PushedResponses += pushed.Responses

		// A refused batch advances the scan and counts toward the push limit.
		if pushed.Jobs == 0 && pushed.Reviews == 0 && pushed.Responses == 0 &&
			(reportableSyncError(w.passError) || (cur.job == prevJob && cur.reviewJob == prevReview && cur.comment == prevComment && len(cur.refusedComments) == prevRefused)) {
			if resumedComments && !reportableSyncError(w.passError) {
				// Revisit comments that became eligible behind the saved cursor.
				cur.comment = 0
				resumedComments = false
				continue
			}
			break
		}
		stepBatches++
		if !unbounded && stepBatches == batchLimit && !cur.commentsStarted && !reportableSyncError(w.passError) {
			// Give comments a bounded scan even when jobs fill the push budget.
			cur.commentsStarted = true
			cur.reviewJob = math.MaxInt64 // Leave remaining reviews for the next sync.
			batchLimit += maxPushBatches
		}
		if pushed.Jobs == 0 && pushed.Reviews == 0 && pushed.Responses == 0 {
			continue
		}
		*batchNum++
		log.Printf("Sync: batch %d - pushed %d jobs, %d reviews, %d responses (total: %d/%d/%d)",
			*batchNum, pushed.Jobs, pushed.Reviews, pushed.Responses,
			stats.PushedJobs, stats.PushedReviews, stats.PushedResponses)

		keepGoing := true
		if progressFn != nil {
			keepGoing = progressFn(SyncProgress{
				Phase:      "push",
				BatchNum:   *batchNum,
				BatchJobs:  pushed.Jobs,
				BatchRevs:  pushed.Reviews,
				BatchResps: pushed.Responses,
				TotalJobs:  stats.PushedJobs,
				TotalRevs:  stats.PushedReviews,
				TotalResps: stats.PushedResponses,
			})
		}
		if reportableSyncError(w.passError) {
			break
		}
		if !keepGoing {
			w.observeFailure(nil)
			return false, nil
		}
	}
	if !reportableSyncError(w.passError) {
		machineID, err := w.db.GetMachineID()
		if err != nil {
			return false, fmt.Errorf("push: check remaining uploads: %w", err)
		}
		stats.UploadsRemaining, err = w.uploadsRemaining(machineID, &cur)
		if err != nil {
			return false, fmt.Errorf("push: check remaining uploads: %w", err)
		}
		if !unbounded && stepBatches >= maxPushBatches && stats.UploadsRemaining {
			w.resumeComments = cur.comment
		}
	}
	if !unbounded && stepBatches == batchLimit {
		log.Printf("Sync: reached max push batches (%d), proceeding to pull", batchLimit)
	}

	// Pull remote changes
	pulled, err := w.pullChangesWithStats(ctx, pool)
	if parent.Err() != nil {
		return false, parent.Err()
	}
	if err != nil {
		w.observeFailure(err)
		return false, fmt.Errorf("pull: %w", err)
	}
	w.observePass()
	stats.PulledJobs += pulled.Jobs
	stats.PulledReviews += pulled.Reviews
	stats.PulledResponses += pulled.Responses

	if progressFn != nil && (pulled.Jobs > 0 || pulled.Reviews > 0 || pulled.Responses > 0) {
		if !progressFn(SyncProgress{
			Phase:      "pull",
			TotalJobs:  stats.PulledJobs,
			TotalRevs:  stats.PulledReviews,
			TotalResps: stats.PulledResponses,
		}) && !reportableSyncError(w.passError) {
			return false, nil
		}
	}
	if reportableSyncError(w.passError) {
		return false, fmt.Errorf("%s; some work wasn't uploaded", uploadFailureMessage(w.passError))
	}

	return true, nil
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
	}()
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
			return w.connect(ctx, connectTimeout)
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

		select {
		case <-stopCh:
			// Stop owns the pool until the final push completes.
			return
		default:
		}

		// Reconnect after losing the connection.
		w.mu.Lock()
		pool := w.closePool()
		w.mu.Unlock()
		if pool != nil {
			pool.Close()
		}
	}
}

// connect establishes the PostgreSQL connection.
// Serialized by connectMu to prevent concurrent connection attempts.
// Returns (true, nil) if a new connection was made, (false, nil) if already connected.
func (w *SyncWorker) connect(parent context.Context, timeout time.Duration) (_ bool, connectErr error) {
	if err := w.connectMu.Acquire(parent, 1); err != nil {
		return false, err
	}
	defer w.connectMu.Release(1)
	defer func() {
		if connectErr != nil && parent.Err() == nil {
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

	url, err := w.cfg.PostgresURLExpanded()
	if err != nil {
		return false, err
	}
	if url == "" {
		return false, fmt.Errorf("postgres_url not configured")
	}

	ctx, cancel := context.WithTimeout(parent, timeout)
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
	if err := w.reconcileTargetDatabaseID(dbIDText); err != nil {
		pool.Close()
		return false, err
	}

	// Register this machine
	machineID, err := w.db.GetMachineID()
	if err != nil {
		pool.Close()
		return false, fmt.Errorf("get machine ID: %w", err)
	}

	dup, err := pool.RegisterMachineInstance(ctx, machineID, w.cfg.MachineName, w.ensureInstanceID())
	if err != nil {
		pool.Close()
		return false, fmt.Errorf("register machine: %w", err)
	}
	w.duplicateMachineID.Store(dup)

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
			return w.syncPass(ctx, syncPassTimeout, &cur)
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
			if err := w.doSync(ctx); err != nil {
				if ctx.Err() != nil {
					return
				}
				log.Printf("Sync: error: %v", err)
				if w.probeCurrentPool(ctx) != nil {
					return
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
		prevJob, prevReview, prevComment, prevRefused, prevAcknowledged := cur.job, cur.reviewJob, cur.comment, len(cur.refusedComments), cur.acknowledged
		var prevAssignCursor storage.ExperimentAssignmentCursor
		if cur.assignmentCursor != nil {
			prevAssignCursor = *cur.assignmentCursor
		}
		err := syncPass()
		if ctx.Err() != nil {
			return false, nil
		}
		if err == nil {
			return true, nil
		}
		log.Printf("Sync: error: %v", err)
		if !errors.Is(err, errSyncPassDeadline) {
			return true, nil
		}
		if probe() != nil {
			return false, nil
		}
		var assignCursor storage.ExperimentAssignmentCursor
		if cur.assignmentCursor != nil {
			assignCursor = *cur.assignmentCursor
		}
		if cur.job != prevJob || cur.reviewJob != prevReview || cur.comment != prevComment || len(cur.refusedComments) != prevRefused || cur.acknowledged != prevAcknowledged || assignCursor != prevAssignCursor {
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
func (w *SyncWorker) doSync(ctx context.Context) error {
	return w.syncPass(ctx, syncPassTimeout, &pushCursor{})
}

func (w *SyncWorker) syncPass(parent context.Context, timeout time.Duration, cur *pushCursor) error {
	w.mu.Lock()
	pool := w.pgPool
	w.mu.Unlock()

	if pool == nil {
		return fmt.Errorf("not connected")
	}

	w.lockSync()
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()

	if err := w.touchMachineInstance(ctx, pool); err != nil {
		if parent.Err() != nil {
			w.syncMu.Release(1)
			return parent.Err()
		}
		log.Printf("Sync: warning: failed to update machine instance: %v", err)
	}

	// Push all local changes to PostgreSQL (loop until no more pending)
	var totalJobs, totalReviews, totalResponses int
	failed := false
	for {
		w.passError = nil
		prevJob, prevReview, prevComment, prevRefused := cur.job, cur.reviewJob, cur.comment, len(cur.refusedComments)
		stats, err := w.pushChangesWithStats(ctx, pool, cur)
		cur.acknowledged += stats.Jobs + stats.Reviews + stats.Responses
		if err == nil {
			err = ctx.Err()
		}
		if parent.Err() != nil {
			w.syncMu.Release(1)
			return parent.Err()
		}
		w.observeFailure(err)
		batchFailed := reportableSyncError(w.passError)
		failed = failed || batchFailed
		w.syncMu.Release(1)
		if err != nil {
			cur.job, cur.reviewJob, cur.comment = prevJob, prevReview, prevComment // replay the interrupted batch
			return fmt.Errorf("push: %w", classifySyncDeadline(ctx, err))
		}
		if stats.Jobs == 0 && stats.Reviews == 0 && stats.Responses == 0 && ((cur.job == prevJob && cur.reviewJob == prevReview && cur.comment == prevComment && len(cur.refusedComments) == prevRefused) || batchFailed) {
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
		if parent.Err() != nil {
			return parent.Err()
		}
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
	progress, err := w.db.GetOrCreateSyncStateValue(storage.JobIdentitySourceBackfill, func() (string, error) { return "0:", nil })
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
			AND j.uuid IS NOT NULL AND r.identity_source != '' AND NOT `+placeholderSQL+`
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
			_, err := w.db.ExecContext(ctx, `UPDATE sync_state SET value = ? WHERE key = ? AND value = ?`, generation+":done", storage.JobIdentitySourceBackfill, progress)
			return err
		}
		batch := &pgx.Batch{}
		for _, j := range jobs {
			batch.Queue(`UPDATE review_jobs j SET repo_identity_source = $1, updated_at = clock_timestamp()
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
		result, err := w.db.ExecContext(ctx, `UPDATE sync_state SET value = ? WHERE key = ? AND value = ?`, next, storage.JobIdentitySourceBackfill, progress)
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

const maxPushBatches = 20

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
	job, reviewJob        int64
	acknowledged          int
	comment               int64
	commentsStarted       bool
	includeOtherMachines  bool
	failedJobs            map[int64]struct{}
	refusedComments       map[int64]struct{}
	refusedExperimentDefs map[string]struct{}
	assignmentCursor      *storage.ExperimentAssignmentCursor
	unsentJobs            map[int64]JobSyncMark // populated for manual syncs
	unsentReviews         map[int64]string      // populated for manual syncs
	repoIDs               map[string]int64      // 0 marks a repository PostgreSQL rejected
	commitIDs             map[pgCommitKey]int64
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
	var definitions []storage.SyncableExperimentDefinition
	if cur.includeOtherMachines {
		definitions, err = w.db.GetAllExperimentDefinitionsToSync()
	} else {
		definitions, err = w.db.GetExperimentDefinitionsToSync(machineID)
	}
	if err != nil {
		return stats, fmt.Errorf("get experiment definitions to sync: %w", err)
	}
	if cur.refusedExperimentDefs == nil {
		cur.refusedExperimentDefs = make(map[string]struct{})
	}
	for _, definition := range definitions {
		if _, refused := cur.refusedExperimentDefs[definition.ExperimentID]; refused {
			continue
		}
		if err := pool.UpsertExperimentDefinition(ctx, definition); err != nil {
			if syncDataError(err) {
				cur.refusedExperimentDefs[definition.ExperimentID] = struct{}{}
				if w.passError == nil {
					w.passError = &syncSourceError{err}
				}
				log.Printf("Sync: experiment definition %s refused: %v", definition.ExperimentID, err)
				continue
			}
			return stats, fmt.Errorf("push experiment definition %s: %w", definition.ExperimentID, &syncSourceError{err})
		}
		if err := w.db.MarkExperimentDefinitionSynced(definition.ExperimentID); err != nil {
			return stats, fmt.Errorf("mark experiment definition synced: %w", err)
		}
	}

	// Push jobs - need to resolve repo/commit IDs first, then batch insert
	var jobs []SyncableJob
	if !cur.commentsStarted {
		if cur.includeOtherMachines {
			jobs, err = jobsToSyncAllMachines(w.db, machineID, cur.job, syncBatchSize)
		} else {
			jobs, err = jobsToSync(w.db, machineID, cur.job, syncBatchSize)
		}
		if err != nil {
			return stats, fmt.Errorf("get jobs to sync: %w", err)
		}
	}

	if cur.refusedComments == nil {
		cur.refusedComments = make(map[int64]struct{})
	}
	if cur.unsentJobs != nil {
		for _, job := range jobs {
			cur.unsentJobs[job.ID] = NewJobSyncMark(job)
		}
	}
	if len(jobs) > 0 {
		cur.job = jobs[len(jobs)-1].ID
		if cur.includeOtherMachines {
			if cur.failedJobs == nil {
				cur.failedJobs = make(map[int64]struct{})
			}
			for _, job := range jobs {
				cur.failedJobs[job.ID] = struct{}{}
			}
		}
		preparedJobs := w.prepareJobs(ctx, pool, cur, machineID, jobs)

		// Batch insert jobs
		if len(preparedJobs) > 0 {
			var processed, inserted []bool
			var err error
			if cur.includeOtherMachines {
				processed, inserted, err = pool.BatchInsertJobsIfMissing(ctx, preparedJobs)
			} else {
				processed, err = pool.BatchUpsertJobs(ctx, preparedJobs)
				inserted = processed
			}
			if err != nil {
				if !syncDataError(err) || w.passError == nil {
					w.passError = &syncSourceError{err}
				}
				log.Printf("Sync: batch upsert jobs error: %v", err)
			}

			// Only mark successfully synced jobs. Carry each job's pushed
			// snapshot so MarkJobsSynced skips rows changed since (a token-usage
			// capture that lands after the job went terminal, or an attempt reset
			// in the same second). In insert-only push-all mode, only rows
			// actually added to PostgreSQL are marked synced; skipped rows keep
			// their local state.
			var syncedMarks []JobSyncMark
			for i, ok := range processed {
				if !ok {
					continue
				}
				if cur.includeOtherMachines {
					delete(cur.failedJobs, preparedJobs[i].Job.ID)
					if !inserted[i] {
						continue
					}
				}
				delete(cur.unsentJobs, preparedJobs[i].Job.ID)
				syncedMarks = append(syncedMarks, NewJobSyncMark(preparedJobs[i].Job))
				stats.Jobs++
			}
			if len(syncedMarks) > 0 {
				if err := MarkJobsSynced(w.db, syncedMarks); err != nil {
					log.Printf("Sync: failed to mark jobs synced: %v", err)
				}
			}
		}
	}

	if err := w.pushExperimentAssignments(ctx, pool, cur, machineID); err != nil {
		return stats, err
	}

	// Push reviews - batch operation
	// Keep edited reviews of higher, already-synced jobs from moving the
	// cursor past jobs that will upload later in this pass.
	throughJobID := int64(math.MaxInt64)
	if len(jobs) == syncBatchSize {
		throughJobID = cur.job
	}
	var reviews []SyncableReview
	if cur.includeOtherMachines {
		reviews, err = reviewsToSyncAllMachines(w.db, machineID, cur.reviewJob, throughJobID, syncBatchSize)
	} else {
		reviews, err = reviewsToSync(w.db, machineID, cur.reviewJob, throughJobID, syncBatchSize)
	}
	if err != nil {
		return stats, fmt.Errorf("get reviews to sync: %w", err)
	}

	cur.advanceReviews(reviews, throughJobID)
	if cur.unsentReviews != nil {
		for _, review := range reviews {
			cur.unsentReviews[review.ID] = review.UpdatedAtRaw
		}
	}
	if cur.includeOtherMachines && len(cur.failedJobs) > 0 {
		filtered := reviews[:0]
		for _, review := range reviews {
			if _, failed := cur.failedJobs[review.JobID]; !failed {
				filtered = append(filtered, review)
			}
		}
		reviews = filtered
	}
	if len(reviews) > 0 {
		var processed, inserted []bool
		var err error
		if cur.includeOtherMachines {
			processed, inserted, err = pool.BatchInsertReviewsIfMissing(ctx, reviews)
		} else {
			processed, err = pool.BatchUpsertReviews(ctx, reviews)
			inserted = processed
		}
		if err != nil {
			return stats, fmt.Errorf("batch upsert reviews: %w", &syncSourceError{err})
		}

		// Only mark successfully synced reviews. In insert-only push-all mode,
		// only rows actually added to PostgreSQL are marked synced; skipped
		// rows keep their local state.
		var syncedReviews []SyncableReview
		var syncedReviewUUIDs []string
		for i, ok := range processed {
			if !ok {
				continue
			}
			if cur.includeOtherMachines && !inserted[i] {
				continue
			}
			delete(cur.unsentReviews, reviews[i].ID)
			syncedReviews = append(syncedReviews, reviews[i])
			syncedReviewUUIDs = append(syncedReviewUUIDs, reviews[i].UUID.String()) //nolint:forbidigo // search sidecar keys reviews by TEXT UUID
			stats.Reviews++
		}
		if len(syncedReviews) > 0 {
			if err := MarkReviewsSynced(w.db, syncedReviews); err != nil {
				log.Printf("Sync: failed to mark reviews synced: %v", err)
			}
		}
		w.notifyAfterReviewPush(syncedReviewUUIDs)
	}

	// Finish scanning jobs before comments so a newly synced parent cannot
	// make an earlier comment eligible behind the cursor.
	if len(jobs) > 0 {
		return stats, nil
	}
	cur.commentsStarted = true

	var rows []SyncableResponse
	if cur.includeOtherMachines {
		rows, err = commentsToSyncAllMachines(w.db, cur.comment, syncBatchSize)
	} else {
		rows, err = commentsToSync(w.db, machineID, cur.comment, syncBatchSize)
	}
	if err != nil {
		return stats, fmt.Errorf("get comments to sync: %w", err)
	}
	var responses []SyncableResponse
	for _, response := range rows {
		cur.comment = response.ID
		if _, refused := cur.refusedComments[response.ID]; refused {
			continue
		}
		if cur.includeOtherMachines {
			if _, failed := cur.failedJobs[response.JobID]; failed {
				continue
			}
		}
		responses = append(responses, response)
		if len(responses) == syncBatchSize {
			break
		}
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
		var syncedResponses []SyncableResponse
		for i, ok := range success {
			if ok {
				syncedResponses = append(syncedResponses, responses[i])
				stats.Responses++
			} else if syncDataError(err) {
				cur.refusedComments[responses[i].ID] = struct{}{}
			}
		}
		if len(syncedResponses) > 0 {
			if err := MarkCommentsSynced(w.db, syncedResponses); err != nil {
				log.Printf("Sync: failed to mark comments synced: %v", err)
			}
		}
	}

	return stats, nil
}

// pushExperimentAssignments uploads every unsynced assignment, oldest first.
// Rows PostgreSQL refuses for data/conflict reasons are logged and skipped so
// unrelated assignments, reviews, comments, and pulls continue.
func (w *SyncWorker) pushExperimentAssignments(ctx context.Context, pool *PgPool, cur *pushCursor, machineID uuid.UUID) error {
	for {
		var (
			assignments []storage.SyncableExperimentAssignment
			nextCursor  *storage.ExperimentAssignmentCursor
			err         error
		)
		if cur.includeOtherMachines {
			assignments, nextCursor, err = w.db.GetAllExperimentAssignmentsToSyncAfter(ctx, cur.assignmentCursor, syncBatchSize)
		} else {
			assignments, nextCursor, err = w.db.GetExperimentAssignmentsToSyncAfter(ctx, machineID, cur.assignmentCursor, syncBatchSize)
		}
		if err != nil {
			return fmt.Errorf("get experiment assignments to sync: %w", err)
		}
		if len(assignments) == 0 {
			return nil
		}
		remaining := make([]storage.SyncableExperimentAssignment, 0, len(assignments))
		for _, assignment := range assignments {
			if _, refused := cur.refusedExperimentDefs[assignment.ExperimentID]; refused {
				log.Printf("Sync: skipping experiment assignment %s/%s for refused definition %s",
					assignment.ReviewUnitKind, assignment.ReviewUnitUUID, assignment.ExperimentID)
				continue
			}
			remaining = append(remaining, assignment)
		}
		for len(remaining) > 0 {
			stored, pushErr := pool.UpsertExperimentAssignments(ctx, remaining)
			// Record committed rows even when the pass deadline has just expired.
			if _, err := w.db.MarkExperimentAssignmentsSynced(context.WithoutCancel(ctx), remaining[:stored]); err != nil {
				return fmt.Errorf("mark experiment assignments synced: %w", err)
			}
			if pushErr == nil {
				break
			}
			if stored >= len(remaining) {
				return fmt.Errorf("push experiment assignments: %w", &syncSourceError{pushErr})
			}
			refused := remaining[stored]
			if !syncDataError(pushErr) {
				return fmt.Errorf("push experiment assignment %s/%s: %w",
					refused.ReviewUnitKind, refused.ReviewUnitUUID, &syncSourceError{pushErr})
			}
			if w.passError == nil {
				w.passError = &syncSourceError{pushErr}
			}
			log.Printf("Sync: experiment assignment %s/%s refused: %v",
				refused.ReviewUnitKind, refused.ReviewUnitUUID, pushErr)
			remaining = remaining[stored+1:]
		}
		cur.assignmentCursor = nextCursor
		if len(assignments) < syncBatchSize {
			return nil
		}
	}
}

func uploadFailureMessage(err error) string {
	if syncFailureReason(err) == "other" {
		return "PostgreSQL refused the upload; see daemon log"
	}
	return syncConnectMessage(err)
}

func (w *SyncWorker) uploadsRemaining(machineID uuid.UUID, cur *pushCursor) (bool, error) {
	var jobs []SyncableJob
	var err error
	if cur.includeOtherMachines {
		jobs, err = jobsToSyncAllMachines(w.db, machineID, 0, len(cur.unsentJobs)+1)
	} else {
		jobs, err = jobsToSync(w.db, machineID, 0, len(cur.unsentJobs)+1)
	}
	if err != nil {
		return false, err
	}
	for _, job := range jobs {
		if previous, found := cur.unsentJobs[job.ID]; !found || previous != NewJobSyncMark(job) {
			return true, nil
		}
	}
	var reviews []SyncableReview
	if cur.includeOtherMachines {
		reviews, err = reviewsToSyncAllMachines(w.db, machineID, 0, math.MaxInt64, len(cur.unsentReviews)+1)
	} else {
		reviews, err = reviewsToSync(w.db, machineID, 0, math.MaxInt64, len(cur.unsentReviews)+1)
	}
	if err != nil {
		return false, err
	}
	for _, review := range reviews {
		if previous, found := cur.unsentReviews[review.ID]; !found || previous != review.UpdatedAtRaw {
			return true, nil
		}
	}
	var comments []SyncableResponse
	if cur.includeOtherMachines {
		comments, err = commentsToSyncAllMachines(w.db, 0, len(cur.refusedComments)+1)
	} else {
		comments, err = GetCommentsToSync(w.db, machineID, len(cur.refusedComments)+1)
	}
	if err != nil {
		return false, err
	}
	for _, comment := range comments {
		if _, found := cur.refusedComments[comment.ID]; !found {
			return true, nil
		}
	}
	return false, nil
}

// prepareJobs resolves PostgreSQL repo and commit IDs. The cursor remembers each
// result, so a replayed batch skips lookups that already answered.
func (w *SyncWorker) prepareJobs(ctx context.Context, pool *PgPool, cur *pushCursor, machineID uuid.UUID, jobs []SyncableJob) []JobWithPgIDs {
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
	conflictingDefs := make(map[string]struct{})
	for _, definition := range definitions {
		if err := w.db.UpsertPulledExperimentDefinition(ctx, definition); err != nil {
			if errors.Is(err, storage.ErrExperimentDefinitionConflict) {
				conflictingDefs[definition.ExperimentID] = struct{}{}
				log.Printf("Sync: skipping conflicting pulled experiment definition %s: %v", definition.ExperimentID, err)
				continue
			}
			return stats, fmt.Errorf("store experiment definition %s: %w", definition.ExperimentID, err)
		}
	}

	session, err := newPullSession(ctx, w.db)
	if err != nil {
		return stats, err
	}
	defer session.close()
	session.notify = w.notifyAfterPullWrite

	if !w.sourcesChecked {
		if err := w.recoverPlaceholderSources(ctx, pool, session); err != nil {
			return stats, fmt.Errorf("recover synced repository identities: %w", err)
		}
		w.sourcesChecked = true
	}

	if err := pullCursorPages(ctx, w, session, SyncStateLastJobCursor, "jobs", timestampIDCursors,
		func(cursor string) ([]PulledJob, string, error) {
			return pool.PullJobs(ctx, machineID, cursor, pullPageSize)
		},
		func(j PulledJob) error {
			if err := w.pullJob(ctx, session, j); err != nil {
				return fmt.Errorf("pull job %s: %w", j.UUID, err)
			}
			stats.Jobs++
			return nil
		}); err != nil {
		return stats, err
	}

	if err := pullCursorPages(ctx, w, session, SyncStateLastExperimentAssignmentCursor, "experiment assignments", timestampIDCursors,
		func(cursor string) ([]storage.SyncableExperimentAssignment, string, error) {
			return pool.PullExperimentAssignments(ctx, machineID, cursor, pullPageSize)
		},
		func(assignment storage.SyncableExperimentAssignment) error {
			if _, conflicted := conflictingDefs[assignment.ExperimentID]; conflicted {
				log.Printf("Sync: skipping pulled experiment assignment %s/%s for conflicting definition %s",
					assignment.ReviewUnitKind, assignment.ReviewUnitUUID, assignment.ExperimentID)
				return nil
			}
			if err := session.begin(ctx, false); err != nil {
				return err
			}
			err := session.upsertPulledExperimentAssignment(ctx, assignment)
			if errors.Is(err, errSyncRowRejected) {
				// upsertPulledExperimentAssignment validates and checks conflicts
				// before writing, so the active page transaction stays intact.
				log.Printf("Sync: skipping conflicting pulled experiment assignment %s/%s: %v",
					assignment.ReviewUnitKind, assignment.ReviewUnitUUID, err)
				return nil
			}
			if err := session.finishRow(false, err); err != nil {
				return fmt.Errorf("store experiment assignment %s/%s: %w",
					assignment.ReviewUnitKind, assignment.ReviewUnitUUID, err)
			}
			return nil
		}); err != nil {
		return stats, err
	}

	// Pull reviews only for jobs we have locally, including those just pulled.
	knownJobUUIDs, err := GetKnownJobUUIDs(ctx, w.db)
	if err != nil {
		return stats, fmt.Errorf("get known job UUIDs: %w", err)
	}
	if err := pullCursorPages(ctx, w, session, SyncStateLastReviewCursor, "reviews", timestampIDCursors,
		func(cursor string) ([]PulledReview, string, error) {
			return pool.PullReviews(ctx, machineID, knownJobUUIDs, cursor, pullPageSize)
		},
		func(r PulledReview) error {
			if err := w.pullReview(ctx, session, r); err != nil {
				return fmt.Errorf("pull review %s: %w", r.UUID, err)
			}
			stats.Reviews++
			return nil
		}); err != nil {
		return stats, err
	}

	if err := pullCursorPages(ctx, w, session, SyncStateLastResponseID, "responses", responseCursors,
		func(cursor string) ([]PulledResponse, string, error) {
			return pool.PullResponses(ctx, machineID, cursor, pullPageSize)
		},
		func(r PulledResponse) error {
			if err := w.pullResponse(ctx, session, r); err != nil {
				return fmt.Errorf("pull response %s: %w", r.UUID, err)
			}
			stats.Responses++
			return nil
		}); err != nil {
		return stats, err
	}

	if stats.Jobs > 0 || stats.Reviews > 0 || stats.Responses > 0 {
		log.Printf("Sync: pulled %d jobs, %d reviews, %d responses", stats.Jobs, stats.Reviews, stats.Responses)
	}

	return stats, nil
}

// pullPageSize is the number of rows each PostgreSQL pull page requests.
const pullPageSize = 100

// pullCursorPages applies every page pulled after the cursor stored under key.
// Save the cursor with the final batch so a row that fails to apply
// leaves the cursor in place and the next sync retries it. cursors maps the
// stored cursor to the query cursor and the lowest cursor it may save.
func pullCursorPages[T any](
	ctx context.Context, w *SyncWorker, session *pullSession, key, name string,
	cursors func(stored string) (query, floor string),
	fetch func(cursor string) ([]T, string, error),
	apply func(T) error,
) error {
	stored, err := w.db.GetSyncState(key)
	if err != nil {
		return fmt.Errorf("get %s cursor: %w", name, err)
	}
	cursor, maxCursor := cursors(stored)
	for {
		rows, next, err := fetch(cursor)
		if err != nil {
			return fmt.Errorf("pull %s: %w", name, &syncSourceError{err})
		}
		if len(rows) == 0 {
			return nil
		}
		for _, row := range rows {
			if err := apply(row); err != nil {
				return err
			}
		}
		cursor = next
		maxCursor = maxTimestampIDCursor(maxCursor, next)
		if err := storage.SetSyncState(ctx, session.conn, key, maxCursor); err != nil {
			return fmt.Errorf("save %s cursor: %w", name, err)
		}
		if err := session.commit(ctx); err != nil {
			return fmt.Errorf("save %s: %w", name, err)
		}
		if len(rows) < pullPageSize {
			return nil
		}
	}
}

func timestampIDCursors(stored string) (query, floor string) {
	return rewindTimestampIDCursor(stored, syncCursorLookback()), stored
}

// responseCursors re-reads from the beginning once when the stored cursor
// predates timestamp cursors, so lower-ID late commits are not stranded.
func responseCursors(stored string) (query, floor string) {
	return rewindResponseCursor(stored, syncCursorLookback()), responseCursorForMax(stored)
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

// Older clients discarded the source on placeholder creation. These jobs may
// already be behind the pull cursor. Read only the missing metadata once per
// worker, before incremental sync takes over.
func (w *SyncWorker) recoverPlaceholderSources(ctx context.Context, pool *PgPool, s *pullSession) error {
	rows, err := w.db.QueryContext(ctx, `SELECT identity FROM repos
		WHERE `+placeholderSQL+` AND identity_source = ''`)
	if err != nil {
		return err
	}
	defer rows.Close()
	var missing []string
	for rows.Next() {
		var value string
		if err := rows.Scan(&value); err != nil {
			return err
		}
		missing = append(missing, value)
	}
	if err := rows.Err(); err != nil || len(missing) == 0 {
		return err
	}

	remote, err := pool.pool.Query(ctx, `SELECT r.identity, MIN(j.repo_identity_source)
		FROM repos r JOIN review_jobs j ON j.repo_id = r.id
		WHERE r.identity = ANY($1) AND j.repo_identity_source IN ('remote', 'explicit')
		GROUP BY r.identity HAVING COUNT(DISTINCT j.repo_identity_source) = 1`, missing)
	if err != nil {
		return &syncSourceError{err}
	}
	identities, err := pgx.CollectRows(remote, func(row pgx.CollectableRow) (storage.RepoIdentity, error) {
		var id storage.RepoIdentity
		err := row.Scan(&id.Value, &id.Source)
		return id, err
	})
	if err != nil {
		return &syncSourceError{err}
	}
	for i, id := range identities {
		if i > 0 && i%pullPageSize == 0 {
			if err := s.commit(ctx); err != nil {
				return err
			}
		}
		if err := s.begin(ctx, false); err != nil {
			return err
		}
		_, err := s.observePlaceholder(ctx, id)
		if err := s.finishRow(false, err); err != nil {
			return err
		}
	}
	return s.commit(ctx)
}

// pullJob inserts a pulled job into SQLite, creating repo/commit as needed
func (w *SyncWorker) pullJob(ctx context.Context, s *pullSession, j PulledJob) error {
	if err := s.begin(ctx, true); err != nil {
		return err
	}
	var owner int64
	err := s.queryRow(ctx, `SELECT repo_id FROM review_jobs WHERE uuid = ?`, j.UUID).Scan(&owner)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return s.finishRow(false, fmt.Errorf("find job owner: %w", err))
	}
	repoID, err := s.resolvePulledRepo(ctx, storage.NewRepoIdentity(j.RepoIdentity, j.RepoIdentitySource), owner)
	if err != nil {
		return s.finishRow(false, fmt.Errorf("get or create repo: %w", err))
	}

	// Get or create commit if we have one
	var commitID *int64
	if j.CommitSHA != "" {
		id, changed, err := s.getOrCreateCommitByRepoAndSHA(ctx, repoID, j.CommitSHA, j.CommitAuthor, j.CommitSubject, j.CommitTimestamp)
		if err != nil {
			return s.finishRow(false, fmt.Errorf("get or create commit: %w", err))
		}
		commitID = &id
		s.changed = s.changed || changed
	}

	changed, err := s.upsertPulledJob(ctx, j, repoID, commitID)
	return s.finishRow(changed, err)
}

func (w *SyncWorker) pullReview(ctx context.Context, s *pullSession, review PulledReview) error {
	if err := s.begin(ctx, false); err != nil {
		return err
	}
	changed, err := s.upsertPulledReview(ctx, review)
	return s.finishRow(changed, err)
}

func (w *SyncWorker) pullResponse(ctx context.Context, s *pullSession, response PulledResponse) error {
	if err := s.begin(ctx, false); err != nil {
		return err
	}
	changed, err := s.upsertPulledResponse(ctx, response)
	return s.finishRow(changed, err)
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
