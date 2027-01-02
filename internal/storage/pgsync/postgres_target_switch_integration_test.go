//go:build postgres

package pgsync

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/storagetest"
	"go.kenn.io/roborev/internal/testutil"
	"go.kenn.io/roborev/pkg/structuredreview"
)

func TestIntegration_ServerSwitchUploadsOnlyLocalUntilExplicitPushAll(t *testing.T) { //nolint:paralleltest // shares the PostgreSQL schema
	env := newIntegrationEnv(t)
	ctx := t.Context()
	repoIdentity := "https://example.com/org/switch-local-only.git"

	// Machine A (also exercising older-daemon-compatible PG v29 sync) creates a
	// job, review, comment, and experiment, and pushes them to Server 1.
	dbA := env.openDB("machine-a.db")
	repoA, err := dbA.GetOrCreateRepo(t.TempDir(), repoIdentity)
	require.NoError(t, err)
	jobA, err := dbA.EnqueueJob(storage.EnqueueOpts{
		RepoID: repoA.ID, GitRef: "aaa111", Agent: "test",
		Experiment: &storage.ExperimentAssignmentInput{
			ExperimentID: "exp-a", DefinitionHash: "hash-a",
			DefinitionJSON: `{"ratio":0.5}`, Arm: "experiment",
			SubjectHash: "sub-a", EffectiveConfigHash: "cfg-a",
			EffectiveConfigJSON: `{"agent":"test"}`,
		},
	})
	require.NoError(t, err)
	_, err = dbA.ExecContext(ctx, `UPDATE review_jobs SET status = 'running', started_at = datetime('now') WHERE id = ?`, jobA.ID)
	require.NoError(t, err)
	require.NoError(t, testutil.CompleteReviewFixture(dbA, jobA.ID, "test", "prompt-a", "output-a"))
	_, err = dbA.AddCommentToJob(jobA.ID, "alice", "comment-a")
	require.NoError(t, err)

	workerA := NewSyncWorker(dbA, config.SyncConfig{})
	workerA.pgPool = env.Pool
	require.NoError(t, workerA.doSync(ctx))

	// Machine B pulls Machine A's history from Server 1 and creates its own review.
	dbB := env.openDB("machine-b.db")
	repoB, err := dbB.GetOrCreateRepo(t.TempDir(), repoIdentity)
	require.NoError(t, err)
	jobB, err := dbB.EnqueueJob(storage.EnqueueOpts{RepoID: repoB.ID, GitRef: "bbb111", Agent: "test"})
	require.NoError(t, err)
	_, err = dbB.ExecContext(ctx, `UPDATE review_jobs SET status = 'running', started_at = datetime('now') WHERE id = ?`, jobB.ID)
	require.NoError(t, err)
	require.NoError(t, testutil.CompleteReviewFixture(dbB, jobB.ID, "test", "prompt-b", "output-b"))

	workerB := NewSyncWorker(dbB, config.SyncConfig{})
	workerB.pgPool = env.Pool
	require.NoError(t, workerB.doSync(ctx))
	env.assertPgCount("review_jobs", 2)

	// Switch to a fresh Server 2 (simulated by truncating PostgreSQL and assigning
	// a new database_id), then reconnect Machine B so connect() detects the server switch.
	_, err = env.Pool.pool.Exec(ctx, `TRUNCATE TABLE responses, reviews, legacy_reviews, experiment_assignments, experiment_definitions, review_jobs, commits, repos RESTART IDENTITY CASCADE`)
	require.NoError(t, err)
	_, err = env.Pool.pool.Exec(ctx, `
		INSERT INTO sync_metadata (key, value) VALUES ('database_id', $1)
		ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value
	`, storagetest.TestUUID("server-2").String())
	require.NoError(t, err)
	require.NoError(t, dbB.SetSyncState(SyncStateSyncTargetID, storagetest.TestUUID("server-1").String()))

	workerB2 := NewSyncWorker(dbB, config.SyncConfig{
		Enabled:     true,
		PostgresURL: env.pgURL,
	})
	connected, err := workerB2.connect(ctx, 10*time.Second)
	require.NoError(t, err)
	require.True(t, connected)
	t.Cleanup(func() {
		workerB2.mu.Lock()
		p := workerB2.pgPool
		workerB2.mu.Unlock()
		if p != nil {
			p.Close()
		}
	})

	// Automatic sync after switching servers uploads ONLY Machine B's own history.
	require.NoError(t, workerB2.doSync(ctx))
	env.assertPgCount("review_jobs", 1)
	env.assertPgCount("reviews", 1)
	env.assertPgCount("responses", 0)
	env.assertPgCount("experiment_assignments", 0)

	// Preview reports Machine A's cached history waiting locally.
	workerB2.running = true
	preview, err := workerB2.CrossMachinePushPreview(ctx)
	require.NoError(t, err)
	assert.Equal(t, storagetest.TestUUID("server-2").String(), preview.TargetDatabaseID)
	assert.Equal(t, 1, preview.OtherMachines)
	assert.Equal(t, 1, preview.Jobs)
	assert.Equal(t, 1, preview.Reviews)
	assert.Equal(t, 1, preview.Comments)
	assert.Equal(t, 1, preview.ExperimentDefinitions)
	assert.Equal(t, 1, preview.ExperimentAssignments)

	// Explicit push-all uploads Machine A's cached history to Server 2.
	stats, err := workerB2.PushAllCachedWithProgress(ctx, preview.TargetDatabaseID, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, stats.PushedJobs)
	assert.Equal(t, 1, stats.PushedReviews)
	assert.Equal(t, 1, stats.PushedResponses)
	env.assertPgCount("review_jobs", 2)
	env.assertPgCount("reviews", 2)
	env.assertPgCount("responses", 1)
	env.assertPgCount("experiment_assignments", 1)

	// Preview is now empty, and a third machine (including an older PG v29 daemon)
	// can pull all history from Server 2 cleanly.
	previewAfter, err := workerB2.CrossMachinePushPreview(ctx)
	require.NoError(t, err)
	assert.Equal(t, 0, previewAfter.TotalRows())

	dbC := env.openDB("machine-c.db")
	_, err = dbC.GetOrCreateRepo(t.TempDir(), repoIdentity)
	require.NoError(t, err)
	workerC := NewSyncWorker(dbC, config.SyncConfig{})
	workerC.pgPool = env.Pool
	require.NoError(t, workerC.doSync(ctx))
	var cJobs int
	require.NoError(t, dbC.QueryRowContext(ctx, `SELECT COUNT(*) FROM review_jobs`).Scan(&cJobs))
	assert.Equal(t, 2, cJobs)
}

