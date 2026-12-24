package workerpool

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/daemon/jobtest"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
	"go.kenn.io/roborev/internal/tokens"
)

func TestAgentsViewWorkerAndReconciliation(t *testing.T) {
	cfg := jobtest.AgentsViewFixture(t)
	tc := newWorkerTestContext(t, 1)
	tc.reconfigurePool(cfg)
	agent.RegisterForTest(t, &sessionStreamingTestAgent{name: "agentsview-session", streamLine: `{"type":"thread.started","thread_id":"raw-id"}`})
	job := tc.createAndClaimJobWithAgent(t, testutil.GetHeadSHA(t, tc.TmpDir), jobtest.TestWorkerID, "agentsview-session")
	tc.Pool.ProcessJob(jobtest.TestWorkerID, job)
	updated := tc.assertJobStatus(t, job.ID, storage.JobStatusDone)
	usage := tokens.ParseJSON(updated.TokenUsage)
	require.NotNil(t, usage)
	assert.InDelta(t, 0.75, usage.CostUSD, 1e-9)

	tc = newWorkerTestContext(t, 1)
	tc.reconfigurePool(cfg)
	candidateJob := seedTokenCostCandidate(t, tc, "raw-id", `{"total_output_tokens":12}`)
	cursor, _ := reconcileTokenCostPageNow(t.Context(), tc.Pool, 0)
	assert.Zero(t, cursor)
	updated, err := tc.DB.GetJobByID(candidateJob.ID)
	require.NoError(t, err)
	usage = tokens.ParseJSON(updated.TokenUsage)
	require.NotNil(t, usage)
	assert.InDelta(t, 0.75, usage.CostUSD, 1e-9)
	assert.Equal(t, int64(12), usage.OutputTokens)
}
