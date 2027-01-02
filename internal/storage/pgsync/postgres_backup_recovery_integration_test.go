//go:build postgres

package pgsync

import (
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

func copySQLiteFile(t *testing.T, src, dst string) {
	t.Helper()
	in, err := os.Open(src)
	require.NoError(t, err)
	defer in.Close()
	out, err := os.Create(dst)
	require.NoError(t, err)
	_, err = io.Copy(out, in)
	require.NoError(t, err)
	require.NoError(t, out.Close())
}

func TestIntegration_BackupRecoveryHoldPausesQueueAndServerWins(t *testing.T) { //nolint:paralleltest // shares the PostgreSQL schema
	env := newIntegrationEnv(t)
	ctx := t.Context()
	repoIdentity := "https://example.com/org/backup-recovery.git"
	repoDir := t.TempDir()

	// Machine A creates two jobs before taking a backup:
	// - jobQueued: still queued at backup time (must NOT re-run after restore!)
	// - jobRebased: currently at commit B with token_usage {"input_tokens":10}
	livePath := filepath.Join(env.TmpDir, "machine-a-live.db")
	backupPath := filepath.Join(env.TmpDir, "machine-a-backup.db")

	dbA, err := storage.Open(livePath)
	require.NoError(t, err)
	repoA, err := dbA.GetOrCreateRepo(repoDir, repoIdentity)
	require.NoError(t, err)
	commitB, err := dbA.GetOrCreateCommit(repoA.ID, "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "dev", "commit B", time.Now().UTC().Add(-time.Hour))
	require.NoError(t, err)
	commitC, err := dbA.GetOrCreateCommit(repoA.ID, "cccccccccccccccccccccccccccccccccccccccc", "dev", "commit C", time.Now().UTC())
	require.NoError(t, err)

	jobQueued, err := dbA.EnqueueJob(storage.EnqueueOpts{RepoID: repoA.ID, GitRef: "aaa111", Agent: "test"})
	require.NoError(t, err)
	jobRebased, err := dbA.EnqueueJob(storage.EnqueueOpts{
		RepoID: repoA.ID, CommitID: commitB.ID, GitRef: commitB.SHA, Branch: "feature-old", Agent: "test",
	})
	require.NoError(t, err)
	_, err = dbA.ExecContext(ctx, `UPDATE review_jobs SET status = 'running', started_at = datetime('now') WHERE id = ?`, jobRebased.ID)
	require.NoError(t, err)
	require.NoError(t, testutil.CompleteReviewFixture(dbA, jobRebased.ID, "test", "prompt B", "output B"))
	_, err = dbA.ExecContext(ctx, `UPDATE review_jobs SET token_usage = '{"input_tokens":10}', synced_at = NULL WHERE id = ?`, jobRebased.ID)
	require.NoError(t, err)

	// Close cleanly so WAL is checkpointed, copy backup, then reopen live DB.
	require.NoError(t, dbA.Close())
	copySQLiteFile(t, livePath, backupPath)

	dbA, err = storage.Open(livePath)
	require.NoError(t, err)
	t.Cleanup(func() { dbA.Close() })

	// After the backup, Machine A completes jobQueued (and closes its review),
	// updates jobRebased to commit C with new token_usage (no merge), creates jobNew + comment,
	// and pushes everything to PostgreSQL.
	_, err = dbA.ExecContext(ctx, `UPDATE review_jobs SET status = 'running', started_at = datetime('now') WHERE id = ?`, jobQueued.ID)
	require.NoError(t, err)
	require.NoError(t, testutil.CompleteReviewFixture(dbA, jobQueued.ID, "test", "prompt queued", "output queued"))
	revQueued, err := dbA.GetReviewByJobID(jobQueued.ID)
	require.NoError(t, err)
	require.NoError(t, dbA.MarkReviewClosed(revQueued.ID, true))

	_, err = dbA.ExecContext(ctx, `UPDATE review_jobs SET commit_id = ?, git_ref = ?, branch = 'main', token_usage = '{"input_tokens":99}', updated_at = datetime('now'), synced_at = NULL WHERE id = ?`,
		commitC.ID, commitC.SHA, jobRebased.ID)
	require.NoError(t, err)

	jobNew, err := dbA.EnqueueJob(storage.EnqueueOpts{RepoID: repoA.ID, GitRef: "ddd444", Agent: "test"})
	require.NoError(t, err)
	_, err = dbA.ExecContext(ctx, `UPDATE review_jobs SET status = 'running', started_at = datetime('now') WHERE id = ?`, jobNew.ID)
	require.NoError(t, err)
	require.NoError(t, testutil.CompleteReviewFixture(dbA, jobNew.ID, "test", "prompt new", "output new"))
	_, err = dbA.AddCommentToJob(jobNew.ID, "alice", "post-backup comment")
	require.NoError(t, err)

	workerA := NewSyncWorker(dbA, config.SyncConfig{})
	workerA.pgPool = env.Pool
	require.NoError(t, workerA.doSync(ctx))
	env.assertPgCount("review_jobs", 3)
	env.assertPgCount("reviews", 3)
	env.assertPgCount("responses", 1)

	// Machine B (exercising an older PG v29 daemon syncing normally) pulls from PostgreSQL.
	dbB := env.openDB("machine-b.db")
	_, err = dbB.GetOrCreateRepo(t.TempDir(), repoIdentity)
	require.NoError(t, err)
	workerB := NewSyncWorker(dbB, config.SyncConfig{})
	workerB.pgPool = env.Pool
	require.NoError(t, workerB.doSync(ctx))

	// Machine A restores the older SQLite backup and starts with sync_recovery_hold
	// (simulating --sync-recovery-hold, plus a crash/reopen before recovery finishes).
	restoredDB, err := storage.Open(backupPath)
	require.NoError(t, err)
	require.NoError(t, restoredDB.SetSyncRecoveryHold(ctx, true))
	require.NoError(t, restoredDB.Close())

	restoredDB, err = storage.Open(backupPath)
	require.NoError(t, err)
	t.Cleanup(func() { restoredDB.Close() })

	// 1. Job queue is paused while recovery hold is persisted in SQLite.
	claimable, err := restoredDB.HasClaimableJob(ctx)
	require.NoError(t, err)
	assert.False(t, claimable, "queued backup job must not be claimable while recovery hold is active")

	// 2. Automatic sync and shutdown FinalPush must NOT upload stale backup rows.
	workerRestored := NewSyncWorker(restoredDB, config.SyncConfig{})
	workerRestored.pgPool = env.Pool
	workerRestored.running = true
	require.NoError(t, workerRestored.doSync(ctx))
	require.NoError(t, workerRestored.FinalPush())

	var pgGitRef, pgTokenUsage string
	require.NoError(t, env.Pool.pool.QueryRow(ctx, `SELECT git_ref, token_usage FROM review_jobs WHERE uuid = $1`, *jobRebased.UUID).Scan(&pgGitRef, &pgTokenUsage))
	assert.Equal(t, commitC.SHA, pgGitRef, "stale backup commit B must not overwrite server commit C")
	assert.Equal(t, `{"input_tokens":99}`, pgTokenUsage, "stale backup token_usage must not overwrite server")

	// Non-recovery SyncNow is refused while recovery hold is active.
	_, err = workerRestored.SyncNowWithProgress(ctx, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "roborev sync recover")

	// Also add one genuinely local-only job on the restored machine to verify
	// post-pull local push uploads only remaining local-only work.
	repoRestored, err := restoredDB.GetOrCreateRepo(repoDir, repoIdentity)
	require.NoError(t, err)
	jobLocalOnly, err := restoredDB.EnqueueJob(storage.EnqueueOpts{RepoID: repoRestored.ID, GitRef: "eee555", Agent: "test"})
	require.NoError(t, err)
	_, err = restoredDB.ExecContext(ctx, `UPDATE review_jobs SET status = 'running', started_at = datetime('now') WHERE id = ?`, jobLocalOnly.ID)
	require.NoError(t, err)
	require.NoError(t, testutil.CompleteReviewFixture(restoredDB, jobLocalOnly.ID, "test", "local prompt", "local output"))

	// 3. Run RecoverNowWithProgress: server wins over stale backup, then local-only pushes, then hold clears.
	stats, err := workerRestored.RecoverNowWithProgress(ctx, nil)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, stats.PulledJobs, 2)
	assert.GreaterOrEqual(t, stats.PulledReviews, 2)
	assert.Equal(t, 1, stats.PulledResponses)
	assert.Equal(t, 1, stats.PushedJobs)
	assert.Equal(t, 1, stats.PushedReviews)

	held, err := restoredDB.IsSyncRecoveryHold()
	require.NoError(t, err)
	assert.False(t, held, "recovery hold must clear after recovery succeeds")

	// Verify jobQueued is now done (not queued) with its closed review restored.
	var restoredQueuedStatus string
	require.NoError(t, restoredDB.QueryRowContext(ctx, `SELECT status FROM review_jobs WHERE uuid = ?`, *jobQueued.UUID).Scan(&restoredQueuedStatus))
	assert.Equal(t, "done", restoredQueuedStatus)
	var restoredQueuedClosed bool
	require.NoError(t, restoredDB.QueryRowContext(ctx, `SELECT closed FROM reviews WHERE uuid = ?`, revQueued.UUID).Scan(&restoredQueuedClosed))
	assert.True(t, restoredQueuedClosed)

	// Verify jobRebased has server's commit C and exact token_usage (no merge), both locally and on PG.
	var localGitRef, localBranch, localTokenUsage string
	require.NoError(t, restoredDB.QueryRowContext(ctx, `SELECT git_ref, branch, token_usage FROM review_jobs WHERE uuid = ?`, *jobRebased.UUID).
		Scan(&localGitRef, &localBranch, &localTokenUsage))
	assert.Equal(t, commitC.SHA, localGitRef)
	assert.Equal(t, "main", localBranch)
	assert.Equal(t, `{"input_tokens":99}`, localTokenUsage)

	require.NoError(t, env.Pool.pool.QueryRow(ctx, `SELECT git_ref, token_usage FROM review_jobs WHERE uuid = $1`, *jobRebased.UUID).Scan(&pgGitRef, &pgTokenUsage))
	assert.Equal(t, commitC.SHA, pgGitRef)
	assert.Equal(t, `{"input_tokens":99}`, pgTokenUsage)

	// Verify post-backup jobNew and its comment were restored, and local-only job was pushed.
	env.assertPgCount("review_jobs", 4)
	var localNewCount, localCommentCount int
	require.NoError(t, restoredDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM review_jobs WHERE uuid = ?`, *jobNew.UUID).Scan(&localNewCount))
	assert.Equal(t, 1, localNewCount)
	require.NoError(t, restoredDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM responses WHERE response = 'post-backup comment'`).Scan(&localCommentCount))
	assert.Equal(t, 1, localCommentCount)

	// Machine B (older PG v29 daemon) pulls cleanly and sees all 4 jobs with commit C intact.
	require.NoError(t, workerB.doSync(ctx))
	var bJobs int
	require.NoError(t, dbB.QueryRowContext(ctx, `SELECT COUNT(*) FROM review_jobs`).Scan(&bJobs))
	assert.Equal(t, 4, bJobs)
	var bGitRef string
	require.NoError(t, dbB.QueryRowContext(ctx, `SELECT git_ref FROM review_jobs WHERE uuid = ?`, *jobRebased.UUID).Scan(&bGitRef))
	assert.Equal(t, commitC.SHA, bGitRef)
}

