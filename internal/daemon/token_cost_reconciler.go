package daemon

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"slices"
	"sync"
	"time"

	"go.kenn.io/roborev/internal/backfill"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/tokens"
)

const (
	tokenCostRetryBufferSize   = 1024
	tokenCostScanInterval      = time.Minute
	tokenCostRetryInterval     = 15 * time.Second
	tokenCostPageSize          = 20
	tokenCostImmediateAttempts = 3
	tokenUsageLogScanInterval  = 15 * time.Minute
	tokenUsageLogPageSize      = 1000
	// tokenCostMaxCandidateAge bounds both periodic scans: usage indexing lags
	// by minutes, so a week-old miss means the data is gone (deleted session
	// or job log, retired provider) and endlessly rescanning would never
	// resolve it. Older jobs remain reachable via `roborev backfill-tokens`,
	// which scans without an age bound.
	tokenCostMaxCandidateAge = 7 * 24 * time.Hour
)

type tokenCostRetryState struct {
	attempts       int
	ticksRemaining int
}

type tokenCostInFlight struct {
	jobs    map[int64]bool
	cancel  map[int64]context.CancelFunc
	done    chan tokenCostCompletion
	wg      sync.WaitGroup
	down    bool
	probeAt time.Time
}

func newTokenCostInFlight(size int) *tokenCostInFlight {
	return &tokenCostInFlight{jobs: make(map[int64]bool), cancel: make(map[int64]context.CancelFunc), done: make(chan tokenCostCompletion, size)}
}

type tokenCostCompletion struct {
	jobID    int64
	retry    bool
	resolved bool
	err      error
}

func tokenCostProviderUnavailable(err error) bool {
	return errors.Is(err, tokens.ErrUsageProviderUnavailable) || errors.Is(err, tokens.ErrUsageProviderOutage)
}

// tokenCostMissDelay leaves half of each pricing window for a scan pass.
func (wp *WorkerPool) tokenCostMissDelay(count int, age time.Duration) time.Duration {
	limit := 30 * time.Minute
	if age >= 24*time.Hour {
		limit = 12 * time.Hour
	}
	delay := wp.tokenCostScanInterval
	for i := 1; i < count && delay < limit; i++ {
		delay *= 2
	}
	return min(delay, limit)
}

func (wp *WorkerPool) queueTokenCostRetry(jobID int64) {
	if jobID <= 0 {
		return
	}
	select {
	case wp.tokenCostRetryCh <- jobID:
	default:
		// The persistent scan is the durable fallback when the short-retry
		// buffer is full.
	}
}

func (wp *WorkerPool) runTokenCostReconciler() {
	defer wp.wg.Done()

	wp.recoverTokenUsageLogs(wp.stopCtx)
	var cursor int64
	inflight := newTokenCostInFlight(wp.tokenCostPageSize)
	defer inflight.wg.Wait()
	scanTimer := time.NewTimer(0)
	defer scanTimer.Stop()
	logScanTicker := time.NewTicker(wp.tokenUsageLogScanInterval)
	defer logScanTicker.Stop()
	retryTicker := time.NewTicker(wp.tokenCostRetryInterval)
	defer retryTicker.Stop()
	pending := make(map[int64]tokenCostRetryState)

	for {
		select {
		case <-wp.stopCtx.Done():
			return
		case jobID := <-wp.tokenCostRetryCh:
			wp.addTokenCostRetry(pending, jobID)
		case <-retryTicker.C:
			wp.processTokenCostRetries(wp.stopCtx, pending, inflight)
		case completed := <-inflight.done:
			if errors.Is(wp.finishTokenCostLookup(inflight, pending, completed), context.Canceled) {
				continue
			}
			delay := time.Duration(0)
			if tokenCostProviderUnavailable(completed.err) {
				cursor = 0
				delay = wp.tokenCostScanInterval
			}
			scanTimer.Reset(delay)
		case <-scanTimer.C:
			var more bool
			cursor, more = wp.reconcileTokenCostPage(wp.stopCtx, cursor, inflight)
			delay := wp.tokenCostScanInterval
			if more {
				delay = 0
			}
			scanTimer.Reset(delay)
		case <-logScanTicker.C:
			wp.recoverTokenUsageLogs(wp.stopCtx)
		}
	}
}

