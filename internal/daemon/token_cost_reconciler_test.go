package daemon

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
	"go.kenn.io/roborev/internal/tokens"
)

func TestDelayedTokenCostRetriesAfterImmediateCaptureMiss(t *testing.T) {
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	tc := newWorkerTestContext(t, 1)
	job := seedTokenCostCandidate(
		t, tc, "delayed-session", `{"total_output_tokens":481}`,
	)
	tc.Pool.tokenCostScanInterval = time.Hour
	tc.Pool.tokenCostRetryInterval = 5 * time.Millisecond

	var indexed atomic.Bool
	var attempts atomic.Int32
	tc.Pool.tokenUsageFetcher = func(context.Context, string) (*tokens.Usage, error) {
		attempts.Add(1)
		if !indexed.Load() {
			return nil, nil
		}
		return &tokens.Usage{HasCost: true, CostUSD: 0.17}, nil
	}

	tc.Pool.captureTokenUsageForSession(
		t.Context(), testWorkerID, job, "delayed-session",
	)
	indexed.Store(true)
	tc.Pool.Start()
	t.Cleanup(tc.Pool.Stop)

	// Wall-clock wait: SQLite-backed token reconciliation.
	require.Eventually(t, func() bool {
		updated, err := tc.DB.GetJobByID(job.ID)
		if err != nil {
			return false
		}
		usage := tokens.ParseJSON(updated.TokenUsage)
		return usage != nil && usage.HasCost
	}, time.Second, 5*time.Millisecond)

	updated, err := tc.DB.GetJobByID(job.ID)
	require.NoError(t, err)
	usage := tokens.ParseJSON(updated.TokenUsage)
	require.NotNil(t, usage)
	assert.Greater(t, attempts.Load(), int32(1))
	assert.Equal(t, int64(481), usage.OutputTokens)
	assert.InDelta(t, 0.17, usage.CostUSD, 1e-9)
}

func TestTokenCostReconcilerDiscoversPersistedCandidateAtStartup(t *testing.T) {
	tc := newWorkerTestContext(t, 1)
	job := seedTokenCostCandidate(
		t, tc, "persisted-session", `{"total_output_tokens":812}`,
	)
	tc.Pool.tokenCostScanInterval = time.Hour
	tc.Pool.tokenUsageFetcher = func(context.Context, string) (*tokens.Usage, error) {
		return &tokens.Usage{HasCost: true, CostUSD: 0.29}, nil
	}

	tc.Pool.Start()
	t.Cleanup(tc.Pool.Stop)

	// Wall-clock wait: SQLite-backed token reconciliation.
	require.Eventually(t, func() bool {
		updated, err := tc.DB.GetJobByID(job.ID)
		if err != nil {
			return false
		}
		usage := tokens.ParseJSON(updated.TokenUsage)
		return usage != nil && usage.HasCost
	}, time.Second, 5*time.Millisecond)
}

func TestTokenCostReconcilerAggregatesPlanPhaseSessions(t *testing.T) {
	tc := newWorkerTestContext(t, 1)
	job := seedTokenCostCandidate(t, tc, "implementation-session", `{"input_tokens":300,"total_output_tokens":40,"provider_session_ids":["planner-session","implementation-session"]}`)
	candidate, err := tc.DB.GetTokenCostCandidate(job.ID)
	require.NoError(t, err)
	require.NotNil(t, candidate)
	var fetchedSessions []string
	tc.Pool.tokenUsageFetcher = func(_ context.Context, sessionID string) (*tokens.Usage, error) {
		fetchedSessions = append(fetchedSessions, sessionID)
		costs := map[string]float64{"planner-session": 0.13, "implementation-session": 0.29}
		return &tokens.Usage{CostUSD: costs[sessionID], HasCost: true}, nil
	}

	resolved, err := tc.Pool.reconcileTokenCostCandidate(t.Context(), *candidate, tc.Pool.fetchTokenUsage)
	require.NoError(t, err)
	assert.True(t, resolved)
	assert.ElementsMatch(t, []string{"planner-session", "implementation-session"}, fetchedSessions)
	updated, err := tc.DB.GetJobByID(job.ID)
	require.NoError(t, err)
	usage := tokens.ParseJSON(updated.TokenUsage)
	require.NotNil(t, usage)
	assert.Equal(t, int64(300), usage.InputTokens)
	assert.Equal(t, int64(40), usage.OutputTokens)
	assert.Equal(t, []string{"planner-session", "implementation-session"}, usage.ProviderSessionIDs)
	assert.True(t, usage.HasCost)
	assert.InDelta(t, 0.42, usage.CostUSD, 1e-9)
}

func TestTokenCostReconcilerPreservesStoredCountsWhenPlanPhaseHasNoCounts(t *testing.T) {
	tc := newWorkerTestContext(t, 1)
	job := seedTokenCostCandidate(t, tc, "implementation-session", `{"input_tokens":300,"total_output_tokens":40,"provider_session_ids":["planner-session","implementation-session"],"expected_provider_sessions":2}`)
	candidate, err := tc.DB.GetTokenCostCandidate(job.ID)
	require.NoError(t, err)
	require.NotNil(t, candidate)
	tc.Pool.tokenUsageFetcher = func(_ context.Context, sessionID string) (*tokens.Usage, error) {
		if sessionID == "planner-session" {
			return &tokens.Usage{CostUSD: 0.13, HasCost: true}, nil
		}
		return &tokens.Usage{InputTokens: 200, OutputTokens: 25, CostUSD: 0.29, HasCost: true}, nil
	}

	resolved, err := tc.Pool.reconcileTokenCostCandidate(t.Context(), *candidate, tc.Pool.fetchTokenUsage)
	require.NoError(t, err)
	assert.True(t, resolved)
	updated, err := tc.DB.GetJobByID(job.ID)
	require.NoError(t, err)
	usage := tokens.ParseJSON(updated.TokenUsage)
	require.NotNil(t, usage)
	assert.Equal(t, int64(300), usage.InputTokens)
	assert.Equal(t, int64(40), usage.OutputTokens)
	assert.True(t, usage.HasCost)
	assert.InDelta(t, 0.42, usage.CostUSD, 1e-9)
}

func TestTokenCostReconcilerPricesAvailableSessionWithMissingPlanSession(t *testing.T) {
	tc := newWorkerTestContext(t, 1)
	job := seedTokenCostCandidate(t, tc, "implementation-session", `{"input_tokens":300,"total_output_tokens":40,"provider_session_ids":["implementation-session"],"expected_provider_sessions":2}`)
	candidate, err := tc.DB.GetTokenCostCandidate(job.ID)
	require.NoError(t, err)
	require.NotNil(t, candidate)
	fetches := 0
	tc.Pool.tokenUsageFetcher = func(_ context.Context, sessionID string) (*tokens.Usage, error) {
		fetches++
		assert.Equal(t, "implementation-session", sessionID)
		return &tokens.Usage{InputTokens: 200, OutputTokens: 25, CostUSD: 0.29, HasCost: true}, nil
	}

	resolved, err := tc.Pool.reconcileTokenCostCandidate(t.Context(), *candidate, tc.Pool.fetchTokenUsage)
	require.NoError(t, err)
	assert.True(t, resolved, "the available implementation session is priced")
	assert.Equal(t, 1, fetches)
	updated, err := tc.DB.GetJobByID(job.ID)
	require.NoError(t, err)
	usage := tokens.ParseJSON(updated.TokenUsage)
	require.NotNil(t, usage)
	assert.True(t, usage.HasCost, "reconciliation recovers known implementation dollars")
	assert.InDelta(t, 0.29, usage.CostUSD, 1e-9)
	assert.EqualValues(t, 300, usage.InputTokens, "combined phase tokens stay unchanged")
	assert.EqualValues(t, 40, usage.OutputTokens, "combined phase tokens stay unchanged")
	assert.Equal(t, []string{"implementation-session"}, usage.ProviderSessionIDs)
	assert.Equal(t, 2, usage.ExpectedProviderSessions, "planner cost coverage stays partial")
}

