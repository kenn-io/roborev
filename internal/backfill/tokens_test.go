package backfill

import (
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/jobcost"
	"go.kenn.io/roborev/internal/testutil"
	"go.kenn.io/roborev/internal/tokens"
)

// driftedUsage is the exact token_usage shape agentsview v0.39.0 produced once
// it moved cost into a microdollar envelope roborev could not read: the priced
// flag survived, the dollar figure did not.
const driftedUsage = `{"input_tokens":275361,"cached_input_tokens":204672,` +
	`"total_output_tokens":2257,"peak_context_tokens":64393,"has_cost":true,` +
	`"usage_source":"job_log_turn_completed","thread_id":"t-1","event_offset":1}`

func TestNeedsTokenCostBackfill(t *testing.T) {
	assert := assert.New(t)

	assert.True(NeedsTokenCostBackfill(""), "no usage at all needs backfill")
	assert.True(NeedsTokenCostBackfill(`{"total_output_tokens":300}`), "usage without a cost flag needs backfill")
	assert.True(NeedsTokenCostBackfill(driftedUsage), "priced flag with no dollar amount needs backfill")
	assert.False(NeedsTokenCostBackfill(`{"has_cost":true,"cost_usd":0.42}`), "a real recorded cost is already backfilled")
	assert.False(NeedsTokenCostBackfill(`{"has_cost":true,"cost_usd":0}`), "an explicit $0 is a real free run, not a lost amount")
	assert.True(NeedsTokenCostBackfill(`{"has_cost":true,"cost_usd":null}`), "a null amount is absent, not $0")
}

func TestNeedsTokenUsageBackfill(t *testing.T) {
	assert := assert.New(t)

	assert.True(NeedsTokenUsageBackfill(driftedUsage), "complete token counts do not excuse a missing dollar amount")
	assert.True(NeedsTokenUsageBackfill(`{"has_cost":true,"cost_usd":0.42}`), "cost without token counts still needs backfill")
	assert.False(NeedsTokenUsageBackfill(`{"total_output_tokens":300,"has_cost":true,"cost_usd":0.42}`), "counts plus a real cost is complete")
	assert.False(NeedsTokenUsageBackfill(`{"cache_creation_tokens":512,"has_cost":true,"cost_usd":0.42}`), "cache-creation tokens count as token data")
}

func TestLogTokenCandidates(t *testing.T) {
	started := time.Now()
	statuses := []storage.JobStatus{
		storage.JobStatusDone, storage.JobStatusApplied, storage.JobStatusRebased,
		storage.JobStatusFailed, storage.JobStatusCanceled, storage.JobStatusSkipped,
	}
	jobs := []storage.ReviewJob{
		{ID: 5297, Status: storage.JobStatusDone, SessionID: "drifted", StartedAt: &started, TokenUsage: driftedUsage},
		{ID: 100, Status: storage.JobStatusQueued, SessionID: "queued-session", TokenUsage: `{"total_output_tokens":42}`},
		{ID: 101, Status: storage.JobStatusRunning, SessionID: "running-session", StartedAt: &started, TokenUsage: `{"total_output_tokens":42}`},
		{ID: 102, Status: storage.JobStatusCanceled}, // unstarted attempt
	}
	for i, status := range statuses {
		jobs = append(jobs, storage.ReviewJob{
			ID: int64(i + 1), Status: status, SessionID: fmt.Sprintf("session-%d", i+1),
			StartedAt: &started, TokenUsage: `{"total_output_tokens":42}`,
		})
	}

	assert.Len(t, LogTokenCandidates(jobs), len(statuses)+1)
}