// finishTokenCostLookup records a finished lookup. A provider outage cancels
// the other lookups and holds new ones until the next probe. It returns the
// lookup's error.
func (wp *WorkerPool) finishTokenCostLookup(
	inflight *tokenCostInFlight, pending map[int64]tokenCostRetryState, completed tokenCostCompletion,
) error {
	delete(inflight.jobs, completed.jobID)
	inflight.cancel[completed.jobID]()
	delete(inflight.cancel, completed.jobID)
	if errors.Is(completed.err, context.Canceled) {
		return completed.err
	}
	if tokenCostProviderUnavailable(completed.err) {
		if !inflight.down {
			log.Printf("token cost reconciliation: usage provider unavailable: %v", completed.err)
			inflight.down = true
			inflight.probeAt = time.Now().Add(wp.tokenCostScanInterval)
			for _, cancel := range inflight.cancel {
				cancel()
			}
		}
	} else if inflight.down {
		inflight.down = false
	}
	if completed.retry {
		wp.finishTokenCostRetry(pending, completed)
	}
	return completed.err
}

func (wp *WorkerPool) recoverTokenUsageLogs(ctx context.Context) {
	var cursor int64
	for {
		if ctx.Err() != nil {
			return
		}
		candidates, err := wp.db.ListTokenUsageLogCandidates(
			cursor, wp.tokenUsageLogPageSize,
			time.Now().Add(-wp.tokenCostMaxCandidateAge),
		)
		if err != nil {
			if !errors.Is(err, context.Canceled) {
				log.Printf("token cost reconciliation: recover job logs: %v", err)
			}
			return
		}
		if len(candidates) == 0 {
			return
		}
		for _, candidate := range candidates {
			wp.recoverTokenUsageLog(ctx, candidate)
			cursor = candidate.JobID
		}
	}
}

func (wp *WorkerPool) recoverTokenUsageLog(ctx context.Context, candidate storage.TokenUsageLogCandidate) {
	current, err := JobLogIsCurrentAttempt(candidate.JobID, &candidate.StartedAt)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	if err != nil {
		log.Printf("token cost reconciliation: job %d log: %v", candidate.JobID, err)
		return
	}
	if !current {
		return
	}
	existing := tokens.ParseJSON(candidate.TokenUsage)
	logUsage, err := parseJobLogUsage(candidate.JobID, candidate.Agent)
	if err != nil {
		log.Printf("token cost reconciliation: job %d log: %v", candidate.JobID, err)
		return
	}

	sessionID := ""
	if logUsage != nil {
		sessionID = logUsage.ThreadID
	}
	if sessionID == "" && existing != nil {
		sessionID = existing.ThreadID
	}
	if sessionID == "" {
		return
	}
	usage := logUsage
	if usage == nil {
		usage = existing
	}
	var job *storage.ReviewJob
	if usage != nil && usage.HasCost {
		job, err = wp.db.GetJobMetadataContext(ctx, candidate.JobID)
		if err != nil {
			log.Printf("token cost reconciliation: job %d metadata: %v", candidate.JobID, err)
			return
		}
	}
	stored, updated, err := backfill.StoreMergedTokenUsage(
		wp.db,
		backfill.CapturedUsage{
			JobID:             candidate.JobID,
			SessionID:         sessionID,
			ExistingJSON:      candidate.TokenUsage,
			ExpectedStartedAt: candidate.StartedAtRaw,
		},
		usage,
		false,
	)
	if err != nil {
		log.Printf("token cost reconciliation: job %d log save: %v", candidate.JobID, err)
		return
	}
	if updated {
		if wp.budgetRouter != nil {
			wp.budgetRouter.Invalidate()
		}
		if job != nil && backfill.TokenCostChanged(candidate.TokenUsage, stored) {
			broadcastTokenCostUpdate(wp.broadcaster, job)
		}
	}
}