func TestIntegration_PushAllNeverModifiesExistingServerRows(t *testing.T) { //nolint:paralleltest // shares the PostgreSQL schema
	env := newIntegrationEnv(t)
	ctx := t.Context()
	repoIdentity := "https://example.com/org/push-all-insert-only.git"

	// Machine A creates two jobs:
	// 1. jobOwned: has a structured review with finding "owner-finding".
	// 2. jobLegacy: has a legacy envelope with verdict_bool = true (pass).
	dbA := env.openDB("owner-a.db")
	repoA, err := dbA.GetOrCreateRepo(t.TempDir(), repoIdentity)
	require.NoError(t, err)

	completeJob := func(db *storage.DB, repoID int64, gitRef, branch, output string) *storage.ReviewJob {
		t.Helper()
		job, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: repoID, GitRef: gitRef, Branch: branch, Agent: "test"})
		require.NoError(t, err)
		_, err = db.ExecContext(ctx, `UPDATE review_jobs SET status = 'running', started_at = datetime('now') WHERE id = ?`, job.ID)
		require.NoError(t, err)
		require.NoError(t, testutil.CompleteReviewFixture(db, job.ID, "test", "prompt", output))
		job, err = db.GetJobByID(job.ID)
		require.NoError(t, err)
		return job
	}

	jobOwned := completeJob(dbA, repoA.ID, "owner-commit-v2", "owner-branch", "owner output")
	revOwned, err := dbA.GetReviewByJobID(jobOwned.ID)
	require.NoError(t, err)
	ownerDoc := string(mustMarshalDoc(t, structuredreview.Document{
		Summary: "Owner review",
		Verdict: structuredreview.VerdictFail,
		Findings: []structuredreview.Finding{
			{Severity: "high", Problem: "owner-finding", Fix: "fix owner finding"},
		},
	}))
	_, err = dbA.ExecContext(ctx, `UPDATE reviews SET structured_output = ?, verdict_bool = 0 WHERE id = ?`, ownerDoc, revOwned.ID)
	require.NoError(t, err)

	jobLegacy := completeJob(dbA, repoA.ID, "legacy-commit", "main", "No issues found.")
	revLegacy, err := dbA.GetReviewByJobID(jobLegacy.ID)
	require.NoError(t, err)
	legacyDoc := string(mustMarshalDoc(t, structuredreview.Document{
		Legacy: &structuredreview.LegacyDocument{Markdown: "No issues found.", RecordedVerdict: new(true)},
	}))
	_, err = dbA.ExecContext(ctx, `UPDATE reviews SET structured_output = ?, verdict_bool = 1 WHERE id = ?`, legacyDoc, revLegacy.ID)
	require.NoError(t, err)

	workerA := NewSyncWorker(dbA, config.SyncConfig{})
	workerA.pgPool = env.Pool
	require.NoError(t, workerA.doSync(ctx))

	// Machine B pulls both from PostgreSQL, then alters both locally while
	// simulating a target switch (synced_at cleared on both peer jobs and
	// reviews) and adds a brand-new missing job from another machine that
	// PostgreSQL does not have yet.
	dbB := env.openDB("relay-b.db")
	repoB, err := dbB.GetOrCreateRepo(t.TempDir(), repoIdentity)
	require.NoError(t, err)
	workerB := NewSyncWorker(dbB, config.SyncConfig{})
	workerB.pgPool = env.Pool
	require.NoError(t, workerB.doSync(ctx))

	future := time.Now().UTC().Add(10 * time.Minute).Format(time.RFC3339Nano)
	_, err = dbB.ExecContext(ctx, `UPDATE review_jobs SET git_ref = 'stale-relay-commit', branch = 'stale-branch', enqueued_at = ?, synced_at = NULL WHERE uuid = ?`, future, *jobOwned.UUID)
	require.NoError(t, err)
	conflictingDoc := string(mustMarshalDoc(t, structuredreview.Document{
		Summary: "Relay review",
		Verdict: structuredreview.VerdictPass,
		Findings: []structuredreview.Finding{
			{Severity: "low", Problem: "stale-relay-finding", Fix: "fix relay finding"},
		},
	}))
	machineB, err := dbB.GetMachineID()
	require.NoError(t, err)
	_, err = dbB.ExecContext(ctx, `UPDATE reviews SET structured_output = ?, verdict_bool = 1, closed = 1, updated_at = ?, updated_by_machine_id = ?, synced_at = NULL WHERE uuid = ?`,
		conflictingDoc, future, machineB, revOwned.UUID)
	require.NoError(t, err)

	var bLegacyID int64
	require.NoError(t, dbB.QueryRowContext(ctx, `SELECT id FROM reviews WHERE uuid = ?`, revLegacy.UUID).Scan(&bLegacyID))
	unratedDoc := mustMarshalDoc(t, structuredreview.Document{
		Summary:  "converted-unrated",
		Verdict:  structuredreview.VerdictUnableToReview,
		Findings: []structuredreview.Finding{},
	})
	require.NoError(t, dbB.MigrateReview(bLegacyID, unratedDoc))
	_, err = dbB.ExecContext(ctx, `UPDATE review_jobs SET synced_at = NULL WHERE uuid = ?`, *jobLegacy.UUID)
	require.NoError(t, err)

	// Add a genuinely missing job/review on Machine B that Server does not have.
	jobMissing := completeJob(dbB, repoB.ID, "missing-commit", "main", "missing output")

	// Machine B runs explicit push-all.
	workerB.running = true
	stats, err := workerB.PushAllCachedWithProgress(ctx, "", nil)
	require.NoError(t, err)
	assert.Equal(t, 1, stats.PushedJobs, "only the missing job is inserted")
	assert.Equal(t, 1, stats.PushedReviews, "only the missing review is inserted")

	// Skipped existing server rows keep their local synced_at = NULL state.
	var skippedJobSynced, skippedRevSynced *string
	require.NoError(t, dbB.QueryRowContext(ctx, `SELECT synced_at FROM review_jobs WHERE uuid = ?`, *jobOwned.UUID).Scan(&skippedJobSynced))
	require.NoError(t, dbB.QueryRowContext(ctx, `SELECT synced_at FROM reviews WHERE uuid = ?`, revOwned.UUID).Scan(&skippedRevSynced))
	assert.Nil(t, skippedJobSynced, "skipped existing job must keep synced_at = NULL")
	assert.Nil(t, skippedRevSynced, "skipped existing review must keep synced_at = NULL")

	// 1. Existing jobOwned row on PostgreSQL is completely unchanged.
	var pgGitRef, pgBranch string
	require.NoError(t, env.Pool.pool.QueryRow(ctx, `SELECT git_ref, COALESCE(branch, '') FROM review_jobs WHERE uuid = $1`, *jobOwned.UUID).Scan(&pgGitRef, &pgBranch))
	assert.Equal(t, "owner-commit-v2", pgGitRef)
	assert.Equal(t, "owner-branch", pgBranch)

	// 2. Existing revOwned row on PostgreSQL is completely unchanged.
	var pgOwnedDoc string
	var pgOwnedClosed bool
	require.NoError(t, env.Pool.pool.QueryRow(ctx, `SELECT structured_output::text, closed FROM reviews WHERE uuid = $1`, revOwned.UUID).Scan(&pgOwnedDoc, &pgOwnedClosed))
	assert.Contains(t, pgOwnedDoc, "owner-finding")
	assert.NotContains(t, pgOwnedDoc, "stale-relay-finding")
	assert.False(t, pgOwnedClosed)

	// 3. Existing revLegacy row on PostgreSQL is also completely unchanged by push-all.
	var pgLegacyVerdict *bool
	var pgLegacyDoc string
	require.NoError(t, env.Pool.pool.QueryRow(ctx, `SELECT verdict_bool, structured_output::text FROM reviews WHERE uuid = $1`, revLegacy.UUID).Scan(&pgLegacyVerdict, &pgLegacyDoc))
	require.NotNil(t, pgLegacyVerdict)
	assert.True(t, *pgLegacyVerdict)
	assert.Contains(t, pgLegacyDoc, `"legacy"`)
	assert.NotContains(t, pgLegacyDoc, "converted-unrated")

	// 4. The genuinely missing job was inserted on PostgreSQL.
	var pgMissingRef string
	require.NoError(t, env.Pool.pool.QueryRow(ctx, `SELECT git_ref FROM review_jobs WHERE uuid = $1`, *jobMissing.UUID).Scan(&pgMissingRef))
	assert.Equal(t, "missing-commit", pgMissingRef)
}