func TestTokenCostReconcilerRecoversSessionFromJobLogAtStartup(t *testing.T) {
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	tc := newWorkerTestContext(t, 1)
	sha := testutil.GetHeadSHA(t, tc.TmpDir)
	job := tc.createAndClaimJobWithAgent(t, sha, testWorkerID, "codex")
	require.NoError(t, testutil.CompleteReviewFixture(tc.DB,
		job.ID, "codex", "prompt", "No issues found.",
	))

	logPath := JobLogPath(job.ID)
	require.NoError(t, os.MkdirAll(filepath.Dir(logPath), 0o700))
	require.NoError(t, os.WriteFile(logPath, []byte(
		`{"type":"thread.started","thread_id":"recovered-session"}`+"\n"+
			`{"type":"turn.completed","usage":{"input_tokens":1024,`+
			`"output_tokens":64}}`+"\n",
	), 0o600))
	// Filesystem write timestamps can lag the nanosecond-precision job start.
	// Give this current-attempt fixture an explicit, whole-second timestamp.
	require.NotNil(t, job.StartedAt)
	logTime := job.StartedAt.Add(time.Second).Truncate(time.Second)
	require.NoError(t, os.Chtimes(logPath, logTime, logTime))

	tc.Pool.tokenUsageFetcher = func(_ context.Context, sessionID string) (*tokens.Usage, error) {
		assert.Equal(t, "recovered-session", sessionID)
		return &tokens.Usage{HasCost: true, CostUSD: 0.21}, nil
	}
	tc.Pool.recoverTokenUsageLogs(t.Context())
	recovered, err := tc.DB.GetJobByID(job.ID)
	require.NoError(t, err)
	assert.Equal(t, "recovered-session", recovered.SessionID)
	candidates, err := tc.DB.ListTokenCostCandidates(0, 10, time.Time{})
	require.NoError(t, err)
	require.Len(t, candidates, 1)

	tc.Pool.Start()
	t.Cleanup(tc.Pool.Stop)

	// Wall-clock wait: SQLite-backed token reconciliation retry.
	require.Eventually(t, func() bool {
		updated, err := tc.DB.GetJobByID(job.ID)
		if err != nil {
			return false
		}
		usage := tokens.ParseJSON(updated.TokenUsage)
		return updated.SessionID == "recovered-session" &&
			usage != nil && usage.HasCost
	}, time.Second, 5*time.Millisecond)
}

func TestTokenCostReconcilerPreservesExpectedSessionsFromPlannerOnlyLog(t *testing.T) {
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	tc := newWorkerTestContext(t, 1)
	sha := testutil.GetHeadSHA(t, tc.TmpDir)
	job := tc.createAndClaimJobWithAgent(t, sha, testWorkerID, "codex")
	saved, err := tc.DB.SaveRunningJobTokenUsage(
		job.ID, testWorkerID, job.StartedAtRaw,
		`{"thread_id":"planner-session","provider_session_ids":["planner-session"],`+
			`"expected_provider_sessions":2}`,
	)
	require.NoError(t, err)
	assert.True(t, saved)
	require.NoError(t, tc.DB.CancelJob(job.ID))
	released, err := tc.DB.ReleaseCanceledJob(job.ID, testWorkerID)
	require.NoError(t, err)
	assert.True(t, released)
	writeCodexUsageLog(t, job, "planner-session", 100, 0, 15)

	// Reconciliation's startup pass recovers the planner-only log after the
	// canceled attempt has been released from its former worker.
	tc.Pool.recoverTokenUsageLogs(t.Context())

	recovered, err := tc.DB.GetJobByID(job.ID)
	require.NoError(t, err)
	assert.Equal(t, "planner-session", recovered.SessionID)
	usage := tokens.ParseJSON(recovered.TokenUsage)
	require.NotNil(t, usage)
	assert.Equal(t, []string{"planner-session"}, usage.ProviderSessionIDs)
	assert.Equal(t, 2, usage.ExpectedProviderSessions)
}

func TestTokenCostReconcilerRejectsJobLogFromPriorAttempt(t *testing.T) {
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	tc := newWorkerTestContext(t, 1)
	sha := testutil.GetHeadSHA(t, tc.TmpDir)
	job := tc.createAndClaimJobWithAgent(t, sha, testWorkerID, "codex")
	require.NoError(t, testutil.CompleteReviewFixture(tc.DB,
		job.ID, "codex", "prompt", "Setup failed before agent invocation.",
	))

	completed, err := tc.DB.GetJobByID(job.ID)
	require.NoError(t, err)
	require.NotNil(t, completed.StartedAt)
	logPath := JobLogPath(job.ID)
	require.NoError(t, os.MkdirAll(filepath.Dir(logPath), 0o700))
	require.NoError(t, os.WriteFile(logPath, []byte(
		`{"type":"thread.started","thread_id":"prior-session"}`+"\n"+
			`{"type":"turn.completed","usage":{"input_tokens":512,`+
			`"output_tokens":32}}`+"\n",
	), 0o600))
	priorAttempt := completed.StartedAt.Add(-time.Minute)
	require.NoError(t, os.Chtimes(logPath, priorAttempt, priorAttempt))

	tc.Pool.recoverTokenUsageLogs(t.Context())

	recovered, err := tc.DB.GetJobByID(job.ID)
	require.NoError(t, err)
	assert.Empty(t, recovered.SessionID)
	assert.Empty(t, recovered.TokenUsage)
}

func TestTokenCostReconcilerAdvancesPastUnavailableCandidate(t *testing.T) {
	tc := newWorkerTestContext(t, 1)
	first := seedTokenCostCandidate(
		t, tc, "missing-session", `{"total_output_tokens":1}`,
	)
	second := seedTokenCostCandidate(t, tc, "priced-session", `{}`)
	tc.Pool.tokenCostScanInterval = 5 * time.Millisecond
	tc.Pool.tokenCostRetryInterval = time.Hour
	tc.Pool.tokenCostPageSize = 1
	tc.Pool.tokenUsageFetcher = func(_ context.Context, sessionID string) (*tokens.Usage, error) {
		if sessionID == "missing-session" {
			return nil, nil
		}
		return &tokens.Usage{HasCost: true, CostUSD: 0.41}, nil
	}

	tc.Pool.Start()
	t.Cleanup(tc.Pool.Stop)

	// Wall-clock wait: SQLite-backed token reconciliation.
	require.Eventually(t, func() bool {
		updated, err := tc.DB.GetJobByID(second.ID)
		if err != nil {
			return false
		}
		usage := tokens.ParseJSON(updated.TokenUsage)
		return usage != nil && usage.HasCost
	}, time.Second, 5*time.Millisecond)

	updated, err := tc.DB.GetJobByID(first.ID)
	require.NoError(t, err)
	usage := tokens.ParseJSON(updated.TokenUsage)
	require.NotNil(t, usage)
	assert.False(t, usage.HasCost)
}

