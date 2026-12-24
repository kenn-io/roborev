package daemon

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"uuid"

	"github.com/cenkalti/backoff/v7"
	gitcmd "go.kenn.io/kit/git/cmd"
	gitrepo "go.kenn.io/kit/git/repo"
	gitworktree "go.kenn.io/kit/git/worktree"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/backfill"
	"go.kenn.io/roborev/internal/config"
	gitpkg "go.kenn.io/roborev/internal/git"
	"go.kenn.io/roborev/internal/goalreview"
	"go.kenn.io/roborev/internal/kata"
	"go.kenn.io/roborev/internal/proctrack"
	"go.kenn.io/roborev/internal/prompt"
	"go.kenn.io/roborev/internal/rebuttal"
	"go.kenn.io/roborev/internal/review"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/tokens"
	"go.kenn.io/roborev/pkg/structuredreview"
)

const (
	workerClaimingJobID          = -1
	agentTimeoutErrorPrefix      = "agent timeout after"
	tokenUsageIndexRetryWindow   = 3 * time.Second
	tokenUsageIndexRetryInterval = 500 * time.Millisecond
)

type runningJobCancellation struct {
	cancel                context.CancelFunc
	deadline              time.Time
	callerBroadcastsEvent bool
	// memoryBreach reports the attempt's memory-limit breach while user
	// cancellation and interrupt shutdown have not ended the attempt.
	memoryBreach func() *proctrack.Breach
}

// WorkerPool manages a pool of review workers
type WorkerPool struct {
	db                   *storage.DB
	cfgGetter            ConfigGetter
	ciGitEnv             func(string) []string
	ciCheckUpstream      string
	ciCheck              func(context.Context, *storage.ReviewJob, ciCheckConfig, structuredreview.Document, []string, io.Writer) (structuredreview.Document, error)
	broadcaster          Broadcaster
	errorLog             *ErrorLog
	activityLog          *ActivityLog
	budgetRouter         *BudgetRouter
	captureSetupFinished func()
	// archiveClient is replaced by tests; nil uses the Kata CLI.
	archiveClient func(string) kata.RubricArchiver

	// workersMu guards numWorkers, liveWorkers, claimCancels, started, and
	// stopped so a resize never adds to wg after Stop has begun waiting on it.
	workersMu     sync.Mutex
	numWorkers    int              // target pool size; workers with id >= numWorkers retire
	liveWorkers   map[int]struct{} // worker ids whose goroutines are running
	claimCancels  map[int]context.CancelFunc
	started       bool
	stopped       bool
	activeWorkers atomic.Int32
	stopCh        chan struct{}
	stopCtx       context.Context //nolint:containedctx // pool lifetime; Stop cancels blocked claims
	stopCancel    context.CancelFunc
	readyCh       chan struct{} // closed after wg.Add in Start
	startOnce     sync.Once
	stopOnce      sync.Once
	wg            sync.WaitGroup

	// Track running jobs for cancellation
	runningJobs    map[int64]runningJobCancellation
	workerJobs     map[string]int64 // worker ID -> claimed job ID or workerClaimingJobID
	pendingCancels map[int64]bool   // job ID -> whether the caller broadcasts the event
	// updateInterruptTargets records attempts that must unwind without normal
	// cancellation, retry, failover, hook, or panel-completion side effects.
	// The daemon's update lease owns the lifetime of this set.
	updateInterruptTargets map[int64]struct{}
	failedUpdateRequeues   map[int64]string
	runningJobsMu          sync.Mutex
	scheduledYieldMu       sync.Mutex
	// attemptTransitionsMu linearizes update-target registration and HTTP
	// cancellation ownership publication with attempt-scoped transitions.
	attemptTransitionsMu sync.RWMutex

	// Agent cooldowns for quota exhaustion
	agentCooldowns   map[string]time.Time // agent name -> expiry
	agentCooldownsMu sync.RWMutex

	// classify is the rate-limit/quota classifier. Defaults to
	// agent.ClassifyLimit; tests substitute a stub by setting this
	// field directly after construction (test-only access).
	classify agent.LimitClassifier

	// tokenUsageFetcher looks up captured session usage and returns
	// tokens.ErrSessionWithoutUsage for a session the provider has with no
	// usage. Nil uses the configured tokens.LookupSessionUsage path; tests
	// substitute a deterministic fetcher.
	tokenUsageFetcher      func(context.Context, string) (*tokens.Usage, error)
	tokenUsageBatchFetcher func(context.Context, []string) (map[string]tokens.SessionUsageResult, error)
	// tokenUsageIndexRetryWindow and tokenUsageIndexRetryInterval bound the
	// fresh-session indexing retry. Tests shorten both values.
	tokenUsageIndexRetryWindow   time.Duration
	tokenUsageIndexRetryInterval time.Duration
	tokenCostRetryCh             chan int64
	wakeMu                       sync.Mutex
	wakeCh                       chan struct{} // closed and replaced by wake
	tokenCostScanInterval        time.Duration
	tokenCostRetryInterval       time.Duration
	tokenCostPageSize            int
	tokenCostImmediateAttempts   int
	tokenCostPendingLimit        int
	tokenCostMaxCandidateAge     time.Duration
	tokenUsageLogScanInterval    time.Duration
	tokenUsageLogPageSize        int

	// Output capture for tail command
	outputBuffers *OutputBuffer

	// retryBackoff is the delay applied to requeued jobs before they
	// become claimable again. Stored on the job (via retry_not_before)
	// so any worker — not just the one that failed — honors it. Prevents
	// rapid concurrent agent startups racing on shared state (notably
	// opencode's sqlite WAL, where PRAGMA wal_checkpoint(PASSIVE) fails
	// when a prior crashed instance left the WAL mid-write).
	retryBackoff time.Duration

	// Test hooks for deterministic synchronization (nil in production)
	testHookAfterSecondCheck    func()           // Called after second runningJobs check, before second DB lookup
	testHookCooldownLockUpgrade func()           // Called between RUnlock and Lock in isAgentCoolingDown
	goalReviewRunner            goalReviewRunner // Test-only schema adapter; nil in production.
}

// NewWorkerPool creates a new worker pool
func NewWorkerPool(db *storage.DB, cfgGetter ConfigGetter, numWorkers int, broadcaster Broadcaster, errorLog *ErrorLog, activityLog *ActivityLog) *WorkerPool {
	stopCtx, stopCancel := context.WithCancel(context.Background())
	pool := &WorkerPool{
		db:                           db,
		cfgGetter:                    cfgGetter,
		broadcaster:                  broadcaster,
		errorLog:                     errorLog,
		activityLog:                  activityLog,
		numWorkers:                   numWorkers,
		liveWorkers:                  make(map[int]struct{}),
		claimCancels:                 make(map[int]context.CancelFunc),
		stopCh:                       make(chan struct{}),
		stopCtx:                      stopCtx,
		stopCancel:                   stopCancel,
		readyCh:                      make(chan struct{}),
		runningJobs:                  make(map[int64]runningJobCancellation),
		workerJobs:                   make(map[string]int64),
		pendingCancels:               make(map[int64]bool),
		updateInterruptTargets:       make(map[int64]struct{}),
		failedUpdateRequeues:         make(map[int64]string),
		agentCooldowns:               make(map[string]time.Time),
		outputBuffers:                NewOutputBuffer(512*1024, 4*1024*1024), // 512KB/job, 4MB total
		classify:                     agent.ClassifyLimit,
		retryBackoff:                 2 * time.Second,
		tokenUsageIndexRetryWindow:   tokenUsageIndexRetryWindow,
		tokenUsageIndexRetryInterval: tokenUsageIndexRetryInterval,
		tokenCostRetryCh:             make(chan int64, tokenCostRetryBufferSize),
		wakeCh:                       make(chan struct{}),
		tokenCostScanInterval:        tokenCostScanInterval,
		tokenCostRetryInterval:       tokenCostRetryInterval,
		tokenCostPageSize:            tokenCostPageSize,
		tokenCostImmediateAttempts:   tokenCostImmediateAttempts,
		tokenCostPendingLimit:        tokenCostRetryBufferSize,
		tokenCostMaxCandidateAge:     tokenCostMaxCandidateAge,
		tokenUsageLogScanInterval:    tokenUsageLogScanInterval,
		tokenUsageLogPageSize:        tokenUsageLogPageSize,
	}
	if db != nil && broadcaster != nil {
		db.SetUsageStoredListener(func(jobID int64) {
			// The write has committed and has no caller context to retain.
			job, err := db.GetJobMetadataContext(context.Background(), jobID)
			if err != nil {
				log.Printf("read job metadata after usage update: %v", err)
				return
			}
			event := eventForJob("review.updated", job, jobID)
			event.SuppressHooks = true
			event.StreamOnly = true
			broadcaster.Broadcast(event)
		})
	}
	pool.budgetRouter = NewBudgetRouter(db, pool.isAgentCoolingDown)
	return pool
}

// pollQueue wakes idle workers when a job has become claimable without a
// wake: a retry delay expired, a session or synthesis was released, a pause
// or drain was cleared, or another path inserted a job directly. One probe
// for the pool replaces a claim check per idle worker.
func (wp *WorkerPool) pollQueue() {
	claimable, err := wp.db.HasClaimableJob(wp.stopCtx)
	if err != nil {
		if wp.stopCtx.Err() == nil {
			wp.noteClaimError("pool", err)
		}
		wp.balanceScheduledWork()
		return
	}
	if claimable {
		wp.wake()
		return
	}
	wp.balanceScheduledWork()
}

// wake prompts every idle worker to check for newly claimable jobs.
func (wp *WorkerPool) wake() {
	wp.balanceScheduledWork()
	wp.wakeMu.Lock()
	defer wp.wakeMu.Unlock()
	close(wp.wakeCh)
	wp.wakeCh = make(chan struct{})
}

// wakeSignal returns a channel that the next wake closes. Workers fetch it
// before trying to claim so a wake during the claim is not lost.
func (wp *WorkerPool) wakeSignal() <-chan struct{} {
	wp.wakeMu.Lock()
	defer wp.wakeMu.Unlock()
	return wp.wakeCh
}

// Start begins the worker pool. Safe to call multiple times;
// only the first call spawns workers.
func (wp *WorkerPool) Start() {
	wp.startOnce.Do(func() {
		wp.workersMu.Lock()
		defer wp.workersMu.Unlock()
		log.Printf(
			"Starting worker pool with %d workers",
			wp.numWorkers,
		)
		wp.started = true
		wp.wg.Add(1)
		go wp.runTokenCostReconciler()
		wp.wg.Go(func() {
			ticker := time.NewTicker(2 * time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-wp.stopCh:
					return
				case <-ticker.C:
					wp.pollQueue()
				}
			}
		})
		wp.spawnWorkersLocked()
		close(wp.readyCh)
	})
}

// SetMaxWorkers resizes the pool. Growing starts the new workers at once.
// Shrinking retires the highest-numbered workers: an idle worker exits right
// away, and a busy one finishes its current job first.
func (wp *WorkerPool) SetMaxWorkers(n int) {
	n = max(n, 0)
	wp.workersMu.Lock()
	old := wp.numWorkers
	if n == old {
		wp.workersMu.Unlock()
		return
	}
	wp.numWorkers = n
	for id, cancel := range wp.claimCancels {
		if id >= n {
			cancel()
		}
	}
	if wp.started && !wp.stopped {
		wp.spawnWorkersLocked()
	}
	wp.workersMu.Unlock()
	log.Printf("Worker pool resized from %d to %d workers", old, n)
	// Idle workers above the new size are waiting for a wake; let them retire.
	wp.wake()
}

// spawnWorkersLocked starts a goroutine for every worker id below the target
// size that is not already running. The caller holds workersMu.
func (wp *WorkerPool) spawnWorkersLocked() {
	for id := range wp.numWorkers {
		if _, ok := wp.liveWorkers[id]; ok {
			continue
		}
		wp.liveWorkers[id] = struct{}{}
		wp.wg.Go(func() { wp.worker(id) })
	}
}

// beginClaim registers cancellation under the resize lock so shrinking can
// interrupt pending claims and retries without canceling a running job.
// A surplus worker retires instead of starting another claim.
func (wp *WorkerPool) beginClaim(id int) (context.Context, context.CancelFunc) {
	wp.workersMu.Lock()
	defer wp.workersMu.Unlock()
	if id >= wp.numWorkers {
		delete(wp.liveWorkers, id)
		return nil, nil
	}
	ctx, cancel := context.WithCancel(wp.stopCtx)
	wp.claimCancels[id] = cancel
	return ctx, cancel
}

// Stop gracefully shuts down the worker pool. Safe to call multiple times.
func (wp *WorkerPool) Stop() {
	wp.BeginStop()
	// Wait for Start to finish wg.Add before calling Wait.
	// If Start was never called, readyCh stays open and there is nothing to wait
	// for. Any later workers see the closed stopCh and exit immediately.
	select {
	case <-wp.readyCh:
		log.Println("Stopping worker pool...")
		wp.wg.Wait()
		log.Println("Worker pool stopped")
	default:
	}
}

// BeginStop synchronously prevents workers from claiming another job without
// waiting for currently active workers to finish.
func (wp *WorkerPool) BeginStop() {
	wp.stopOnce.Do(func() {
		wp.workersMu.Lock()
		wp.stopped = true
		wp.workersMu.Unlock()
		wp.stopCancel()
		close(wp.stopCh)
	})
}

// ActiveWorkers returns the number of currently active workers
func (wp *WorkerPool) ActiveWorkers() int {
	return int(wp.activeWorkers.Load())
}

// MaxWorkers returns the configured pool size. Right after a shrink, busy
// workers above this size keep running until their current job ends.
func (wp *WorkerPool) MaxWorkers() int {
	wp.workersMu.Lock()
	defer wp.workersMu.Unlock()
	return wp.numWorkers
}

// GetJobOutput returns the current output lines for a job.
func (wp *WorkerPool) GetJobOutput(jobID int64) []OutputLine {
	return wp.outputBuffers.GetLines(jobID)
}

// SubscribeJobOutput returns initial lines and a channel for new output.
// Call cancel when done to unsubscribe.
func (wp *WorkerPool) SubscribeJobOutput(jobID int64) ([]OutputLine, <-chan OutputLine, func()) {
	initial, ch, cancel := wp.outputBuffers.Subscribe(jobID)
	// Close a subscription that raced with attempt teardown. CloseJob removes
	// the live buffer, so a subscriber arriving just afterward can create a new
	// one; the authoritative status check turns that buffer into a closed stream.
	if job, err := wp.db.GetJobByID(jobID); err == nil && job.Status != storage.JobStatusRunning {
		wp.outputBuffers.CloseJob(jobID)
	}
	return initial, ch, cancel
}

// HasJobOutput returns true if there's active output capture for a job.
func (wp *WorkerPool) HasJobOutput(jobID int64) bool {
	return wp.outputBuffers.IsActive(jobID)
}

// balanceScheduledWork releases only the capacity needed by waiting reviews.
func (wp *WorkerPool) balanceScheduledWork() {
	wp.scheduledYieldMu.Lock()
	defer wp.scheduledYieldMu.Unlock()
	wp.workersMu.Lock()
	defer wp.workersMu.Unlock()
	workers := wp.numWorkers
	wp.runningJobsMu.Lock()
	active := make(map[string]int64, workers)
	claimed := 0
	for id := range workers {
		workerID := fmt.Sprintf("worker-%d", id)
		if jobID, ok := wp.workerJobs[workerID]; ok {
			active[workerID] = jobID
			if jobID > 0 {
				claimed++
			}
		}
	}
	wp.runningJobsMu.Unlock()
	if workers <= 0 || claimed < workers {
		return
	}
	demand, err := wp.db.ClaimableForegroundReviews(wp.stopCtx)
	if err != nil {
		log.Printf("find claimable review: %v", err)
		return
	}
	if demand == 0 {
		return
	}
	var running []storage.ReviewJob
	for workerID, id := range active {
		if id <= 0 {
			continue
		}
		job, err := wp.db.GetJobByID(id)
		if err != nil {
			log.Printf("find scheduled job %d: %v", id, err)
			return
		}
		if job.Source != storage.JobSourceScheduled || job.WorkerID != workerID {
			continue
		}
		if job.Status == storage.JobStatusRunning {
			running = append(running, *job)
		} else {
			demand--
		}
	}
	for _, job := range running {
		if demand <= 0 {
			return
		}
		canceled, err := wp.db.CancelScheduledForReview(wp.stopCtx, job.ID, job.WorkerID, job.StartedAtRaw)
		if err != nil {
			log.Printf("cancel scheduled job %d: %v", job.ID, err)
			return
		}
		if canceled {
			wp.CancelJob(job.ID)
			demand--
		}
	}
}

// CancelJob cancels a running job by its ID, killing the subprocess.
// Returns true if the job was canceled or marked for pending cancellation.
// Returns false only if the job doesn't exist or isn't in a cancellable state.
func (wp *WorkerPool) CancelJob(jobID int64) bool {
	return wp.cancelJob(jobID, false)
}

func (wp *WorkerPool) invalidateBudgetSpend() {
	if wp.budgetRouter != nil {
		wp.budgetRouter.Invalidate()
	}
}

func (wp *WorkerPool) cancelAccepted() bool {
	wp.invalidateBudgetSpend()
	return true
}