func TestIntegration_PushAllNeverReclosesAfterSwitchAndReopen(t *testing.T) { //nolint:paralleltest // shares the PostgreSQL schema
	env := newIntegrationEnv(t)
	ctx := t.Context()
	repoIdentity := "https://example.com/org/push-all-preserve-closed.git"

	// Machine A creates and syncs an open review to Server 1.
	dbA := env.openDB("owner-close-a.db")
	repoA, err := dbA.GetOrCreateRepo(t.TempDir(), repoIdentity)
	require.NoError(t, err)
	jobA, err := dbA.EnqueueJob(storage.EnqueueOpts{RepoID: repoA.ID, GitRef: "ccc111", Agent: "test"})
	require.NoError(t, err)
	_, err = dbA.ExecContext(ctx, `UPDATE review_jobs SET status = 'running', started_at = datetime('now') WHERE id = ?`, jobA.ID)
	require.NoError(t, err)
	require.NoError(t, testutil.CompleteReviewFixture(dbA, jobA.ID, "test", "prompt-a", "output-a"))
	revA, err := dbA.GetReviewByJobID(jobA.ID)
	require.NoError(t, err)

	workerA := NewSyncWorker(dbA, config.SyncConfig{})
	workerA.pgPool = env.Pool
	require.NoError(t, workerA.doSync(ctx))

	// Machine B pulls Machine A's review, closes it, and syncs to Server 1.
	dbB := env.openDB("relay-close-b.db")
	_, err = dbB.GetOrCreateRepo(t.TempDir(), repoIdentity)
	require.NoError(t, err)
	workerB := NewSyncWorker(dbB, config.SyncConfig{})
	workerB.pgPool = env.Pool
	require.NoError(t, workerB.doSync(ctx))

	var bJobID int64
	require.NoError(t, dbB.QueryRowContext(ctx, `SELECT id FROM review_jobs WHERE uuid = ?`, *jobA.UUID).Scan(&bJobID))
	require.NoError(t, dbB.MarkReviewClosedByJobID(bJobID, true))
	require.NoError(t, workerB.doSync(ctx))

	var pgClosed bool
	require.NoError(t, env.Pool.pool.QueryRow(ctx, `SELECT closed FROM reviews WHERE uuid = $1`, revA.UUID).Scan(&pgClosed))
	require.True(t, pgClosed)

	// Machine B switches to Server 2.
	require.NoError(t, dbB.SetSyncState(SyncStateSyncTargetID, storagetest.TestUUID("other-server-2").String()))

	// While Machine B is on Server 2, Machine A pulls B's close and reopens the review on Server 1.
	require.NoError(t, workerA.doSync(ctx))
	require.NoError(t, dbA.MarkReviewClosed(revA.ID, false))
	require.NoError(t, workerA.doSync(ctx))
	require.NoError(t, env.Pool.pool.QueryRow(ctx, `SELECT closed FROM reviews WHERE uuid = $1`, revA.UUID).Scan(&pgClosed))
	require.False(t, pgClosed)

	// Machine B switches back to Server 1 and runs preview + push-all (including a retry).
	workerB2 := NewSyncWorker(dbB, config.SyncConfig{
		Enabled:     true,
		PostgresURL: env.pgURL,
	})
	workerB2.running = true
	t.Cleanup(func() {
		workerB2.mu.Lock()
		p := workerB2.pgPool
		workerB2.mu.Unlock()
		if p != nil {
			p.Close()
		}
	})

	preview, err := workerB2.CrossMachinePushPreview(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, preview.OtherMachines)

	stats, err := workerB2.PushAllCachedWithProgress(ctx, preview.TargetDatabaseID, nil)
	require.NoError(t, err)
	assert.Equal(t, 0, stats.PushedJobs)
	assert.Equal(t, 0, stats.PushedReviews)

	// Server 1 MUST remain open (neither Step 1 ordinary sync nor Step 2
	// insert-only push-all re-closes a review reopened on PostgreSQL).
	require.NoError(t, env.Pool.pool.QueryRow(ctx, `SELECT closed FROM reviews WHERE uuid = $1`, revA.UUID).Scan(&pgClosed))
	assert.False(t, pgClosed, "push-all after switching back must never re-close a review reopened on PostgreSQL")

	// Skipped existing rows keep their local synced_at = NULL state.
	var localRevSynced *string
	require.NoError(t, dbB.QueryRowContext(ctx, `SELECT synced_at FROM reviews WHERE uuid = ?`, revA.UUID).Scan(&localRevSynced))
	assert.Nil(t, localRevSynced, "skipped review must not be marked synced")

	// Retrying push-all after clearing synced_at still never changes Server 1's close state.
	require.NoError(t, dbA.MarkReviewClosed(revA.ID, true))
	require.NoError(t, workerA.doSync(ctx))
	require.NoError(t, ClearAllSyncedAt(dbB))
	_, err = workerB2.PushAllCachedWithProgress(ctx, preview.TargetDatabaseID, nil)
	require.NoError(t, err)
	require.NoError(t, env.Pool.pool.QueryRow(ctx, `SELECT closed FROM reviews WHERE uuid = $1`, revA.UUID).Scan(&pgClosed))
	assert.True(t, pgClosed, "push-all must never reopen a closed server review either")
}

