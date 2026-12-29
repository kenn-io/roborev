package storage

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBudgetFailoverLockSurvivesRestart(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	var seq int
	var name, path string
	require.NoError(t, db.QueryRowContext(t.Context(), "PRAGMA database_list").Scan(&seq, &name, &path))
	repo := createRepo(t, db, "/tmp/budget-restart-repo")
	job, err := db.EnqueueJob(EnqueueOpts{RepoID: repo.ID, GitRef: "HEAD", Agent: "codex"})
	require.NoError(t, err)
	claimed, err := db.ClaimJob("worker-a")
	require.NoError(t, err)
	require.NotNil(t, claimed)
	changed, err := db.FailoverJobToTarget(t.Context(), job.ID, "worker-a", "test", "", "", "", "")
	require.NoError(t, err)
	require.True(t, changed)
	claimed, err = db.ClaimJob("worker-b")
	require.NoError(t, err)
	require.NotNil(t, claimed)
	require.NoError(t, db.Close())
	db, err = Open(path)
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	require.NoError(t, db.ResetStaleJobs())
	claimed, err = db.ClaimJob("worker-c")
	require.NoError(t, err)
	require.NotNil(t, claimed)
	assert.True(t, claimed.BudgetRoutingLocked)
	assert.Equal(t, "test", claimed.Agent)
	assert.Zero(t, claimed.RetryCount)
}