func TestTokenCostReconcilerBacksOffRepeatedMisses(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tc := newWorkerTestContext(t, 1)
		job := seedTokenCostCandidate(t, tc, "late-session", `{}`)
		tc.Pool.tokenCostScanInterval = time.Minute
		tc.Pool.tokenCostRetryInterval = time.Hour
		// Keep worker lock retries and overlapping log scans from delaying cost
		// scans; SQLite retry sleeps on macOS let synctest.Wait return early.
		tc.Pool.numWorkers = 0
		tc.Pool.tokenUsageLogScanInterval = 24 * time.Hour

		var indexed atomic.Bool
		var lookups atomic.Int32
		tc.Pool.tokenUsageFetcher = func(context.Context, string) (*tokens.Usage, error) {
			lookups.Add(1)
			if !indexed.Load() {
				return nil, nil
			}
			return &tokens.Usage{HasCost: true, CostUSD: 0.12}, nil
		}
		tc.Pool.Start()
		t.Cleanup(tc.Pool.Stop)
		synctest.Wait()
		require.Equal(t, int32(1), lookups.Load())

		// Misses wait 1, 2, 4, 8, and 16 minutes, so lookups run at
		// minutes 0, 1, 3, 7, 15, and 31 rather than every scan.
		time.Sleep(time.Hour - time.Second)
		synctest.Wait()
		assert.Equal(t, int32(6), lookups.Load())

		// The next lookup is due at minute 61 and still prices the job.
		indexed.Store(true)
		time.Sleep(4 * time.Minute)
		synctest.Wait()
		assert.Equal(t, int32(7), lookups.Load())
		updated, err := tc.DB.GetJobByID(job.ID)
		require.NoError(t, err)
		usage := tokens.ParseJSON(updated.TokenUsage)
		require.NotNil(t, usage)
		assert.InDelta(t, 0.12, usage.CostUSD, 1e-9)
	})
}

// reconcileTokenCostPageNow runs one scan page and the lookups it starts, then
// records their results as the reconciler loop does.
func reconcileTokenCostPageNow(ctx context.Context, pool *WorkerPool, afterJobID int64) (int64, bool) {
	inflight := newTokenCostInFlight(pool.tokenCostPageSize)
	cursor, more := pool.reconcileTokenCostPage(ctx, afterJobID, inflight)
	inflight.wg.Wait()
	for len(inflight.done) > 0 {
		_ = pool.finishTokenCostLookup(inflight, nil, <-inflight.done)
	}
	return cursor, more
}

// startQuietTokenCostReconciler runs only the cost scan, once a minute, so a
// synctest bubble counts provider lookups without worker or log-scan noise.
func startQuietTokenCostReconciler(t *testing.T, pool *WorkerPool) {
	t.Helper()
	pool.tokenCostScanInterval = time.Minute
	pool.tokenCostRetryInterval = time.Hour
	// Keep worker lock retries and overlapping log scans from delaying cost
	// scans; SQLite retry sleeps on macOS let synctest.Wait return early.
	pool.numWorkers = 0
	pool.tokenUsageLogScanInterval = 24 * time.Hour
	pool.Start()
}

func TestTokenCostReconcilerPricesUsageAfterTwentyMinutes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tc := newWorkerTestContext(t, 1)
		job := seedTokenCostCandidate(t, tc, "late-session", `{}`)
		var indexed atomic.Bool
		tc.Pool.tokenUsageFetcher = func(context.Context, string) (*tokens.Usage, error) {
			if !indexed.Load() {
				return nil, tokens.ErrSessionWithoutUsage
			}
			return &tokens.Usage{HasCost: true, CostUSD: 0.08}, nil
		}
		startQuietTokenCostReconciler(t, tc.Pool)
		t.Cleanup(tc.Pool.Stop)
		time.Sleep(20 * time.Minute)
		synctest.Wait()
		indexed.Store(true)
		time.Sleep(time.Hour)
		synctest.Wait()
		updated, err := tc.DB.GetJobByID(job.ID)
		require.NoError(t, err)
		usage := tokens.ParseJSON(updated.TokenUsage)
		require.NotNil(t, usage)
		assert.True(t, usage.HasCost)
		assert.InDelta(t, 0.08, usage.CostUSD, 1e-9)
		aggregate, err := tc.DB.GetCostAggregate(storage.CostOptions{})
		require.NoError(t, err)
		assert.Equal(t, 1, aggregate.JobsWithCost)
	})
}

func TestTokenCostReconcilerPricesUsageThatArrivesAfterEmptyAnswers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tc := newWorkerTestContext(t, 1)
		job := seedTokenCostCandidate(t, tc, "arriving-session", `{}`)
		var indexed atomic.Bool
		tc.Pool.tokenUsageFetcher = func(context.Context, string) (*tokens.Usage, error) {
			if !indexed.Load() {
				return nil, tokens.ErrSessionWithoutUsage
			}
			return &tokens.Usage{OutputTokens: 64, HasCost: true, CostUSD: 0.08}, nil
		}
		startQuietTokenCostReconciler(t, tc.Pool)
		t.Cleanup(tc.Pool.Stop)

		// Empty answers at minutes 0, 1, and 3 all come within 15 minutes of
		// the job finishing, so the lookup at minute 7 still runs.
		time.Sleep(5 * time.Minute)
		synctest.Wait()
		indexed.Store(true)
		time.Sleep(3 * time.Minute)
		synctest.Wait()

		updated, err := tc.DB.GetJobByID(job.ID)
		require.NoError(t, err)
		usage := tokens.ParseJSON(updated.TokenUsage)
		require.NotNil(t, usage)
		assert.True(t, usage.HasCost)
		assert.InDelta(t, 0.08, usage.CostUSD, 1e-9)
	})
}

func TestTokenCostReconcilerKeepsAskingWhenEmptyAnswerMovesToAnotherPhase(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tc := newWorkerTestContext(t, 1)
		job := seedTokenCostCandidate(t, tc, "implementation-session", `{"input_tokens":300,"total_output_tokens":40,"provider_session_ids":["planner-session","implementation-session"],"expected_provider_sessions":2}`)
		var plannerIndexed, implementationIndexed atomic.Bool
		tc.Pool.tokenUsageFetcher = func(_ context.Context, sessionID string) (*tokens.Usage, error) {
			switch sessionID {
			case "planner-session":
				if !plannerIndexed.Load() {
					return nil, tokens.ErrSessionWithoutUsage
				}
				return &tokens.Usage{CostUSD: 0.13, HasCost: true}, nil
			case "implementation-session":
				if !implementationIndexed.Load() {
					return nil, tokens.ErrSessionWithoutUsage
				}
				return &tokens.Usage{CostUSD: 0.29, HasCost: true}, nil
			}
			return nil, fmt.Errorf("unexpected session %q", sessionID)
		}
		startQuietTokenCostReconciler(t, tc.Pool)
		t.Cleanup(tc.Pool.Stop)

		// The planner comes back empty at minutes 0, 1, 3, and 7.
		time.Sleep(10 * time.Minute)
		synctest.Wait()
		// At minute 15 the planner has usage and the implementation session
		// is empty for the first time, so the lookup at minute 31 still runs.
		plannerIndexed.Store(true)
		time.Sleep(10 * time.Minute)
		synctest.Wait()
		implementationIndexed.Store(true)
		time.Sleep(15 * time.Minute)
		synctest.Wait()

		updated, err := tc.DB.GetJobByID(job.ID)
		require.NoError(t, err)
		usage := tokens.ParseJSON(updated.TokenUsage)
		require.NotNil(t, usage)
		assert.True(t, usage.HasCost)
		assert.InDelta(t, 0.42, usage.CostUSD, 1e-9)
	})
}