func TestIntegration_RecoverNowOnAlreadyRunningDaemonPersistsHoldAndClearsOnSuccess(t *testing.T) { //nolint:paralleltest // shares the PostgreSQL schema
	env := newIntegrationEnv(t)
	ctx := t.Context()
	repoIdentity := "https://example.com/org/recovery-running-daemon.git"

	// Machine A pushes a review, then Machine B runs RecoverNowWithProgress without
	// pre-setting sync_recovery_hold (already-running daemon).
	dbA := env.openDB("running-a.db")
	repoA, err := dbA.GetOrCreateRepo(t.TempDir(), repoIdentity)
	require.NoError(t, err)
	jobA, err := dbA.EnqueueJob(storage.EnqueueOpts{RepoID: repoA.ID, GitRef: "aaa111", Agent: "test"})
	require.NoError(t, err)
	_, err = dbA.ExecContext(ctx, `UPDATE review_jobs SET status = 'running', started_at = datetime('now') WHERE id = ?`, jobA.ID)
	require.NoError(t, err)
	require.NoError(t, testutil.CompleteReviewFixture(dbA, jobA.ID, "test", "prompt A", "output A"))

	workerA := NewSyncWorker(dbA, config.SyncConfig{})
	workerA.pgPool = env.Pool
	require.NoError(t, workerA.doSync(ctx))

	dbB := env.openDB("running-b.db")
	_, err = dbB.GetOrCreateRepo(t.TempDir(), repoIdentity)
	require.NoError(t, err)
	workerB := NewSyncWorker(dbB, config.SyncConfig{})
	workerB.pgPool = env.Pool
	workerB.running = true

	var holdSeenDuringPull bool
	_, err = workerB.RecoverNowWithProgress(ctx, func(p SyncProgress) bool {
		if p.Phase == "pull" {
			held, checkErr := dbB.IsSyncRecoveryHold()
			assert.NoError(t, checkErr)
			holdSeenDuringPull = held
		}
		return true
	})
	require.NoError(t, err)
	assert.True(t, holdSeenDuringPull, "sync_recovery_hold must be persisted in SQLite while recovery runs")

	heldAfter, err := dbB.IsSyncRecoveryHold()
	require.NoError(t, err)
	assert.False(t, heldAfter, "sync_recovery_hold must be cleared once recovery finishes")
}