func TestMergeTokenUsage(t *testing.T) {
	tests := []struct {
		name     string
		existing string
		fetched  *tokens.Usage
		check    func(t *testing.T, merged *tokens.Usage)
	}{
		{
			name:     "keeps explicit zero cost",
			existing: `{"total_output_tokens":300,"has_cost":true,"cost_usd":0}`,
			fetched:  &tokens.Usage{OutputTokens: 300},
			check: func(t *testing.T, merged *tokens.Usage) {
				assert.True(t, merged.HasCost, "an explicit $0 stays priced")
				assert.Zero(t, merged.CostUSD)
			},
		},
		{
			name:     "preserves provider session IDs",
			existing: `{"input_tokens":12,"provider_session_ids":["planner-session","implementation-session"]}`,
			fetched:  &tokens.Usage{CostUSD: 0.42, HasCost: true},
			check: func(t *testing.T, merged *tokens.Usage) {
				assert.Equal(t, []string{"planner-session", "implementation-session"}, merged.ProviderSessionIDs)
				assert.Equal(t, merged.ProviderSessionIDs, tokens.ParseJSON(tokens.ToJSON(merged)).ProviderSessionIDs)
			},
		},
		{
			name:     "preserves complete phase metadata from partial log",
			existing: `{"provider_session_ids":["planner-session","implementation-session"],"expected_provider_sessions":2}`,
			fetched:  &tokens.Usage{ThreadID: "planner-session", ProviderSessionIDs: []string{"planner-session"}, ExpectedProviderSessions: 1},
			check: func(t *testing.T, merged *tokens.Usage) {
				assert.Equal(t, []string{"planner-session", "implementation-session"}, merged.ProviderSessionIDs)
				assert.Equal(t, 2, merged.ExpectedProviderSessions)
			},
		},
		{
			name:     "keeps recorded cost over unpriced fetch",
			existing: `{"total_output_tokens":300,"has_cost":true,"cost_usd":1.23}`,
			fetched:  &tokens.Usage{OutputTokens: 300, HasCost: true, CostUSD: 0},
			check: func(t *testing.T, merged *tokens.Usage) {
				assert.True(t, merged.HasCost)
				assert.InDelta(t, 1.23, merged.CostUSD, 1e-9, "a fresh $0 must not overwrite real recorded spend")
			},
		},
		{
			name:     "takes fetched cost over drifted zero",
			existing: driftedUsage,
			fetched:  &tokens.Usage{HasCost: true, CostUSD: 0.598641},
			check: func(t *testing.T, merged *tokens.Usage) {
				assert.True(t, merged.HasCost)
				assert.InDelta(t, 0.598641, merged.CostUSD, 1e-9)
				assert.Equal(t, int64(2257), merged.OutputTokens)
				assert.Equal(t, int64(64393), merged.PeakContextTokens)
			},
		},
		{
			name:     "drops unpriced cost flag",
			existing: driftedUsage,
			fetched:  &tokens.Usage{OutputTokens: 2257, PeakContextTokens: 64393},
			check: func(t *testing.T, merged *tokens.Usage) {
				assert.False(t, merged.HasCost, "a cost flag with no dollars anywhere must not survive the merge")
				assert.Zero(t, merged.CostUSD)
			},
		},
		{
			name:     "carries cache creation tokens",
			existing: `{"cache_creation_tokens":8192,"total_output_tokens":300}`,
			fetched:  &tokens.Usage{HasCost: true, CostUSD: 0.42},
			check: func(t *testing.T, merged *tokens.Usage) {
				assert.Equal(t, int64(8192), merged.CacheCreationTokens)
			},
		},
		{
			name: "preserves codex input buckets for cost-only fetch",
			existing: `{"input_tokens":79150,"cached_input_tokens":2560,` +
				`"total_output_tokens":3389,"usage_source":"job_log_turn_completed",` +
				`"thread_id":"thread-123","event_offset":91}`,
			fetched: &tokens.Usage{CostUSD: 0.42, HasCost: true},
			check: func(t *testing.T, got *tokens.Usage) {
				assert := assert.New(t)
				assert.Equal(int64(79150), got.InputTokens)
				assert.Equal(int64(2560), got.CachedInputTokens)
				assert.Equal(int64(3389), got.OutputTokens)
				assert.Equal("job_log_turn_completed", got.UsageSource)
				assert.Equal("thread-123", got.ThreadID)
				assert.Equal(int64(91), got.EventOffset)
				assert.True(got.HasCost)
				assert.InDelta(0.42, got.CostUSD, 1e-9)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			merged := MergeTokenUsage(tt.existing, tt.fetched)
			require.NotNil(t, merged)
			tt.check(t, merged)
		})
	}

	// Conflict merge also preserves existing provider session IDs.
	conflictMerge := mergeMissingTokenUsage(
		`{"input_tokens":12,"provider_session_ids":["planner-session","implementation-session"]}`,
		&tokens.Usage{CostUSD: 0.42, HasCost: true},
	)
	assert.Equal(t, []string{"planner-session", "implementation-session"}, conflictMerge.ProviderSessionIDs)
}