func TestTokenCostReconcilerBackoffSurvivesRestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tc := newWorkerTestContext(t, 1)
		seedTokenCostCandidate(t, tc, "unindexed-session", `{}`)
		var lookups atomic.Int32
		fetcher := func(context.Context, string) (*tokens.Usage, error) {
			lookups.Add(1)
			return nil, nil
		}
		tc.Pool.tokenUsageFetcher = fetcher
		startQuietTokenCostReconciler(t, tc.Pool)

		// Lookups at minutes 0, 1, and 3 schedule the next one for minute 7.
		time.Sleep(3*time.Minute + 30*time.Second)
		synctest.Wait()
		require.Equal(t, int32(3), lookups.Load())
		tc.Pool.Stop()

		cfg := config.DefaultConfig()
		restarted := NewWorkerPool(tc.DB, NewStaticConfig(cfg), cfg.MaxWorkers, tc.Broadcaster, nil, nil)
		restarted.tokenUsageFetcher = fetcher
		startQuietTokenCostReconciler(t, restarted)
		t.Cleanup(restarted.Stop)

		time.Sleep(3*time.Minute + 30*time.Second)
		synctest.Wait()
		assert.Equal(t, int32(3), lookups.Load(), "restart must not reset the backoff")

		time.Sleep(time.Minute)
		synctest.Wait()
		assert.Equal(t, int32(4), lookups.Load())
	})
}

func TestTokenCostReconcilerShutdownCancelsProviderLookup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tc := newWorkerTestContext(t, 1)
		seedTokenCostCandidate(t, tc, "blocking-session", `{"provider_session_ids":["session-1","session-2","blocking-session"],"expected_provider_sessions":3}`)
		cfg := config.DefaultConfig()
		cfg.Cost.Endpoint = "https://example.com/{session_id}"
		tc.reconfigurePool(cfg)
		tc.Pool.tokenCostPageSize = 1

		started := make(chan struct{})
		var calls atomic.Int32
		tc.Pool.tokenUsageFetcher = func(ctx context.Context, _ string) (*tokens.Usage, error) {
			if calls.Add(1) == 1 {
				close(started)
			}
			<-ctx.Done()
			return nil, ctx.Err()
		}
		tc.Pool.Start()
		synctest.Wait()
		<-started

		stopped := make(chan struct{})
		go func() {
			tc.Pool.Stop()
			close(stopped)
		}()
		synctest.Wait()
		<-stopped
		assert.Equal(t, int32(1), calls.Load())
	})
}

func TestTokenCostReconcilerMergesWithUsageSavedDuringLookup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tc := newWorkerTestContext(t, 1)
		job := seedTokenCostCandidate(
			t, tc, "concurrent-session", `{"total_output_tokens":10}`,
		)

		started := make(chan struct{})
		release := make(chan struct{})
		tc.Pool.tokenUsageFetcher = func(context.Context, string) (*tokens.Usage, error) {
			close(started)
			<-release
			return &tokens.Usage{HasCost: true, CostUSD: 0.33}, nil
		}
		tc.Pool.Start()
		t.Cleanup(tc.Pool.Stop)
		synctest.Wait()
		<-started

		require.NoError(t, tc.DB.SaveJobTokenUsage(
			job.ID,
			"concurrent-session",
			`{"total_output_tokens":20,"peak_context_tokens":200}`,
		))
		close(release)

		synctest.Wait()

		updated, err := tc.DB.GetJobByID(job.ID)
		require.NoError(t, err)
		usage := tokens.ParseJSON(updated.TokenUsage)
		require.NotNil(t, usage)
		assert.True(t, usage.HasCost)
		assert.Equal(t, int64(20), usage.OutputTokens)
		assert.Equal(t, int64(200), usage.PeakContextTokens)
		assert.InDelta(t, 0.33, usage.CostUSD, 1e-9)
	})
}

func TestTokenCostRetryAdmissionIsBounded(t *testing.T) {
	tc := newWorkerTestContext(t, 1)
	tc.Pool.tokenCostPendingLimit = 2
	pending := make(map[int64]tokenCostRetryState)

	assert := assert.New(t)
	assert.True(tc.Pool.addTokenCostRetry(pending, 1))
	assert.True(tc.Pool.addTokenCostRetry(pending, 2))
	assert.True(tc.Pool.addTokenCostRetry(pending, 1), "duplicate remains admitted")
	assert.False(tc.Pool.addTokenCostRetry(pending, 3))
	assert.Len(pending, 2)
}

func seedTokenCostCandidate(
	t *testing.T, tc *workerTestContext, sessionID, tokenUsage string,
) *storage.ReviewJob {
	t.Helper()
	sha := testutil.GetHeadSHA(t, tc.TmpDir)
	job := tc.createAndClaimJobWithAgent(t, sha, testWorkerID, "codex")
	require.NoError(t, tc.DB.MarkJobAgentInvoked(job.ID, testWorkerID, "codex review"))
	require.NoError(t, tc.DB.SaveJobSessionID(job.ID, testWorkerID, sessionID))
	require.NoError(t, testutil.CompleteReviewFixture(tc.DB, job.ID, "codex", "prompt", "No issues found."))
	if tokenUsage != "" {
		updated, err := tc.DB.BackfillJobTokenUsageIfCurrent(storage.TokenUsageWrite{
			JobID:                job.ID,
			SessionID:            sessionID,
			TokenUsageJSON:       tokenUsage,
			RequireUniqueSession: true,
		})
		require.NoError(t, err)
		require.True(t, updated)
	}
	return job
}

func TestTokenCostPageBatchesPartialCandidate(t *testing.T) {
	worker := newWorkerTestContext(t, 1)
	job := seedTokenCostCandidate(t, worker, "implementation-session", `{"input_tokens":300,"total_output_tokens":40,"provider_session_ids":["implementation-session"],"expected_provider_sessions":2}`)
	var calls [][]string
	worker.Pool.tokenUsageBatchFetcher = func(_ context.Context, ids []string) (map[string]tokens.SessionUsageResult, error) {
		calls = append(calls, ids)
		return map[string]tokens.SessionUsageResult{"implementation-session": {Usage: &tokens.Usage{HasCost: true, CostUSD: 0.25}}}, nil
	}
	var individualCalls []string
	worker.Pool.tokenUsageFetcher = func(_ context.Context, id string) (*tokens.Usage, error) {
		individualCalls = append(individualCalls, id)
		return nil, nil
	}
	cursor, _ := reconcileTokenCostPageNow(t.Context(), worker.Pool, 0)
	assert.Zero(t, cursor)
	assert.Equal(t, [][]string{{"implementation-session"}}, calls)
	assert.Empty(t, individualCalls)
	updated, err := worker.DB.GetJobByID(job.ID)
	require.NoError(t, err)
	usage := tokens.ParseJSON(updated.TokenUsage)
	require.NotNil(t, usage)
	assert.True(t, usage.HasCost)
	assert.InDelta(t, 0.25, usage.CostUSD, 1e-9)
}

func tokenCostPageSessionIDs(count int) []string {
	ids := make([]string, count)
	for i := range count {
		ids[i] = fmt.Sprintf("session-%d", i)
	}
	return ids
}