// cancelJob records whether another layer owns the terminal event. Direct
// worker-pool callers use CancelJob and leave the event to the worker.
func (wp *WorkerPool) cancelJob(jobID int64, callerBroadcastsEvent bool) bool {
	if cancel, ok := wp.registeredJobCancel(jobID, callerBroadcastsEvent); ok {
		log.Printf("Canceling job %d", jobID)
		cancel()
		return wp.cancelAccepted()
	}

	// Job not registered yet - check if it's a valid job before marking pending
	// This prevents unbounded growth of pendingCancels for invalid/finished job IDs
	// Note: we release the lock before the DB call to avoid blocking other operations
	job, err := wp.db.GetJobByID(jobID)
	if err != nil {
		// DB error - but job may have registered while we were trying to read
		// Re-check runningJobs before giving up
		if cancel, ok := wp.registeredJobCancel(jobID, callerBroadcastsEvent); ok {
			log.Printf("Canceling job %d (registered during failed DB check)", jobID)
			cancel()
			return wp.cancelAccepted()
		}
		return false
	}

	// Accept jobs that are queued, running, OR canceled-but-claimed (race condition case)
	// When db.CancelJob is called before workerPool.CancelJob, the status becomes 'canceled'
	// but the worker may not have registered yet. We detect this via WorkerID being set.
	if !wp.isJobCancellable(job) {
		return false
	}

	// Re-lock and check if job was registered while we were checking DB
	if cancel, ok := wp.registeredJobCancel(jobID, callerBroadcastsEvent); ok {
		log.Printf("Canceling job %d (registered during DB check)", jobID)
		cancel()
		return wp.cancelAccepted()
	}

	// Test hook: allows tests to register job between second check and final check
	if wp.testHookAfterSecondCheck != nil {
		wp.testHookAfterSecondCheck()
	}

	// Re-verify job is still cancellable before adding to pendingCancels
	// The job may have registered and finished during our DB lookup window
	// Do this outside the lock to avoid blocking other operations
	job, err = wp.db.GetJobByID(jobID)
	if err != nil || !wp.isJobCancellable(job) {
		// Job finished or became non-cancellable - don't add stale entry
		return false
	}

	// Final lock acquisition to set pendingCancels
	wp.runningJobsMu.Lock()

	// Final check if job registered while we did the second DB lookup
	if running, ok := wp.runningJobs[jobID]; ok {
		running.callerBroadcastsEvent = running.callerBroadcastsEvent || callerBroadcastsEvent
		wp.runningJobs[jobID] = running
		wp.runningJobsMu.Unlock()
		log.Printf("Canceling job %d (registered during second DB check)", jobID)
		running.cancel()
		return wp.cancelAccepted()
	}

	// Mark for pending cancellation
	wp.pendingCancels[jobID] = wp.pendingCancels[jobID] || callerBroadcastsEvent
	wp.runningJobsMu.Unlock()
	log.Printf("Job %d not yet registered, marking for pending cancellation", jobID)
	return wp.cancelAccepted()
}

func (wp *WorkerPool) registeredJobCancel(
	jobID int64, callerBroadcastsEvent bool,
) (context.CancelFunc, bool) {
	wp.runningJobsMu.Lock()
	defer wp.runningJobsMu.Unlock()
	running, ok := wp.runningJobs[jobID]
	if !ok {
		return nil, false
	}
	running.callerBroadcastsEvent = running.callerBroadcastsEvent || callerBroadcastsEvent
	wp.runningJobs[jobID] = running
	return running.cancel, true
}

// isJobCancellable returns true if the job is in a state that can be canceled
func (wp *WorkerPool) isJobCancellable(job *storage.ReviewJob) bool {
	return job.Status == storage.JobStatusQueued ||
		job.Status == storage.JobStatusRunning ||
		(job.Status == storage.JobStatusCanceled && job.WorkerID != "")
}

// registerRunningJob tracks a running job for potential cancellation.
// If the job was already marked for cancellation (race condition), it
// immediately cancels it.
func (wp *WorkerPool) registerRunningJob(
	jobID int64, cancel context.CancelFunc, deadline time.Time, memoryBreach func() *proctrack.Breach,
) {
	wp.runningJobsMu.Lock()
	callerBroadcastsEvent, pending := wp.pendingCancels[jobID]
	_, updateInterrupted := wp.updateInterruptTargets[jobID]
	wp.runningJobs[jobID] = runningJobCancellation{
		cancel: cancel, deadline: deadline, callerBroadcastsEvent: callerBroadcastsEvent,
		memoryBreach: memoryBreach,
	}

	// Check if this job was canceled before we registered it
	if pending || updateInterrupted {
		delete(wp.pendingCancels, jobID)
		wp.runningJobsMu.Unlock()
		if updateInterrupted {
			log.Printf("Job %d was targeted by an update, interrupting now", jobID)
		} else {
			log.Printf("Job %d was pending cancellation, canceling now", jobID)
		}
		cancel()
		return
	}
	wp.runningJobsMu.Unlock()
}

// countStalledJobs preserves the 30-minute check for abandoned jobs while
// allowing tracked attempts to use their assigned timeout, even after reloads.
func (wp *WorkerPool) countStalledJobs() (int, error) {
	// Snapshot before the query so a job completing during collection retains
	// its deadline instead of briefly appearing abandoned.
	wp.runningJobsMu.Lock()
	running := maps.Clone(wp.runningJobs)
	wp.runningJobsMu.Unlock()
	ids, err := wp.db.ListStalledJobIDs(30 * time.Minute)
	if err != nil {
		return 0, err
	}
	now := time.Now()
	count := 0
	for _, id := range ids {
		if !now.Before(running[id].deadline) {
			count++
		}
	}
	return count, nil
}

// InterruptJobsForUpdate marks the running attempts as update-owned and
// cancels any that have already registered their contexts. A job that
// registers after this call observes the target in registerRunningJob and is
// canceled there, closing the claim-to-registration race.
func (wp *WorkerPool) InterruptJobsForUpdate(jobIDs []int64) {
	wp.attemptTransitionsMu.Lock()
	defer wp.attemptTransitionsMu.Unlock()
	wp.interruptJobsForUpdateLocked(jobIDs)
}

// interruptJobsForUpdateLocked requires attemptTransitionsMu to be write
// locked. Update preparation holds that lock across the claim gate, running-job
// snapshot, and target registration so the three operations form one boundary.
func (wp *WorkerPool) interruptJobsForUpdateLocked(jobIDs []int64) {
	cancels := make([]context.CancelFunc, 0, len(jobIDs))
	wp.runningJobsMu.Lock()
	for _, jobID := range jobIDs {
		wp.updateInterruptTargets[jobID] = struct{}{}
		if running, ok := wp.runningJobs[jobID]; ok {
			cancels = append(cancels, running.cancel)
		}
	}
	wp.runningJobsMu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
}

// ClearUpdateInterruptTargets releases attempt markers after the daemon's
// update lease ends. It does not cancel or otherwise mutate jobs.
func (wp *WorkerPool) ClearUpdateInterruptTargets() {
	wp.runningJobsMu.Lock()
	clear(wp.updateInterruptTargets)
	clear(wp.failedUpdateRequeues)
	wp.runningJobsMu.Unlock()
}

// RetryFailedUpdateRequeues retries attempt-scoped transitions that failed
// while workers were unwinding. Callers must wait until the active worker
// count reaches zero so the old attempt cannot resume terminal handling after
// a successful retry.
func (wp *WorkerPool) RetryFailedUpdateRequeues() error {
	wp.runningJobsMu.Lock()
	pending := maps.Clone(wp.failedUpdateRequeues)
	wp.runningJobsMu.Unlock()

	var retryErr error
	for jobID, workerID := range pending {
		_, err := wp.db.RequeueUpdateInterruptedJob(jobID, workerID)
		if err != nil {
			retryErr = errors.Join(retryErr, fmt.Errorf("requeue job %d: %w", jobID, err))
			continue
		}
		wp.runningJobsMu.Lock()
		if wp.failedUpdateRequeues[jobID] == workerID {
			delete(wp.failedUpdateRequeues, jobID)
		}
		wp.runningJobsMu.Unlock()
	}
	return retryErr
}

// handleUpdateInterruption returns an update-owned attempt to the queue without
// consuming a retry or producing terminal side effects. The target marker is
// authoritative even before context cancellation becomes visible. The storage
// transition is guarded by both status and worker ID, so an ordinary user
// cancellation that wins the race is never overwritten.
func (wp *WorkerPool) handleUpdateInterruption(
	_ context.Context, workerID string, job *storage.ReviewJob,
) bool {
	wp.attemptTransitionsMu.RLock()
	defer wp.attemptTransitionsMu.RUnlock()
	return wp.handleUpdateInterruptionLocked(workerID, job)
}

// handleUpdateInterruptionLocked requires attemptTransitionsMu to be read
// locked so target registration cannot race the guarded storage transition.
func (wp *WorkerPool) handleUpdateInterruptionLocked(
	workerID string, job *storage.ReviewJob,
) bool {
	wp.runningJobsMu.Lock()
	_, targeted := wp.updateInterruptTargets[job.ID]
	wp.runningJobsMu.Unlock()
	if !targeted {
		return false
	}
	requeued, err := wp.db.RequeueUpdateInterruptedJob(job.ID, workerID)
	if err != nil {
		log.Printf("[%s] Error requeueing update-interrupted job %d: %v", workerID, job.ID, err)
		wp.runningJobsMu.Lock()
		wp.failedUpdateRequeues[job.ID] = workerID
		wp.runningJobsMu.Unlock()
		// Keep update-owned attempts out of normal failure and cancellation
		// handling even when the immediate transition fails. The row remains
		// running and replacement startup's stale-job recovery requeues it.
		return true
	}
	if requeued {
		log.Printf("[%s] Requeued update-interrupted job %d", workerID, job.ID)
	}
	return requeued
}

// runAttemptTransition guards the claim and its side effects against update
// cutover and sync replacement. It returns true when the transition was skipped.
func (wp *WorkerPool) runAttemptTransition(
	workerID string, job *storage.ReviewJob, transition func(),
) bool {
	wp.attemptTransitionsMu.RLock()
	defer wp.attemptTransitionsMu.RUnlock()
	if wp.handleUpdateInterruptionLocked(workerID, job) {
		return true
	}
	// A memory breach decides the attempt's one outcome, whatever error the
	// agent returned: no retry, failover, or backup agent.
	if b := wp.attemptMemoryBreach(job.ID); b != nil {
		transition = func() {
			wp.failNonRetryableJobLocked(workerID, job, job.Agent, b.Error())
		}
	}
	ran, err := wp.db.RunJobAttempt(job, workerID, transition)
	if err != nil {
		log.Printf("[%s] Job %d: validate attempt: %v", workerID, job.ID, err)
	}
	return !ran
}

func (wp *WorkerPool) attemptMemoryBreach(jobID int64) *proctrack.Breach {
	wp.runningJobsMu.Lock()
	memoryBreach := wp.runningJobs[jobID].memoryBreach
	wp.runningJobsMu.Unlock()
	if memoryBreach == nil {
		return nil
	}
	return memoryBreach()
}

// IsJobPendingCancel reports whether a job is in the pendingCancels set.
// This is intended for use in tests.
func (wp *WorkerPool) IsJobPendingCancel(jobID int64) bool {
	wp.runningJobsMu.Lock()
	defer wp.runningJobsMu.Unlock()
	_, pending := wp.pendingCancels[jobID]
	return pending
}

func (wp *WorkerPool) cancellationEventOwnedByCaller(jobID int64) bool {
	wp.runningJobsMu.Lock()
	defer wp.runningJobsMu.Unlock()
	return wp.runningJobs[jobID].callerBroadcastsEvent
}

func (wp *WorkerPool) ownsJob(workerID string, jobID int64) bool {
	wp.runningJobsMu.Lock()
	defer wp.runningJobsMu.Unlock()
	_, pendingRequeue := wp.failedUpdateRequeues[jobID]
	ownedJobID := wp.workerJobs[workerID]
	return ownedJobID == workerClaimingJobID || ownedJobID == jobID || pendingRequeue
}

func unsafeWorktreeFallback(job *storage.ReviewJob, agentRepoPath string) string {
	if (job.Agentic || agent.AllowUnsafeAgents() || agent.CodexSandboxDisabled()) && !job.IsFixJob() &&
		job.WorktreePath != "" && job.WorktreePath != job.RepoPath && samePath(agentRepoPath, job.RepoPath) {
		return fmt.Sprintf("This job did not run because its worktree is missing or no longer valid: %s", job.WorktreePath)
	}
	return ""
}

// resolveEffectiveRepoPath returns the non-CI checkout a job should run
// against: its worktree when set and still a valid checkout of the same repo,
// otherwise the main repo path.
func resolveEffectiveRepoPath(workerID string, job *storage.ReviewJob) string {
	if job.WorktreePath == "" {
		return job.RepoPath
	}
	if !gitpkg.ValidateWorktreeForRepo(job.WorktreePath, job.RepoPath) {
		log.Printf("[%s] Worktree %s invalid or gone for job %d, using main repo",
			workerID, job.WorktreePath, job.ID)
		return job.RepoPath
	}
	return job.WorktreePath
}

type preparedJobCheckout struct {
	// promptRepoPath is the checkout used for prompt Git reads. Local isolated
	// reviews use the daemon-owned detached checkout here.
	promptRepoPath string
	// configRepoPath is the checkout used to resolve repo-local review policy
	// and configuration. It may be the caller worktree while that checkout is
	// valid, then the main repo if the caller has gone away.
	configRepoPath string
	// agentRepoPath is the checkout used as the agent cwd.
	agentRepoPath string
	// snapshotTarget controls where oversized diff snapshot files are written.
	// Isolated jobs write snapshots into the agent checkout and resolve
	// snapshot_dir from the trusted config checkout.
	snapshotTarget prompt.SnapshotTarget
	// eventWorktreePath is the caller-provided worktree path safe to expose
	// to event consumers and hooks. Internal checkouts must stay private.
	eventWorktreePath   string
	cleanup             func()
	isolatedLocalReview bool
}

func (checkout preparedJobCheckout) resolvedConfigRepoPath() string {
	if checkout.configRepoPath != "" {
		return checkout.configRepoPath
	}
	return checkout.promptRepoPath
}

func cleanupStaleSnapshotsForJob(
	builder *prompt.Builder,
	checkout preparedJobCheckout,
	repoID int64,
) error {
	if checkout.isolatedLocalReview {
		builder = builder.ForRepo(checkout.resolvedConfigRepoPath(), repoID)
	}
	return builder.CleanupStaleSnapshots(prompt.DefaultStaleSnapshotAge)
}

func (wp *WorkerPool) refreshIsolatedReviewConfigPath(
	workerID string,
	checkout preparedJobCheckout,
	job *storage.ReviewJob,
) preparedJobCheckout {
	if !checkout.isolatedLocalReview {
		return checkout
	}
	checkout.configRepoPath = resolveEffectiveRepoPath(workerID, job)
	checkout.snapshotTarget.ConfigRepoPath = checkout.configRepoPath
	return checkout
}

func (wp *WorkerPool) prepareJobCheckout(
	ctx context.Context, workerID string, job *storage.ReviewJob,
	cfg *config.Config,
) (preparedJobCheckout, error) {
	requiresCIWorktree, err := wp.jobRequiresCIExactCheckout(job)
	if err != nil {
		return preparedJobCheckout{}, err
	}
	checkout := preparedJobCheckout{promptRepoPath: job.RepoPath, configRepoPath: job.RepoPath}
	if !requiresCIWorktree {
		repoPath := resolveEffectiveRepoPath(workerID, job)
		checkout.promptRepoPath = repoPath
		checkout.configRepoPath = repoPath
		checkout.agentRepoPath = repoPath
		if job.WorktreePath != "" && repoPath == job.WorktreePath {
			checkout.eventWorktreePath = job.WorktreePath
		}
		// Dirty panels have synthesis jobs with a "dirty" ref, even though
		// IsDirtyJob only identifies the member jobs themselves.
		committedReview := (job.IsReviewJob() || job.IsSynthesisJob()) &&
			!job.IsDirtyJob() && job.GitRef != "dirty"
		if !committedReview {
			return checkout, nil
		}
		exact, err := needsExactCheckout(job, repoPath, cfg)
		if err != nil {
			return preparedJobCheckout{}, err
		}
		if !exact && unsafeWorktreeFallback(job, repoPath) == "" {
			return checkout, nil
		}
		checkout.isolatedLocalReview = true
	}
	// A CI checkout can be a fork's pull request head, so it keeps kit's
	// isolated git config. A local review checks out the user's own commits
	// and needs their credentials and URL rewrites to clone private submodules.
	var setupRunner gitcmd.Runner
	if checkout.isolatedLocalReview {
		setupRunner = gitpkg.UserConfigRunner()
	}
	agentRepoPath, cleanup, err := wp.createExactCheckout(ctx, workerID, job, setupRunner)
	if err != nil {
		return preparedJobCheckout{}, err
	}
	checkout.agentRepoPath = agentRepoPath
	if checkout.isolatedLocalReview {
		checkout.promptRepoPath = agentRepoPath
	}
	checkout.snapshotTarget = prompt.SnapshotTarget{
		RepoPath: agentRepoPath, ConfigRepoPath: checkout.configRepoPath,
	}
	checkout.cleanup = cleanup
	return checkout, nil
}

