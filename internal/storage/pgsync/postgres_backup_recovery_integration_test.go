//go:build postgres

package pgsync

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"
	"uuid"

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

	// 3. Prepare preview (no conflicting closes/reopens/reruns) and run bound recovery.
	preview, err := workerRestored.PrepareRecovery(ctx)
	require.NoError(t, err)
	assert.Empty(t, preview.Conflicts, "stale backup rows and local-only rows must not report as conflicts")

	stats, err := workerRestored.RecoverNowWithOptions(ctx, RecoverOptions{
		TargetDatabaseID: preview.TargetDatabaseID,
		PreviewDigest:    preview.PreviewDigest,
	}, nil)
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

func TestIntegration_RecoveryPreviewConflictsBindingAndInterruption(t *testing.T) { //nolint:paralleltest // shares the PostgreSQL schema
	env := newIntegrationEnv(t)
	ctx := t.Context()
	repoIdentity := "https://example.com/org/recovery-conflicts.git"
	repoDir := t.TempDir()

	livePath := filepath.Join(env.TmpDir, "conflicts-live.db")
	backupPath := filepath.Join(env.TmpDir, "conflicts-backup.db")

	dbA, err := storage.Open(livePath)
	require.NoError(t, err)
	repoA, err := dbA.GetOrCreateRepo(repoDir, repoIdentity)
	require.NoError(t, err)

	makeDoneJob := func(ref string) (*storage.ReviewJob, *storage.Review) {
		j, err := dbA.EnqueueJob(storage.EnqueueOpts{RepoID: repoA.ID, GitRef: ref, Agent: "test"})
		require.NoError(t, err)
		_, err = dbA.ExecContext(ctx, `UPDATE review_jobs SET status = 'running', started_at = datetime('now') WHERE id = ?`, j.ID)
		require.NoError(t, err)
		require.NoError(t, testutil.CompleteReviewFixture(dbA, j.ID, "test", "prompt "+ref, "output "+ref))
		rev, err := dbA.GetReviewByJobID(j.ID)
		require.NoError(t, err)
		return j, rev
	}

	jobClose, revClose := makeDoneJob("111111111111")   // stays open on PG; closed locally after restore
	jobReopen, revReopen := makeDoneJob("222222222222") // closed on PG; reopened locally after restore
	jobRerun, _ := makeDoneJob("333333333333")          // done on PG; rerun locally after restore
	jobComment, _ := makeDoneJob("444444444444")        // commented locally after restore (survives!)
	require.NoError(t, dbA.MarkReviewClosed(revReopen.ID, true))

	workerA := NewSyncWorker(dbA, config.SyncConfig{})
	workerA.pgPool = env.Pool
	require.NoError(t, workerA.doSync(ctx))
	env.assertPgCount("review_jobs", 4)
	env.assertPgCount("reviews", 4)

	// Take backup while fully synced.
	require.NoError(t, dbA.Close())
	copySQLiteFile(t, livePath, backupPath)

	restoredDB, err := storage.Open(backupPath)
	require.NoError(t, err)
	t.Cleanup(func() { restoredDB.Close() })

	// User makes post-restore local changes before taking the hold:
	// 1. Conflicting close on jobClose (open on PG).
	require.NoError(t, restoredDB.MarkReviewClosed(revClose.ID, true))
	// 2. Conflicting reopen on jobReopen (closed on PG).
	require.NoError(t, restoredDB.MarkReviewClosed(revReopen.ID, false))
	// 3. Conflicting rerun on jobRerun (newer attempt than PG).
	require.NoError(t, restoredDB.ReenqueueJob(jobRerun.ID, storage.ReenqueueOpts{}))
	// 4. Local comment on jobComment (must NOT be listed; survives recovery).
	_, err = restoredDB.AddCommentToJob(jobComment.ID, "alice", "local note survives")
	require.NoError(t, err)
	// 5. Local-only job + review (must NOT be listed; survives recovery).
	repoRestored, err := restoredDB.GetOrCreateRepo(repoDir, repoIdentity)
	require.NoError(t, err)
	jobLocalOnly, err := restoredDB.EnqueueJob(storage.EnqueueOpts{RepoID: repoRestored.ID, GitRef: "555555555555", Agent: "test"})
	require.NoError(t, err)
	_, err = restoredDB.ExecContext(ctx, `UPDATE review_jobs SET status = 'running', started_at = datetime('now') WHERE id = ?`, jobLocalOnly.ID)
	require.NoError(t, err)
	require.NoError(t, testutil.CompleteReviewFixture(restoredDB, jobLocalOnly.ID, "test", "local prompt", "local output"))

	worker := NewSyncWorker(restoredDB, config.SyncConfig{})
	worker.pgPool = env.Pool
	worker.running = true

	// PrepareRecovery requires sync_recovery_hold to be active first.
	_, err = worker.PrepareRecovery(ctx)
	require.ErrorIs(t, err, ErrRecoveryHoldNotActive)

	require.NoError(t, restoredDB.SetSyncRecoveryHold(ctx, true))
	preview, err := worker.PrepareRecovery(ctx)
	require.NoError(t, err)
	require.Len(t, preview.Conflicts, 3, "only conflicting close, reopen, and rerun must be listed")

	byJob := map[uuid.UUID]RecoveryConflict{}
	for _, c := range preview.Conflicts {
		byJob[c.JobUUID] = c
	}
	require.Contains(t, byJob, *jobClose.UUID)
	assert.Equal(t, RecoveryConflictClose, byJob[*jobClose.UUID].Kind)
	assert.True(t, *byJob[*jobClose.UUID].LocalClosed)
	assert.False(t, *byJob[*jobClose.UUID].ServerClosed)

	require.Contains(t, byJob, *jobReopen.UUID)
	assert.Equal(t, RecoveryConflictReopen, byJob[*jobReopen.UUID].Kind)
	assert.False(t, *byJob[*jobReopen.UUID].LocalClosed)
	assert.True(t, *byJob[*jobReopen.UUID].ServerClosed)

	require.Contains(t, byJob, *jobRerun.UUID)
	assert.Equal(t, RecoveryConflictRerun, byJob[*jobRerun.UUID].Kind)
	assert.Equal(t, "queued", byJob[*jobRerun.UUID].LocalStatus)
	assert.Equal(t, "done", byJob[*jobRerun.UUID].ServerStatus)

	assert.NotContains(t, byJob, *jobComment.UUID, "comments survive and must not be listed")
	assert.NotContains(t, byJob, *jobLocalOnly.UUID, "local-only jobs survive and must not be listed")

	// Binding check 1: wrong target database ID is rejected and hold stays ON.
	_, err = worker.RecoverNowWithOptions(ctx, RecoverOptions{
		TargetDatabaseID: uuid.New(),
		PreviewDigest:    preview.PreviewDigest,
	}, nil)
	require.ErrorIs(t, err, ErrRecoveryPreviewStale)
	held, err := restoredDB.IsSyncRecoveryHold()
	require.NoError(t, err)
	assert.True(t, held, "hold must remain active after stale database ID rejection")

	// Binding check 2: server state changes after preview -> old digest is rejected.
	_, err = env.Pool.pool.Exec(ctx, `UPDATE reviews SET closed = true, updated_at = NOW() WHERE uuid = $1`, *revClose.UUID)
	require.NoError(t, err)
	_, err = worker.RecoverNowWithOptions(ctx, RecoverOptions{
		TargetDatabaseID: preview.TargetDatabaseID,
		PreviewDigest:    preview.PreviewDigest,
	}, nil)
	require.ErrorIs(t, err, ErrRecoveryPreviewStale)
	held, err = restoredDB.IsSyncRecoveryHold()
	require.NoError(t, err)
	assert.True(t, held, "hold must remain active after stale conflict digest rejection")

	// Revert server change on revClose so all 3 conflicts remain for the final run.
	_, err = env.Pool.pool.Exec(ctx, `UPDATE reviews SET closed = false, updated_at = NOW() WHERE uuid = $1`, *revClose.UUID)
	require.NoError(t, err)

	// Interruption check: canceling mid-stream (!progressFn) MUST keep hold ON.
	freshPreview, err := worker.PrepareRecovery(ctx)
	require.NoError(t, err)
	assert.Equal(t, preview.PreviewDigest, freshPreview.PreviewDigest)

	_, err = worker.RecoverNowWithOptions(ctx, RecoverOptions{
		TargetDatabaseID: freshPreview.TargetDatabaseID,
		PreviewDigest:    freshPreview.PreviewDigest,
	}, func(p SyncProgress) bool {
		return false // simulate client disconnect right after pull
	})
	require.ErrorIs(t, err, context.Canceled)
	held, err = restoredDB.IsSyncRecoveryHold()
	require.NoError(t, err)
	assert.True(t, held, "hold must stay active when recovery is interrupted before push completes")

	// Retry to completion: re-prepare (pull already overwrote conflicts), run to completion.
	retryPreview, err := worker.PrepareRecovery(ctx)
	require.NoError(t, err)
	assert.Empty(t, retryPreview.Conflicts)

	stats, err := worker.RecoverNowWithOptions(ctx, RecoverOptions{
		TargetDatabaseID: retryPreview.TargetDatabaseID,
		PreviewDigest:    retryPreview.PreviewDigest,
	}, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, stats.PushedJobs)
	assert.Equal(t, 1, stats.PushedReviews)
	assert.Equal(t, 1, stats.PushedResponses)

	held, err = restoredDB.IsSyncRecoveryHold()
	require.NoError(t, err)
	assert.False(t, held, "hold must clear once recovery completes")

	// Server won on close, reopen, and rerun; local comment and local-only job survived and pushed.
	var closedA, closedB bool
	require.NoError(t, restoredDB.QueryRowContext(ctx, `SELECT closed FROM reviews WHERE uuid = ?`, revClose.UUID).Scan(&closedA))
	require.NoError(t, restoredDB.QueryRowContext(ctx, `SELECT closed FROM reviews WHERE uuid = ?`, revReopen.UUID).Scan(&closedB))
	assert.False(t, closedA, "server open state must win over local close")
	assert.True(t, closedB, "server closed state must win over local reopen")

	var statusC string
	require.NoError(t, restoredDB.QueryRowContext(ctx, `SELECT status FROM review_jobs WHERE uuid = ?`, *jobRerun.UUID).Scan(&statusC))
	assert.Equal(t, "done", statusC, "server done attempt must win over local queued rerun")

	env.assertPgCount("review_jobs", 5)
	env.assertPgCount("reviews", 5)
	env.assertPgCount("responses", 1)
}