func TestTokenCostPageHandlesBatchFailures(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		batchErr                error
		individualCalls         []string
		unpricedIDs             map[string]bool
		individualTimeoutID     string
		individualUnavailableID string
		logMessage              string
		cancelBatch             bool
		wantDue                 int
	}{
		{
			name:                "timeout retries sessions individually",
			batchErr:            context.DeadlineExceeded,
			individualCalls:     []string{"slow", "healthy"},
			unpricedIDs:         map[string]bool{"slow": true},
			individualTimeoutID: "slow",
			logMessage:          "batch usage lookup",
			wantDue:             0,
		},
		{
			name:                    "provider unavailable stops page",
			batchErr:                tokens.ErrBatchUnsupported,
			individualCalls:         []string{"slow", "healthy"},
			unpricedIDs:             map[string]bool{"slow": true},
			individualUnavailableID: "slow",
			logMessage:              "token cost reconciliation: usage provider unavailable",
			wantDue:                 1,
		},
		{
			name:        "batch cancellation leaves candidates due",
			cancelBatch: true,
			wantDue:     2,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			worker := newWorkerTestContext(t, 1)
			slow := seedTokenCostCandidate(t, worker, "slow", `{}`)
			healthy := seedTokenCostCandidate(t, worker, "healthy", `{}`)
			ctx := t.Context()
			cancel := func() {}
			if tc.cancelBatch {
				ctx, cancel = context.WithCancel(t.Context())
			}
			defer cancel()
			var logOutput bytes.Buffer
			origOutput := log.Writer()
			log.SetOutput(&logOutput)
			t.Cleanup(func() { log.SetOutput(origOutput) })
			var batches [][]string
			worker.Pool.tokenUsageBatchFetcher = func(ctx context.Context, ids []string) (map[string]tokens.SessionUsageResult, error) {
				batches = append(batches, ids)
				if tc.cancelBatch {
					cancel()
					return nil, ctx.Err()
				}
				return nil, tc.batchErr
			}
			var individualCalls []string
			var callsMu sync.Mutex
			worker.Pool.tokenUsageFetcher = func(_ context.Context, id string) (*tokens.Usage, error) {
				callsMu.Lock()
				individualCalls = append(individualCalls, id)
				callsMu.Unlock()
				if id == tc.individualUnavailableID {
					return nil, tokens.ErrUsageProviderUnavailable
				}
				if id == tc.individualTimeoutID {
					return nil, context.DeadlineExceeded
				}
				return &tokens.Usage{HasCost: true, CostUSD: 0.37}, nil
			}

			cursor, more := reconcileTokenCostPageNow(ctx, worker.Pool, 0)
			assert.Zero(t, cursor)
			assert.False(t, more)
			if !tc.cancelBatch {
				for id, job := range map[string]*storage.ReviewJob{"slow": slow, "healthy": healthy} {
					updated, err := worker.DB.GetJobByID(job.ID)
					require.NoError(t, err)
					if tc.unpricedIDs[id] {
						assert.Equal(t, "{}", updated.TokenUsage)
						continue
					}
					usage := tokens.ParseJSON(updated.TokenUsage)
					require.NotNil(t, usage)
					assert.True(t, usage.HasCost)
					assert.InDelta(t, 0.37, usage.CostUSD, 1e-9)
				}
			}
			assert.Equal(t, [][]string{{"slow", "healthy"}}, batches)
			assert.ElementsMatch(t, tc.individualCalls, individualCalls)
			if tc.logMessage != "" {
				assert.Contains(t, logOutput.String(), tc.logMessage)
			}
			due, err := worker.DB.ListDueTokenCostCandidates(
				t.Context(), 0, 10,
				time.Now().Add(-worker.Pool.tokenCostMaxCandidateAge), time.Now(),
			)
			require.NoError(t, err)
			assert.Len(t, due, tc.wantDue)
		})
	}
}

func TestTokenCostPageRealBatchPages(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test uses shell scripts")
	}
	dir := t.TempDir()
	calls := filepath.Join(dir, "calls")
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CALLS", calls)
	script := `#!/bin/sh
printf '%s\n' "$*" >> "$CALLS"
shift 2
printf '{"results":['
sep=''
while [ "$1" != --format ]; do
  printf '%s{"requested_id":"%s","exit_code":0,"usage":{"has_cost":true,"cost_usd":0.25}}' "$sep" "$1"
  sep=,
  shift
done
printf ']}'
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "agentsview"), []byte(script), 0o755))
	worker := newWorkerTestContext(t, 1)
	cfg := config.DefaultConfig()
	cfg.Cost.Timeout = "1s"
	worker.reconfigurePool(cfg)
	ids := tokenCostPageSessionIDs(21)
	var jobs []*storage.ReviewJob
	for _, id := range ids {
		jobs = append(jobs, seedTokenCostCandidate(t, worker, id, `{"total_output_tokens":40}`))
	}
	cursor, more := reconcileTokenCostPageNow(t.Context(), worker.Pool, 0)
	require.Equal(t, jobs[19].ID, cursor)
	require.True(t, more)
	cursor, more = reconcileTokenCostPageNow(t.Context(), worker.Pool, cursor)
	require.Zero(t, cursor)
	require.False(t, more)
	data, err := os.ReadFile(calls)
	require.NoError(t, err)
	assert.Equal(t, "session usage-batch "+strings.Join(ids[:20], " ")+" --format json --no-sync\nsession usage-batch "+ids[20]+" --format json --no-sync\n", string(data))
	for _, job := range jobs {
		updated, err := worker.DB.GetJobByID(job.ID)
		require.NoError(t, err)
		usage := tokens.ParseJSON(updated.TokenUsage)
		require.NotNil(t, usage)
		assert.Equal(t, int64(40), usage.OutputTokens)
		assert.True(t, usage.HasCost)
		assert.InDelta(t, 0.25, usage.CostUSD, 1e-9)
	}
}

func TestTokenCostReconcilerRecoversAfterThreeDayOutage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tc := newWorkerTestContext(t, 1)
		job := seedTokenCostCandidate(t, tc, "outage-session", `{}`)
		var recovered atomic.Bool
		tc.Pool.tokenUsageFetcher = func(context.Context, string) (*tokens.Usage, error) {
			if !recovered.Load() {
				return nil, fmt.Errorf("provider failed")
			}
			return &tokens.Usage{HasCost: true, CostUSD: 0.17}, nil
		}
		startQuietTokenCostReconciler(t, tc.Pool)
		t.Cleanup(tc.Pool.Stop)
		time.Sleep(72 * time.Hour)
		synctest.Wait()
		recovered.Store(true)
		time.Sleep(24 * time.Hour)
		synctest.Wait()
		updated, err := tc.DB.GetJobByID(job.ID)
		require.NoError(t, err)
		usage := tokens.ParseJSON(updated.TokenUsage)
		require.NotNil(t, usage)
		assert.InDelta(t, 0.17, usage.CostUSD, 1e-9)
		aggregate, err := tc.DB.GetCostAggregate(storage.CostOptions{})
		require.NoError(t, err)
		assert.Equal(t, 1, aggregate.JobsWithCost)
	})
}

func TestTokenCostMissDelayAgeCaps(t *testing.T) {
	wp := &WorkerPool{tokenCostScanInterval: time.Minute}
	assert.Equal(t, 30*time.Minute, wp.tokenCostMissDelay(100, 23*time.Hour))
	assert.Equal(t, 12*time.Hour, wp.tokenCostMissDelay(100, 24*time.Hour))
}

func TestTokenCostReconcilerBacklog(t *testing.T) {
	for _, batch := range []bool{true, false} {
		t.Run(fmt.Sprintf("batch-%t", batch), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				tc := newWorkerTestContext(t, 1)
				tc.Pool.tokenCostPageSize = 1
				first := seedTokenCostCandidate(t, tc, "backlog-0", `{}`)
				_, err := tc.DB.ExecContext(t.Context(), `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 89)
