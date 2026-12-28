package daemon

import (
	"testing"
	"uuid"

	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/daemon/jobtest"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

// markMemberRunning transitions a queued member job to running so that the
// status-guarded CompleteJob/FailJob transitions take effect by ID.
func markMemberRunning(t *testing.T, tc *workerTestContext, jobID int64) {
	t.Helper()
	_, err := tc.DB.ExecContext(t.Context(),
		"UPDATE review_jobs SET status = 'running', worker_id = ? WHERE id = ?",
		jobtest.TestWorkerID, jobID,
	)
	require.NoError(t, err)
}

// completeMember drives a specific member to a done review with the given output.
func completeMember(t *testing.T, tc *workerTestContext, jobID int64, ag, output string) {
	t.Helper()
	markMemberRunning(t, tc, jobID)
	require.NoError(t, testutil.CompleteReviewFixture(tc.DB, jobID, ag, "", output))
}

// failMember drives a specific member to terminal failure.
func failMember(t *testing.T, tc *workerTestContext, jobID int64) {
	t.Helper()
	failMemberWithError(t, tc, jobID, "boom")
}

func failMemberWithError(t *testing.T, tc *workerTestContext, jobID int64, errMsg string) {
	t.Helper()
	markMemberRunning(t, tc, jobID)
	ok, err := tc.DB.FailJob(jobID, jobtest.TestWorkerID, errMsg)
	require.NoError(t, err)
	require.True(t, ok, "FailJob should mark the running member failed")
}

// setSynthesisAgent points the run's synthesis job at a specific agent so tests
// can attach a uniquely-named FakeAgent without clobbering the global "test"
// agent that the rest of the package relies on.
func setSynthesisAgent(t *testing.T, tc *workerTestContext, runUUID uuid.UUID, agentName string) {
	t.Helper()
	_, err := tc.DB.ExecContext(t.Context(),
		"UPDATE review_jobs SET agent = ? WHERE panel_run_uuid = ? AND panel_role = 'synthesis'",
		agentName, runUUID,
	)
	require.NoError(t, err)
}

// releaseAndClaimSynthesis releases the gated synthesis job for the run and
// claims it, asserting the claimed job is the synthesis row.
func releaseAndClaimSynthesis(
	t *testing.T, tc *workerTestContext, runUUID uuid.UUID,
) *storage.ReviewJob {
	t.Helper()
	require.NoError(t, tc.DB.MaybeReleasePanelSynthesis(runUUID))
	claimed, err := tc.DB.ClaimJob(jobtest.TestWorkerID)
	require.NoError(t, err)
	require.NotNil(t, claimed, "expected the released synthesis job to be claimable")
	require.True(t, claimed.IsSynthesisJob(), "claimed job must be the synthesis row")
	return claimed
}

// jobAgentInvoked reads the raw agent_invoked cost-eligibility marker for a job.
func jobAgentInvoked(t *testing.T, tc *workerTestContext, jobID int64) bool {
	t.Helper()
	var invoked int
	require.NoError(t, tc.DB.QueryRowContext(t.Context(),
		`SELECT agent_invoked FROM review_jobs WHERE id = ?`, jobID).Scan(&invoked))
	return invoked == 1
}
