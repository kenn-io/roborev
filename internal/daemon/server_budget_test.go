package daemon

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon/daemontest"
	"go.kenn.io/roborev/internal/daemon/jobtest"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/jobcost"
	"go.kenn.io/roborev/internal/testutil"
)

func TestRerunPreservesBudgetSpend(t *testing.T) {
	daemontest.SetupTestEnv(t)
	tc := newWorkerTestContext(t, 1)
	cfg, now := configureUnpricedBudgetRouting(t, tc)
	cfg.Budget.ReserveFloorCents = 20
	server := NewServer(tc.DB, cfg, "")
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	server.workerPool.BudgetRouter.Now = func() time.Time { return now }
	job, err := tc.DB.EnqueueJob(storage.EnqueueOpts{
		RepoID: tc.Repo.ID, GitRef: testutil.GetHeadSHA(t, tc.TmpDir), Agent: "codex",
	})
	require.NoError(t, err)
	_, err = tc.DB.ExecContext(t.Context(), `UPDATE review_jobs SET status='done',started_at=?,finished_at=?,
		agent_invoked=1,token_usage='{"has_cost":true,"cost_usd":1}' WHERE id=?`,
		now.Format(time.RFC3339), now.Format(time.RFC3339), job.ID)
	require.NoError(t, err)
	before, err := server.workerPool.BudgetRouter.ResolveAgent("codex", nil, cfg, config.ReviewTypeDefault, nil)
	require.NoError(t, err)
	require.Equal(t, "gemini", before.Name())

	w := httptest.NewRecorder()
	server.httpServer.Handler.ServeHTTP(w, testutil.MakeJSONRequest(t, http.MethodPost,
		"/api/job/rerun", daemonapi.RerunJobRequest{JobID: job.ID}))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	rerunID := decodeRerunJobID(t, w)
	require.NotEqual(t, job.ID, rerunID)
	spend, err := jobcost.GetBudgetSpend(tc.DB, now)
	require.NoError(t, err)
	assert.InDelta(t, 1.0, spend.TotalUSD, 1e-9, "prior job's spend stays counted when rerun creates a new job")
	rerun, err := tc.DB.ClaimJob(jobtest.TestWorkerID)
	require.NoError(t, err)
	require.NotNil(t, rerun)
	require.Equal(t, rerunID, rerun.ID)
	server.workerPool.ProcessJob(jobtest.TestWorkerID, rerun)
	done := tc.assertJobStatus(t, rerunID, storage.JobStatusDone)
	assert.Equal(t, "gemini", done.Agent)
}