func TestStoreCapturedTokenUsageRejectsReenqueuedJob(t *testing.T) {
	db, job := newCompletedBackfillJob(t, "capture-race", "capture-worker", "")
	selected, err := db.GetJobByID(job.ID)
	require.NoError(t, err)

	_, err = db.ExecContext(t.Context(), `
		UPDATE review_jobs
		SET started_at = '2026-08-20T16:00:00.987654321Z',
		    finished_at = '2026-08-20T16:00:02Z'
		WHERE id = ?`, job.ID)
	require.NoError(t, err)
	_, saved, err := StoreCapturedTokenUsage(
		db,
		CapturedUsage{
			JobID:             job.ID,
			SessionID:         "prior-session",
			ExistingJSON:      selected.TokenUsage,
			ExpectedStartedAt: selected.StartedAtRaw,
		},
		&tokens.Usage{OutputTokens: 32, ThreadID: "prior-session"},
		nil,
	)
	require.NoError(t, err)
	assert.False(t, saved)

	current, err := db.GetJobByID(job.ID)
	require.NoError(t, err)
	assert.Empty(t, current.SessionID)
	assert.Empty(t, current.TokenUsage)
}

func TestStoreMergedTokenUsagePreservesNewerUsageAfterConflict(t *testing.T) {
	db, job := newCompletedBackfillJob(t, "usage-conflict", "usage-worker", "usage-session")

	oldUsage := `{"total_output_tokens":10,"peak_context_tokens":100}`
	updated, err := db.BackfillJobTokenUsageIfCurrent(storage.TokenUsageWrite{
		JobID:                job.ID,
		SessionID:            "usage-session",
		TokenUsageJSON:       oldUsage,
		ExpectedStartedAt:    job.StartedAtRaw,
		RequireUniqueSession: true,
	})
	require.NoError(t, err)
	require.True(t, updated)
	newerUsage := `{"total_output_tokens":20,"peak_context_tokens":200,"has_cost":true,"cost_usd":0.66}`
	require.NoError(t, db.SaveJobTokenUsage(job.ID, "usage-session", newerUsage))

	_, saved, err := StoreMergedTokenUsage(
		db,
		CapturedUsage{
			JobID:             job.ID,
			SessionID:         "usage-session",
			ExistingJSON:      oldUsage,
			ExpectedStartedAt: job.StartedAtRaw,
		},
		&tokens.Usage{OutputTokens: 10, PeakContextTokens: 100, HasCost: true, CostUSD: 0.33},
		true,
	)
	require.NoError(t, err)
	assert.False(t, saved)

	current, err := db.GetJobByID(job.ID)
	require.NoError(t, err)
	usage := tokens.ParseJSON(current.TokenUsage)
	require.NotNil(t, usage)
	assert.Equal(t, int64(20), usage.OutputTokens)
	assert.Equal(t, int64(200), usage.PeakContextTokens)
	assert.InDelta(t, 0.66, usage.CostUSD, 1e-9)
}

func TestAggregateTokenUsagesDoesNotSumPartialCountSnapshots(t *testing.T) {
	usage := AggregateTokenUsages([]*tokens.Usage{
		{CostUSD: 0.13, HasCost: true},
		{InputTokens: 200, OutputTokens: 25, CostUSD: 0.29, HasCost: true},
	})
	require.NotNil(t, usage)
	assert.Zero(t, usage.InputTokens)
	assert.Zero(t, usage.OutputTokens)
	assert.True(t, usage.HasCost)
	assert.InDelta(t, 0.42, usage.CostUSD, 1e-9)
}