// buildDirtyPrompt lists earlier reviews from the commit saved at enqueue,
// since HEAD may have moved while the job waited.
func (wp *WorkerPool) buildDirtyPrompt(
	pb *prompt.Builder, job *storage.ReviewJob, contextCount int, minSeverity string,
) (prompt.BuildResult, error) {
	diffContent := ""
	if job.DiffContent != nil {
		diffContent = *job.DiffContent
	}
	savedSHA := ""
	if job.CommitID != nil {
		commit, err := wp.db.GetCommitByID(*job.CommitID)
		if err != nil {
			return prompt.BuildResult{}, fmt.Errorf("get saved commit: %w", err)
		}
		savedSHA = commit.SHA
	}
	return pb.BuildDirtyResult(
		diffContent, job.DirtyFiles, contextCount, job.Agent, job.ReviewType, minSeverity, savedSHA,
	)
}

func (wp *WorkerPool) promptBuilderForJob(
	ctx context.Context,
	checkout preparedJobCheckout,
	job *storage.ReviewJob,
	cfg *config.Config,
) (*prompt.Builder, error) {
	builder := wp.basePromptBuilderForJob(ctx, checkout, job, cfg)
	if job.IsCIReview() && strings.TrimSpace(job.CIBaseBranch) != "" {
		repoConfig, err := loadCIRepoConfigContext(ctx, checkout.resolvedConfigRepoPath())
		if err != nil {
			if !config.IsConfigParseError(err) {
				return nil, fmt.Errorf("load CI review config: %w", err)
			}
			log.Printf("worker: warning: failed to load CI review config: %v", err)
			repoConfig.Config = nil
		}
		builder = builder.WithRepoConfig(
			repoConfig.Config,
			repoConfig.Ref,
		)
	}
	return builder, nil
}

func (wp *WorkerPool) basePromptBuilderForJob(
	ctx context.Context,
	checkout preparedJobCheckout,
	job *storage.ReviewJob,
	cfg *config.Config,
) *prompt.Builder {
	builder := prompt.NewBuilderWithConfig(wp.db, cfg).
		WithContext(ctx).
		ForRepo(checkout.promptRepoPath, job.RepoID).
		WithConfigRepoPath(checkout.resolvedConfigRepoPath()).
		WithStructuredOutput(reviewJobUsesStructuredOutput(job))
	if !job.IsCIReview() {
		builder = builder.WithKataClient(
			kata.NewFromConfig(checkout.resolvedConfigRepoPath(), cfg),
		)
	}
	if !job.IsCIReview() && job.IsReviewJob() && !job.IsDirtyJob() && !job.IsGoalReviewJob() && job.Source != storage.JobSourceRebuttal {
		builder = builder.WithSessionContext()
	}
	return builder
}

// reviewJobUsesStructuredOutput selects the JSON contract for reviews and
// compact jobs. Tasks and fixes retain their own output contracts.
func reviewJobUsesStructuredOutput(job *storage.ReviewJob) bool {
	return job.IsReviewJob() || job.JobType == storage.JobTypeCompact
}

// markAgentInvoked records that an agent is being invoked for this attempt. Call
// it only after all pre-agent gates pass, immediately before the agent runs, so
// a job that fails a gate is never counted as an agent run. This is the synced
// cost-eligibility signal (and stores the command line for TUI display); a
// failed write only under-reports cost, so it is logged, not fatal.
func (wp *WorkerPool) markAgentInvoked(workerID string, job *storage.ReviewJob, a agent.Agent) {
	wp.markAgentInvokedWithCommandLine(workerID, job, a.CommandLine())
}

func (wp *WorkerPool) markAgentInvokedWithCommandLine(workerID string, job *storage.ReviewJob, commandLine string) {
	if err := wp.db.MarkJobAgentInvoked(job.ID, workerID, commandLine); err != nil {
		log.Printf("[%s] Error marking agent invoked for job %d: %v", workerID, job.ID, err)
	}
}

func (wp *WorkerPool) jobRequiresCIExactCheckout(job *storage.ReviewJob) (bool, error) {
	if job == nil || job.PanelRunUUID == nil || job.IsFixJob() {
		return false, nil
	}
	if job.Source == storage.JobSourceCI || job.Source == storage.JobSourceCIBranch {
		return true, nil
	}
	if wp.db == nil {
		return false, nil
	}
	if _, err := wp.db.GetCIPanelByRunUUID(*job.PanelRunUUID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, fmt.Errorf("lookup CI panel run: %w", err)
	}
	return true, nil
}

// createExactCheckout shares the CI checkout lifecycle, including its on-disk
// directory and marker format so startup cleanup handles all detached reviews.
// A zero setupRunner uses kit's isolated gitcmd.New configuration.
func (wp *WorkerPool) createExactCheckout(
	ctx context.Context, workerID string, job *storage.ReviewJob,
	setupRunner gitcmd.Runner,
) (string, func(), error) {
	headRef := strings.TrimSpace(headOf(job.GitRef))
	if headRef == "" {
		return "", nil, fmt.Errorf("job %d has empty checkout ref", job.ID)
	}
	commonDir, err := gitpkg.ResolveGitCommonDir(job.RepoPath)
	if err != nil {
		return "", nil, fmt.Errorf("resolve review repository: %w", err)
	}
	parentDir := ciWorktreeRepoDir(job.RepoPath)
	if err := os.MkdirAll(parentDir, 0o755); err != nil {
		return "", nil, fmt.Errorf("create review worktree parent: %w", err)
	}
	unlock := lockGitMetadata(job.RepoPath)
	wt, createErr := createWorkerWorktree(ctx, job.RepoPath, headRef, gitworktree.Options{
		ParentDir:      parentDir,
		Prefix:         fmt.Sprintf("%s%d-", ciWorktreePrefix, job.ID),
		InitSubmodules: true,
		PullLFS:        true,
		Runner:         setupRunner,
	})
	if createErr == nil {
		// Bare-backed repositories may be registered at a disposable checkout.
		// Cleanup must still reach Git after that checkout has been removed.
		wt.Repo = commonDir
		createErr = writeCIWorktreeMarker(wt.Dir, commonDir)
		if createErr != nil {
			// Remove the checkout even when the job was canceled.
			_ = wt.Close(context.WithoutCancel(ctx))
			createErr = fmt.Errorf("write review worktree marker: %w", createErr)
		}
	}
	unlock()
	if createErr != nil {
		return "", nil, createErr
	}
	log.Printf("[%s] Job %d: running agent in exact checkout %s (%s)",
		workerID, job.ID, wt.Dir, gitpkg.ShortRef(headRef))
	cleanup := func() {
		unlock := lockGitMetadata(job.RepoPath)
		defer unlock()
		// Cleanup runs after the job ends and must not inherit its cancellation.
		if err := wt.Close(context.WithoutCancel(ctx)); err != nil {
			log.Printf("[%s] Warning: remove review worktree for job %d: %v",
				workerID, job.ID, err)
		}
	}
	return wt.Dir, cleanup, nil
}

func (wp *WorkerPool) worker(id int) {
	workerID := fmt.Sprintf("worker-%d", id)

	log.Printf("[%s] Started", workerID)

	for {
		select {
		case <-wp.stopCh:
			log.Printf("[%s] Shutting down", workerID)
			return
		default:
		}
		wakeCh := wp.wakeSignal()
		claimCtx, cancelClaim := wp.beginClaim(id)
		if claimCtx == nil {
			log.Printf("[%s] Retired after pool shrank", workerID)
			return
		}

		job, err := backoff.Retry(claimCtx, func() (*storage.ReviewJob, error) {
			if err := claimCtx.Err(); err != nil {
				return nil, backoff.Permanent(err)
			}
			wp.runningJobsMu.Lock()
			wp.workerJobs[workerID] = workerClaimingJobID
			wp.runningJobsMu.Unlock()
			job, err := wp.db.ClaimJobContext(claimCtx, workerID)
			wp.runningJobsMu.Lock()
			if job != nil && err == nil {
				wp.workerJobs[workerID] = job.ID
			} else {
				delete(wp.workerJobs, workerID)
			}
			wp.runningJobsMu.Unlock()
			wp.balanceScheduledWork()
			if err != nil && claimCtx.Err() == nil {
				wp.noteClaimError(workerID, err)
			}
			return job, err
		}, backoff.WithBackOff(backoff.NewConstantBackOff(5*time.Second)),
			backoff.WithMaxTries(0), backoff.WithMaxElapsedTime(0))
		wp.workersMu.Lock()
		delete(wp.claimCancels, id)
		wp.workersMu.Unlock()
		cancelClaim()
		if err != nil {
			// A shrink cancels only the pending claim. Recheck the target in
			// the next iteration, since the pool may already have grown again.
			continue
		}
		if job == nil {
			// Nothing claimable, or the queue is paused or draining. Wait for
			// a wake; pollQueue wakes the pool when work appears without one.
			select {
			case <-wp.stopCh:
				log.Printf("[%s] Shutting down", workerID)
				return
			case <-wakeCh:
			}
			continue
		}

		// Process the job
		wp.activeWorkers.Add(1)
		wp.processJob(workerID, job)
		wp.runningJobsMu.Lock()
		delete(wp.workerJobs, workerID)
		wp.runningJobsMu.Unlock()
		wp.activeWorkers.Add(-1)
		wp.balanceScheduledWork()
	}
}

// maxRetries is the number of retry attempts allowed after initial failure.
// With maxRetries=3, a job can run up to 4 times total (1 initial + 3 retries).
const maxRetries = 3

// reviewTypeTag returns a display prefix for non-default review types
// (e.g. "security "). Returns "" for the default review type to avoid
// redundant "review review" in log lines.
func reviewTypeTag(rt string) string {
	if config.IsDefaultReviewType(rt) {
		return ""
	}
	return rt + " "
}

// noteClaimError records a ClaimJob failure. SQLITE_BUSY / "database is
// locked" is lock contention: retry/backoff already happened inside
// ClaimJob, so do not spam the daemon error log. Empty-queue is silent
// (nil job, nil error). Real claim failures stay errors.
func (wp *WorkerPool) noteClaimError(workerID string, err error) {
	if storage.IsSQLiteBusy(err) {
		log.Printf("[%s] Claim job deferred (database busy): %v", workerID, err)
		return
	}
	log.Printf("[%s] Error claiming job: %v", workerID, err)
	if wp.errorLog != nil {
		wp.errorLog.LogError("worker", fmt.Sprintf("claim job: %v", err), 0)
	}
}