func (wp *WorkerPool) addTokenCostRetry(
	pending map[int64]tokenCostRetryState, jobID int64,
) bool {
	if _, exists := pending[jobID]; exists {
		return true
	}
	if len(pending) >= wp.tokenCostPendingLimit {
		return false
	}
	pending[jobID] = tokenCostRetryState{ticksRemaining: 1}
	return true
}

func (wp *WorkerPool) processTokenCostRetries(
	ctx context.Context, pending map[int64]tokenCostRetryState, inflight *tokenCostInFlight,
) {
	if inflight.down && time.Now().Before(inflight.probeAt) {
		return
	}
	jobIDs := make([]int64, 0, len(pending))
	for jobID, state := range pending {
		if state.ticksRemaining > 0 {
			state.ticksRemaining--
			pending[jobID] = state
		}
		if state.ticksRemaining == 0 {
			jobIDs = append(jobIDs, jobID)
		}
	}
	slices.Sort(jobIDs)
	if len(jobIDs) > wp.tokenCostPageSize {
		jobIDs = jobIDs[:wp.tokenCostPageSize]
	}

	for _, jobID := range jobIDs {
		if inflight.jobs[jobID] {
			continue
		}
		if len(inflight.jobs) >= wp.tokenCostPageSize {
			break
		}
		startTokenCostLookup(ctx, inflight, jobID, true, func(ctx context.Context) (bool, error) {
			return wp.reconcileTokenCostJob(ctx, jobID)
		})
		if inflight.down {
			inflight.probeAt = time.Now().Add(wp.tokenCostScanInterval)
			break
		}
	}
}

// startTokenCostLookup runs one lookup outside the reconciler loop, which
// reads its result from inflight.done.
func startTokenCostLookup(
	ctx context.Context, inflight *tokenCostInFlight, jobID int64, retry bool,
	lookup func(context.Context) (bool, error),
) {
	inflight.jobs[jobID] = true
	lookupCtx, cancel := context.WithCancel(ctx)
	inflight.cancel[jobID] = cancel
	inflight.wg.Go(func() {
		resolved, err := lookup(lookupCtx)
		if lookupCtx.Err() != nil {
			err = lookupCtx.Err()
		}
		inflight.done <- tokenCostCompletion{jobID: jobID, retry: retry, resolved: resolved, err: err}
	})
}

func (wp *WorkerPool) finishTokenCostRetry(pending map[int64]tokenCostRetryState, completed tokenCostCompletion) {
	if tokenCostProviderUnavailable(completed.err) {
		return
	}
	if completed.resolved {
		delete(pending, completed.jobID)
		return
	}
	if completed.err != nil && !errors.Is(completed.err, tokens.ErrSessionWithoutUsage) && !errors.Is(completed.err, context.Canceled) {
		log.Printf("token cost reconciliation: job %d: %v", completed.jobID, completed.err)
	}
	state := pending[completed.jobID]
	state.attempts++
	if state.attempts >= wp.tokenCostImmediateAttempts {
		delete(pending, completed.jobID)
		return
	}
	state.ticksRemaining = 1 << state.attempts
	pending[completed.jobID] = state
}