INSERT INTO review_jobs (repo_id, git_ref, agent, status, started_at, finished_at, session_id, agent_invoked, source_machine_id, uuid)
SELECT j.repo_id, j.git_ref, j.agent, 'done', j.started_at, j.finished_at, printf('backlog-%d', n.i), 1, j.source_machine_id, printf('00000000-0000-4000-8000-%012x', n.i)
FROM review_jobs j, n WHERE j.id = ?`, first.ID)
				require.NoError(t, err)
				last := seedTokenCostCandidate(t, tc, "late", `{}`)
				var indexed atomic.Bool
				tc.Pool.tokenUsageBatchFetcher = func(ctx context.Context, ids []string) (map[string]tokens.SessionUsageResult, error) {
					if !batch {
						return nil, tokens.ErrBatchUnsupported
					}
					// Model the lookup time of a 90-candidate backlog.
					time.Sleep(2 * time.Second)
					results := make(map[string]tokens.SessionUsageResult, len(ids))
					for _, id := range ids {
						results[id] = tokens.SessionUsageResult{Err: tokens.ErrSessionWithoutUsage}
						if id == "late" && indexed.Load() {
							results[id] = tokens.SessionUsageResult{Usage: &tokens.Usage{HasCost: true, CostUSD: 0.08}}
						}
					}
					return results, nil
				}
				tc.Pool.tokenUsageFetcher = func(ctx context.Context, id string) (*tokens.Usage, error) {
					time.Sleep(8334 * time.Millisecond)
					if id == "late" && indexed.Load() {
						return &tokens.Usage{HasCost: true, CostUSD: 0.08}, nil
					}
					return nil, tokens.ErrSessionWithoutUsage
				}
				startQuietTokenCostReconciler(t, tc.Pool)
				t.Cleanup(tc.Pool.Stop)
				time.Sleep(20 * time.Minute)
				synctest.Wait()
				indexed.Store(true)
				time.Sleep(time.Hour)
				synctest.Wait()
				updated, err := tc.DB.GetJobByID(last.ID)
				require.NoError(t, err)
				usage := tokens.ParseJSON(updated.TokenUsage)
				require.NotNil(t, usage)
				assert.InDelta(t, 0.08, usage.CostUSD, 1e-9)
			})
		})
	}
}

func TestTokenCostLegacyCLIBacklogPricesLateUsageWithinHour(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tc := newWorkerTestContext(t, 1)
		first := seedTokenCostCandidate(t, tc, "older-0", `{}`)
		_, err := tc.DB.ExecContext(t.Context(), `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 39)
INSERT INTO review_jobs (repo_id, git_ref, agent, status, started_at, finished_at, session_id, agent_invoked, source_machine_id, uuid)
SELECT j.repo_id, j.git_ref, j.agent, 'done', j.started_at, j.finished_at, printf('older-%d', n.i), 1, j.source_machine_id, printf('00000000-0000-4000-8000-%012x', n.i)
FROM review_jobs j, n WHERE j.id = ?`, first.ID)
		require.NoError(t, err)
		target := seedTokenCostCandidate(t, tc, "late-cli", `{}`)
		var indexed atomic.Bool
		tc.Pool.tokenUsageBatchFetcher = func(context.Context, []string) (map[string]tokens.SessionUsageResult, error) {
			return nil, tokens.ErrBatchUnsupported
		}
		tc.Pool.tokenUsageFetcher = func(_ context.Context, id string) (*tokens.Usage, error) {
			time.Sleep(2 * time.Minute)
			if id == "late-cli" && indexed.Load() {
				return &tokens.Usage{HasCost: true, CostUSD: 0.08}, nil
			}
			return nil, tokens.ErrSessionWithoutUsage
		}
		startQuietTokenCostReconciler(t, tc.Pool)
		t.Cleanup(tc.Pool.Stop)
		time.Sleep(20 * time.Minute)
		synctest.Wait()
		indexed.Store(true)
		time.Sleep(time.Hour)
		synctest.Wait()
		updated, err := tc.DB.GetJobByID(target.ID)
		require.NoError(t, err)
		usage := tokens.ParseJSON(updated.TokenUsage)
		require.NotNil(t, usage)
		assert.InDelta(t, 0.08, usage.CostUSD, 1e-9)
		aggregate, err := tc.DB.GetCostAggregate(storage.CostOptions{})
		require.NoError(t, err)
		assert.Equal(t, 1, aggregate.JobsWithCost)
	})
}

func TestTokenCostHTTPBacklogPricesLateUsageWithinHour(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tc := newWorkerTestContext(t, 1)
		first := seedTokenCostCandidate(t, tc, "older-0", `{}`)
		_, err := tc.DB.ExecContext(t.Context(), `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 599)