func TestIntegration_RecoveryListsOlderUnpublishedRerunAndUsesSingleSnapshot(t *testing.T) { //nolint:paralleltest // shares the PostgreSQL schema
	env := newIntegrationEnv(t)
	ctx := t.Context()
	repoIdentity := "https://example.com/org/recovery-snapshot.git"
	repoDir := t.TempDir()

	livePath := filepath.Join(env.TmpDir, "snap-live.db")
	backupPath := filepath.Join(env.TmpDir, "snap-backup.db")

	dbA, err := storage.Open(livePath)
	require.NoError(t, err)
	repoA, err := dbA.GetOrCreateRepo(repoDir, repoIdentity)
	require.NoError(t, err)

	makeDoneJob := func(ref string) (*storage.ReviewJob, *storage.Review) {
		j, err := dbA.EnqueueJob(storage.EnqueueOpts{RepoID: repoA.ID, GitRef: ref, Agent: "test"})
		require.NoError(t, err)
		_, err = dbA.ExecContext(ctx, `UPDATE review_jobs SET status = 'running', started_at = datetime('now') WHERE id = ?`, j.ID)
		require.NoError(t, err)
		require.NoError(t, testutil.CompleteReviewFixture(dbA, j.ID, "test", "prompt "+ref, "output "+ref))
		rev, err := dbA.GetReviewByJobID(j.ID)
		require.NoError(t, err)
		return j, rev
	}

	jobOlder, _ := makeDoneJob("older1111111")
	_, revSnap := makeDoneJob("snap22222222")
	require.NoError(t, dbA.MarkReviewClosed(revSnap.ID, true))

	workerA := NewSyncWorker(dbA, config.SyncConfig{})
	workerA.pgPool = env.Pool
	require.NoError(t, workerA.doSync(ctx))

	require.NoError(t, dbA.Close())
	copySQLiteFile(t, livePath, backupPath)

	// Part 1: Machine A restores backup, reruns jobOlder locally at T1 (unpublished),
	// while Machine B reruns jobOlder LATER at T2 > T1 on PostgreSQL.
	restoredDB, err := storage.Open(backupPath)
	require.NoError(t, err)
	t.Cleanup(func() { restoredDB.Close() })

	require.NoError(t, restoredDB.ReenqueueJob(jobOlder.ID, storage.ReenqueueOpts{}))
	t1 := time.Now().UTC().Add(1 * time.Minute)
	_, err = restoredDB.ExecContext(ctx, `UPDATE review_jobs SET enqueued_at = ?, updated_at = ?, synced_at = NULL WHERE id = ?`,
		t1.Format(time.RFC3339Nano), t1.Format(time.RFC3339Nano), jobOlder.ID)
	require.NoError(t, err)

	// Machine B publishes a strictly newer rerun of jobOlder (T2 > T1) to PG.
	t2 := t1.Add(1 * time.Minute)
	peerMachineID := uuid.New()
	_, err = env.Pool.pool.Exec(ctx, `
		UPDATE review_jobs
		SET enqueued_at = $1, source_machine_id = $2, status = 'done', updated_at = NOW()
		WHERE uuid = $3
	`, t2, peerMachineID, *jobOlder.UUID)
	require.NoError(t, err)

	// Machine A also has a local unsynced close on revSnap that currently matches PG (closed=true).
	require.NoError(t, restoredDB.MarkReviewClosed(revSnap.ID, true))
	require.NoError(t, restoredDB.SetSyncRecoveryHold(ctx, true))

	worker := NewSyncWorker(restoredDB, config.SyncConfig{})
	worker.pgPool = env.Pool
	worker.running = true

	preview, err := worker.PrepareRecovery(ctx)
	require.NoError(t, err)
	require.Len(t, preview.Conflicts, 1, "older unpublished local rerun must be listed when another machine reran later")
	assert.Equal(t, RecoveryConflictRerun, preview.Conflicts[0].Kind)
	assert.Equal(t, *jobOlder.UUID, preview.Conflicts[0].JobUUID)

	// Part 2: Machine B reopens revSnap on PG BETWEEN PrepareRecovery and RecoverNowWithOptions.
	// Recovery must refuse to proceed and return the updated preview showing revSnap.
	_, err = env.Pool.pool.Exec(ctx, `UPDATE reviews SET closed = false, updated_at = NOW() WHERE uuid = $1`, revSnap.UUID)
	require.NoError(t, err)

	_, err = worker.RecoverNowWithOptions(ctx, RecoverOptions{
		TargetDatabaseID: preview.TargetDatabaseID,
		PreviewDigest:    preview.PreviewDigest,
	}, nil)
	var staleErr *RecoveryPreviewStaleError
	require.ErrorAs(t, err, &staleErr)
	require.NotNil(t, staleErr.Preview)
	require.Len(t, staleErr.Preview.Conflicts, 2, "stale error preview must include the newly conflicting close")
	held, err := restoredDB.IsSyncRecoveryHold()
	require.NoError(t, err)
	assert.True(t, held, "hold must remain active after stale preview rejection")

	// Part 3: Reset revSnap on PG back to closed=true and re-prepare (only jobOlder conflicts).
	// Then have Machine B reopen revSnap RIGHT AFTER verification (inside OnVerified, before pull).
	// Because check and pull share one REPEATABLE READ snapshot, recovery pull must NOT
	// silently overwrite local revSnap.Closed=true, nor clobber PG's post-check closed=false.
	_, err = env.Pool.pool.Exec(ctx, `UPDATE reviews SET closed = true, updated_at = NOW() WHERE uuid = $1`, revSnap.UUID)
	require.NoError(t, err)

	preview2, err := worker.PrepareRecovery(ctx)
	require.NoError(t, err)
	require.Len(t, preview2.Conflicts, 1)

	reopenedAfterCheck := false
	_, err = worker.RecoverNowWithOptions(ctx, RecoverOptions{
		TargetDatabaseID: preview2.TargetDatabaseID,
		PreviewDigest:    preview2.PreviewDigest,
		OnVerified: func() {
			_, execErr := env.Pool.pool.Exec(ctx, `UPDATE reviews SET closed = false, updated_at = NOW() WHERE uuid = $1`, revSnap.UUID)
			require.NoError(t, execErr)
			reopenedAfterCheck = true
		},
	}, nil)
	require.NoError(t, err)
	require.True(t, reopenedAfterCheck)

	var localClosed bool
	require.NoError(t, restoredDB.QueryRowContext(ctx, `SELECT closed FROM reviews WHERE uuid = ?`, revSnap.UUID).Scan(&localClosed))
	assert.True(t, localClosed, "recovery pull must read the same snapshot as the check and not silently overwrite local close")

	var pgClosed bool
	require.NoError(t, env.Pool.pool.QueryRow(ctx, `SELECT closed FROM reviews WHERE uuid = $1`, revSnap.UUID).Scan(&pgClosed))
	assert.False(t, pgClosed, "post-pull push must not clobber peer's post-check reopen on PostgreSQL")
}

