//go:build postgres

package pgsync

import (
	"database/sql"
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

func TestIntegration_PushAllProtectsOwnerAndConvergesRejectedConversionAndUnratedVerdict(t *testing.T) { //nolint:paralleltest // shares the PostgreSQL schema
	env := newIntegrationEnv(t)
	ctx := t.Context()
	repoIdentity := "https://example.com/org/push-all-owner-protect.git"

	// Machine A creates two jobs:
	// 1. jobOwned: has an authoritative converted review with finding "owner-finding".
	// 2. jobLegacy: has a legacy envelope with old verdict_bool = true (pass).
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

	// Machine B pulls both from PostgreSQL.
	dbB := env.openDB("relay-b.db")
	_, err = dbB.GetOrCreateRepo(t.TempDir(), repoIdentity)
	require.NoError(t, err)
	workerB := NewSyncWorker(dbB, config.SyncConfig{})
	workerB.pgPool = env.Pool
	require.NoError(t, workerB.doSync(ctx))

	// Simulate Machine B holding:
	// - stale cached job fields + conflicting local conversion for jobOwned (with clock ahead)
	// - an unrated structured conversion (verdict_bool = NULL) for jobLegacy
	_, err = dbB.ExecContext(ctx, `UPDATE review_jobs SET git_ref = 'stale-relay-commit', branch = 'stale-branch', synced_at = NULL WHERE uuid = ?`, *jobOwned.UUID)
	require.NoError(t, err)
	conflictingDoc := string(mustMarshalDoc(t, structuredreview.Document{
		Summary: "Relay review",
		Verdict: structuredreview.VerdictPass,
		Findings: []structuredreview.Finding{
			{Severity: "low", Problem: "stale-relay-finding", Fix: "fix relay finding"},
		},
	}))
	future := time.Now().UTC().Add(10 * time.Minute).Format(time.RFC3339Nano)
	machineB, err := dbB.GetMachineID()
	require.NoError(t, err)
	_, err = dbB.ExecContext(ctx, `UPDATE reviews SET structured_output = ?, verdict_bool = 1, updated_at = ?, updated_by_machine_id = ?, synced_at = NULL WHERE uuid = ?`,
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

	// Machine B runs explicit push-all.
	workerB.running = true
	_, err = workerB.PushAllCachedWithProgress(ctx, "", nil)
	require.NoError(t, err)

	// 1. PostgreSQL kept Machine A's authoritative job fields and converted review.
	var pgGitRef, pgBranch string
	require.NoError(t, env.Pool.pool.QueryRow(ctx, `SELECT git_ref, COALESCE(branch, '') FROM review_jobs WHERE uuid = $1`, *jobOwned.UUID).Scan(&pgGitRef, &pgBranch))
	assert.Equal(t, "owner-commit-v2", pgGitRef)
	assert.Equal(t, "owner-branch", pgBranch)

	var pgOwnedDoc string
	require.NoError(t, env.Pool.pool.QueryRow(ctx, `SELECT structured_output::text FROM reviews WHERE uuid = $1`, revOwned.UUID).Scan(&pgOwnedDoc))
	assert.Contains(t, pgOwnedDoc, "owner-finding")
	assert.NotContains(t, pgOwnedDoc, "stale-relay-finding")

	// 2. Machine B converged its rejected local conversion to Machine A's
	// authoritative findings on the pull phase of push-all (no lingering conflict).
	var bOwnedDoc string
	require.NoError(t, dbB.QueryRowContext(ctx, `SELECT structured_output FROM reviews WHERE uuid = ?`, revOwned.UUID).Scan(&bOwnedDoc))
	assert.Contains(t, bOwnedDoc, "owner-finding")
	assert.NotContains(t, bOwnedDoc, "stale-relay-finding")

	// 3. Unrated conversion upgraded the legacy envelope on PostgreSQL AND cleared
	// the old pass verdict (verdict_bool IS NULL), and Machine A sees NULL on pull.
	var pgLegacyVerdict *bool
	var pgLegacyDoc string
	require.NoError(t, env.Pool.pool.QueryRow(ctx, `SELECT verdict_bool, structured_output::text FROM reviews WHERE uuid = $1`, revLegacy.UUID).Scan(&pgLegacyVerdict, &pgLegacyDoc))
	assert.Nil(t, pgLegacyVerdict, "unrated conversion must clear old legacy pass verdict on PostgreSQL")
	assert.Contains(t, pgLegacyDoc, "converted-unrated")

	require.NoError(t, workerA.doSync(ctx))
	var aLegacyVerdict sql.NullBool
	require.NoError(t, dbA.QueryRowContext(ctx, `SELECT verdict_bool FROM reviews WHERE uuid = ?`, revLegacy.UUID).Scan(&aLegacyVerdict))
	assert.False(t, aLegacyVerdict.Valid, "owner pulling unrated conversion must clear old pass verdict locally")
}

func TestIntegration_PushAllNeverChangesExistingClosedStateEvenOnRetry(t *testing.T) { //nolint:paralleltest // shares the PostgreSQL schema
	env := newIntegrationEnv(t)
	ctx := t.Context()
	repoIdentity := "https://example.com/org/push-all-preserve-closed.git"

	// Machine A creates and syncs an open review.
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

	// Machine B pulls Machine A's open review into its local cache.
	dbB := env.openDB("relay-close-b.db")
	_, err = dbB.GetOrCreateRepo(t.TempDir(), repoIdentity)
	require.NoError(t, err)
	workerB := NewSyncWorker(dbB, config.SyncConfig{})
	workerB.pgPool = env.Pool
	require.NoError(t, workerB.doSync(ctx))

	// Machine A closes the review and syncs the closed state to PostgreSQL.
	require.NoError(t, dbA.MarkReviewClosed(revA.ID, true))
	require.NoError(t, workerA.doSync(ctx))
	var pgClosed bool
	require.NoError(t, env.Pool.pool.QueryRow(ctx, `SELECT closed FROM reviews WHERE uuid = $1`, revA.UUID).Scan(&pgClosed))
	require.True(t, pgClosed)

	// Simulate Machine B holding an out-of-date open cached copy (synced_at cleared)
	// and retrying push-all twice before pulling.
	for attempt := range 2 {
		require.NoError(t, ClearAllSyncedAt(dbB))
		machineB, err := dbB.GetMachineID()
		require.NoError(t, err)
		// Mark parent job synced so reviewsToSyncAllMachines selects the cached open review.
		_, err = dbB.ExecContext(ctx, `UPDATE review_jobs SET synced_at = datetime('now')`)
		require.NoError(t, err)
		revs, err := reviewsToSyncAllMachines(dbB, machineB, 0, 1000, 10)
		require.NoError(t, err)
		require.Len(t, revs, 1)
		require.False(t, revs[0].Closed)

		ok, err := env.Pool.batchUpsertReviewsWithPusher(ctx, revs, machineB)
		require.NoError(t, err)
		require.Equal(t, []bool{true}, ok)

		require.NoError(t, env.Pool.pool.QueryRow(ctx, `SELECT closed FROM reviews WHERE uuid = $1`, revA.UUID).Scan(&pgClosed))
		assert.True(t, pgClosed, "out-of-date push-all attempt %d must never reopen a server-closed review", attempt+1)
	}

	// Full PushAllCachedWithProgress preserves closed=true on PostgreSQL AND
	// converges Machine B's stale open cache back to closed=true on pull.
	require.NoError(t, ClearAllSyncedAt(dbB))
	workerB.running = true
	_, err = workerB.PushAllCachedWithProgress(ctx, "", nil)
	require.NoError(t, err)

	require.NoError(t, env.Pool.pool.QueryRow(ctx, `SELECT closed FROM reviews WHERE uuid = $1`, revA.UUID).Scan(&pgClosed))
	assert.True(t, pgClosed)

	var localClosed int
	require.NoError(t, dbB.QueryRowContext(ctx, `SELECT closed FROM reviews WHERE uuid = ?`, revA.UUID).Scan(&localClosed))
	assert.Equal(t, 1, localClosed, "pull phase of push-all must converge stale local open cache to closed")

	// Also verify the opposite direction: Machine A reopens the review on PostgreSQL,
	// and a stale closed copy on Machine B must not re-close it via push-all.
	require.NoError(t, dbA.MarkReviewClosed(revA.ID, false))
	require.NoError(t, workerA.doSync(ctx))
	require.NoError(t, env.Pool.pool.QueryRow(ctx, `SELECT closed FROM reviews WHERE uuid = $1`, revA.UUID).Scan(&pgClosed))
	require.False(t, pgClosed)

	require.NoError(t, ClearAllSyncedAt(dbB))
	_, err = workerB.PushAllCachedWithProgress(ctx, "", nil)
	require.NoError(t, err)

	require.NoError(t, env.Pool.pool.QueryRow(ctx, `SELECT closed FROM reviews WHERE uuid = $1`, revA.UUID).Scan(&pgClosed))
	assert.False(t, pgClosed, "out-of-date push-all must never re-close a server-open review")
	require.NoError(t, dbB.QueryRowContext(ctx, `SELECT closed FROM reviews WHERE uuid = ?`, revA.UUID).Scan(&localClosed))
	assert.Equal(t, 0, localClosed, "pull phase of push-all must converge stale local closed cache to open")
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

	// Confirming against the previewed server succeeds.
	stats, err := workerB2.PushAllCachedWithProgress(ctx, preview.TargetDatabaseID, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, stats.PushedJobs)
	assert.Equal(t, 1, stats.PushedReviews)
	assert.Equal(t, 1, stats.PushedResponses)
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