INSERT INTO review_jobs (repo_id, git_ref, agent, status, started_at, finished_at, session_id, agent_invoked, source_machine_id, uuid)
SELECT j.repo_id, j.git_ref, j.agent, 'done', j.started_at, j.finished_at, printf('older-%d', n.i), 1, j.source_machine_id, printf('00000000-0000-4000-8000-%012x', n.i)
FROM review_jobs j, n WHERE j.id = ?`, first.ID)
		require.NoError(t, err)
		target := seedTokenCostCandidate(t, tc, "late-http", `{}`)
		cfg := config.DefaultConfig()
		cfg.Cost.Endpoint = "https://example.com/{session_id}"
		tc.reconfigurePool(cfg)
		var indexed atomic.Bool
		tc.Pool.tokenUsageFetcher = func(_ context.Context, id string) (*tokens.Usage, error) {
			time.Sleep(9 * time.Second)
			if id == "late-http" && indexed.Load() {
				return &tokens.Usage{HasCost: true, CostUSD: 0.08}, nil
			}
			return nil, tokens.ErrSessionWithoutUsage
		}
		startQuietTokenCostReconciler(t, tc.Pool)
		t.Cleanup(tc.Pool.Stop)
		time.Sleep(20 * time.Minute)
		synctest.Wait()
		indexed.Store(true)
		time.Sleep(time.Hour)
		synctest.Wait()
		updated, err := tc.DB.GetJobByID(target.ID)
		require.NoError(t, err)
		usage := tokens.ParseJSON(updated.TokenUsage)
		require.NotNil(t, usage)
		assert.InDelta(t, 0.08, usage.CostUSD, 1e-9)
		aggregate, err := tc.DB.GetCostAggregate(storage.CostOptions{})
		require.NoError(t, err)
		assert.Equal(t, 601, aggregate.JobsTotal)
		assert.Equal(t, 1, aggregate.JobsWithCost)
	})
}

func TestTokenCostPageUsesConcurrentHTTP(t *testing.T) {
	var active, peak atomic.Int32
	both := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := active.Add(1)
		if n == 2 {
			peak.Store(n)
			close(both)
		}
		defer active.Add(-1)
		select {
		case <-both:
		case <-r.Context().Done():
			return
		}
		fmt.Fprint(w, `{"session_id":"session","agent":"codex","total_output_tokens":1,"peak_context_tokens":1,"has_token_data":true,"cost_usd":0.08,"has_cost":true}`)
	}))
	t.Cleanup(server.Close)
	tc := newWorkerTestContext(t, 1)
	seedTokenCostCandidate(t, tc, "http-1", `{}`)
	seedTokenCostCandidate(t, tc, "http-2", `{}`)
	cfg := config.DefaultConfig()
	cfg.Cost.Endpoint = server.URL + "/{session_id}"
	cfg.Cost.Timeout = "2s"
	tc.reconfigurePool(cfg)
	reconcileTokenCostPageNow(t.Context(), tc.Pool, 0)
	aggregate, err := tc.DB.GetCostAggregate(storage.CostOptions{})
	require.NoError(t, err)
	assert.Equal(t, int32(2), peak.Load())
	assert.Equal(t, 2, aggregate.JobsWithCost)
}

func TestTokenCostPageUsesConcurrentCLIFallback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tc := newWorkerTestContext(t, 1)
		seedTokenCostCandidate(t, tc, "cli-1", `{}`)
		seedTokenCostCandidate(t, tc, "cli-2", `{}`)
		tc.Pool.tokenUsageBatchFetcher = func(context.Context, []string) (map[string]tokens.SessionUsageResult, error) {
			return nil, tokens.ErrBatchUnsupported
		}
		var active, peak atomic.Int32
		tc.Pool.tokenUsageFetcher = func(context.Context, string) (*tokens.Usage, error) {
			n := active.Add(1)
			for old := peak.Load(); n > old && !peak.CompareAndSwap(old, n); old = peak.Load() {
			}
			time.Sleep(time.Second)
			active.Add(-1)
			return &tokens.Usage{HasCost: true, CostUSD: 0.08}, nil
		}
		reconcileTokenCostPageNow(t.Context(), tc.Pool, 0)
		assert.Equal(t, int32(2), peak.Load())
	})
}

func TestTokenCostPageSavesWhilePeerLookupIsPending(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tc := newWorkerTestContext(t, 1)
		seedTokenCostCandidate(t, tc, "slow", `{}`)
		healthy := seedTokenCostCandidate(t, tc, "healthy", `{}`)
		late := seedTokenCostCandidate(t, tc, "late", `{}`)
		var indexed atomic.Bool
		tc.Pool.tokenUsageBatchFetcher = func(context.Context, []string) (map[string]tokens.SessionUsageResult, error) {
			return nil, tokens.ErrBatchUnsupported
		}
		release := make(chan struct{})
		done := make(chan struct{})
		tc.Pool.tokenUsageFetcher = func(_ context.Context, id string) (*tokens.Usage, error) {
			if id == "slow" {
				<-release
				return nil, tokens.ErrSessionWithoutUsage
			}
			time.Sleep(time.Second)
			if id == "late" && !indexed.Load() {
				return nil, tokens.ErrSessionWithoutUsage
			}
			return &tokens.Usage{HasCost: true, CostUSD: 0.08}, nil
		}
		go func() {
			defer close(done)
			reconcileTokenCostPageNow(t.Context(), tc.Pool, 0)
		}()
		released := false
		defer func() {
			if !released {
				close(release)
				<-done
			}
		}()
		time.Sleep(20 * time.Second)
		synctest.Wait()
		indexed.Store(true)
		time.Sleep(time.Minute)
		synctest.Wait()
		updated, err := tc.DB.GetJobByID(healthy.ID)
		require.NoError(t, err)
		usage := tokens.ParseJSON(updated.TokenUsage)
		require.NotNil(t, usage)
		assert.InDelta(t, 0.08, usage.CostUSD, 1e-9)
		due, err := tc.DB.ListDueTokenCostCandidates(t.Context(), 0, 20, time.Now().Add(-tc.Pool.tokenCostMaxCandidateAge), time.Now())
		require.NoError(t, err)
		assert.Condition(t, func() bool {
			for _, candidate := range due {
				if candidate.JobID == late.ID && candidate.LookupMisses == 1 {
					return true
				}
			}
			return false
		})
		close(release)
		released = true
		<-done
		reconcileTokenCostPageNow(t.Context(), tc.Pool, 0)
		updated, err = tc.DB.GetJobByID(late.ID)
		require.NoError(t, err)
		usage = tokens.ParseJSON(updated.TokenUsage)
		require.NotNil(t, usage)
		assert.InDelta(t, 0.08, usage.CostUSD, 1e-9)
	})
}

func TestTokenCostReconcilerRetriesWhilePeerLookupIsPending(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tc := newWorkerTestContext(t, 1)
		seedTokenCostCandidate(t, tc, "slow", `{}`)
		late := seedTokenCostCandidate(t, tc, "late", `{}`)
		var indexed atomic.Bool
		cfg := config.DefaultConfig()
		cfg.Cost.Timeout = "2h"
		tc.reconfigurePool(cfg)
		fetchConfig, err := tokens.FetchConfigFromConfig(cfg)
		require.NoError(t, err)
		tc.Pool.tokenUsageBatchFetcher = func(context.Context, []string) (map[string]tokens.SessionUsageResult, error) {
			return nil, tokens.ErrBatchUnsupported
		}
		tc.Pool.tokenUsageFetcher = func(ctx context.Context, id string) (*tokens.Usage, error) {
			if id == "slow" {
				lookupCtx, cancel := context.WithTimeout(ctx, fetchConfig.Timeout)
				defer cancel()
				<-lookupCtx.Done()
				return nil, lookupCtx.Err()
			}
			time.Sleep(time.Second)
			if !indexed.Load() {
				return nil, tokens.ErrSessionWithoutUsage
			}
			return &tokens.Usage{HasCost: true, CostUSD: 0.08}, nil
		}
		startQuietTokenCostReconciler(t, tc.Pool)
		defer tc.Pool.Stop()
		time.Sleep(20 * time.Minute)
		synctest.Wait()
		indexed.Store(true)
		time.Sleep(time.Hour)
		synctest.Wait()
		updated, err := tc.DB.GetJobByID(late.ID)
		require.NoError(t, err)
		usage := tokens.ParseJSON(updated.TokenUsage)
		require.NotNil(t, usage)
		assert.InDelta(t, 0.08, usage.CostUSD, 1e-9)
	})
}

func TestTokenCostReconcilerSavesWhileRetryLookupIsPending(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tc := newWorkerTestContext(t, 1)
		slow := seedTokenCostCandidate(t, tc, "slow-retry", `{}`)
		healthy := seedTokenCostCandidate(t, tc, "healthy", `{}`)
		candidate, err := tc.DB.GetTokenCostCandidate(slow.ID)
		require.NoError(t, err)
		require.NotNil(t, candidate)
		require.NoError(t, tc.DB.SaveTokenCostLookup(t.Context(), storage.TokenCostLookup{JobID: slow.ID, StartedAt: candidate.StartedAtRaw, SessionID: "slow-retry", NextCheckAt: time.Now().Add(3 * time.Hour)}))
		var slowCalls atomic.Int32
		var indexed atomic.Bool
		cfg := config.DefaultConfig()
		cfg.Cost.Timeout = "2h"
		tc.reconfigurePool(cfg)
		fetchConfig, err := tokens.FetchConfigFromConfig(cfg)
		require.NoError(t, err)
		tc.Pool.tokenUsageBatchFetcher = func(context.Context, []string) (map[string]tokens.SessionUsageResult, error) {
			return nil, tokens.ErrBatchUnsupported
		}
		tc.Pool.tokenUsageFetcher = func(ctx context.Context, id string) (*tokens.Usage, error) {
			if id == "slow-retry" {
				slowCalls.Add(1)
				lookupCtx, cancel := context.WithTimeout(ctx, fetchConfig.Timeout)
				defer cancel()
				<-lookupCtx.Done()
				return nil, lookupCtx.Err()
			}
			if !indexed.Load() {
				return nil, tokens.ErrSessionWithoutUsage
			}
			return &tokens.Usage{HasCost: true, CostUSD: 0.08}, nil
		}
		tc.Pool.numWorkers = 0
		tc.Pool.tokenUsageLogScanInterval = 24 * time.Hour
		tc.Pool.queueTokenCostRetry(slow.ID)
		tc.Pool.Start()
		defer tc.Pool.Stop()
		time.Sleep(20 * time.Minute)
		synctest.Wait()
		indexed.Store(true)
		time.Sleep(time.Hour)
		synctest.Wait()
		assert.Equal(t, int32(1), slowCalls.Load())
		updated, err := tc.DB.GetJobByID(healthy.ID)
		require.NoError(t, err)
		usage := tokens.ParseJSON(updated.TokenUsage)
		require.NotNil(t, usage)
		assert.InDelta(t, 0.08, usage.CostUSD, 1e-9)
	})
}

func TestTokenCostReconcilerServesRetryDuringPass(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tc := newWorkerTestContext(t, 1)
		tc.Pool.tokenCostPageSize = 1
		first := seedTokenCostCandidate(t, tc, "first", `{}`)
		for i := range 20 {
			seedTokenCostCandidate(t, tc, fmt.Sprintf("other-%d", i), `{}`)
		}
		var retries atomic.Int32
		tc.Pool.tokenUsageBatchFetcher = func(ctx context.Context, ids []string) (map[string]tokens.SessionUsageResult, error) {
			time.Sleep(20 * time.Second)
			return map[string]tokens.SessionUsageResult{ids[0]: {Err: tokens.ErrSessionWithoutUsage}}, nil
		}
		tc.Pool.tokenUsageFetcher = func(ctx context.Context, id string) (*tokens.Usage, error) {
			retries.Add(1)
			return &tokens.Usage{HasCost: true, CostUSD: 0.1}, nil
		}
		tc.Pool.numWorkers = 0
		tc.Pool.tokenCostRetryInterval = 15 * time.Second
		tc.Pool.tokenUsageLogScanInterval = 24 * time.Hour
		tc.Pool.Start()
		tc.Pool.queueTokenCostRetry(first.ID)
		synctest.Wait()
		time.Sleep(5 * time.Minute)
		synctest.Wait()
		assert.GreaterOrEqual(t, retries.Load(), int32(1))
		tc.Pool.Stop()
	})
}

func TestTokenCostReconcilerUnavailableWaitsForInterval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tc := newWorkerTestContext(t, 1)
		tc.Pool.tokenCostPageSize = 1
		seedTokenCostCandidate(t, tc, "unavailable", `{}`)
		var calls atomic.Int32
		tc.Pool.tokenUsageFetcher = func(context.Context, string) (*tokens.Usage, error) {
			calls.Add(1)
			return nil, tokens.ErrUsageProviderUnavailable
		}
		startQuietTokenCostReconciler(t, tc.Pool)
		t.Cleanup(tc.Pool.Stop)
		synctest.Wait()
		assert.Equal(t, int32(1), calls.Load())
		time.Sleep(59 * time.Second)
		synctest.Wait()
		assert.Equal(t, int32(1), calls.Load())
		time.Sleep(time.Second)
		synctest.Wait()
		assert.Equal(t, int32(2), calls.Load())
	})
}

func TestTokenCostUnavailableDoesNotFanOutOrFloodLogs(t *testing.T) {
	for _, retry := range []bool{false, true} {
		t.Run(fmt.Sprintf("retry-%t", retry), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				tc := newWorkerTestContext(t, 1)
				first := seedTokenCostCandidate(t, tc, "outage-0", `{}`)
				_, err := tc.DB.ExecContext(t.Context(), `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 19)