func TestIntegration_PushAllPreviewConnectsFirstAndRejectsTargetMismatch(t *testing.T) { //nolint:paralleltest // shares the PostgreSQL schema
	env := newIntegrationEnv(t)
	ctx := t.Context()
	repoIdentity := "https://example.com/org/push-all-preview-connect.git"

	// Machine A pushes a job, review, and comment to Server 1.
	dbA := env.openDB("preview-a.db")
	repoA, err := dbA.GetOrCreateRepo(t.TempDir(), repoIdentity)
	require.NoError(t, err)
	jobA, err := dbA.EnqueueJob(storage.EnqueueOpts{RepoID: repoA.ID, GitRef: "ddd111", Agent: "test"})
	require.NoError(t, err)
	_, err = dbA.ExecContext(ctx, `UPDATE review_jobs SET status = 'running', started_at = datetime('now') WHERE id = ?`, jobA.ID)
	require.NoError(t, err)
	require.NoError(t, testutil.CompleteReviewFixture(dbA, jobA.ID, "test", "prompt-a", "output-a"))
	_, err = dbA.AddCommentToJob(jobA.ID, "alice", "comment-a")
	require.NoError(t, err)

	workerA := NewSyncWorker(dbA, config.SyncConfig{})
	workerA.pgPool = env.Pool
	require.NoError(t, workerA.doSync(ctx))

	// Machine B pulls Machine A's history, then was previously synced to Server 2
	// (so synced_at is non-NULL locally while sync_target_id points at Server 2).
	dbB := env.openDB("preview-b.db")
	_, err = dbB.GetOrCreateRepo(t.TempDir(), repoIdentity)
	require.NoError(t, err)
	workerB1 := NewSyncWorker(dbB, config.SyncConfig{})
	workerB1.pgPool = env.Pool
	require.NoError(t, workerB1.doSync(ctx))

	server1ID, err := env.Pool.GetDatabaseID(ctx)
	require.NoError(t, err)
	server2ID := storagetest.TestUUID("other-server-2")
	require.NoError(t, dbB.SetSyncState(SyncStateSyncTargetID, server2ID.String()))

	// Now Machine B points back at Server 1 with a disconnected worker (pgPool == nil).
	workerB2 := NewSyncWorker(dbB, config.SyncConfig{
		Enabled:     true,
		PostgresURL: env.pgURL,
	})
	workerB2.running = true
	t.Cleanup(func() {
		workerB2.mu.Lock()
		p := workerB2.pgPool
		workerB2.mu.Unlock()
		if p != nil {
			p.Close()
		}
	})

	// CrossMachinePushPreview must connect first, detect the target switch back to
	// Server 1, clear synced_at, and report the exact rows that push-all will upload.
	preview, err := workerB2.CrossMachinePushPreview(ctx)
	require.NoError(t, err)
	assert.Equal(t, server1ID.String(), preview.TargetDatabaseID)
	assert.Equal(t, 1, preview.OtherMachines)
	assert.Equal(t, 1, preview.Jobs)
	assert.Equal(t, 1, preview.Reviews)
	assert.Equal(t, 1, preview.Comments)

	// Confirming against a different target database ID must fail without uploading.
	_, err = workerB2.PushAllCachedWithProgress(ctx, server2ID.String(), nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "changed since preview")

	// Confirming against the previewed server succeeds without modifying rows
	// Server 1 already has, and leaves skipped rows unmarked locally.
	stats, err := workerB2.PushAllCachedWithProgress(ctx, preview.TargetDatabaseID, nil)
	require.NoError(t, err)
	assert.Equal(t, 0, stats.PushedJobs)
	assert.Equal(t, 0, stats.PushedReviews)

	var skippedJobSynced, skippedRevSynced *string
	require.NoError(t, dbB.QueryRowContext(ctx, `SELECT synced_at FROM review_jobs WHERE uuid = ?`, *jobA.UUID).Scan(&skippedJobSynced))
	require.NoError(t, dbB.QueryRowContext(ctx, `SELECT synced_at FROM reviews WHERE job_id = (SELECT id FROM review_jobs WHERE uuid = ?)`, *jobA.UUID).Scan(&skippedRevSynced))
	assert.Nil(t, skippedJobSynced, "skipped job keeps synced_at = NULL")
	assert.Nil(t, skippedRevSynced, "skipped review keeps synced_at = NULL")
}