func TestApplyTokenUsagePlanPhases(t *testing.T) {
	tests := []struct {
		name        string
		sessions    []SessionUsage
		wantUpdated int
		wantSkipped int
		wantStatus  string
		wantHasCost bool
		wantCostUSD float64
		wantIDs     []string
		// Fetched phases total 300 in / 40 out; the stored usage is 900 / 70.
		wantInput, wantOutput int64
	}{
		{
			name: "aggregates complete priced phases",
			sessions: []SessionUsage{
				{SessionID: "planner-session", Usage: &tokens.Usage{InputTokens: 100, OutputTokens: 15, CostUSD: 0.13, HasCost: true}},
				{SessionID: "implementation-session", Usage: &tokens.Usage{InputTokens: 200, OutputTokens: 25, CostUSD: 0.29, HasCost: true}},
			},
			wantUpdated: 2, wantStatus: ResultUpdated, wantHasCost: true, wantCostUSD: 0.42,
			wantIDs:   []string{"planner-session", "implementation-session"},
			wantInput: 300, wantOutput: 40,
		},
		{
			name: "preserves stored counts when phase lacks counts",
			sessions: []SessionUsage{
				{SessionID: "planner-session", Usage: &tokens.Usage{CostUSD: 0.13, HasCost: true}},
				{SessionID: "implementation-session", Usage: &tokens.Usage{InputTokens: 200, OutputTokens: 25, CostUSD: 0.29, HasCost: true}},
			},
			wantUpdated: 2, wantStatus: ResultUpdated, wantHasCost: true, wantCostUSD: 0.42,
			wantInput: 900, wantOutput: 70,
		},
		{
			name: "skips incomplete phase set",
			sessions: []SessionUsage{
				{SessionID: "implementation-session", Usage: &tokens.Usage{InputTokens: 200, OutputTokens: 25, CostUSD: 0.29, HasCost: true}},
			},
			wantSkipped: 1, wantStatus: ResultSkipped, wantHasCost: false, wantCostUSD: 0,
			wantInput: 900, wantOutput: 70,
		},
		{
			name: "prices only when every phase is priced",
			sessions: []SessionUsage{
				{SessionID: "planner-session", Usage: &tokens.Usage{InputTokens: 100, OutputTokens: 15, CostUSD: 0.13, HasCost: true}},
				{SessionID: "implementation-session", Usage: &tokens.Usage{InputTokens: 200, OutputTokens: 25}},
			},
			wantUpdated: 2, wantStatus: ResultUpdated, wantHasCost: false, wantCostUSD: 0.13,
			wantInput: 300, wantOutput: 40,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db, job := newPlanTokenCostCandidate(t)
			summary, err := ApplyTokenUsage(db, tt.sessions, false)
			require.NoError(t, err)
			assert := assert.New(t)
			assert.Equal(tt.wantUpdated, summary.Updated)
			assert.Equal(tt.wantSkipped, summary.Skipped)
			require.Len(t, summary.Results, len(tt.sessions))
			for _, res := range summary.Results {
				assert.Equal(tt.wantStatus, res.Status)
			}

			updated, err := db.GetJobByID(job.ID)
			require.NoError(t, err)
			usage := tokens.ParseJSON(updated.TokenUsage)
			require.NotNil(t, usage)
			assert.Equal(tt.wantInput, usage.InputTokens)
			assert.Equal(tt.wantOutput, usage.OutputTokens)
			assert.Equal(tt.wantHasCost, usage.HasCost)
			assert.InDelta(tt.wantCostUSD, usage.CostUSD, 1e-9)
			if tt.wantIDs != nil {
				assert.Equal(tt.wantIDs, usage.ProviderSessionIDs)
				assert.Equal(len(tt.wantIDs), usage.ExpectedProviderSessions)
			}
		})
	}
}

func newCompletedBackfillJob(t *testing.T, sha, worker, sessionID string) (*storage.DB, *storage.ReviewJob) {
	t.Helper()
	db, err := storage.Open(filepath.Join(t.TempDir(), "reviews.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	repo, err := db.GetOrCreateRepo(filepath.Join(t.TempDir(), "repo"))
	require.NoError(t, err)
	commit, err := db.GetOrCreateCommit(repo.ID, sha, "test", sha, time.Now())
	require.NoError(t, err)
	job, err := db.EnqueueJob(storage.EnqueueOpts{
		RepoID: repo.ID, CommitID: commit.ID, GitRef: commit.SHA, Agent: "codex",
	})
	require.NoError(t, err)
	claimed, err := db.ClaimJob(worker)
	require.NoError(t, err)
	require.Equal(t, job.ID, claimed.ID)
	if sessionID != "" {
		require.NoError(t, db.MarkJobAgentInvoked(job.ID, worker, "codex review"))
		require.NoError(t, db.SaveJobSessionID(job.ID, worker, sessionID))
	}
	require.NoError(t, testutil.CompleteReviewFixture(db, job.ID, "codex", "prompt", "No issues found."))
	updated, err := db.GetJobByID(job.ID)
	require.NoError(t, err)
	return db, updated
}

func newPlanTokenCostCandidate(t *testing.T) (*storage.DB, *storage.ReviewJob) {
	t.Helper()
	db, job := newCompletedBackfillJob(t, "plan-usage", "plan-usage-worker", "implementation-session")
	require.NoError(t, db.SaveJobTokenUsage(job.ID, "implementation-session",
		`{"input_tokens":900,"total_output_tokens":70,`+
			`"provider_session_ids":["planner-session","implementation-session"],`+
			`"expected_provider_sessions":2}`))
	updated, err := db.GetJobByID(job.ID)
	require.NoError(t, err)
	candidates, err := jobcost.ListTokenCostCandidates(db, 0, 10, time.Time{})
	require.NoError(t, err)
	require.Len(t, candidates, 1, "fixture must be eligible for token backfill")
	return db, updated
}