INSERT INTO review_jobs (repo_id, git_ref, agent, status, started_at, finished_at, session_id, agent_invoked, source_machine_id, uuid)
SELECT j.repo_id, j.git_ref, j.agent, 'done', j.started_at, j.finished_at, printf('outage-%d', n.i), 1, j.source_machine_id, printf('00000000-0000-4000-8000-%012x', n.i)
FROM review_jobs j, n WHERE j.id = ?`, first.ID)
				require.NoError(t, err)
				if retry {
					_, err = tc.DB.ExecContext(t.Context(), `INSERT INTO token_cost_lookups (job_id, started_at, session_id, misses, no_usage_session_id, next_check_at)
SELECT id, started_at, session_id, 1, '', ? FROM review_jobs WHERE id >= ?`, time.Now().Add(24*time.Hour).UTC().Format(time.RFC3339Nano), first.ID)
					require.NoError(t, err)
					for i := range 20 {
						tc.Pool.queueTokenCostRetry(first.ID + int64(i))
					}
				}
				var calls atomic.Int32
				var canceled atomic.Int32
				var available atomic.Bool
				tc.Pool.tokenUsageBatchFetcher = func(context.Context, []string) (map[string]tokens.SessionUsageResult, error) {
					return nil, tokens.ErrBatchUnsupported
				}
				tc.Pool.tokenUsageFetcher = func(ctx context.Context, id string) (*tokens.Usage, error) {
					calls.Add(1)
					if available.Load() {
						return &tokens.Usage{HasCost: true, CostUSD: 0.08}, nil
					}
					if id != "outage-0" {
						<-ctx.Done()
						canceled.Add(1)
						return nil, fmt.Errorf("lookup stopped")
					}
					time.Sleep(time.Second)
					if retry {
						return nil, tokens.ErrUsageProviderUnavailable
					}
					return nil, tokens.ErrUsageProviderOutage
				}
				var logs bytes.Buffer
				previous := log.Writer()
				log.SetOutput(&logs)
				defer log.SetOutput(previous)
				tc.Pool.numWorkers = 0
				tc.Pool.tokenUsageLogScanInterval = 24 * time.Hour
				tc.Pool.Start()
				defer tc.Pool.Stop()
				time.Sleep(20 * time.Second)
				synctest.Wait()
				initial := calls.Load()
				time.Sleep(40 * time.Second)
				synctest.Wait()
				assert.Equal(t, initial, calls.Load())
				time.Sleep(40 * time.Second)
				synctest.Wait()
				assert.Equal(t, initial+1, calls.Load())
				time.Sleep(80 * time.Second)
				synctest.Wait()
				assert.LessOrEqual(t, calls.Load(), int32(24))
				assert.Positive(t, canceled.Load())
				assert.LessOrEqual(t, strings.Count(logs.String(), "token cost reconciliation:"), 1)
				available.Store(true)
				time.Sleep(time.Hour)
				synctest.Wait()
				aggregate, err := tc.DB.GetCostAggregate(storage.CostOptions{})
				require.NoError(t, err)
				assert.Positive(t, aggregate.JobsWithCost)
			})
		})
	}
}

func TestTokenCostCanceledOutageDoesNotUndoRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tc := newWorkerTestContext(t, 1)
		probe := seedTokenCostCandidate(t, tc, "probe", `{}`)
		seedTokenCostCandidate(t, tc, "old", `{}`)
		var available, canceled atomic.Bool
		release := make(chan struct{})
		tc.Pool.tokenUsageBatchFetcher = func(context.Context, []string) (map[string]tokens.SessionUsageResult, error) {
			return nil, tokens.ErrBatchUnsupported
		}
		tc.Pool.tokenUsageFetcher = func(ctx context.Context, id string) (*tokens.Usage, error) {
			if id == "old" {
				<-release
				canceled.Store(ctx.Err() != nil)
				return nil, tokens.ErrUsageProviderOutage
			}
			if available.Load() {
				return &tokens.Usage{HasCost: true, CostUSD: 0.08}, nil
			}
			time.Sleep(time.Second)
			return nil, tokens.ErrUsageProviderOutage
		}
		var logs bytes.Buffer
		previous := log.Writer()
		log.SetOutput(&logs)
		defer log.SetOutput(previous)
		startQuietTokenCostReconciler(t, tc.Pool)
		released := false
		defer func() {
			if !released {
				close(release)
			}
			tc.Pool.Stop()
		}()
		time.Sleep(20 * time.Second)
		synctest.Wait()
		available.Store(true)
		time.Sleep(2 * time.Minute)
		synctest.Wait()
		updated, err := tc.DB.GetJobByID(probe.ID)
		require.NoError(t, err)
		usage := tokens.ParseJSON(updated.TokenUsage)
		require.NotNil(t, usage)
		assert.InDelta(t, 0.08, usage.CostUSD, 1e-9)
		close(release)
		released = true
		synctest.Wait()
		assert.True(t, canceled.Load())
		assert.Equal(t, 1, strings.Count(logs.String(), "usage provider unavailable"))
	})
}