func TestIntegration_PushAllSendsLocalCloseReopenAndRerunAfterSwitchBack(t *testing.T) { //nolint:paralleltest // shares the PostgreSQL schema
	env := newIntegrationEnv(t)
	ctx := t.Context()
	repoIdentity := "https://example.com/org/push-all-local-edits-after-switch.git"

	completeJob := func(db *storage.DB, repoID int64, gitRef, output string) (*storage.ReviewJob, *storage.Review) {
		t.Helper()
		job, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: repoID, GitRef: gitRef, Agent: "test"})
		require.NoError(t, err)
		_, err = db.ExecContext(ctx, `UPDATE review_jobs SET status = 'running', started_at = datetime('now') WHERE id = ?`, job.ID)
		require.NoError(t, err)
		require.NoError(t, testutil.CompleteReviewFixture(db, job.ID, "test", "prompt-"+gitRef, output))
		job, err = db.GetJobByID(job.ID)
		require.NoError(t, err)
		rev, err := db.GetReviewByJobID(job.ID)
		require.NoError(t, err)
		return job, rev
	}

	// Machine A creates two jobs on Server 1:
	// - jobRerun: Machine B will rerun it after switching back.
	// - jobPeerExisting: stays untouched on Server 1 so Step 2 skips it.
	dbA := env.openDB("edits-a.db")
	repoA, err := dbA.GetOrCreateRepo(t.TempDir(), repoIdentity)
	require.NoError(t, err)
	jobRerun, revRerunOrig := completeJob(dbA, repoA.ID, "rerun-ref", "original-output-a")
	jobPeerExisting, _ := completeJob(dbA, repoA.ID, "peer-existing-ref", "peer-existing-output")

	workerA := NewSyncWorker(dbA, config.SyncConfig{})
	workerA.pgPool = env.Pool
	require.NoError(t, workerA.doSync(ctx))

	// Machine B pulls A's history and creates two of its own jobs on Server 1:
	// - jobClose: initially open, Machine B will close it after switching back.
	// - jobReopen: initially closed, Machine B will reopen it after switching back.
	dbB := env.openDB("edits-b.db")
	repoB, err := dbB.GetOrCreateRepo(t.TempDir(), repoIdentity)
	require.NoError(t, err)
	jobClose, revClose := completeJob(dbB, repoB.ID, "close-ref", "close-output")
	jobReopen, revReopen := completeJob(dbB, repoB.ID, "reopen-ref", "reopen-output")
	require.NoError(t, dbB.MarkReviewClosed(revReopen.ID, true))

	workerB := NewSyncWorker(dbB, config.SyncConfig{})
	workerB.pgPool = env.Pool
	require.NoError(t, workerB.doSync(ctx))

	// Confirm initial Server 1 state.
	var pgClosed bool
	require.NoError(t, env.Pool.pool.QueryRow(ctx, `SELECT closed FROM reviews WHERE uuid = $1`, revClose.UUID).Scan(&pgClosed))
	require.False(t, pgClosed)
	require.NoError(t, env.Pool.pool.QueryRow(ctx, `SELECT closed FROM reviews WHERE uuid = $1`, revReopen.UUID).Scan(&pgClosed))
	require.True(t, pgClosed)

	// Machine B switches away to Server 2, then switches back to Server 1.
	// Preview detects the switch and clears synced_at before any ordinary sync runs.
	require.NoError(t, dbB.SetSyncState(SyncStateSyncTargetID, storagetest.TestUUID("other-server-edits").String()))
	workerB2 := NewSyncWorker(dbB, config.SyncConfig{
		Enabled:     true,
		PostgresURL: env.pgURL,
	})
	workerB2.running = true
	t.Cleanup(func() {
		workerB2.mu.Lock()
		p := workerB2.pgPool
		workerB2.mu.Unlock()
		if p != nil {
			p.Close()
		}
	})

	// Also seed a cached peer job from Machine C in B's SQLite that Server 1 lacks,
	// so we verify Step 2 still inserts missing peer history in the same push-all.
	machineC := storagetest.TestUUID("machine-c-missing")
	jobMissing, revMissing := completeJob(dbB, repoB.ID, "missing-peer-ref", "missing-peer-output")
	_, err = dbB.ExecContext(ctx, `UPDATE review_jobs SET source_machine_id = ?, synced_at = NULL WHERE id = ?`, machineC, jobMissing.ID)
	require.NoError(t, err)
	_, err = dbB.ExecContext(ctx, `UPDATE reviews SET updated_by_machine_id = ?, synced_at = NULL WHERE id = ?`, machineC, revMissing.ID)
	require.NoError(t, err)

	preview, err := workerB2.CrossMachinePushPreview(ctx)
	require.NoError(t, err)
	require.Positive(t, preview.TotalRows())

	// Before any ordinary sync runs after switching back, Machine B closes jobClose,
	// reopens jobReopen, and reruns Machine A's jobRerun.
	require.NoError(t, dbB.MarkReviewClosedByJobID(jobClose.ID, true))
	require.NoError(t, dbB.MarkReviewClosedByJobID(jobReopen.ID, false))

	var bRerunJobID int64
	require.NoError(t, dbB.QueryRowContext(ctx, `SELECT id FROM review_jobs WHERE uuid = ?`, *jobRerun.UUID).Scan(&bRerunJobID))
	require.NoError(t, dbB.ReenqueueJob(bRerunJobID, storage.ReenqueueOpts{}))
	newerAttempt := time.Now().UTC().Add(time.Minute).Format(time.RFC3339Nano)
	_, err = dbB.ExecContext(ctx, `UPDATE review_jobs SET enqueued_at = ?, status = 'running', started_at = ? WHERE id = ?`, newerAttempt, newerAttempt, bRerunJobID)
	require.NoError(t, err)
	require.NoError(t, testutil.CompleteReviewFixture(dbB, bRerunJobID, "test", "rerun-prompt-b", "rerun-output-b"))
	revRerunNew, err := dbB.GetReviewByJobID(bRerunJobID)
	require.NoError(t, err)
	require.NotEqual(t, revRerunOrig.UUID, revRerunNew.UUID)

	// Run push-all BEFORE any ordinary sync.
	_, err = workerB2.PushAllCachedWithProgress(ctx, preview.TargetDatabaseID, nil)
	require.NoError(t, err)

	// 1. Close reached Server 1.
	require.NoError(t, env.Pool.pool.QueryRow(ctx, `SELECT closed FROM reviews WHERE uuid = $1`, revClose.UUID).Scan(&pgClosed))
	assert.True(t, pgClosed, "local close before ordinary sync must reach PostgreSQL")

	// 2. Reopen reached Server 1.
	require.NoError(t, env.Pool.pool.QueryRow(ctx, `SELECT closed FROM reviews WHERE uuid = $1`, revReopen.UUID).Scan(&pgClosed))
	assert.False(t, pgClosed, "local reopen before ordinary sync must reach PostgreSQL")

	// 3. Rerun reached Server 1 (both new attempt on review_jobs and new review row).
	machineB, err := dbB.GetMachineID()
	require.NoError(t, err)
	var pgRerunMachine string
	require.NoError(t, env.Pool.pool.QueryRow(ctx, `SELECT source_machine_id::text FROM review_jobs WHERE uuid = $1`, *jobRerun.UUID).Scan(&pgRerunMachine))
	assert.Equal(t, machineB.String(), pgRerunMachine, "local rerun attempt must reach PostgreSQL")
	var pgRerunDoc string
	require.NoError(t, env.Pool.pool.QueryRow(ctx, `SELECT structured_output::text FROM reviews WHERE uuid = $1`, revRerunNew.UUID).Scan(&pgRerunDoc))
	assert.Contains(t, pgRerunDoc, "rerun-output-b")

	// 4. Step 2 inserted the genuinely missing peer job/review and marked them synced.
	var pgMissingRef string
	require.NoError(t, env.Pool.pool.QueryRow(ctx, `SELECT git_ref FROM review_jobs WHERE uuid = $1`, *jobMissing.UUID).Scan(&pgMissingRef))
	assert.Equal(t, "missing-peer-ref", pgMissingRef)
	var missingSynced *string
	require.NoError(t, dbB.QueryRowContext(ctx, `SELECT synced_at FROM review_jobs WHERE id = ?`, jobMissing.ID).Scan(&missingSynced))
	assert.NotNil(t, missingSynced, "newly inserted peer row must be marked synced")

	// 5. Existing peer row skipped by Step 2 kept its synced_at = NULL state.
	var peerExistingSynced *string
	require.NoError(t, dbB.QueryRowContext(ctx, `SELECT synced_at FROM review_jobs WHERE uuid = ?`, *jobPeerExisting.UUID).Scan(&peerExistingSynced))
	assert.Nil(t, peerExistingSynced, "skipped existing peer row must keep synced_at = NULL")
}