func (wp *WorkerPool) processJob(workerID string, job *storage.ReviewJob) {
	rtTag := reviewTypeTag(job.ReviewType)

	log.Printf("[%s] Processing job %d %s %sreview/%s ref=%s",
		workerID, job.ID, job.RepoName,
		rtTag, job.Agent, gitpkg.ShortRef(job.GitRef))
	jobStart := time.Now()

	// Snapshot config once to ensure consistent settings throughout the job.
	// This prevents mixed settings if config reloads mid-job.
	cfg := wp.cfgGetter.Config()

	// Get timeout from config (per-repo or global, default 30 minutes), then
	// overlay any frozen panel-member timeout captured at enqueue time.
	configRoot := GoalReviewConfigRepoPath(job)
	var timeoutMinutes int
	if hasSuppliedReviewSettings(job) {
		timeoutMinutes = config.ResolveJobTimeoutFromConfig(nil, cfg)
	} else {
		timeoutMinutes = config.ResolveJobTimeout(configRoot, cfg)
	}
	jobTimeoutDuration := resolveJobTimeoutDuration(job, timeoutMinutes)
	timeoutDuration := jobTimeoutDuration
	var planningTimeout time.Duration
	planningPrompt := ""
	// A prebuilt prompt stored by an earlier attempt already ends with the
	// member instructions; drop them so this attempt appends them once.
	memberSuffix := memberInstructionSuffix(job)
	storedPromptValue := strings.TrimSuffix(job.Prompt, memberSuffix)
	var planningDecodeErr error
	if job.IsFixJob() {
		planningPrompt, storedPromptValue, _, planningDecodeErr = prompt.DecodeFixPlan(job.Prompt)
		if planningDecodeErr == nil && planningPrompt != "" {
			// Give plan-first fixes a second per-job timeout budget for planning.
			// The worker's cancellation context still covers the entire job.
			planningTimeout = jobTimeoutDuration
			timeoutDuration += planningTimeout
		}
	}
	ctx, cancel := withWallClockTimeout(context.Background(), timeoutDuration)
	defer cancel()
	ctx = context.WithValue(ctx, jobTimeoutKey{}, jobTimeoutDuration)
	ctx = config.RememberDefaultBranchConfigs(ctx)
	if job.IsCIReview() {
		// CI jobs run in a checkout of the pull request head, so the agent
		// must not load project configuration its author controls.
		ctx = agent.WithUntrustedCheckout(ctx)
	}
	releaseAttempt, err := wp.db.StartJobAttempt(ctx, job, workerID, cancel)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			log.Printf("[%s] Job %d: register attempt: %v", workerID, job.ID, err)
			wp.failOrRetryContext(ctx, workerID, job, job.Agent, fmt.Sprintf("register attempt: %v", err))
		}
		// This claim never registered: it must release only its database
		// ownership, leaving the previous worker's handler and output intact.
		wp.releaseCanceledClaim(workerID, job.ID)
		return
	}
	defer releaseAttempt()

	attemptCtx := ctx
	// Every process the attempt starts belongs to this scope.
	ctx, procScope := proctrack.New(ctx, uint64(max(cfg.AgentMemoryMaxMB, 0))<<20)
	memoryBreach := func() *proctrack.Breach {
		// Cancellation and interrupt shutdown take precedence over a breach;
		// a deadline that passes after the breach does not.
		if errors.Is(attemptCtx.Err(), context.Canceled) {
			return nil
		}
		return procScope.Breach()
	}

	// Register for cancellation tracking
	deadline, _ := ctx.Deadline()
	wp.registerRunningJob(job.ID, cancel, deadline, memoryBreach)
	// Cleanup must still reach the database after the job context ends.
	defer wp.finishRunningJob(context.WithoutCancel(ctx), workerID, job.ID)
	// Every attempt owns the lifetime of its output stream, including paths that
	// fail before an agent starts and synthesis paths that do not invoke one.
	defer wp.outputBuffers.CloseJob(job.ID)
	// Stop the attempt's leftover processes before its claim is released, so a
	// rerun never overlaps them.
	defer func() {
		if err := procScope.Close(); err != nil {
			log.Printf("[%s] Job %d: %v", workerID, job.ID, err)
		}
		// A path that returned without recording an outcome must not leave a
		// breached attempt running. A recorded outcome makes this a no-op.
		if b := memoryBreach(); b != nil {
			wp.runAttemptTransition(workerID, job, func() {
				wp.failNonRetryableJobLocked(workerID, job, job.Agent, b.Error())
			})
		}
	}()
	if ctx.Err() != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			wp.failOrRetryContext(ctx, workerID, job, job.Agent, "job timed out waiting for previous attempt cleanup")
		} else {
			wp.finishCanceledAttempt(workerID, job, job.Agent, job.WorktreePath)
		}
		return
	}

	jobUUID := uuid.Nil()
	if job.UUID != nil {
		jobUUID = *job.UUID
	}
	assignment, err := wp.db.GetExperimentAssignmentInputForJobUUID(jobUUID)
	if err != nil {
		wp.logJobStarted(workerID, job)
		wp.failOrRetryContext(ctx, workerID, job, job.Agent,
			fmt.Sprintf("load frozen experiment plan: %v", err))
		return
	}
	if assignment != nil {
		if err := applyFrozenExperimentSettings(job, assignment); err != nil {
			wp.logJobStarted(workerID, job)
			wp.failOrRetryContext(ctx, workerID, job, job.Agent,
				fmt.Sprintf("load frozen experiment plan: %v", err))
			return
		}
		job.FrozenExperimentPlan = assignment
	}

	// Synthesis jobs route to their own handler before the cooldown gate: the
	// all-failed and passthrough branches call no agent, so a synthesis-agent
	// quota cooldown must not skip or fail them. Placing this after
	// registerRunningJob keeps synthesis jobs cancellable.
	if job.IsSynthesisJob() {
		wp.logJobStarted(workerID, job)
		wp.processSynthesisJob(ctx, workerID, job)
		return
	}

	// Isolate persisted output at the start of the attempt, before checkout,
	// prompt, configuration, or cooldown failures can terminate it. A promoted
	// classifier row carries its classifier output into the design review once;
	// every other attempt starts with an empty log.
	appendJobLog := false
	logTruncated := false
	if job.JobType == storage.JobTypeClassify {
		discardJobLogAppendMarker(job.ID)
	} else {
		appendJobLog = consumeJobLogAppendMarker(job.ID)
	}
	if !appendJobLog {
		if err := truncateJobLog(job.ID); err != nil {
			log.Printf("[%s] Warning: truncate job log for job %d: %v", workerID, job.ID, err)
		} else {
			logTruncated = true
		}
	}

	if job.Source == storage.JobSourceRebuttal {
		if _, err := rebuttalAgent(job, cfg); err != nil {
			wp.logJobStarted(workerID, job)
			wp.failOrRetryContext(ctx, workerID, job, job.Agent, err.Error())
			return
		}
	}

	// Budget selection precedes the cooldown gate and prompt construction so
	// both use the actual selected agent. Guarded persistence prevents a
	// canceled or reassigned row from starting an agent.
	budgetAgent, proceed := wp.selectBudgetJobAgent(ctx, workerID, job, cfg)
	if !proceed {
		return
	}

	if logTruncated {
		if err := RecordJobLogAgent(job.ID, job.Agent); err != nil {
			log.Printf("[%s] Warning: record agent for job log %d: %v", workerID, job.ID, err)
		}
	}
	wp.logJobStarted(workerID, job)

	if job.Source == storage.JobSourceReviewPrompt && strings.TrimSpace(storedPromptValue) == "" {
		// Neither rebuilding local policy nor switching agents can recover caller input.
		wp.runAttemptTransition(workerID, job, func() {
			wp.failNonRetryableJobLocked(workerID, job, job.Agent,
				"supplied review prompt is missing; enqueue a new review with review_prompt")
		})
		return
	}

	// Skip immediately if the agent is in quota cooldown.
	// Resolve alias so "claude" checks cooldown for "claude-code".
	canonicalAgent := agent.CanonicalName(job.Agent)
	if wp.isJobCoolingDown(job, cfg) {
		// A review with nothing to review needs no agent, so it is skipped
		// rather than failed for the agent's cooldown.
		if wp.skipUnreviewableWithoutAgent(ctx, workerID, job, cfg) {
			return
		}
		log.Printf("[%s] Agent %s in cooldown, skipping job %d",
			workerID, canonicalAgent, job.ID)
		wp.failCooldownOrFailoverContext(ctx, workerID, job, canonicalAgent,
			fmt.Sprintf("agent %s quota cooldown active", canonicalAgent))
		return
	}

	if job.IsGoalReviewJob() {
		wp.processGoalReview(ctx, workerID, job, cfg)
		return
	}

	// Classify jobs route through their own handler — no prompt building,
	// no review path; the row gets converted in place.
	if job.JobType == storage.JobTypeClassify {
		wp.processClassifyJob(ctx, workerID, job)
		return
	}

	// CI panel jobs and opted-in local reviews run in detached worktrees.
	checkout, err := wp.prepareJobCheckout(ctx, workerID, job, cfg)
	if checkout.cleanup != nil {
		defer checkout.cleanup()
	}
	if err != nil {
		log.Printf("[%s] Error preparing checkout: %v", workerID, err)
		wp.failOrRetryContext(ctx, workerID, job, job.Agent, fmt.Sprintf("prepare checkout: %v", err))
		return
	}
	// Session resume can retain the old checkout cwd. Clear both persisted and
	// in-memory metadata before capturing a fresh session for this attempt.
	if checkout.isolatedLocalReview {
		if err := wp.db.IsolateJobSession(job.ID, workerID); err != nil {
			wp.failOrRetryContext(ctx, workerID, job, job.Agent, fmt.Sprintf("clear review session: %v", err))
			return
		}
		job.SessionID = ""
		job.ResumeSourceJobUUID = nil
	}
	checkout = wp.refreshIsolatedReviewConfigPath(workerID, checkout, job)
	checkout.snapshotTarget.IgnoreRepoConfig = hasSuppliedReviewSettings(job)
	// Settings frozen at enqueue time decide this review's tools and evidence.
	settings, err := reviewJobSettings(ctx, job, checkout.resolvedConfigRepoPath(), cfg)
	if err != nil {
		wp.failOrRetryContext(ctx, workerID, job, job.Agent, err.Error())
		return
	}

	// Prompt-independent cleanup must not force a prebuilt CI job to reload
	// repository review configuration that it no longer needs.
	pb := wp.basePromptBuilderForJob(ctx, checkout, job, cfg).WithBinaryEvidence(settings.BinaryEvidence)
	if !hasSuppliedReviewSettings(job) {
		if err := cleanupStaleSnapshotsForJob(pb, checkout, job.RepoID); err != nil {
			log.Printf("[%s] Warning: cleanup stale snapshots for job %d: %v", workerID, job.ID, err)
		}
	}
	var compactManifest *review.CompactManifest
	if job.JobType == storage.JobTypeCompact {
		compactManifest, err = review.ParseCompactPrompt(storedPromptValue)
		if err != nil {
			wp.runAttemptTransition(workerID, job, func() {
				wp.failNonRetryableJobLocked(workerID, job, job.Agent, fmt.Sprintf("read compact manifest: %v", err))
			})
			return
		}
		// Fail before the agent runs, so nothing closes. A prompt without a
		// manifest was queued by an older roborev. A missing or invalid linked
		// worktree must not fall back to the main checkout, whose code may differ.
		if compactManifest == nil || (job.WorktreePath != "" && resolveEffectiveRepoPath(workerID, job) != job.WorktreePath) {
			message := "compact prompt has no manifest because an older roborev queued it, so no reviews were closed; run roborev compact again"
			if compactManifest != nil {
				message = "compact checkout is gone: the worktree it was queued from was removed or is no longer a valid checkout, so no reviews were closed; run roborev compact again from a valid checkout"
			}
			wp.runAttemptTransition(workerID, job, func() { wp.failNonRetryableJobLocked(workerID, job, job.Agent, message) })
			return
		}
	}
	if message := unsafeWorktreeFallback(job, checkout.agentRepoPath); message != "" {
		wp.runAttemptTransition(workerID, job, func() { wp.failNonRetryableJobLocked(workerID, job, job.Agent, message) })
		return
	}
	var reviewPrompt string
	var rubricDigest *string
	var rubricBytes []byte
	var rubricArchiveEnabled bool
	var rubricArchiveSkipReason string
	var fileCoverage *storage.ReviewFileCoverage
	var promptToPersist string
	effectiveMinSeverity := job.MinSeverity
	// Built prompts resolve the context count below. Prebuilt CI prompts
	// resolve it only if they still need the prior range reviews file.
	var contextCount int
	var contextCountResolved bool
	if job.IsFixJob() {
		if planningDecodeErr != nil {
			wp.failoverOrFailNonRetryableAgentContext(ctx, workerID, job, job.Agent, planningDecodeErr.Error())
			return
		}
	}
	if job.Source == storage.JobSourceRebuttal {
		if storedPromptValue == "" {
			err = fmt.Errorf("rebuttal job has no stored prompt")
		} else {
			reviewPrompt, promptToPersist = rebuttal.AssessmentPrompt(storedPromptValue), storedPromptValue
		}
	} else if job.PromptPrebuilt && storedPromptValue != "" {
		// CI-enqueued review with prebuilt prompt (includes PR
		// discussion context and system prompt). Use as-is so the
		// discussion context survives retries and failover.
		reviewPrompt = storedPromptValue
		promptToPersist = storedPromptValue
		if ciPollerJob(job) {
			rubricDigest = job.RubricSHA256
		}
		// CI jobs store their threshold at enqueue. A supplied prompt replaces
		// only the prompt, so its threshold resolves like an ordinary review's.
		if job.Source == storage.JobSourceReviewPrompt && !hasSuppliedReviewSettings(job) && effectiveMinSeverity == "" {
			resolved, resErr := config.ResolveReviewMinSeverity("", checkout.resolvedConfigRepoPath(), cfg)
			if resErr != nil {
				log.Printf("[%s] Error resolving min-severity: %v", workerID, resErr)
				wp.failOrRetryContext(ctx, workerID, job, job.Agent, fmt.Sprintf("resolve min-severity: %v", resErr))
				return
			}
			effectiveMinSeverity = resolved
		}
		var cleanup func()
		excludes := reviewJobExcludes(ctx, job, settings, checkout.resolvedConfigRepoPath(), cfg)
		reviewPrompt, cleanup, err = preparePrebuiltPrompt(
			ctx, checkout.promptRepoPath, checkout.snapshotTarget, job, reviewPrompt, excludes,
		)
		if cleanup != nil {
			defer cleanup()
		}
		if err != nil {
			log.Printf("[%s] Error preparing prebuilt prompt: %v", workerID, err)
			wp.failOrRetryContext(ctx, workerID, job, job.Agent, fmt.Sprintf("prepare prebuilt prompt: %v", err))
			return
		}
	} else if job.UsesStoredPrompt() && job.Prompt != "" {
		// Prompt-native job (task, compact, insights) — prepend agent-specific preamble
		body := storedPromptValue
		if job.JobType == storage.JobTypeInsights {
			body = prompt.InsightsPromptBody(body)
		}
		preamble := prompt.GetSystemPrompt(job.Agent, "run")
		if preamble != "" {
			reviewPrompt = preamble + "\n" + body
		} else {
			reviewPrompt = body
		}
		promptToPersist = job.Prompt
	} else if job.UsesStoredPrompt() {
		// Prompt-native job (task/compact) with missing prompt — likely a
		// daemon version mismatch or storage issue. Fail clearly instead
		// of trying to build a prompt from a non-git label.
		err = fmt.Errorf("%s job %d has no stored prompt (git_ref=%q); restart the daemon with 'roborev daemon restart'", job.JobType, job.ID, job.GitRef)
	} else {
		// CI rebuilds use the same default-branch config and template files as
		// enqueue-time prompt construction.
		pb, err = wp.promptBuilderForJob(ctx, checkout, job, cfg)
		if err != nil {
			log.Printf("[%s] Error configuring prompt builder: %v", workerID, err)
			wp.failOrRetryContext(ctx, workerID, job, job.Agent, fmt.Sprintf("configure prompt builder: %v", err))
			return
		}
		pb = pb.WithBinaryEvidence(settings.BinaryEvidence)

		// Attributed jobs use the frozen plan verbatim, including an explicit
		// empty value. Ordinary jobs keep the legacy config cascade.
		if effectiveMinSeverity == "" && job.FrozenExperimentPlan == nil {
			resolved, resErr := config.ResolveReviewMinSeverity("", checkout.resolvedConfigRepoPath(), cfg)
			if resErr != nil {
				log.Printf("[%s] Error resolving min-severity: %v", workerID, resErr)
				wp.failOrRetryContext(ctx, workerID, job, job.Agent, fmt.Sprintf("resolve min-severity: %v", resErr))
				return
			}
			effectiveMinSeverity = resolved
		}

		contextCount, err = pb.ReviewContextCount()
		if err != nil {
			log.Printf("[%s] Error resolving review context count: %v", workerID, err)
			wp.failOrRetryContext(ctx, workerID, job, job.Agent, fmt.Sprintf("resolve review context count: %v", err))
			return
		}
		contextCountResolved = true

		if job.IsDirtyJob() {
			// Dirty job - use pre-captured diff
			var built prompt.BuildResult
			built, err = wp.buildDirtyPrompt(pb, job, contextCount, effectiveMinSeverity)
			reviewPrompt = built.Prompt
			if built.RubricSHA256 != "" {
				rubricDigest = &built.RubricSHA256
				rubricBytes = built.Rubric
				rubricArchiveEnabled = built.RubricArchiveEnabled
				rubricArchiveSkipReason = built.RubricArchiveSkipReason
			}
		} else {
			// Build the complete prompt; preparation happens after all additions.
			excludes := config.ResolveExcludePatterns(
				ctx, checkout.resolvedConfigRepoPath(), cfg, job.ReviewType,
			)
			census := reviewPathCensusForJob(ctx, checkout.promptRepoPath, job, excludes)
			// The CI poller skips a PR or landed commit with nothing to
			// review before it enqueues, and publishes that skip itself.
			if !ciPollerJob(job) &&
				wp.skipUnreviewableCensus(ctx, workerID, job, census, settings.BinaryEvidence) {
				return
			}
			var built prompt.BuildResult
			built, err = pb.BuildResultWithAdditionalContext(
				job.GitRef, contextCount, job.Agent, job.ReviewType, effectiveMinSeverity, "",
			)
			reviewPrompt = built.Prompt
			if built.RubricSHA256 != "" {
				rubricDigest = &built.RubricSHA256
				rubricBytes = built.Rubric
				rubricArchiveEnabled = built.RubricArchiveEnabled
				rubricArchiveSkipReason = built.RubricArchiveSkipReason
			}
			if err == nil {
				fileCoverage = coverageFromCensus(census)
			}
		}
	}
	if err != nil {
		log.Printf("[%s] Error building prompt: %v", workerID, err)
		wp.failOrRetryContext(ctx, workerID, job, job.Agent, fmt.Sprintf("build prompt: %v", err))
		return
	}
	// splitSource is the complete prompt before per-attempt additions: binary
	// evidence files, member instructions, and prior-review files. A member
	// too large to review is split from it, and its parts get those additions
	// again when they run.
	splitSource := reviewPrompt
	// Each attempt writes fresh committed binary evidence into the agent's
	// checkout; it is removed when the attempt ends.
	if !job.IsDirtyJob() && !job.UsesStoredPrompt() && job.Source != storage.JobSourceRebuttal {
		excludes := reviewJobExcludes(ctx, job, settings, checkout.resolvedConfigRepoPath(), cfg)
		var cleanup func()
		reviewPrompt, cleanup, err = pb.AppendBinaryEvidence(reviewPrompt, job.GitRef, excludes, checkout.snapshotTarget)
		if cleanup != nil {
			defer cleanup()
		}
		if err != nil {
			wp.failOrRetryContext(ctx, workerID, job, job.Agent, fmt.Sprintf("prepare binary evidence: %v", err))
			return
		}
	}
	// Panel members carry trusted reviewer instructions resolved at enqueue
	// time. Append them after every prompt path (snapshot/dirty/range/
	// prebuilt) so the agent and the stored prompt both include them.
	reviewPrompt += memberSuffix
	if promptToPersist == "" {
		promptToPersist = reviewPrompt
	} else {
		promptToPersist = strings.TrimSuffix(promptToPersist, memberSuffix) + memberSuffix
	}

	// The job's stored prompt is the only copy the prompt views read, so a
	// failed save retries the job instead of running the agent without it.
	if !wp.savePromptOrFinish(ctx, workerID, job, promptToPersist, rubricDigest, checkout.eventWorktreePath) {
		return
	}

	job.RubricSHA256 = rubricDigest
	jobEligibleForArchive := rubricArchiveEligible(job)
	archiveEligible := jobEligibleForArchive && rubricArchiveEnabled

	// Get the configured job agent. Backup failover is handled explicitly by
	// failOrRetryAgent so jobs never silently run on the hardcoded fallback chain.
	var agentErr error
	baseAgent := budgetAgent
	if baseAgent == nil {
		baseAgent, agentErr = resolveReviewJobAgent(job, cfg)
	}
	if agentErr != nil {
		log.Printf("[%s] Error getting agent: %v", workerID, agentErr)
		wp.handleAgentSelectionError(ctx, workerID, job, agentErr)
		return
	}

	// Use reasoning level from job (defaults to thorough for legacy rows)
	// Normalize legacy mixed-case/whitespace values (e.g., "FAST", "High") before parsing
	reasoning := strings.ToLower(strings.TrimSpace(job.Reasoning))
	if reasoning == "" {
		reasoning = "thorough"
	}
	reasoningLevel := agent.ParseReasoningLevel(reasoning)
	// Disable agentic mode when the prompt contains external data
	// (PR discussion) to prevent prompt-injection from influencing
	// tool-capable agents. CI reviews are always non-agentic, but
	// this guard defends against future callers setting the flag.
	agentic := job.Agentic
	if job.PromptPrebuilt || job.Source == storage.JobSourceRebuttal {
		agentic = false
	}
	a := applyCodexReviewSettings(
		baseAgent.WithReasoning(reasoningLevel).WithAgentic(agentic).WithModel(job.Model),
		job,
		cfg,
	)
	clearSession := func() error {
		if err := wp.db.ClearJobSessionID(job.ID, workerID); err != nil {
			return err
		}
		job.SessionID = ""
		job.SessionCLI = ""
		job.ResumeSourceJobUUID = nil
		return nil
	}
	// A queued session ID only works with the CLI that created it.
	if job.SessionID != "" && job.SessionCLI != sessionCLIForAgent(a) {
		if err := clearSession(); err != nil {
			wp.failOrRetryContext(ctx, workerID, job, a.Name(), fmt.Sprintf("clear incompatible session: %v", err))
			return
		}
	}
	if job.SessionID != "" || checkout.isolatedLocalReview {
		if sa, ok := a.(agent.SessionAgent); ok {
			a = sa.WithSessionID(job.SessionID)
		}
	}

	a, err = applyJobProvider(a, job.Provider, job.Model, cfg)
	if err != nil {
		wp.failoverOrFailNonRetryableAgentContext(ctx, workerID, job, a.Name(), err.Error())
		return
	}

	// A strict tool policy must never run unrestricted. An agent that cannot
	// enforce it fails before starting; failover may pick a capable backup.
	tools := settings.Tools
	if err := agent.ValidateReviewToolSelection(tools, a, job.Agentic); err != nil {
		wp.failoverOrFailNonRetryableAgentContext(ctx, workerID, job, a.Name(), err.Error())
		return
	}
	// A strict review starts a fresh session, and isolation keeps the session
	// it captures from being resumed by later reviews.
	if tools != nil && !checkout.isolatedLocalReview {
		if err := wp.db.IsolateJobSession(job.ID, workerID); err != nil {
			wp.failOrRetryContext(ctx, workerID, job, a.Name(), fmt.Sprintf("clear review session: %v", err))
			return
		}
		job.SessionID = ""
		job.ResumeSourceJobUUID = nil
	}

	// Use the actual agent name (may differ from requested if fallback occurred)
	agentName := a.Name()
	if agentName != job.Agent {
		log.Printf("[%s] Agent %s not available, using %s", workerID, job.Agent, agentName)
	}

	// Reconcile the actual agent's output contract before shared preparation.
	if job.IsReviewJob() {
		reviewPrompt = prompt.ReconcileStructuredOutputInstruction(reviewPrompt, true)
	}

	eventWorktreePath := checkout.eventWorktreePath

	// Broadcast started event
	started := eventForJob("review.started", job, job.ID)
	started.Agent = agentName
	started.WorktreePath = eventWorktreePath
	wp.broadcaster.Broadcast(started)

	// Create output writer for tail command
	normalizer := GetNormalizer(agentName)
	outputWriter := wp.outputBuffers.Writer(job.ID, normalizer)
	defer func() {
		outputWriter.Flush()
		wp.outputBuffers.CloseJob(job.ID)
	}()

	// Store agent output in a per-job log file on disk. The writer retries
	// transient filesystem failures so resource pressure does not permanently
	// disable logging for the rest of the job.
	var jobLog *jobLogWriter
	if appendJobLog {
		jobLog = newAppendingJobLogWriter(job.ID)
	} else {
		jobLog = newAgentJobLogWriter(job.ID, agentName)
	}
	defer func() {
		if err := jobLog.Close(); err != nil {
			log.Printf("[%s] Warning: close job log for job %d: %v", workerID, job.ID, err)
		}
		// Strict Claude sessions are not saved, so read usage from the job log
		// on every terminal path; failed attempts can still spend tokens.
		if planningPrompt == "" && tools != nil && agentName == "claude-code" {
			wp.captureSessionlessUsage(workerID, job, agentName)
		}
	}()
	displayOutput := io.MultiWriter(jobLog, outputWriter)
	logOutput := newPiInvocationLogWriter(a.Name(), jobLog)
	agentOutput := io.MultiWriter(logOutput, outputWriter)
	var planningUsageCapture *tokens.CodexUsageCaptureWriter
	var implementationUsageCapture *tokens.CodexUsageCaptureWriter
	var planningSessionWriter *agent.SessionCaptureWriter
	var plannerInvoked, implementationInvoked bool
	if planningPrompt != "" {
		planningUsageCapture = tokens.NewCodexUsageCaptureWriter()
		implementationUsageCapture = tokens.NewCodexUsageCaptureWriter()
		agentOutput = io.MultiWriter(logOutput, outputWriter, implementationUsageCapture)
	}
	var invocationStream invocationOutput
	if hasSuppliedReviewSettings(job) {
		agentOutput = io.MultiWriter(&invocationStream, agentOutput)
	}
	// Keep the session writer outermost: adapters may report sessions directly.
	sessionWriter := agent.NewSessionCaptureWriter(agentOutput, func(sessionID string) {
		if err := wp.db.SaveJobSessionIDWithCLI(job.ID, workerID, sessionID, sessionCLIForAgent(a)); err != nil {
			log.Printf("[%s] Error saving session ID for job %d: %v", workerID, job.ID, err)
		}
		if planningPrompt != "" && implementationInvoked {
			wp.persistPlanTokenUsageForRunningAttempt(workerID, job, []planTokenPhase{
				{invoked: plannerInvoked, sessionID: planningSessionWriter.SessionID(), logUsage: planningUsageCapture.Usage()},
				{invoked: true, implementation: true, sessionID: sessionID, logUsage: implementationUsageCapture.Usage()},
			}, false)
		}
	}, clearSession)
	agentOutput = sessionWriter

	// For fix jobs, create an isolated worktree to run the agent in.
	// The agent modifies files in the worktree; afterwards we capture the diff as a patch.
	reviewRepoPath := checkout.agentRepoPath
	var fixWorktree *gitworktree.Worktree
	if job.IsFixJob() {
		wt, wtErr := createWorkerWorktree(ctx, job.RepoPath, job.GitRef, gitworktree.Options{
			Prefix:         "roborev-worktree-",
			InitSubmodules: true,
			PullLFS:        true,
		})
		if wtErr != nil {
			log.Printf("[%s] Error creating worktree for fix job %d: %v", workerID, job.ID, wtErr)
			wp.failOrRetryContext(ctx, workerID, job, agentName, fmt.Sprintf("create worktree: %v", wtErr))
			return
		}
		defer func() {
			if err := wt.Close(context.Background()); err != nil {
				log.Printf("[%s] Warning: remove worktree for fix job %d: %v", workerID, job.ID, err)
			}
		}()
		fixWorktree = wt
		reviewRepoPath = wt.Dir
		log.Printf("[%s] Fix job %d: running agent in worktree %s", workerID, job.ID, wt.Dir)
	}

	// A session the agent cannot resume in the final run directory would
	// start fresh silently; drop the stored resume record so the job does not
	// claim a resume that did not happen. Rebuttals were checked above.
	if checker, ok := a.(agent.SessionResumeChecker); ok && job.SessionID != "" && job.Source != storage.JobSourceRebuttal {
		if resumeErr := checker.CheckSessionResume(job.SessionID, reviewRepoPath); resumeErr != nil {
			log.Printf("[%s] Job %d: cannot resume session %s (%v); starting a fresh session", workerID, job.ID, job.SessionID, resumeErr)
			if err := clearSession(); err != nil {
				wp.failOrRetryContext(ctx, workerID, job, agentName, fmt.Sprintf("clear unresumable session: %v", err))
				return
			}
			if sa, ok := a.(agent.SessionAgent); ok {
				a = sa.WithSessionID("")
			}
		}
	}

	if !contextCountResolved && strings.Contains(reviewPrompt, prompt.PriorRangeReviewsFilePathPlaceholder) {
		// CI jobs must read the count from the default-branch config.
		countBuilder, countErr := wp.promptBuilderForJob(ctx, checkout, job, cfg)
		if countErr == nil {
			contextCount, countErr = countBuilder.ReviewContextCount()
		}
		if countErr != nil {
			wp.failOrRetryContext(ctx, workerID, job, agentName, fmt.Sprintf("resolve review context count: %v", countErr))
			return
		}
	}
	snapshotTarget := checkout.snapshotTarget
	snapshotTarget.RepoPath = reviewRepoPath
	priorResult, priorErr := pb.PreparePriorRangeReviewsSnapshot(reviewPrompt, job.GitRef, contextCount, snapshotTarget)
	if priorErr != nil {
		wp.failOrRetryContext(ctx, workerID, job, agentName, fmt.Sprintf("prepare prior reviews: %v", priorErr))
		return
	}
	if priorResult.Cleanup != nil {
		defer priorResult.Cleanup()
	}
	reviewPrompt = priorResult.Prompt

	var fixPlan string
	defer func() {
		if planningPrompt == "" || (!plannerInvoked && !implementationInvoked) {
			return
		}
		var plannerSessionID string
		var plannerLogUsage *tokens.Usage
		if planningSessionWriter != nil {
			plannerSessionID = planningSessionWriter.SessionID()
			plannerLogUsage = planningUsageCapture.Usage()
		}
		wp.capturePlanTokenUsageForTerminalAttempt(
			context.Background(), workerID, job, []planTokenPhase{
				{invoked: plannerInvoked, sessionID: plannerSessionID, logUsage: plannerLogUsage},
				{invoked: implementationInvoked, implementation: true, sessionID: sessionWriter.SessionID(), logUsage: implementationUsageCapture.Usage()},
			},
		)
	}()
	implementationRef := job.GitRef
	if planningPrompt != "" {
		implementationRef, err = gitrepo.Resolve(ctx, reviewRepoPath, "HEAD")
		if err == nil {
			planningSessionWriter = agent.NewSessionCaptureWriter(
				io.MultiWriter(newPiInvocationLogWriter(a.Name(), jobLog), outputWriter, planningUsageCapture), nil, nil,
			)
			fixPlan, reviewPrompt, err = wp.prepareFixPlan(
				ctx, planningTimeout, workerID, a, job, reviewRepoPath,
				planningPrompt, reviewPrompt, pb, checkout.resolvedConfigRepoPath(),
				planningSessionWriter, func() { plannerInvoked = true },
			)
			planningSessionWriter.Flush()
			planningUsageCapture.Flush()
		}
	}
	if err == nil {
		err = ctx.Err()
	}
	if plannerInvoked {
		wp.persistPlanTokenUsageForRunningAttempt(workerID, job, []planTokenPhase{
			{invoked: true, sessionID: planningSessionWriter.SessionID(), logUsage: planningUsageCapture.Usage()},
			{implementation: true},
		}, err != nil)
	}
	var invocation *storage.ReviewInvocation
	// promptFileSize is the length of a prompt delivered as a file, or 0 when
	// the agent got it inline.
	var promptFileSize int
	if err == nil {
		preparedPrompt, prepareErr := pb.Prepare(reviewPrompt, snapshotTarget)
		if prepareErr != nil {
			wp.failOrRetryContext(ctx, workerID, job, agentName, fmt.Sprintf("prepare prompt: %v", prepareErr))
			return
		}
		if preparedPrompt.Cleanup != nil {
			defer preparedPrompt.Cleanup()
		}
		if preparedPrompt.FilePath != "" {
			promptFileSize = len(reviewPrompt)
		}
		reviewPrompt = preparedPrompt.Prompt
		preparedAgent, toolCleanup, toolErr := agent.PrepareReviewToolPolicy(a, tools, cfg)
		if toolErr != nil {
			wp.failOrRetryContext(ctx, workerID, job, agentName, fmt.Sprintf("prepare review tools: %v", toolErr))
			return
		}
		defer toolCleanup()
		a = preparedAgent
		if hasSuppliedReviewSettings(job) {
			var record storage.ReviewInvocation
			var recordErr error
			if wp.runAttemptTransition(workerID, job, func() {
				record, recordErr = wp.db.BeginReviewInvocation(ctx, job, agentName)
			}) {
				return
			}
			if recordErr != nil {
				wp.runAttemptTransition(workerID, job, func() {
					wp.failNonRetryableJobLocked(workerID, job, agentName, fmt.Sprintf("record review invocation: %v", recordErr))
				})
				return
			}
			invocation = &record
		}
		wp.markAgentInvoked(workerID, job, a)
		if planningPrompt != "" {
			implementationInvoked = true
			wp.persistPlanTokenUsageForRunningAttempt(workerID, job, []planTokenPhase{
				{invoked: plannerInvoked, sessionID: planningSessionWriter.SessionID(), logUsage: planningUsageCapture.Usage()},
				{invoked: true, implementation: true},
			}, false)
		}
	}

	// Tasks and fixes use free-form output. Reviews and compact jobs validate
	// the same JSON document before completing.
	log.Printf("[%s] Running %s %sreview (job %d)...",
		workerID, agentName, rtTag, job.ID)
	var agentReview review.ReviewResult
	if err == nil && job.Source == storage.JobSourceRebuttal {
		agentReview.Output, err = runRebuttalAssessment(
			ctx, a, reviewRepoPath, implementationRef, reviewPrompt, agentOutput,
		)
	} else if err == nil && (job.IsTaskJob() || job.IsFixJob()) {
		agentReview.Output, err = a.Review(
			ctx, reviewRepoPath, implementationRef, reviewPrompt, agentOutput,
		)
		agentReview.RawOutput = agentReview.Output
	} else if err == nil && compactManifest != nil {
		agentReview, err = review.RunCompactReview(
			ctx, a, reviewRepoPath, job.GitRef, reviewPrompt,
			tools, *compactManifest, agentOutput,
		)
		if err == nil {
			// Render for readers without treating review text as provider events.
			_, _ = fmt.Fprintln(displayOutput, agentReview.Output)
		}
	} else if err == nil {
		agentReview, err = review.RunAgentReview(
			ctx, a, reviewRepoPath, job.GitRef, reviewPrompt, job.ReviewType,
			effectiveMinSeverity, tools, agentOutput,
		)
		if err == nil {
			// Render for readers without treating review text as provider events.
			_, _ = fmt.Fprintln(displayOutput, agentReview.Output)
		}
	}
	output := agentReview.Output
	sessionWriter.Flush()
	if invocation != nil {
		if recordErr := wp.finishReviewInvocation(ctx, *invocation, agentReview, err, sessionWriter.SessionID(), invocationStream.String()); recordErr != nil {
			wp.runAttemptTransition(workerID, job, func() {
				wp.failNonRetryableJobLocked(workerID, job, agentName, fmt.Sprintf("record invocation outcome: %v", recordErr))
			})
			return
		}
	}

	if implementationUsageCapture != nil {
		implementationUsageCapture.Flush()
	}
	if planningPrompt != "" && implementationInvoked {
		wp.persistPlanTokenUsageForRunningAttempt(workerID, job, []planTokenPhase{
			{invoked: plannerInvoked, sessionID: planningSessionWriter.SessionID(), logUsage: planningUsageCapture.Usage()},
			{invoked: true, implementation: true, sessionID: sessionWriter.SessionID(), logUsage: implementationUsageCapture.Usage()},
		}, true)
	}
	if sessionID := sessionWriter.SessionID(); sessionID != "" {
		if saveErr := wp.db.SaveJobSessionIDWithCLI(job.ID, workerID, sessionID, sessionCLIForAgent(a)); saveErr != nil {
			log.Printf("[%s] Error persisting session ID for job %d: %v", workerID, job.ID, saveErr)
		}
	}
	if err != nil {
		// Check if this was a cancellation
		if ctx.Err() == context.Canceled {
			if wp.handleUpdateInterruption(ctx, workerID, job) {
				return
			}
			wp.finishCanceledAttempt(workerID, job, agentName, eventWorktreePath)
			return // Job already marked as canceled in DB, nothing more to do
		}
		if errors.Is(err, context.DeadlineExceeded) || ctx.Err() == context.DeadlineExceeded {
			timeoutErr := agentTimeoutMessage(ctx)
			log.Printf("[%s] Job %d timed out: %v", workerID, job.ID, err)
			if planningPrompt != "" && !implementationInvoked {
				wp.failoverOrFailNonRetryableAgentContext(ctx, workerID, job, agentName, timeoutErr)
			} else {
				wp.failOrRetryAgentContext(ctx, workerID, job, agentName, timeoutErr)
			}
			return
		}
		log.Printf("[%s] Agent error on job %d: %v",
			workerID, job.ID, err)
		// An agent that could not review a prompt too large to pass inline
		// would fail the same way on every retry.
		if unable, ok := errors.AsType[*review.UnableToReviewError](err); ok && promptFileSize > 0 {
			wp.failPromptTooLarge(ctx, workerID, job, agentName,
				review.PromptTooLargeMessage(promptFileSize, unable), splitSource)
			return
		}
		wp.failOrRetryAgentExecutionContext(ctx, workerID, job, cfg, agentName, agent.Executable(a), err)
		return
	}
	if wp.handleUpdateInterruption(ctx, workerID, job) {
		return
	}

	if fixPlan != "" {
		output = "## Plan\n\n" + fixPlan + "\n\n## Implementation\n\n" + output
	}

	// For fix jobs, capture the patch from the worktree. Patch capture
	// failures are fatal — a fix job without a patch is useless.
	var fixPatch string
	if job.IsFixJob() {
		var patchErr error
		fixPatch, patchErr = fixWorktree.CapturePatch(ctx)
		if patchErr != nil {
			log.Printf("[%s] Fix job %d: patch capture failed: %v", workerID, job.ID, patchErr)
			wp.failOrRetryContext(ctx, workerID, job, agentName, fmt.Sprintf("patch capture: %v", patchErr))
			return
		}
		if fixPatch == "" {
			log.Printf("[%s] Fix job %d: agent produced no file changes", workerID, job.ID)
			wp.failOrRetryContext(ctx, workerID, job, agentName, "agent produced no file changes")
			return
		}
		log.Printf("[%s] Fix job %d: captured patch (%d bytes)", workerID, job.ID, len(fixPatch))
	}

	if job.Source == storage.JobSourceRebuttal {
		if _, err := rebuttal.Parse(output); err != nil {
			wp.failOrRetryAgentContext(ctx, workerID, job, agentName, err.Error())
			return
		}
	}

	var tokenUsage *sessionTokenUsage
	if planningPrompt == "" && (tools == nil || agentName != "claude-code") {
		collected := wp.collectTokenUsageForSession(context.Background(), workerID, job, sessionWriter.SessionID())
		tokenUsage = &collected
	}

	completed := false
	wp.runAttemptTransition(workerID, job, func() {
		// Store the result (use actual agent name, not requested).
		// CompleteJob/CompleteFixJob is a no-op (returns nil) if the job was
		// canceled between agent finish and now. A store error ends the
		// attempt here: a job left running would only be failed later by the
		// orphan sweep, with an error that hides the real cause. Only fix
		// jobs rerun, because they write to their own worktree. Any other
		// agent may have edited the checkout, and the worker cannot tell from
		// agent flags and settings whether it could, so a rerun could repeat
		// those edits.
		storeFailed := func(errorMsg string) {
			if job.IsFixJob() {
				wp.failOrRetryInnerLocked(workerID, job, agentName, errorMsg, false, nil)
				return
			}
			wp.failNonRetryableJobLocked(workerID, job, agentName, errorMsg)
		}
		if job.IsFixJob() {
			if err := wp.db.CompleteFixJob(job.ID, agentName, output, fixPatch); err != nil {
				log.Printf("[%s] Error storing fix review: %v", workerID, err)
				storeFailed(fmt.Sprintf("store fix review: %v", err))
				return
			}
		} else if job.JobType == storage.JobTypeCompact {
			sources := make([]storage.CompactSourceIdentity, 0, len(compactManifest.Sources))
			for _, source := range compactManifest.Sources {
				sources = append(sources, storage.CompactSourceIdentity{JobID: source.JobID, ReviewUUID: source.ReviewUUID, ContentDigest: source.ContentDigest})
			}
			// Completion must finish after the review deadline; the running-status
			// guard still honors cancellation.
			if err := wp.db.CompleteCompactJobResult(context.WithoutCancel(ctx), job.ID, agentName, storage.ReviewCompletion{
				Output: output, Verdict: agentReview.Verdict, StructuredOutput: agentReview.StructuredOutput,
				MinSeverity: "low", FileCoverage: fileCoverage,
			}, sources); err != nil {
				storeFailed(fmt.Sprintf("store compact result: %v", err))
				return
			}
		} else if job.IsReviewJob() &&
			agentReview.Verdict != storage.VerdictUnknown {
			if err := wp.db.CompleteJobResult(
				job.ID, agentName, storage.ReviewCompletion{
					Output:           output,
					Verdict:          agentReview.Verdict,
					StructuredOutput: agentReview.StructuredOutput,
					MinSeverity:      effectiveMinSeverity,
					FileCoverage:     fileCoverage,
				},
			); err != nil {
				log.Printf("[%s] Error storing review verdict: %v", workerID, err)
				storeFailed(fmt.Sprintf("store review: %v", err))
				return
			}
		} else if err := wp.db.CompleteJobResult(job.ID, agentName, storage.ReviewCompletion{
			Output:       output,
			FileCoverage: fileCoverage,
		}); err != nil {
			log.Printf("[%s] Error storing review: %v", workerID, err)
			storeFailed(fmt.Sprintf("store review: %v", err))
			return
		}

		// Verify the job actually completed (not silently skipped due to
		// cancel race). CompleteJob/CompleteFixJob no-ops when status !=
		// running, so a job canceled between agent finish and DB update
		// must not broadcast review.completed or the batch counters will
		// over-count successes.
		{
			j, err := wp.db.GetJobByID(job.ID)
			if err != nil {
				log.Printf("[%s] Job %d: failed to verify status: %v", workerID, job.ID, err)
			} else if j.Status != storage.JobStatusDone {
				log.Printf("[%s] Job %d not completed (status=%s), skipping broadcast", workerID, job.ID, j.Status)
				return
			} else {
				completed = true
				clearSignInOnSuccess(agentName, job.Provider, cfg)
			}
		}

		// For compact jobs, mark source jobs as closed now that we've
		// confirmed the compact job completed.
		if job.JobType == storage.JobTypeCompact {
			for _, source := range compactManifest.Sources {
				sourceJob, err := wp.db.GetJobByIDContext(context.WithoutCancel(ctx), source.JobID)
				if err != nil {
					log.Printf("[%s] Load closed compact source job %d: %v", workerID, source.JobID, err)
				}
				event := eventForJob("review.closed", sourceJob, source.JobID)
				event.SuppressHooks = true
				wp.broadcaster.Broadcast(event)
			}
		}

		verdict := agentReview.Verdict
		if verdict == storage.VerdictUnknown {
			verdict = storage.ParseVerdict(output)
		}
		closed := wp.autoClosePassingReview(workerID, job, verdict)

		if tokenUsage != nil {
			wp.storeTokenUsageForSession(workerID, job, *tokenUsage)
		}
		wp.invalidateBudgetSpend()

		// Member done — release the panel synthesis once all members are terminal.
		wp.releaseIfPanelMember(job)

		log.Printf("[%s] Completed job %d %s %sreview/%s",
			workerID, job.ID, job.RepoName, rtTag, agentName)

		if wp.activityLog != nil {
			wp.activityLog.Log(
				"job.completed", "worker",
				fmt.Sprintf("job %d completed by %s", job.ID, workerID),
				map[string]string{
					"job_id":   fmt.Sprintf("%d", job.ID),
					"worker":   workerID,
					"agent":    agentName,
					"duration": time.Since(jobStart).Round(time.Second).String(),
				},
			)
		}

		// Broadcast completion event
		eventVerdict := string(verdict)
		if job.IsTaskJob() || job.IsFixJob() || job.Source == storage.JobSourceRebuttal {
			eventVerdict = ""
		}
		event := eventForJob("review.completed", job, job.ID)
		event.Agent = agentName
		event.Verdict = eventVerdict
		event.Findings = output
		event.WorktreePath = eventWorktreePath
		wp.broadcastReviewCompletion(job, event, closed)
	})
	if completed && jobEligibleForArchive && rubricArchiveSkipReason != "" {
		log.Printf("rubric archive for job %d skipped: %s", job.ID, rubricArchiveSkipReason)
	}
	if completed && archiveEligible {
		archiveJob := *job
		archivePath := checkout.resolvedConfigRepoPath()
		client := kata.RubricArchiver(kata.NewCLIClient(archivePath))
		if wp.archiveClient != nil {
			client = wp.archiveClient(archivePath)
		}
		// Archive after completion without holding up worker-pool shutdown. The
		// pool lifetime context still cancels the external archive work on stop.
		go func() {
			archiveRubric(wp.stopCtx, client, archiveJob, archivePath, rubricBytes, *rubricDigest, func(err error) {
				log.Printf("rubric archive for job %d failed; check Kata binding and Docbank setup: %v", archiveJob.ID, err)
			})
		}()
	}
	if completed && wp.captureSetupFinished != nil {
		wp.captureSetupFinished()
	}
}

