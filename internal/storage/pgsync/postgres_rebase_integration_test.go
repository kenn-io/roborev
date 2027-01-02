//go:build postgres

package pgsync

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

func TestIntegration_SyncPreservesLocalRebaseOnSecondMachine(t *testing.T) { //nolint:paralleltest // shares the PostgreSQL schema
	assert := assert.New(t)
	env := newIntegrationEnv(t)
	const identity = "https://example.com/team/local-rebase.git"

	a := env.setupNode("machine-a", identity, "1h")
	b := env.setupNode("machine-b", identity, "1h")

	commitA, err := a.DB.GetOrCreateCommit(a.Repo.ID, "sha-orig-a", "Alice", "Feature commit", time.Now().UTC())
	require.NoError(t, err)
	jobA, err := a.DB.EnqueueJob(storage.EnqueueOpts{
		RepoID:   a.Repo.ID,
		CommitID: commitA.ID,
		GitRef:   "sha-orig-a",
		Agent:    "test",
		PatchID:  "patch-same-content",
	})
	require.NoError(t, err)
	claimed, err := a.DB.ClaimJob("worker-a")
	require.NoError(t, err)
	require.Equal(t, jobA.ID, claimed.ID)
	require.NoError(t, testutil.CompleteReviewFixture(a.DB, jobA.ID, "test", "prompt", "No issues found."))

	_, err = a.Worker.SyncNow()
	require.NoError(t, err)
	_, err = b.Worker.SyncNow()
	require.NoError(t, err)

	jobB := requireLocalJobByUUID(t, b.DB, jobA.UUID)

	// Machine B rebases locally onto B (same patch ID).
	moved, _, err := b.DB.RemapJob(b.Repo.ID, "sha-orig-a", "sha-rebased-b", "patch-same-content", "Alice", "Feature commit", time.Now().UTC())
	require.NoError(t, err)
	require.Equal(t, 1, moved)

	// Machine A independently rebases onto C (same patch ID) and records cost.
	movedA, _, err := a.DB.RemapJob(a.Repo.ID, "sha-orig-a", "sha-rebased-c", "patch-same-content", "Alice", "Feature commit", time.Now().UTC())
	require.NoError(t, err)
	require.Equal(t, 1, movedA)
	const costJSON = `{"cost_usd":1.75,"has_cost":true}`
	_, err = a.DB.ExecContext(t.Context(), `UPDATE review_jobs SET token_usage = ?, synced_at = NULL WHERE id = ?`, costJSON, jobA.ID)
	require.NoError(t, err)

	_, err = a.Worker.SyncNow()
	require.NoError(t, err)

	// Machine B pulls A's update: B keeps its local rebased SHA B in git_ref,
	// records A's newer commit C separately in owner_git_ref, receives A's cost,
	// and never publishes B to PostgreSQL.
	stats, err := b.Worker.SyncNow()
	require.NoError(t, err)
	assert.Equal(1, stats.PulledJobs)

	updatedB, err := b.DB.GetJobByID(jobB.ID)
	require.NoError(t, err)
	assert.Equal("sha-rebased-b", updatedB.GitRef)
	assert.JSONEq(costJSON, updatedB.TokenUsage)

	var ownerRefB string
	require.NoError(t, b.DB.QueryRowContext(t.Context(),
		`SELECT COALESCE(owner_git_ref, '') FROM review_jobs WHERE id = ?`, jobB.ID).Scan(&ownerRefB))
	assert.Equal("sha-rebased-c", ownerRefB, "peer must track owner's newer commit separately from local override")

	var pgRef string
	require.NoError(t, env.Pool.pool.QueryRow(t.Context(),
		`SELECT git_ref FROM review_jobs WHERE uuid = $1`, jobA.UUID).Scan(&pgRef))
	assert.Equal("sha-rebased-c", pgRef, "PostgreSQL must retain owner's commit C")

	// A subsequent idle sync (replaying the unchanged job inside cursor lookback)
	// must be a no-op in SQLite (synced_at untouched) and keep the local rebase.
	var syncedBefore string
	require.NoError(t, b.DB.QueryRowContext(t.Context(), `SELECT synced_at FROM review_jobs WHERE id = ?`, jobB.ID).Scan(&syncedBefore))
	_, err = b.Worker.SyncNow()
	require.NoError(t, err)
	var syncedAfter, refAfter string
	require.NoError(t, b.DB.QueryRowContext(t.Context(), `SELECT synced_at, git_ref FROM review_jobs WHERE id = ?`, jobB.ID).Scan(&syncedAfter, &refAfter))
	assert.Equal(syncedBefore, syncedAfter, "replaying an unchanged remote job after local rebase must not rewrite the SQLite row")
	assert.Equal("sha-rebased-b", refAfter)

	// A newer attempt (rerun) from machine A replaces the local rebase override.
	require.NoError(t, a.DB.ReenqueueJob(jobA.ID, storage.ReenqueueOpts{}))
	claimed2, err := a.DB.ClaimJob("worker-a-2")
	require.NoError(t, err)
	require.Equal(t, jobA.ID, claimed2.ID)
	require.NoError(t, testutil.CompleteReviewFixture(a.DB, jobA.ID, "test", "prompt-2", "Rerun review."))
	_, err = a.Worker.SyncNow()
	require.NoError(t, err)
	_, err = b.Worker.SyncNow()
	require.NoError(t, err)

	require.NoError(t, b.DB.QueryRowContext(t.Context(),
		`SELECT git_ref, COALESCE(owner_git_ref, '') FROM review_jobs WHERE id = ?`, jobB.ID).Scan(&refAfter, &ownerRefB))
	assert.Equal("sha-rebased-c", refAfter, "newer attempt must replace the prior local rebase override")
	assert.Empty(ownerRefB)
}

func TestIntegration_SyncUploadsBackfilledJobBranch(t *testing.T) { //nolint:paralleltest // shares the PostgreSQL schema
	assert := assert.New(t)
	env := newIntegrationEnv(t)
	const identity = "https://example.com/team/branch-sync.git"

	a := env.setupNode("machine-a", identity, "1h")
	b := env.setupNode("machine-b", identity, "1h")

	jobA, _ := createCompletedReview(t, a.DB, a.Repo.ID, "sha-branch-1", "Alice", "Initial", "prompt", "No issues.")
	_, err := a.DB.ExecContext(t.Context(), `UPDATE review_jobs SET branch = NULL WHERE id = ?`, jobA.ID)
	require.NoError(t, err)

	_, err = a.Worker.SyncNow()
	require.NoError(t, err)
	_, err = b.Worker.SyncNow()
	require.NoError(t, err)

	jobB := requireLocalJobByUUID(t, b.DB, jobA.UUID)
	assert.Empty(jobB.Branch)

	// Backfilling branch on the owning machine uploads it to PostgreSQL and peers.
	affected, err := a.DB.UpdateJobBranch(jobA.ID, "feat/branch-backfill")
	require.NoError(t, err)
	require.Equal(t, int64(1), affected)

	_, err = a.Worker.SyncNow()
	require.NoError(t, err)
	_, err = b.Worker.SyncNow()
	require.NoError(t, err)

	var pgBranch string
	require.NoError(t, env.Pool.pool.QueryRow(t.Context(), `SELECT COALESCE(branch, '') FROM review_jobs WHERE uuid = $1`, jobA.UUID).Scan(&pgBranch))
	assert.Equal("feat/branch-backfill", pgBranch)

	updatedB, err := b.DB.GetJobByID(jobB.ID)
	require.NoError(t, err)
	assert.Equal("feat/branch-backfill", updatedB.Branch)
}