func TestIntegration_RecoveryDrainsAll501CommentsBeforeReleasingHold(t *testing.T) { //nolint:paralleltest // shares the PostgreSQL schema
	env := newIntegrationEnv(t)
	ctx := t.Context()
	repoIdentity := "https://example.com/org/recovery-501-comments.git"
	repoDir := t.TempDir()

	dbA := env.openDB("comments-501.db")
	repoA, err := dbA.GetOrCreateRepo(repoDir, repoIdentity)
	require.NoError(t, err)
	job, err := dbA.EnqueueJob(storage.EnqueueOpts{RepoID: repoA.ID, GitRef: "c501", Agent: "test"})
	require.NoError(t, err)
	_, err = dbA.ExecContext(ctx, `UPDATE review_jobs SET status = 'running', started_at = datetime('now') WHERE id = ?`, job.ID)
	require.NoError(t, err)
	require.NoError(t, testutil.CompleteReviewFixture(dbA, job.ID, "test", "prompt 501", "output 501"))

	worker := NewSyncWorker(dbA, config.SyncConfig{})
	worker.pgPool = env.Pool
	worker.running = true
	require.NoError(t, worker.doSync(ctx))

	// Add 501 local-only comments (> 500 = maxPushBatches * syncBatchSize).
	const totalComments = 501
	for i := range totalComments {
		_, err := dbA.AddCommentToJob(job.ID, "alice", fmt.Sprintf("comment-%03d", i))
		require.NoError(t, err)
	}

	require.NoError(t, dbA.SetSyncRecoveryHold(ctx, true))
	preview, err := worker.PrepareRecovery(ctx)
	require.NoError(t, err)
	assert.Empty(t, preview.Conflicts)

	stats, err := worker.RecoverNowWithOptions(ctx, RecoverOptions{
		TargetDatabaseID: preview.TargetDatabaseID,
		PreviewDigest:    preview.PreviewDigest,
	}, nil)
	require.NoError(t, err)
	assert.Equal(t, totalComments, stats.PushedResponses)
	assert.False(t, stats.UploadsRemaining)

	held, err := dbA.IsSyncRecoveryHold()
	require.NoError(t, err)
	assert.False(t, held, "hold must clear only after all 501 comments finish uploading")
	env.assertPgCount("responses", totalComments)
}
