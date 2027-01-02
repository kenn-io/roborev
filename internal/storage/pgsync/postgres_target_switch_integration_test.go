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
	_, err = env.Pool.pool.Exec(ctx, `UPDATE sync_metadata SET value = $1 WHERE key = 'database_id'`, storagetest.TestUUID("server-2").String())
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
	preview, err := workerB2.CrossMachinePushPreview(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, preview.OtherMachines)
	assert.Equal(t, 1, preview.Jobs)
	assert.Equal(t, 1, preview.Reviews)
	assert.Equal(t, 1, preview.Comments)
	assert.Equal(t, 1, preview.ExperimentDefinitions)
	assert.Equal(t, 1, preview.ExperimentAssignments)

	// Explicit push-all uploads Machine A's cached history to Server 2.
	workerB2.running = true
	stats, err := workerB2.PushAllCachedWithProgress(ctx, nil)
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
	_, err = workerB.PushAllCachedWithProgress(ctx, nil)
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
