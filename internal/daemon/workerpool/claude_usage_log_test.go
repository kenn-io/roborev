package workerpool

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/daemon/joblog"
	"go.kenn.io/roborev/internal/daemon/jobtest"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
	"go.kenn.io/roborev/internal/tokens"
)

func TestCaptureTokenUsageForSessionUsesClaudeJobLog(t *testing.T) {
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	tc := newWorkerTestContext(t, 1)
	sha := testutil.GetHeadSHA(t, tc.TmpDir)
	newJob := func(t *testing.T, agentName string) *storage.ReviewJob {
		job := tc.createAndClaimJobWithAgent(t, sha, jobtest.TestWorkerID, agentName)
		require.NoError(t, testutil.CompleteReviewFixture(tc.DB, job.ID, agentName, "prompt", "No issues found."))
		return job
	}

	t.Run("no usage provider", func(t *testing.T) {
		assert := assert.New(t)
		job := newJob(t, "claude-code")
		jobtest.WriteClaudeUsageLog(t, job, "session-a")
		tc.Pool.TokenUsageFetcher = func(context.Context, string) (*tokens.Usage, error) {
			return nil, tokens.ErrUsageProviderUnavailable
		}

		tc.Pool.captureTokenUsageForSession(t.Context(), jobtest.TestWorkerID, job, "session-a")

		updated, usage := jobtest.StoredUsage(t, tc.DB, job.ID)
		assert.Equal("session-a", updated.SessionID)
		assert.Equal(int64(100), usage.InputTokens)
		assert.Equal(int64(10), usage.OutputTokens)
		assert.Equal(int64(1000), usage.CachedInputTokens)
		assert.Equal(int64(500), usage.CacheCreationTokens)
		assert.True(usage.HasCost)
		assert.InDelta(0.25, usage.CostUSD, 1e-9)
	})

	t.Run("provider adds what the log lacks", func(t *testing.T) {
		assert := assert.New(t)
		job := newJob(t, "claude-code")
		jobtest.WriteClaudeUsageLog(t, job, "session-b")
		tc.Pool.TokenUsageFetcher = func(context.Context, string) (*tokens.Usage, error) {
			return &tokens.Usage{OutputTokens: 12, PeakContextTokens: 9000, CostUSD: 0.3, HasCost: true}, nil
		}

		tc.Pool.captureTokenUsageForSession(t.Context(), jobtest.TestWorkerID, job, "session-b")

		_, usage := jobtest.StoredUsage(t, tc.DB, job.ID)
		assert.Equal(int64(100), usage.InputTokens)
		assert.Equal(int64(1000), usage.CachedInputTokens)
		assert.Equal(int64(500), usage.CacheCreationTokens)
		assert.Equal(int64(9000), usage.PeakContextTokens)
		assert.InDelta(0.3, usage.CostUSD, 1e-9)
	})

	t.Run("wrapper that ran the CLI twice", func(t *testing.T) {
		assert := assert.New(t)
		job := newJob(t, "claude-code")
		jobtest.WriteClaudeUsageLog(t, job, "session-c", "session-d")
		lookups := 0
		tc.Pool.TokenUsageFetcher = func(context.Context, string) (*tokens.Usage, error) {
			lookups++
			return &tokens.Usage{OutputTokens: 10, CostUSD: 0.25, HasCost: true}, nil
		}

		tc.Pool.captureTokenUsageForSession(t.Context(), jobtest.TestWorkerID, job, "session-d")

		_, usage := jobtest.StoredUsage(t, tc.DB, job.ID)
		assert.Equal(int64(200), usage.InputTokens)
		assert.Equal(int64(20), usage.OutputTokens)
		assert.Equal(int64(2000), usage.CachedInputTokens)
		assert.Equal(int64(1000), usage.CacheCreationTokens)
		assert.InDelta(0.5, usage.CostUSD, 1e-9)
		assert.True(usage.CostComplete())
		// One session's provider total must not replace the sum of both runs.
		assert.Zero(lookups)
	})

	t.Run("unpriced wrapper runs wait for every session's price", func(t *testing.T) {
		assert := assert.New(t)
		job := newJob(t, "claude-code")
		logPath := joblog.JobLogPath(job.ID)
		require.NoError(t, os.MkdirAll(filepath.Dir(logPath), 0o700))
		require.NoError(t, os.WriteFile(logPath, []byte(
			`{"type":"result","session_id":"session-f","modelUsage":{"model-a":{"inputTokens":100,"outputTokens":10}}}`+"\n"+
				`{"type":"result","session_id":"session-g","modelUsage":{"model-a":{"inputTokens":100,"outputTokens":10}}}`+"\n",
		), 0o600))
		lookups := 0
		tc.Pool.TokenUsageFetcher = func(context.Context, string) (*tokens.Usage, error) {
			lookups++
			return &tokens.Usage{OutputTokens: 10, CostUSD: 0.25, HasCost: true}, nil
		}

		tc.Pool.captureTokenUsageForSession(t.Context(), jobtest.TestWorkerID, job, "session-g")

		_, usage := jobtest.StoredUsage(t, tc.DB, job.ID)
		assert.Equal(int64(200), usage.InputTokens)
		assert.Equal(int64(20), usage.OutputTokens)
		assert.Equal([]string{"session-f", "session-g"}, usage.ProviderSessionIDs)
		// One session's price must not stand in for both runs.
		assert.False(usage.HasCost)
		assert.Zero(lookups)
	})

	t.Run("log written by a failover agent", func(t *testing.T) {
		job := newJob(t, "codex")
		jobtest.WriteClaudeUsageLog(t, job, "session-e")
		require.NoError(t, joblog.RecordJobLogAgent(job.ID, "claude-code"))
		tc.Pool.TokenUsageFetcher = func(context.Context, string) (*tokens.Usage, error) {
			return nil, tokens.ErrUsageProviderUnavailable
		}

		tc.Pool.captureTokenUsageForSession(t.Context(), jobtest.TestWorkerID, job, "session-e")

		_, usage := jobtest.StoredUsage(t, tc.DB, job.ID)
		assert.Equal(t, int64(100), usage.InputTokens)
	})
}

func TestTokenCostReconcilerRecoversClaudeJobLog(t *testing.T) {
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	tc := newWorkerTestContext(t, 1)
	sha := testutil.GetHeadSHA(t, tc.TmpDir)
	job := tc.createAndClaimJobWithAgent(t, sha, jobtest.TestWorkerID, "claude-code")
	require.NoError(t, testutil.CompleteReviewFixture(tc.DB, job.ID, "claude-code", "prompt", "No issues found."))
	jobtest.WriteClaudeUsageLog(t, job, "recovered-session")

	tc.Pool.recoverTokenUsageLogs(t.Context())

	assert := assert.New(t)
	recovered, usage := jobtest.StoredUsage(t, tc.DB, job.ID)
	assert.Equal("recovered-session", recovered.SessionID)
	assert.Equal(int64(100), usage.InputTokens)
	assert.Equal(int64(1000), usage.CachedInputTokens)
	assert.Equal(int64(500), usage.CacheCreationTokens)
	assert.Equal(int64(10), usage.OutputTokens)
	assert.True(usage.HasCost)
	assert.InDelta(0.25, usage.CostUSD, 1e-9)
}
