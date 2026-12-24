package daemon

import (
	"encoding/json/v2"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/daemon/jobtest"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

func TestBackfillTokensUsesClaudeJobLog(t *testing.T) {
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	// No agentsview on PATH: the log is the only source.
	t.Setenv("PATH", t.TempDir())
	server, db, _ := newTestServer(t)
	repo, err := db.GetOrCreateRepo(filepath.Join(t.TempDir(), "repo"))
	require.NoError(t, err)
	commit, err := db.GetOrCreateCommit(repo.ID, "abc123", "Author", "Subject", time.Now())
	require.NoError(t, err)
	_, err = db.EnqueueJob(storage.EnqueueOpts{
		RepoID: repo.ID, CommitID: commit.ID, GitRef: "abc123", Agent: "claude-code",
	})
	require.NoError(t, err)
	job, err := db.ClaimJob("worker-1")
	require.NoError(t, err)
	require.NotNil(t, job)
	require.NoError(t, testutil.CompleteReviewFixture(db, job.ID, "claude-code", "prompt", "No issues found."))
	jobtest.WriteClaudeUsageLog(t, job, "session-a", "session-b")

	response := maintenanceRequest(t, server, "/api/maintenance/tokens/backfill", map[string]any{"dry_run": false})
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	var report ScanTokenUsageReport
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &report))

	assert := assert.New(t)
	assert.Equal(1, report.Updated)
	_, usage := jobtest.StoredUsage(t, db, job.ID)
	assert.Equal(int64(200), usage.InputTokens)
	assert.Equal(int64(2000), usage.CachedInputTokens)
	assert.Equal(int64(1000), usage.CacheCreationTokens)
	assert.Equal(int64(20), usage.OutputTokens)
	assert.True(usage.HasCost)
	assert.InDelta(0.5, usage.CostUSD, 1e-9)
}