func TestIntegration_PushAllStopsWhenOrdinarySyncFails(t *testing.T) { //nolint:paralleltest // shares the PostgreSQL schema
	env := newIntegrationEnv(t)
	ctx := t.Context()
	repoIdentity := "https://example.com/org/push-all-step1-stops.git"

	dbB := env.openDB("step1-fail-b.db")
	repoB, err := dbB.GetOrCreateRepo(t.TempDir(), repoIdentity)
	require.NoError(t, err)

	// Local job owned by Machine B with a malformed review document so Step 1
	// (ordinary sync) fails with a reportable upload error.
	jobBad, err := dbB.EnqueueJob(storage.EnqueueOpts{RepoID: repoB.ID, GitRef: "bad-local-ref", Agent: "test"})
	require.NoError(t, err)
	_, err = dbB.ExecContext(ctx, `UPDATE review_jobs SET status = 'running', started_at = datetime('now') WHERE id = ?`, jobBad.ID)
	require.NoError(t, err)
	require.NoError(t, testutil.CompleteReviewFixture(dbB, jobBad.ID, "test", "prompt-bad", "output-bad"))
	_, err = dbB.ExecContext(ctx, `UPDATE reviews SET structured_output = '{not-json' WHERE job_id = ?`, jobBad.ID)
	require.NoError(t, err)

	// Missing peer job owned by Machine C that Step 2 would otherwise insert.
	machineC := storagetest.TestUUID("machine-c-step1-fail")
	jobPeer, err := dbB.EnqueueJob(storage.EnqueueOpts{RepoID: repoB.ID, GitRef: "peer-blocked-ref", Agent: "test"})
	require.NoError(t, err)
	_, err = dbB.ExecContext(ctx, `UPDATE review_jobs SET status = 'running', started_at = datetime('now') WHERE id = ?`, jobPeer.ID)
	require.NoError(t, err)
	require.NoError(t, testutil.CompleteReviewFixture(dbB, jobPeer.ID, "test", "prompt-peer", "output-peer"))
	_, err = dbB.ExecContext(ctx, `UPDATE review_jobs SET source_machine_id = ?, synced_at = NULL WHERE id = ?`, machineC, jobPeer.ID)
	require.NoError(t, err)
	_, err = dbB.ExecContext(ctx, `UPDATE reviews SET updated_by_machine_id = ?, synced_at = NULL WHERE job_id = ?`, machineC, jobPeer.ID)
	require.NoError(t, err)

	workerB := NewSyncWorker(dbB, config.SyncConfig{
		Enabled:     true,
		PostgresURL: env.pgURL,
	})
	workerB.pgPool = env.Pool
	workerB.running = true

	_, err = workerB.PushAllCachedWithProgress(ctx, "", nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "ordinary sync before push-all failed")

	// Step 2 must NOT have run: the missing peer job must not be on PostgreSQL.
	var count int
	require.NoError(t, env.Pool.pool.QueryRow(ctx, `SELECT COUNT(*) FROM review_jobs WHERE uuid = $1`, *jobPeer.UUID).Scan(&count))
	assert.Equal(t, 0, count, "Step 2 must not run when Step 1 ordinary sync fails")
}