// savePromptOrFinish stores the prompt and digest for a running claim and
// reports whether the worker may continue. For a canceled row, it waits for
// the context and emits its event. Explicit delivery records ownership before
// cancellation; the HTTP transition lock orders independent deadlines. Other
// save errors retry; a replaced claim does nothing. A failed status read is
// logged without emitting or retrying; the finalizer still verifies the claim.
func (wp *WorkerPool) savePromptOrFinish(
	ctx context.Context, workerID string, job *storage.ReviewJob, text string,
	digest *string, eventWorktreePath string,
) bool {
	saved, err := wp.db.SaveJobPromptForAttempt(ctx, job, workerID, text, digest)
	if saved {
		return true
	}
	current, getErr := wp.db.GetJobMetadataContext(context.WithoutCancel(ctx), job.ID)
	switch {
	case getErr == nil && current.Status == storage.JobStatusCanceled:
		// Explicit cancellation delivery records ownership before canceling the
		// context. The context may also expire independently; the HTTP writer
		// lock orders ownership publication before worker finalization in that case.
		<-ctx.Done()
		wp.finishCanceledAttempt(workerID, job, job.Agent, eventWorktreePath)
	case err != nil:
		log.Printf("[%s] Error saving prompt: %v", workerID, err)
		wp.failOrRetryContext(ctx, workerID, job, job.Agent, fmt.Sprintf("save prompt: %v", err))
	case getErr != nil:
		log.Printf("[%s] Error reading job %d after unsaved prompt: %v", workerID, job.ID, getErr)
	}
	return false
}