// reconcileTokenCostPage looks up one page of due candidates. Each lookup can
// start an agentsview process or send an HTTP request, so a job that does not
// resolve is rechecked with exponential backoff. The state is stored per job
// attempt so a daemon restart keeps it. When the batch lookup fails, each
// candidate's lookup runs in the background and reports on inflight.done.
func (wp *WorkerPool) reconcileTokenCostPage(
	ctx context.Context, afterJobID int64, inflight *tokenCostInFlight,
) (int64, bool) {
	now := time.Now()
	if inflight.down && now.Before(inflight.probeAt) {
		return 0, false
	}
	startedAfter := now.Add(-wp.tokenCostMaxCandidateAge)
	candidates, err := wp.db.ListDueTokenCostCandidates(
		ctx, afterJobID, wp.tokenCostPageSize, startedAfter, now,
	)
	if err != nil {
		if !errors.Is(err, context.Canceled) {
			log.Printf("token cost reconciliation: %v", err)
		}
		return afterJobID, false
	}
	if len(candidates) < wp.tokenCostPageSize {
		// The scan wraps here, so drop state for jobs that left the scan.
		if err := wp.db.PruneTokenCostLookups(ctx, startedAfter); err != nil &&
			!errors.Is(err, context.Canceled) {
			log.Printf("token cost reconciliation: %v", err)
		}
	}
	fullPage := len(candidates) == wp.tokenCostPageSize
	truncated := false
	selected := candidates[:0]
	for _, candidate := range candidates {
		if inflight.jobs[candidate.JobID] {
			continue
		}
		if len(selected)+len(inflight.jobs) >= wp.tokenCostPageSize {
			truncated = true
			break
		}
		selected = append(selected, candidate)
		if inflight.down {
			inflight.probeAt = now.Add(wp.tokenCostScanInterval)
			break
		}
	}
	candidates = selected
	if len(candidates) == 0 {
		return 0, false
	}

	var ids []string
	for _, candidate := range candidates {
		sessionIDs, _ := tokenUsageProviderSessions(candidate.TokenCostCandidate)
		ids = append(ids, sessionIDs...)
	}
	fetch := wp.fetchTokenUsage
	reconcile := func(ctx context.Context, candidate storage.DueTokenCostCandidate, fetch func(context.Context, string) (*tokens.Usage, error)) (bool, error) {
		resolved, err := wp.reconcileTokenCostCandidate(ctx, candidate.TokenCostCandidate, fetch)
		if ctx.Err() != nil || errors.Is(err, context.Canceled) || tokenCostProviderUnavailable(err) {
			return resolved, err
		}
		if !resolved {
			wp.recordTokenCostMiss(ctx, candidate, time.Now())
		}
		if err != nil && !errors.Is(err, tokens.ErrSessionWithoutUsage) {
			log.Printf("token cost reconciliation: job %d: %v", candidate.JobID, err)
		}
		return resolved, err
	}
	if len(ids) > 0 {
		results, batchErr := wp.fetchTokenUsageBatch(ctx, ids)
		if ctx.Err() != nil {
			return afterJobID, false
		}
		if batchErr != nil {
			if !errors.Is(batchErr, tokens.ErrBatchUnsupported) {
				log.Printf("token cost reconciliation: batch usage lookup: %v", batchErr)
			}
			for _, candidate := range candidates {
				startTokenCostLookup(ctx, inflight, candidate.JobID, false, func(ctx context.Context) (bool, error) {
					return reconcile(ctx, candidate, wp.fetchTokenUsage)
				})
			}
			if !fullPage && !truncated {
				return 0, false
			}
			return candidates[len(candidates)-1].JobID, fullPage && len(inflight.jobs) < wp.tokenCostPageSize
		}
		inflight.down = false
		fetch = func(ctx context.Context, id string) (*tokens.Usage, error) {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			result := results[id]
			return result.Usage, result.Err
		}
	}

	cursor := afterJobID
	for _, candidate := range candidates {
		_, err := reconcile(ctx, candidate, fetch)
		if ctx.Err() != nil || errors.Is(err, context.Canceled) {
			return cursor, false
		}
		if tokenCostProviderUnavailable(err) {
			log.Printf("token cost reconciliation: usage provider unavailable: %v", err)
			return cursor, false
		}
		cursor = candidate.JobID
	}
	if !fullPage {
		return 0, false
	}
	return cursor, true
}

