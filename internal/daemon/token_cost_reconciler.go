package daemon

import (
	"context"
	"errors"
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
			wp.processTokenCostRetries(wp.stopCtx, pending)
		case <-scanTimer.C:
			var more bool
			cursor, more = wp.reconcileTokenCostPage(wp.stopCtx, cursor)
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
			wp.recoverTokenUsageLog(candidate)
			cursor = candidate.JobID
		}
	}
}

func (wp *WorkerPool) recoverTokenUsageLog(candidate storage.TokenUsageLogCandidate) {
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
	_, updated, err := backfill.StoreMergedTokenUsage(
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
	if updated && wp.budgetRouter != nil {
		wp.budgetRouter.Invalidate()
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
	ctx context.Context, pending map[int64]tokenCostRetryState,
) {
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

	providerUnavailableLogged := false
	for _, jobID := range jobIDs {
		resolved, err := wp.reconcileTokenCostJob(ctx, jobID)
		if resolved {
			delete(pending, jobID)
			continue
		}
		if err != nil && !errors.Is(err, tokens.ErrSessionWithoutUsage) {
			if errors.Is(err, tokens.ErrUsageProviderUnavailable) {
				if !providerUnavailableLogged {
					log.Printf("token cost reconciliation: usage provider unavailable: %v", err)
					providerUnavailableLogged = true
				}
			} else if !errors.Is(err, context.Canceled) {
				log.Printf("token cost reconciliation: job %d: %v", jobID, err)
			}
		}
		state := pending[jobID]
		state.attempts++
		if state.attempts >= wp.tokenCostImmediateAttempts {
			delete(pending, jobID)
			continue
		}
		state.ticksRemaining = 1 << state.attempts
		pending[jobID] = state
	}
}

// reconcileTokenCostPage looks up one page of due candidates. Each lookup can
// start an agentsview process or send an HTTP request, so a job that does not
// resolve is rechecked with exponential backoff. The state is stored per job
// attempt so a daemon restart keeps it.
func (wp *WorkerPool) reconcileTokenCostPage(
	ctx context.Context, afterJobID int64,
) (int64, bool) {
	now := time.Now()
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
	if len(candidates) == 0 {
		return 0, false
	}

	var ids []string
	for _, candidate := range candidates {
		sessionIDs, _ := tokenUsageProviderSessions(candidate.TokenCostCandidate)
		ids = append(ids, sessionIDs...)
	}
	fetch := wp.fetchTokenUsage
	if len(ids) > 0 {
		results, batchErr := wp.fetchTokenUsageBatch(ctx, ids)
		cfg := wp.cfgGetter.Config()
		if errors.Is(batchErr, tokens.ErrBatchUnsupported) && (cfg.Cost.Endpoint != "" || cfg.AgentsView.URL != "") {
			fetchConfig, configErr := tokens.FetchConfigFromConfig(cfg)
			if configErr == nil {
				fetchHTTP := wp.tokenUsageFetcher
				if fetchHTTP == nil {
					fetchHTTP = func(ctx context.Context, id string) (*tokens.Usage, error) {
						return tokens.LookupSessionUsage(ctx, id, fetchConfig)
					}
				}
				results = wp.fetchTokenUsageHTTPPage(ctx, ids, fetchHTTP)
				batchErr = nil
			}
		}
		if ctx.Err() != nil {
			return afterJobID, false
		}
		if batchErr == nil {
			fetch = func(ctx context.Context, id string) (*tokens.Usage, error) {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				result := results[id]
				return result.Usage, result.Err
			}
		} else if !errors.Is(batchErr, tokens.ErrBatchUnsupported) {
			log.Printf("token cost reconciliation: batch usage lookup: %v", batchErr)
		}
	}

	cursor := afterJobID
	for _, candidate := range candidates {
		resolved, err := wp.reconcileTokenCostCandidate(ctx, candidate.TokenCostCandidate, fetch)
		if ctx.Err() != nil || errors.Is(err, context.Canceled) {
			return cursor, false
		}
		if err != nil && !errors.Is(err, tokens.ErrSessionWithoutUsage) {
			if errors.Is(err, tokens.ErrUsageProviderUnavailable) {
				log.Printf("token cost reconciliation: usage provider unavailable: %v", err)
				return cursor, false
			}
			log.Printf("token cost reconciliation: job %d: %v", candidate.JobID, err)
		}
		if !resolved {
			wp.recordTokenCostMiss(ctx, candidate, now)
		}
		cursor = candidate.JobID
	}
	if len(candidates) < wp.tokenCostPageSize {
		return 0, false
	}
	return cursor, true
}

// fetchTokenUsageHTTPPage bounds concurrent HTTP requests by the page size.
func (wp *WorkerPool) fetchTokenUsageHTTPPage(ctx context.Context, ids []string, fetch func(context.Context, string) (*tokens.Usage, error)) map[string]tokens.SessionUsageResult {
	results := make([]tokens.SessionUsageResult, len(ids))
	indexes := make(chan int)
	var workers sync.WaitGroup
	for range min(wp.tokenCostPageSize, len(ids)) {
		workers.Go(func() {
			for i := range indexes {
				usage, err := fetch(ctx, ids[i])
				results[i] = tokens.SessionUsageResult{Usage: usage, Err: err}
			}
		})
	}
	for i := range ids {
		select {
		case indexes <- i:
		case <-ctx.Done():
			close(indexes)
			workers.Wait()
			return nil
		}
	}
	close(indexes)
	workers.Wait()
	if ctx.Err() != nil {
		return nil
	}
	byID := make(map[string]tokens.SessionUsageResult, len(ids))
	for i, id := range ids {
		byID[id] = results[i]
	}
	return byID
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
	_, updated, err := backfill.StoreMergedTokenUsage(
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
	if updated && wp.budgetRouter != nil {
		wp.budgetRouter.Invalidate()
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