func sessionCLIForAgent(a agent.Agent) string {
	if cli, ok := a.(interface{ SessionCLI() string }); ok {
		return cli.SessionCLI()
	}
	return ""
}

// finishCanceledAttempt emits cancellation only for the claim that still owns
// the row. A newer pulled attempt has its own result and terminal events.
func (wp *WorkerPool) finishCanceledAttempt(workerID string, job *storage.ReviewJob, agentName, eventWorktreePath string) {
	wp.runAttemptTransition(workerID, job, func() {
		log.Printf("[%s] Job %d was canceled", workerID, job.ID)
		if !wp.cancellationEventOwnedByCaller(job.ID) {
			event := eventForJob(jobEventType(job, "canceled"), job, job.ID)
			event.Agent = agentName
			event.WorktreePath = eventWorktreePath
			wp.broadcaster.Broadcast(event)
		}
		// Member canceled is terminal — release the panel synthesis.
		wp.releaseIfPanelMember(job)
	})
}

func (wp *WorkerPool) finishRunningJob(ctx context.Context, workerID string, jobID int64) {
	// Remove the old cancellation handler before releasing the database row.
	// Once worker_id becomes NULL, a rerun may be claimed and register a new
	// handler for the same job ID.
	wp.runningJobsMu.Lock()
	var canceledSuccessor bool
	if wp.runningJobs[jobID].callerBroadcastsEvent {
		// A failover can be claimed before this worker finishes cleanup. A
		// cancellation during that wait reaches this handler, but its event
		// ownership belongs to the new claim as well.
		err := wp.db.QueryRowContext(ctx, `SELECT EXISTS (
			SELECT 1 FROM review_jobs WHERE id = ? AND status = 'canceled'
			AND worker_id IS NOT NULL AND worker_id != ?
		)`, jobID, workerID).Scan(&canceledSuccessor)
		if err != nil {
			log.Printf("[%s] Error checking canceled successor for job %d: %v", workerID, jobID, err)
		}
	}
	delete(wp.runningJobs, jobID)
	delete(wp.pendingCancels, jobID)
	if canceledSuccessor {
		wp.pendingCancels[jobID] = true
	}
	wp.runningJobsMu.Unlock()
	wp.releaseCanceledClaim(workerID, jobID)
}

func (wp *WorkerPool) releaseCanceledClaim(workerID string, jobID int64) {
	released, err := wp.db.ReleaseCanceledJob(jobID, workerID)
	if err != nil {
		log.Printf("[%s] Error releasing canceled job %d: %v", workerID, jobID, err)
	} else if released {
		wp.invalidateBudgetSpend()
	}
}

func (wp *WorkerPool) failJobAndInvalidateBudget(jobID int64, workerID, errorMsg string) (bool, error) {
	updated, err := wp.db.FailJob(jobID, workerID, errorMsg)
	if updated {
		wp.invalidateBudgetSpend()
	}
	return updated, err
}

func (wp *WorkerPool) autoClosePassingReview(
	workerID string, job *storage.ReviewJob, verdict storage.Verdict,
) bool {
	if !job.IsReviewJob() && !job.IsSynthesisJob() {
		return false
	}
	if verdict != "P" {
		return false
	}
	cfg := wp.cfgGetter.Config()
	autoClose := cfg.AutoClosePassingReviews
	if !hasSuppliedReviewSettings(job) {
		autoClose = config.ResolveAutoClosePassingReviews(GoalReviewConfigRepoPath(job), cfg)
	}
	if !autoClose {
		return false
	}
	if err := wp.db.MarkReviewClosedByJobID(job.ID, true); err != nil {
		log.Printf("[%s] Warning: auto-close passing review for job %d: %v", workerID, job.ID, err)
		return false
	}
	return true
}

func (wp *WorkerPool) broadcastReviewCompletion(job *storage.ReviewJob, event Event, closed bool) {
	wp.broadcaster.Broadcast(event)
	if closed {
		closedEvent := eventForJob(jobEventType(job, "closed"), job, job.ID)
		closedEvent.Agent = event.Agent
		closedEvent.WorktreePath = event.WorktreePath
		wp.broadcaster.Broadcast(closedEvent)
	}
}

func applyCodexReviewSettings(a agent.Agent, job *storage.ReviewJob, cfg *config.Config) agent.Agent {
	if !job.IsReviewJob() && !job.UsesStoredPrompt() {
		return a
	}
	a = agent.WithCodexSkillsDisabled(
		a,
		config.ResolveDisableCodexReviewSkills(job.RepoPath, cfg),
	)
	// Non-editing stored-prompt jobs (including analysis) use the same user
	// config isolation as reviews. Explicit agentic tasks and fixes retain it.
	if !job.IsReviewJob() && job.Source != storage.JobSourceRebuttal &&
		(job.Agentic || job.IsFixJob()) {
		return a
	}
	a = agent.WithCodexUserConfigIgnored(
		a,
		config.ResolveIgnoreCodexReviewUserConfig(job.RepoPath, cfg),
	)
	return a
}

func separateCodexProvider(agentName, provider string, cfg *config.Config) bool {
	defaultProvider, _ := cfg.Agent.Codex.Config["model_provider"].(string)
	return agent.CanonicalName(agentName) == "codex" && provider != "" &&
		(provider != "openai" || (defaultProvider != "" && defaultProvider != "openai"))
}

func redactProviderKey(agentName, provider, details string, cfg *config.Config) string {
	provider = strings.TrimSpace(provider)
	if key := strings.TrimSpace(os.Getenv(cfg.Agent.Codex.Providers[provider].EnvKey)); agent.CanonicalName(agentName) == "codex" && key != "" {
		details = strings.ReplaceAll(details, key, "[redacted]")
	}
	return details
}

func (wp *WorkerPool) isJobCoolingDown(job *storage.ReviewJob, cfg *config.Config) bool {
	if !wp.isAgentCoolingDown(quotaPauseKey(job.Agent, job.Provider, cfg)) {
		return false
	}
	// A quota may apply to only one model. Let each explicit target run.
	s := jobFallbacks(job)
	return len(s.Fallbacks) == 0 && s.Progress == nil
}

// quotaPauseKey names the account a job's quota belongs to. It resolves the
// default Codex provider, so a pause stays with its provider when the default
// changes.
func quotaPauseKey(agentName, provider string, cfg *config.Config) string {
	name := agent.CanonicalName(agentName)
	if name != "codex" {
		return name
	}
	defaultProvider, _ := cfg.Agent.Codex.Config["model_provider"].(string)
	provider = cmp.Or(strings.TrimSpace(provider), strings.TrimSpace(defaultProvider), "openai")
	if provider == "openai" {
		return name
	}
	return name + ":" + provider
}

func applyJobProvider(a agent.Agent, provider, model string, cfg *config.Config) (agent.Agent, error) {
	provider = strings.TrimSpace(provider)
	if provider == "" {
		return a, nil
	}
	switch selected := a.(type) {
	case *agent.PiAgent:
		return selected.WithProvider(provider), nil
	case *agent.CodexAgent:
		configured, err := selected.WithProvider(provider, cfg.Agent.Codex)
		if err != nil {
			return a, err
		}
		if provider != "openai" && strings.TrimSpace(model) == "" {
			return a, fmt.Errorf("a model is required for the selected provider")
		}
		return configured, nil
	default:
		// Older jobs and panel settings can carry unused provider names.
		return a, nil
	}
}

func clearSignInOnSuccess(agentName, provider string, cfg *config.Config) {
	if !separateCodexProvider(agentName, provider, cfg) {
		agent.ClearSignInNeeded(agentName)
	}
}

// failOrRetryContext retries a non-agent error or marks the job as failed.
func (wp *WorkerPool) failOrRetryContext(
	_ context.Context, workerID string, job *storage.ReviewJob, agentName string, errorMsg string,
) {
	wp.runAttemptTransition(workerID, job, func() {
		wp.failOrRetryInnerLocked(workerID, job, agentName, errorMsg, false, nil)
	})
}

// jobTimeoutKey carries the timeout processJob resolved from its config
// snapshot on the job context.
type jobTimeoutKey struct{}

// agentTimeoutMessage reports the configured timeout of a context derived from
// processJob's job context.
func agentTimeoutMessage(ctx context.Context) string {
	timeout := ctx.Value(jobTimeoutKey{}).(time.Duration)
	return fmt.Sprintf("%s %s", agentTimeoutErrorPrefix, timeout.Round(time.Second))
}

// failOrRetryAgentContext is like failOrRetryContext but allows failover to a
// backup agent when retries are exhausted. Used for agent-execution errors
// where switching agents may resolve the issue.
func (wp *WorkerPool) failOrRetryAgentContext(
	ctx context.Context, workerID string, job *storage.ReviewJob, agentName string, errorMsg string,
) {
	if ctx.Err() == context.DeadlineExceeded {
		wp.failoverOrFailNonRetryableAgentContext(ctx, workerID, job, agentName, agentTimeoutMessage(ctx))
		return
	}
	wp.runAttemptTransition(workerID, job, func() {
		wp.failOrRetryInnerLocked(workerID, job, agentName, errorMsg, true, nil)
	})
}

// failOrRetryAgentExecutionContext preserves the typed category attached by an
// agent adapter until existing provider-limit classification has run. Unknown
// pre-protocol failures skip same-agent retries and use the non-retryable
// backup path; recognized quota, session, and transient signals retain their
// existing behavior.
func (wp *WorkerPool) failOrRetryAgentExecutionContext(
	ctx context.Context,
	workerID string,
	job *storage.ReviewJob,
	cfg *config.Config,
	agentName string,
	executable string,
	executionErr error,
) {
	if ctx.Err() == context.DeadlineExceeded {
		wp.failoverOrFailNonRetryableAgentContext(ctx, workerID, job, agentName, agentTimeoutMessage(ctx))
		return
	}
	// A review that ran but produced no verdict (typically an unreadable
	// diff) is deterministic for that agent: retrying it wastes runs. Fail
	// over to the backup agent at once, or fail with the agent output kept
	// in the stored error so the reason stays inspectable.
	if noVerdict, ok := errors.AsType[*review.NoVerdictError](executionErr); ok {
		wp.failoverOrFailNonRetryableAgentContext(
			ctx, workerID, job, agentName, review.NoVerdictMessage(noVerdict),
		)
		return
	}
	errorMsg := redactProviderKey(agentName, job.Provider, fmt.Sprintf("agent: %v", executionErr), cfg)
	classification, attached := agent.LimitClassificationFromError(executionErr)
	if !attached {
		classification = wp.classify(agent.CanonicalName(agentName), errorMsg)
	}
	separate := separateCodexProvider(agentName, job.Provider, cfg)
	// Each provider words a rejected key its own way after the status.
	rejectedKey := separate && strings.Contains(errorMsg, "401 Unauthorized:")
	if (classification.Kind == agent.LimitKindNone || classification.Kind == agent.LimitKindPermanent) &&
		(classification.SignIn || agent.IsSignInError(errorMsg) || rejectedKey) {
		if separate {
			wp.failoverOrFailNonRetryableAgentContext(ctx, workerID, job, agentName,
				fmt.Sprintf("Codex provider %q authentication failed; check the daemon's Codex login or the provider's API key\n\nDetails: %s", strings.TrimSpace(job.Provider), errorMsg))
			return
		}
		// Retrying cannot help until the person signs in.
		agent.MarkSignInNeeded(agentName, executable)
		wp.failoverOrFailNonRetryableAgentContext(
			ctx, workerID, job, agentName, agent.SignInErrorText(agentName, executable, errorMsg),
		)
		return
	}
	if classification.Kind == agent.LimitKindNone && agent.IsUnavailable(executionErr) {
		wp.failoverOrFailNonRetryableAgentContext(
			ctx, workerID, job, agentName, review.UnavailableError(errorMsg),
		)
		return
	}
	if attached && classification.Kind == agent.LimitKindTransient {
		errorMsg = review.OutageError(errorMsg)
	}
	wp.runAttemptTransition(workerID, job, func() {
		wp.failOrRetryInnerLocked(
			workerID, job, agentName, errorMsg, true, &classification,
		)
	})
}