func TestIntegration_PushAllPublishesOwnerCommitNotLocalRebase(t *testing.T) { //nolint:paralleltest // shares the PostgreSQL schema
	env := newIntegrationEnv(t)
	ctx := t.Context()
	repoIdentity := "https://example.com/org/push-all-owner-rebase.git"

	const (
		commitASHA = "1111111111111111111111111111111111111111"
		commitBSHA = "2222222222222222222222222222222222222222"
	)

	// Machine A reviews commit A and pushes to Server 1.
	dbA := env.openDB("rebase-owner-a.db")
	repoA, err := dbA.GetOrCreateRepo(t.TempDir(), repoIdentity)
	require.NoError(t, err)
	commitA, err := dbA.GetOrCreateCommit(repoA.ID, commitASHA, "Author", "Commit A", time.Now().UTC())
	require.NoError(t, err)
	jobA, err := dbA.EnqueueJob(storage.EnqueueOpts{RepoID: repoA.ID, CommitID: commitA.ID, GitRef: commitASHA, Agent: "test"})
	require.NoError(t, err)
	_, err = dbA.ExecContext(ctx, `UPDATE review_jobs SET status = 'running', started_at = datetime('now') WHERE id = ?`, jobA.ID)
	require.NoError(t, err)
	require.NoError(t, testutil.CompleteReviewFixture(dbA, jobA.ID, "test", "prompt-a", "output-a"))

	workerA := NewSyncWorker(dbA, config.SyncConfig{})
	workerA.pgPool = env.Pool
	require.NoError(t, workerA.doSync(ctx))

	// Machine B pulls Machine A's review, then locally rebases commit A -> commit B.
	dbB := env.openDB("rebase-peer-b.db")
	repoB, err := dbB.GetOrCreateRepo(t.TempDir(), repoIdentity)
	require.NoError(t, err)
	workerB := NewSyncWorker(dbB, config.SyncConfig{})
	workerB.pgPool = env.Pool
	require.NoError(t, workerB.doSync(ctx))

	remapped, _, err := dbB.RemapJob(repoB.ID, commitASHA, commitBSHA, "patch-ab", "Author", "Commit B", time.Now().UTC())
	require.NoError(t, err)
	require.Equal(t, 1, remapped)

	// Switch to a fresh Server 2 and run explicit push-all from Machine B.
	_, err = env.Pool.pool.Exec(ctx, `TRUNCATE TABLE responses, reviews, legacy_reviews, experiment_assignments, experiment_definitions, review_jobs, commits, repos RESTART IDENTITY CASCADE`)
	require.NoError(t, err)
	server2ID := storagetest.TestUUID("rebase-server-2")
	_, err = env.Pool.pool.Exec(ctx, `
		INSERT INTO sync_metadata (key, value) VALUES ('database_id', $1)
		ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value
	`, server2ID.String())
	require.NoError(t, err)
	require.NoError(t, dbB.SetSyncState(SyncStateSyncTargetID, storagetest.TestUUID("rebase-server-1").String()))

	workerB2 := NewSyncWorker(dbB, config.SyncConfig{
		Enabled:     true,
		PostgresURL: env.pgURL,
	})
	workerB2.running = true
	t.Cleanup(func() {
		workerB2.mu.Lock()
		p := workerB2.pgPool
		workerB2.mu.Unlock()
		if p != nil {
			p.Close()
		}
	})

	preview, err := workerB2.CrossMachinePushPreview(ctx)
	require.NoError(t, err)
	require.Equal(t, server2ID.String(), preview.TargetDatabaseID)
	require.Equal(t, 1, preview.Jobs)

	_, err = workerB2.PushAllCachedWithProgress(ctx, preview.TargetDatabaseID, nil)
	require.NoError(t, err)

	// Server 2 must receive Machine A's owner commit A, NEVER Machine B's local rebase B.
	var pgGitRef, pgCommitSHA string
	require.NoError(t, env.Pool.pool.QueryRow(ctx, `
		SELECT j.git_ref, COALESCE(c.sha, '')
		FROM review_jobs j
		LEFT JOIN commits c ON c.id = j.commit_id
		WHERE j.uuid = $1
	`, *jobA.UUID).Scan(&pgGitRef, &pgCommitSHA))
	assert.Equal(t, commitASHA, pgGitRef)
	assert.Equal(t, commitASHA, pgCommitSHA)

	// Machine B still preserves its own local rebase mapping B with owner commit A.
	var localGitRef, localOwnerGitRef string
	require.NoError(t, dbB.QueryRowContext(ctx,
		`SELECT git_ref, COALESCE(owner_git_ref, '') FROM review_jobs WHERE uuid = ?`, *jobA.UUID).
		Scan(&localGitRef, &localOwnerGitRef))
	assert.Equal(t, commitBSHA, localGitRef)
	assert.Equal(t, commitASHA, localOwnerGitRef)
}
