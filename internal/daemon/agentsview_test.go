package daemon

import (
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/daemon/jobtest"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
	"go.kenn.io/roborev/internal/tokens"
)

func TestAgentsViewMaintenance(t *testing.T) {
	cfg := jobtest.AgentsViewFixture(t)
	server, db, _ := newTestServer(t)
	server.configWatcher.CfgMu.Lock()
	server.configWatcher.Cfg = cfg
	server.configWatcher.CfgMu.Unlock()
	repo, err := db.GetOrCreateRepo(t.TempDir())
	require.NoError(t, err)
	commit, err := db.GetOrCreateCommit(repo.ID, "abc123", "Author", "Subject", time.Now())
	require.NoError(t, err)
	job, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: repo.ID, CommitID: commit.ID, GitRef: "abc123", Agent: "test"})
	require.NoError(t, err)
	claimed, err := db.ClaimJob(jobtest.TestWorkerID)
	require.NoError(t, err)
	require.Equal(t, job.ID, claimed.ID)
	require.NoError(t, db.MarkJobAgentInvoked(job.ID, jobtest.TestWorkerID, "test review"))
	require.NoError(t, db.SaveJobSessionID(job.ID, jobtest.TestWorkerID, "raw-id"))
	require.NoError(t, testutil.CompleteReviewFixture(db, job.ID, "test", "prompt", "No issues found."))
	response := maintenanceRequest(t, server, "/api/maintenance/tokens/backfill", map[string]any{"dry_run": false})
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	updated, err := db.GetJobByID(job.ID)
	require.NoError(t, err)
	usage := tokens.ParseJSON(updated.TokenUsage)
	require.NotNil(t, usage)
	assert.InDelta(t, 0.75, usage.CostUSD, 1e-9)
}