// finalErrorMsg tags the stored error with review.OutageErrorPrefix when an
// agent failure classifies as a transient provider outage or session cap so the
// CI batch layer can treat it as retryable rather than a genuine failure.
// Non-agent and non-transient errors are returned unchanged.
func (wp *WorkerPool) finalErrorMsg(agentName, errorMsg string, agentError bool) string {
	if !agentError {
		return errorMsg
	}
	switch wp.classify(agent.CanonicalName(agentName), errorMsg).Kind {
	case agent.LimitKindTransient, agent.LimitKindSession:
		return review.OutageError(errorMsg)
	default:
		return errorMsg
	}
}

func (wp *WorkerPool) cooldownAgentForLimit(
	workerID, agentName string, job *storage.ReviewJob,
	classification agent.LimitClassification,
) {
	dur := wp.agentQuotaCooldown()
	if classification.CooldownFor > 0 && classification.CooldownFor < dur {
		dur = classification.CooldownFor
	}
	if !classification.ResetAt.IsZero() {
		if until := time.Until(classification.ResetAt); until > 0 && until < dur {
			dur = until
		}
	}
	wp.cooldownAgent(quotaPauseKey(agentName, job.Provider, wp.cfgGetter.Config()), time.Now().Add(dur))
	log.Printf("[%s] Agent %s limit exhausted, cooldown %v", workerID, agentName, dur)
}

func (wp *WorkerPool) failOrRetryInnerLocked(
	workerID string,
	job *storage.ReviewJob,
	agentName string,
	errorMsg string,
	agentError bool,
	classificationOverride *agent.LimitClassification,
) {
	// RetryJob clears sessions. Rebuttals must never start fresh.
	if job.Source == storage.JobSourceRebuttal {
		if agentError {
			cls := wp.classify(agent.CanonicalName(agentName), errorMsg)
			if classificationOverride != nil {
				cls = *classificationOverride
			}
			if cls.Kind == agent.LimitKindQuota || cls.Kind == agent.LimitKindSession {
				wp.cooldownAgentForLimit(workerID, agentName, job, cls)
			}
		}
		wp.failoverOrFailNonRetryableAgentLocked(workerID, job, agentName, errorMsg)
		return
	}
	// Quota and session-limit errors skip retries entirely — cool down
	// the agent and attempt failover or fail. Behavior matches the
	// original isQuotaError branch; classification now lives in
	// internal/agent (ClassifyLimit) so the CLI fix loop can share it.
	if agentError {
		cls := wp.classify(agent.CanonicalName(agentName), errorMsg)
		if classificationOverride != nil {
			cls = *classificationOverride
		}
		switch cls.Kind {
		case agent.LimitKindPermanent:
			wp.failoverOrFailNonRetryableAgentLocked(workerID, job, agentName, errorMsg)
			return
		case agent.LimitKindQuota, agent.LimitKindSession:
			wp.cooldownAgentForLimit(workerID, agentName, job, cls)
			prefix := review.QuotaErrorPrefix
			label := "quota"
			if cls.Kind == agent.LimitKindSession {
				prefix = review.OutageErrorPrefix
				label = "session limit"
			}
			wp.failoverOrFailWithPrefixLocked(workerID, job, agentName, errorMsg, prefix, label)
			return
		case agent.LimitKindNone:
			if errorMsg != "" {
				log.Printf("[%s] unclassified agent error from %s: %s",
					workerID, agentName, logExcerpt(errorMsg))
			}
			// fall through to context-window / retry handling
		case agent.LimitKindTransient:
			// fall through to retry handling
		}
	}
	if agentError && isContextWindowError(errorMsg) {
		wp.failoverOrFailNonRetryableAgentLocked(workerID, job, agentName, errorMsg)
		return
	}

	retried, err := wp.db.RetryJob(job.ID, workerID, maxRetries, wp.retryBackoff)
	if err != nil {
		log.Printf("[%s] Error retrying job: %v", workerID, err)
		if updated, fErr := wp.failJobAndInvalidateBudget(job.ID, workerID, wp.finalErrorMsg(agentName, errorMsg, agentError)); fErr != nil {
			log.Printf("[%s] Error failing job %d: %v", workerID, job.ID, fErr)
		} else if updated {
			wp.broadcastFailed(job, agentName, errorMsg)
			if wp.errorLog != nil {
				wp.errorLog.LogError("worker", fmt.Sprintf("job %d failed: %s", job.ID, errorMsg), job.ID)
			}
			wp.logJobFailed(job.ID, workerID, agentName, errorMsg)
		}
		return
	}

	if retried {
		retryCount, _ := wp.db.GetJobRetryCount(job.ID)
		log.Printf("[%s] Job %d %s queued for retry (%d/%d)",
			workerID, job.ID, job.RepoName, retryCount, maxRetries)
	} else {
		if agentError && wp.tryFailoverLocked(workerID, job, agentName) {
			return
		}

		// No backup or failover failed -- mark as failed
		if updated, fErr := wp.failJobAndInvalidateBudget(job.ID, workerID, wp.finalErrorMsg(agentName, errorMsg, agentError)); fErr != nil {
			log.Printf("[%s] Error failing job %d: %v", workerID, job.ID, fErr)
		} else if updated {
			log.Printf("[%s] Job %d %s %sreview/%s failed after %d retries",
				workerID, job.ID, job.RepoName,
				reviewTypeTag(job.ReviewType), agentName,
				maxRetries)
			wp.broadcastFailed(job, agentName, errorMsg)
			if wp.errorLog != nil {
				wp.errorLog.LogError("worker", fmt.Sprintf("job %d failed after %d retries: %s", job.ID, maxRetries, errorMsg), job.ID)
			}
			wp.logJobFailed(job.ID, workerID, agentName, errorMsg)
		}
	}
}

func (wp *WorkerPool) failoverOrFailNonRetryableAgentContext(
	_ context.Context,
	workerID string, job *storage.ReviewJob,
	agentName, errorMsg string,
) {
	wp.runAttemptTransition(workerID, job, func() {
		wp.failoverOrFailNonRetryableAgentLocked(workerID, job, agentName, errorMsg)
	})
}

func (wp *WorkerPool) failoverOrFailNonRetryableAgentLocked(
	workerID string, job *storage.ReviewJob, agentName, errorMsg string,
) {
	if wp.tryFailoverLocked(workerID, job, agentName) {
		return
	}
	wp.failNonRetryableJobLocked(workerID, job, agentName, errorMsg)
}

func (wp *WorkerPool) failNonRetryableJobLocked(
	workerID string, job *storage.ReviewJob, agentName, errorMsg string,
) {
	if updated, err := wp.failJobAndInvalidateBudget(job.ID, workerID, errorMsg); err != nil {
		log.Printf("[%s] Error failing job %d: %v", workerID, job.ID, err)
	} else if updated {
		log.Printf("[%s] Job %d %s %sreview/%s failed without retry: %s",
			workerID, job.ID, job.RepoName,
			reviewTypeTag(job.ReviewType), agentName, errorMsg)
		wp.broadcastFailed(job, agentName, errorMsg)
		if wp.errorLog != nil {
			wp.errorLog.LogError("worker", fmt.Sprintf("job %d failed without retry: %s", job.ID, errorMsg), job.ID)
		}
		wp.logJobFailed(job.ID, workerID, agentName, errorMsg)
	}
}

// failoverWorkflow returns the config workflow key for backup
// agent/model resolution. Fix jobs map to "fix"; specialized review
// jobs use their review-type workflow mapping.
func failoverWorkflow(job *storage.ReviewJob) string {
	if job.IsFixJob() {
		return "fix"
	}
	return config.WorkflowForReviewType(job.ReviewType)
}

// resolveBackupAgent determines the backup agent for a job. A frozen
// experiment plan is authoritative, including an explicit empty backup.
// Ordinary jobs retain the workflow-config fallback.
func (wp *WorkerPool) resolveBackupAgent(job *storage.ReviewJob) string {
	primaryAgent, provider := job.Agent, job.Provider
	if progress := jobFallbacks(job).Progress; progress != nil {
		primaryAgent, provider = progress.Primary.Agent, progress.Primary.Provider
	}
	if job.Source == storage.JobSourceRebuttal || customCodexProvider(primaryAgent, provider) {
		return ""
	}
	// An explicit per-job backup wins, for reliability: the enqueuer (e.g. a CI
	// panel synthesis) chose this failover deliberately. Canonicalize the alias
	// (e.g. "claude" -> "claude-code") via the registry; fall back to the raw
	// value if the name is unknown so the override is never silently dropped.
	// Note: agent.Get resolves from the registry, not PATH, so this does not
	// require local installation.
	if (job.FrozenExperimentPlan != nil || hasSuppliedReviewSettings(job)) && job.BackupAgent == "" {
		return ""
	}
	if job.BackupAgent != "" {
		if resolved, err := agent.Get(job.BackupAgent); err == nil {
			return resolved.Name()
		}
		return job.BackupAgent
	}
	if job.JobType == storage.JobTypeSynthesis {
		return ""
	}
	cfg := wp.cfgGetter.Config()
	configRoot := GoalReviewConfigRepoPath(job)
	resolution, err := agent.ResolveWorkflowConfig(
		"", configRoot, cfg, failoverWorkflow(job), "",
	)
	if err != nil {
		return ""
	}
	backup := resolution.BackupAgent
	if backup == "" {
		return ""
	}
	// Resolve exactly the configured backup using the config-aware path so
	// command overrides and configured ACP aliases participate in failover
	// without falling through to unrelated agents.
	resolved, err := agent.GetAvailableExactWithConfig(configRoot, backup, cfg)
	if err != nil {
		return ""
	}
	if job.IsGoalReviewJob() && goalreview.ValidateAgent(resolved) != nil {
		return ""
	}
	if resolution.AgentMatches(resolved.Name(), job.Agent) && len(jobFallbacks(job).Fallbacks) == 0 {
		return ""
	}
	return resolved.Name()
}

// resolveBackupModel returns the frozen experiment value when present.
// Ordinary jobs retain the workflow-config fallback.
func (wp *WorkerPool) resolveBackupModel(job *storage.ReviewJob) string {
	// Stored backup agent present => use the stored model, even if empty. Never
	// fall through to the workflow backup model, which is resolved for a
	// different agent (the user's F7 guardrail).
	if job.FrozenExperimentPlan != nil || hasSuppliedReviewSettings(job) {
		return job.BackupModel
	}
	if job.BackupAgent != "" {
		return job.BackupModel
	}
	if job.JobType == storage.JobTypeSynthesis {
		return ""
	}
	cfg := wp.cfgGetter.Config()
	configRoot := GoalReviewConfigRepoPath(job)
	resolution, err := agent.ResolveWorkflowConfig(
		"", configRoot, cfg, failoverWorkflow(job), "",
	)
	if err != nil {
		return ""
	}
	backup := strings.TrimSpace(resolution.BackupAgent)
	if backup == "" {
		return ""
	}
	// Resolve the model for the concrete backup agent through the same
	// chokepoint the enqueue paths use so the ACP backup pairing guard
	// applies: an inherited global default_backup_model must not be
	// persisted for a mispaired ACP backup agent, or the failover attempt
	// would hand ACP a model it never advertised and fail again.
	if len(jobFallbacks(job).Fallbacks) > 0 {
		resolution.PreferredAgent = ""
	}
	return resolution.ModelForSelectedAgent(backup, "")
}

// broadcastFailed sends a review.failed event for a job
func (wp *WorkerPool) broadcastFailed(job *storage.ReviewJob, agentName, errorMsg string) {
	wtPath := ""
	if job.WorktreePath != "" {
		if _, err := os.Stat(job.WorktreePath); err == nil {
			wtPath = job.WorktreePath
		}
	}
	event := eventForJob(jobEventType(job, "failed"), job, job.ID)
	event.Agent = agentName
	event.Error = errorMsg
	event.WorktreePath = wtPath
	wp.broadcaster.Broadcast(event)
	// broadcastFailed is the terminal-failure chokepoint (never reached on
	// retry/failover), so a member that finally fails releases its panel's
	// synthesis here. No-op for non-member and synthesis jobs (role gate).
	wp.releaseIfPanelMember(job)
}

// memberInstructionSuffix returns the trusted reviewer-instruction block to
// append to a panel member's review prompt. It returns "" for a non-member job,
// or when the member config is missing/unparseable or carries no instructions.
func memberInstructionSuffix(job *storage.ReviewJob) string {
	if job.PanelRole != storage.PanelRoleMember || job.PanelMemberConfigJSON == "" {
		return ""
	}
	var m config.ResolvedMember
	if json.Unmarshal([]byte(job.PanelMemberConfigJSON), &m) != nil || m.Instructions == "" {
		return ""
	}
	return fmt.Sprintf(
		"\n\n## Additional reviewer instructions (panel: %s / member: %s)\n%s\n",
		job.PanelName, job.PanelMemberName, m.Instructions,
	)
}

func resolveJobTimeoutDuration(job *storage.ReviewJob, defaultMinutes int) time.Duration {
	defaultDuration := time.Duration(defaultMinutes) * time.Minute
	if job.PanelRole != storage.PanelRoleMember || job.PanelMemberConfigJSON == "" {
		return defaultDuration
	}
	var m config.ResolvedMember
	if json.Unmarshal([]byte(job.PanelMemberConfigJSON), &m) != nil || m.Timeout == "" {
		return defaultDuration
	}
	d, err := time.ParseDuration(m.Timeout)
	if err != nil || d <= 0 {
		return defaultDuration
	}
	return d
}

// releaseIfPanelMember releases a panel run's blocked synthesis job when this
// member reaches a terminal state. MaybeReleasePanelSynthesis is idempotent and
// only releases once every member is terminal, so calling it on each member's
// terminal transition is safe; the Task 7 sweep is the backstop.
func (wp *WorkerPool) releaseIfPanelMember(job *storage.ReviewJob) {
	if job.PanelRole == storage.PanelRoleMember && job.PanelRunUUID != nil {
		if err := wp.db.MaybeReleasePanelSynthesis(*job.PanelRunUUID); err != nil {
			log.Printf("panel %s: release synthesis: %v", job.PanelRunUUID, err)
		}
	}
}

// sessionTokenUsage is the usage gathered for one attempt before it is stored.
type sessionTokenUsage struct {
	capturedSession  string
	wasResumed       bool
	logUsage         *tokens.Usage
	providerUsage    *tokens.Usage
	allowSessionless bool
}

// withUnpricedPhase includes usage from a disposable session whose cost cannot be fetched.
func (collected *sessionTokenUsage) withUnpricedPhase(sessionRan bool, u *tokens.Usage) {
	if u == nil {
		return
	}
	collected.allowSessionless = true
	aggregate := func(usage *tokens.Usage) *tokens.Usage {
		var combined *tokens.Usage
		if sessionRan && usage != nil {
			combined = backfill.AggregateTokenUsages([]*tokens.Usage{usage, u})
			// Count checker tokens while preserving the synthesis's known cost.
			if combined != nil {
				combined.CostUSD = usage.CostUSD
				combined.HasCost = usage.HasCost
			}
		} else {
			combined = backfill.AggregateTokenUsages([]*tokens.Usage{u})
		}
		if combined != nil {
			var sessionID string
			var sessionIDs []string
			if collected.capturedSession != "" && !collected.wasResumed {
				sessionID = collected.capturedSession
				sessionIDs = []string{collected.capturedSession}
			}
			combined.ThreadID = sessionID
			combined.ProviderSessionIDs = sessionIDs
			combined.ExpectedProviderSessions = 1
			if sessionRan {
				combined.ExpectedProviderSessions = 2
			}
		}
		return combined
	}
	if collected.providerUsage != nil {
		collected.providerUsage = aggregate(backfill.MergeTokenUsage(tokens.ToJSON(collected.logUsage), collected.providerUsage))
	}
	collected.logUsage = aggregate(collected.logUsage)
}