// recordTokenCostMiss schedules another lookup of an unpriced attempt.
func (wp *WorkerPool) recordTokenCostMiss(
	ctx context.Context, candidate storage.DueTokenCostCandidate, now time.Time,
) {
	lookup := storage.TokenCostLookup{
		JobID:     candidate.JobID,
		StartedAt: candidate.StartedAtRaw,
		SessionID: candidate.SessionID,
		Misses:    candidate.LookupMisses + 1,
	}
	lookup.NextCheckAt = now.Add(wp.tokenCostMissDelay(lookup.Misses, now.Sub(candidate.StartedAt)))
	if err := wp.db.SaveTokenCostLookup(ctx, lookup); err != nil &&
		!errors.Is(err, context.Canceled) {
		log.Printf("token cost reconciliation: job %d: %v", candidate.JobID, err)
	}
}

func (wp *WorkerPool) reconcileTokenCostJob(
	ctx context.Context, jobID int64,
) (bool, error) {
	candidate, err := wp.db.GetTokenCostCandidate(jobID)
	if err != nil {
		return false, err
	}
	if candidate == nil {
		return true, nil
	}
	return wp.reconcileTokenCostCandidate(ctx, *candidate, wp.fetchTokenUsage)
}

func (wp *WorkerPool) reconcileTokenCostCandidate(
	ctx context.Context, candidate storage.TokenCostCandidate,
	fetch func(context.Context, string) (*tokens.Usage, error),
) (bool, error) {
	sessionIDs, expectedSessions := tokenUsageProviderSessions(candidate)
	fetchedSessions := make([]*tokens.Usage, 0, len(sessionIDs))
	for _, sessionID := range sessionIDs {
		fetched, err := fetch(ctx, sessionID)
		if err != nil {
			return false, err
		}
		if backfill.NeedsTokenCostBackfill(tokens.ToJSON(fetched)) {
			return false, nil
		}
		fetchedSessions = append(fetchedSessions, fetched)
	}
	fetched := aggregateTokenUsages(fetchedSessions)
	if fetched == nil {
		return false, nil
	}
	setReconciledSessions(fetched, candidate.SessionID, sessionIDs, expectedSessions)
	merged := backfill.MergeTokenUsage(candidate.TokenUsage, fetched)
	if backfill.NeedsTokenCostBackfill(tokens.ToJSON(merged)) {
		return false, nil
	}
	job, err := wp.db.GetJobMetadataContext(ctx, candidate.JobID)
	if err != nil {
		return false, fmt.Errorf("load job %d metadata: %w", candidate.JobID, err)
	}
	stored, updated, err := backfill.StoreMergedTokenUsage(
		wp.db,
		backfill.CapturedUsage{
			JobID:             candidate.JobID,
			SessionID:         candidate.SessionID,
			ExistingJSON:      candidate.TokenUsage,
			ExpectedStartedAt: candidate.StartedAtRaw,
		},
		fetched,
		true,
	)
	if err != nil {
		return false, err
	}
	if updated {
		if wp.budgetRouter != nil {
			wp.budgetRouter.Invalidate()
		}
		if backfill.TokenCostChanged(candidate.TokenUsage, stored) {
			broadcastTokenCostUpdate(wp.broadcaster, job)
		}
	}
	return updated, nil
}

// setReconciledSessions records the sessions reconciliation priced. When some
// expected sessions have no ID, the stored row already counts every phase's
// tokens, so only the fetched dollars are kept: MergeTokenUsage then refills
// the stored counts and keeps the higher stored session count, so the row
// keeps its known dollars while its coverage stays partial.
func setReconciledSessions(fetched *tokens.Usage, sessionID string, sessionIDs []string, expectedSessions int) {
	if expectedSessions > len(sessionIDs) {
		*fetched = tokens.Usage{CostUSD: fetched.CostUSD, HasCost: fetched.HasCost}
	}
	setTokenUsageSessions(fetched, sessionID, sessionIDs, len(sessionIDs))
}

func tokenUsageProviderSessions(candidate storage.TokenCostCandidate) ([]string, int) {
	return backfill.TokenUsageProviderSessions(candidate)
}