// collectTokenUsageForSession reads usage from the job log and the usage
// provider. The provider lookup can run an external command, so callers must
// not hold the attempt lock: claimed jobs wait for that lock before they
// register for cancellation and timeout.
func (wp *WorkerPool) collectTokenUsageForSession(
	ctx context.Context, workerID string, job *storage.ReviewJob, capturedSession string,
) sessionTokenUsage {
	// Only fetch agentsview usage for fresh sessions (where we captured a new
	// session ID). Resumed-session agentsview totals are cumulative across
	// turns, but usage events in the job log belong to this job's stream and
	// are safe to parse below.
	collected := sessionTokenUsage{
		capturedSession: capturedSession,
		wasResumed:      job.SessionID != "" && capturedSession == job.SessionID,
	}
	logUsage, logErr := parseJobLogUsage(job.ID, job.Agent)
	if logErr != nil {
		log.Printf("[%s] Warning: parse token usage from job log for job %d: %v",
			workerID, job.ID, logErr)
	}
	collected.logUsage = logUsage

	// A log that sums several sessions is stored as it is. When it carries no
	// cost, reconciliation prices every session it names.
	if capturedSession != "" && !collected.wasResumed && !logUsageCoversSeveralSessions(logUsage) {
		fetched, tokenErr := wp.fetchFreshSessionUsage(
			ctx, wp.fetchTokenUsage, capturedSession,
		)
		switch {
		case tokenErr == nil:
			collected.providerUsage = fetched
		case !errors.Is(tokenErr, tokens.ErrUsageProviderUnavailable):
			log.Printf("[%s] Warning: fetch token usage for job %d: %v",
				workerID, job.ID, tokenErr)
		}
	}
	return collected
}

// storeTokenUsageForSession saves collected usage on the job's terminal row.
// Writes are pinned to the attempt that collected the usage.
func (wp *WorkerPool) storeTokenUsageForSession(
	workerID string, job *storage.ReviewJob, collected sessionTokenUsage,
) {
	capturedSession, wasResumed := collected.capturedSession, collected.wasResumed
	logUsage, providerUsage := collected.logUsage, collected.providerUsage
	usage := backfill.MergeTokenUsage(tokens.ToJSON(logUsage), providerUsage)
	needsLateCost := capturedSession != "" && !wasResumed &&
		backfill.NeedsTokenCostBackfill(tokens.ToJSON(usage))
	if needsLateCost {
		wp.queueTokenCostRetry(job.ID)
	}

	if usage == nil {
		return
	}
	sessionID := capturedSession
	if sessionID == "" {
		sessionID = usage.ThreadID
	}
	if sessionID == "" && !collected.allowSessionless {
		return
	}
	current, err := wp.db.GetJobByID(job.ID)
	if err != nil {
		log.Printf("[%s] Warning: reload job %d before saving token usage: %v",
			workerID, job.ID, err)
		return
	}
	_, _, err = backfill.StoreCapturedTokenUsage(
		wp.db,
		backfill.CapturedUsage{
			JobID:             job.ID,
			SessionID:         sessionID,
			ExistingJSON:      current.TokenUsage,
			ExpectedStartedAt: job.StartedAtRaw,
		},
		logUsage,
		providerUsage,
	)
	wp.invalidateBudgetSpend()
	if err != nil {
		log.Printf("[%s] Warning: save token usage for job %d: %v",
			workerID, job.ID, err)
		if capturedSession != "" && !wasResumed {
			wp.queueTokenCostRetry(job.ID)
		}
	}
}

func (wp *WorkerPool) fetchTokenUsage(
	ctx context.Context, sessionID string,
) (*tokens.Usage, error) {
	if wp.tokenUsageFetcher != nil {
		return wp.tokenUsageFetcher(ctx, sessionID)
	}
	cfg := wp.cfgGetter.Config()
	fetchConfig, err := tokens.FetchConfigFromConfig(cfg)
	if err != nil {
		return nil, err
	}
	return tokens.LookupSessionUsage(ctx, sessionID, fetchConfig)
}

func (wp *WorkerPool) fetchTokenUsageBatch(
	ctx context.Context, ids []string,
) (map[string]tokens.SessionUsageResult, error) {
	if wp.tokenUsageBatchFetcher != nil {
		return wp.tokenUsageBatchFetcher(ctx, ids)
	}
	if wp.tokenUsageFetcher != nil {
		return nil, tokens.ErrBatchUnsupported
	}
	fetchConfig, err := tokens.FetchConfigFromConfig(wp.cfgGetter.Config())
	if err != nil {
		return nil, tokens.ErrBatchUnsupported
	}
	return tokens.FetchForSessionsWithConfig(ctx, ids, fetchConfig)
}

func (wp *WorkerPool) fetchFreshSessionUsage(
	ctx context.Context,
	fetcher func(context.Context, string) (*tokens.Usage, error),
	sessionID string,
) (*tokens.Usage, error) {
	retryCtx, cancel := context.WithTimeout(ctx, wp.tokenUsageIndexRetryWindow)
	defer cancel()

	for {
		usage, err := fetcher(retryCtx, sessionID)
		// Right after a job ends, a session without usage may still be
		// indexing its token counts, so keep waiting for them.
		if errors.Is(err, tokens.ErrSessionWithoutUsage) {
			usage, err = nil, nil
		}
		if err != nil {
			if retryCtx.Err() != nil {
				return nil, nil
			}
			return nil, err
		}
		if usage != nil {
			return usage, nil
		}

		timer := time.NewTimer(wp.tokenUsageIndexRetryInterval)
		select {
		case <-retryCtx.Done():
			if !timer.Stop() {
				<-timer.C
			}
			return nil, nil
		case <-timer.C:
		}
	}
}

func (wp *WorkerPool) agentQuotaCooldown() time.Duration {
	if wp == nil || wp.cfgGetter == nil {
		return config.DefaultAgentQuotaCooldown
	}
	return config.ResolveAgentQuotaCooldown(wp.cfgGetter.Config())
}

func isContextWindowError(errMsg string) bool {
	lower := strings.ToLower(errMsg)
	patterns := []string{
		"context window",
		"ran out of room",
		"context_length_exceeded",
		"maximum context length",
		"input is too long",
		"prompt is too long",
	}
	for _, p := range patterns {
		if strings.Contains(lower, p) {
			return true
		}
	}
	return false
}

// cooldownAgent records the cooldown expiry for an agent, bounded by the
// current configured maximum. Later provider hints may shorten an existing
// cooldown; a subsequent quota error can extend it again, but never past config.
func (wp *WorkerPool) cooldownAgent(name string, until time.Time) {
	name = agent.CanonicalName(name)
	until = wp.clampAgentCooldownExpiry(until, time.Now())
	wp.agentCooldownsMu.Lock()
	defer wp.agentCooldownsMu.Unlock()
	wp.agentCooldowns[name] = until
}

// isAgentCoolingDown returns true if the agent is currently in a
// quota cooldown period. Expired entries are cleaned up eagerly.
func (wp *WorkerPool) isAgentCoolingDown(name string) bool {
	name = agent.CanonicalName(name)
	now := time.Now()
	wp.agentCooldownsMu.RLock()
	expiry, ok := wp.agentCooldowns[name]
	if !ok {
		wp.agentCooldownsMu.RUnlock()
		return false
	}
	if now.After(expiry) {
		wp.agentCooldownsMu.RUnlock()
		if wp.testHookCooldownLockUpgrade != nil {
			wp.testHookCooldownLockUpgrade()
		}
		wp.agentCooldownsMu.Lock()
		cooling := wp.clampActiveCooldownLocked(name)
		wp.agentCooldownsMu.Unlock()
		return cooling
	}
	clampedExpiry := wp.clampAgentCooldownExpiry(expiry, now)
	if clampedExpiry.Before(expiry) {
		wp.agentCooldownsMu.RUnlock()
		wp.agentCooldownsMu.Lock()
		cooling := wp.clampActiveCooldownLocked(name)
		wp.agentCooldownsMu.Unlock()
		return cooling
	}
	wp.agentCooldownsMu.RUnlock()
	return true
}

// clampActiveCooldownLocked rechecks and clamps a cooldown under the write lock.
// The caller must hold agentCooldownsMu for writing.
func (wp *WorkerPool) clampActiveCooldownLocked(name string) bool {
	expiry, ok := wp.agentCooldowns[name]
	if !ok {
		return false
	}
	now := time.Now()
	if now.After(expiry) {
		delete(wp.agentCooldowns, name)
		return false
	}
	clampedExpiry := wp.clampAgentCooldownExpiry(expiry, now)
	if clampedExpiry.Before(expiry) {
		wp.agentCooldowns[name] = clampedExpiry
	}
	return true
}

func (wp *WorkerPool) clampAgentCooldownExpiry(expiry, now time.Time) time.Time {
	maxExpiry := now.Add(wp.agentQuotaCooldown())
	if expiry.After(maxExpiry) {
		return maxExpiry
	}
	return expiry
}

func (wp *WorkerPool) failCooldownOrFailoverContext(
	_ context.Context,
	workerID string, job *storage.ReviewJob,
	agentName, errorMsg string,
) {
	wp.failoverOrFailWithPrefixContext(workerID, job, agentName, errorMsg, review.QuotaErrorPrefix, "quota")
}

func (wp *WorkerPool) failoverOrFailWithPrefixContext(
	workerID string, job *storage.ReviewJob,
	agentName, errorMsg, prefix, label string,
) {
	wp.runAttemptTransition(workerID, job, func() {
		wp.failoverOrFailWithPrefixLocked(workerID, job, agentName, errorMsg, prefix, label)
	})
}

func (wp *WorkerPool) failoverOrFailWithPrefixLocked(
	workerID string, job *storage.ReviewJob,
	agentName, errorMsg, prefix, label string,
) {
	if wp.tryFailoverLocked(workerID, job, agentName) {
		return
	}
	wp.failJobWithPrefixLocked(workerID, job, agentName, errorMsg, prefix, label)
}

// Keep the full list for reruns. Next is one past the selected entry, or
// one past the end of the list after switching to the legacy backup.
type fallbackProgress struct {
	Primary config.FallbackTarget `json:"primary"`
	Next    int                   `json:"next"`
}

type fallbackSnapshot struct {
	Fallbacks []config.FallbackTarget `json:"fallbacks,omitempty"`
	Progress  *fallbackProgress       `json:"fallback_progress,omitzero"`
	raw       string
}

func jobFallbacks(job *storage.ReviewJob) fallbackSnapshot {
	var snapshot fallbackSnapshot
	if job.PanelMemberConfigJSON != "" && json.Unmarshal([]byte(job.PanelMemberConfigJSON), &snapshot) != nil {
		return fallbackSnapshot{}
	}
	snapshot.raw = fallbackSettings(cmp.Or(job.PanelMemberConfigJSON, "{}"), snapshot.Progress)
	return snapshot
}

const progressKey = `"fallback_progress":`

// Session reuse compares settings byte for byte. Only strip a cursor we
// decoded at the top level, since an ACP agent can have the same name.
func fallbackSettings(raw string, progress *fallbackProgress) string {
	if progress == nil {
		return raw
	}
	if settings, _, ok := strings.CutLast(raw, ","+progressKey); ok {
		return settings + "}"
	}
	if strings.HasPrefix(raw, "{"+progressKey) {
		return "{}"
	}
	return raw
}

func (s fallbackSnapshot) encode() (string, error) {
	if s.Progress == nil {
		return s.raw, nil
	}
	raw, err := json.Marshal(s.Progress)
	if err != nil {
		return "", err
	}
	body := strings.TrimSuffix(s.raw, "}")
	if body != "{" {
		body += ","
	}
	return body + progressKey + string(raw) + "}", nil
}

func (wp *WorkerPool) handleAgentSelectionError(ctx context.Context, workerID string, job *storage.ReviewJob, err error) {
	msg := fmt.Sprintf("get agent: %v", err)
	if len(jobFallbacks(job).Fallbacks) > 0 {
		wp.failoverOrFailNonRetryableAgentContext(ctx, workerID, job, job.Agent, review.UnavailableError(msg))
		return
	}
	wp.failOrRetryAgentContext(ctx, workerID, job, job.Agent, msg)
}

func normalizedFallback(target config.FallbackTarget) config.FallbackTarget {
	target.Agent = agent.CanonicalName(strings.TrimSpace(target.Agent))
	target.Model = strings.TrimSpace(target.Model)
	target.Provider = strings.TrimSpace(target.Provider)
	return target
}

func (wp *WorkerPool) tryFailoverLocked(workerID string, job *storage.ReviewJob, agentName string) bool {
	s := jobFallbacks(job)
	current := config.FallbackTarget{Agent: job.Agent, Model: job.Model, Provider: job.Provider}
	if s.Progress == nil {
		s.Progress = &fallbackProgress{Primary: current}
	}
	current.Agent = agent.CanonicalName(current.Agent)
	if s.Progress.Next > len(s.Fallbacks) {
		return false
	}
	var target config.FallbackTarget
	for s.Progress.Next < len(s.Fallbacks) {
		candidate := normalizedFallback(s.Fallbacks[s.Progress.Next])
		s.Progress.Next++
		if candidate.Agent != "" && candidate != current {
			target = candidate
			break
		}
	}
	explicit := len(s.Fallbacks) > 0
	if target.Agent == "" {
		backup := agent.CanonicalName(wp.resolveBackupAgent(job))
		explicit = explicit || (job.JobType == storage.JobTypeSynthesis && backup == current.Agent)
		if backup == "" || (!explicit && (backup == agent.CanonicalName(agentName) || wp.isAgentCoolingDown(quotaPauseKey(backup, "", wp.cfgGetter.Config())))) {
			return false
		}
		target = config.FallbackTarget{Agent: backup, Model: wp.resolveBackupModel(job), Provider: s.Progress.Primary.Provider}
		if backup == "codex" {
			target.Provider = ""
		}
		primary := s.Progress.Primary
		primary.Agent = agent.CanonicalName(primary.Agent)
		for _, tried := range s.Fallbacks {
			if normalizedFallback(tried) == target {
				return false
			}
		}
		if target == current || target == primary {
			return false
		}
		s.Progress.Next++
	}
	var snapshot string
	if explicit {
		var err error
		snapshot, err = s.encode()
		if err != nil {
			return false
		}
	}
	// Finalize the owned attempt even if the agent context was canceled.
	changed, err := wp.db.FailoverJobToTarget(context.Background(), job.ID, workerID, target.Agent, target.Model, target.Provider, snapshot)
	if err != nil {
		log.Printf("[%s] Error attempting failover for job %d: %v", workerID, job.ID, err)
	}
	if changed {
		log.Printf("[%s] Job %d failing over from %s to %s/%s", workerID, job.ID, agentName, target.Agent, target.Model)
	}
	return changed
}

func (wp *WorkerPool) failJobWithPrefixLocked(
	workerID string, job *storage.ReviewJob,
	agentName, errorMsg, prefix, label string,
) {
	storedMsg := prefixedFailure(prefix, errorMsg)
	if updated, err := wp.failJobAndInvalidateBudget(job.ID, workerID, storedMsg); err != nil {
		log.Printf("[%s] Error failing job %d: %v", workerID, job.ID, err)
	} else if updated {
		log.Printf("[%s] Job %d skipped (agent %s %s)",
			workerID, job.ID, agentName, label)
		wp.broadcastFailed(job, agentName, storedMsg)
		if wp.errorLog != nil {
			wp.errorLog.LogError("worker",
				fmt.Sprintf("job %d skipped (%s): %s", job.ID, label, errorMsg),
				job.ID)
		}
		wp.logJobFailed(job.ID, workerID, agentName, storedMsg)
	}
}

func prefixedFailure(prefix, msg string) string {
	if prefix == "" || strings.HasPrefix(msg, prefix) {
		return msg
	}
	if prefix == review.OutageErrorPrefix {
		return review.OutageError(msg)
	}
	return prefix + msg
}

func preparePrebuiltPrompt(
	ctx context.Context, repoPath string, snapshotTarget prompt.SnapshotTarget,
	job *storage.ReviewJob, reviewPrompt string, excludes []string,
) (string, func(), error) {
	if !strings.Contains(reviewPrompt, prompt.DiffFilePathPlaceholder) {
		return reviewPrompt, nil, nil
	}
	builder := prompt.NewBuilder(nil).WithContext(ctx).ForRepo(repoPath, job.RepoID)
	diffFile, cleanup, err := builder.WriteDiffSnapshotTarget(job.GitRef, excludes, snapshotTarget)
	if err != nil {
		return "", nil, fmt.Errorf("prepare diff snapshot for prebuilt prompt: %w", err)
	}
	replacer := strings.NewReplacer(
		shellQuoteForPrompt(prompt.DiffFilePathPlaceholder),
		shellQuoteForPrompt(diffFile),
		prompt.DiffFilePathPlaceholder, diffFile,
	)
	return replacer.Replace(reviewPrompt), cleanup, nil
}

func shellQuoteForPrompt(s string) string {
	if s == "" {
		return "''"
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// logJobFailed logs a job failure to the activity log
func (wp *WorkerPool) logJobFailed(
	jobID int64, workerID, agentName, errorMsg string,
) {
	if wp.activityLog == nil {
		return
	}
	wp.activityLog.Log(
		"job.failed", "worker",
		fmt.Sprintf("job %d failed", jobID),
		map[string]string{
			"job_id": fmt.Sprintf("%d", jobID),
			"worker": workerID,
			"agent":  agentName,
			"error":  errorMsg,
		},
	)
}

func (wp *WorkerPool) logJobStarted(workerID string, job *storage.ReviewJob) {
	if wp.activityLog != nil {
		wp.activityLog.Log(
			"job.started", "worker",
			fmt.Sprintf("job %d started by %s", job.ID, workerID),
			map[string]string{
				"job_id": fmt.Sprintf("%d", job.ID),
				"worker": workerID,
				"agent":  job.Agent,
				"ref":    job.GitRef,
			},
		)
	}
}
