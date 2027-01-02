//go:build postgres

package pgsync

import (
	"context"
	"fmt"
	"net/url"
	"testing"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

func createSecondTestDatabase(t *testing.T, env *integrationEnv, dbName string) (string, *PgPool) {
	t.Helper()
	ctx := t.Context()
	_, _ = env.Pool.pool.Exec(ctx, fmt.Sprintf("DROP DATABASE IF EXISTS %s WITH (FORCE)", dbName))
	_, err := env.Pool.pool.Exec(ctx, fmt.Sprintf("CREATE DATABASE %s", dbName))
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = env.Pool.pool.Exec(context.WithoutCancel(ctx), fmt.Sprintf("DROP DATABASE IF EXISTS %s WITH (FORCE)", dbName))
	})

	parsed, err := url.Parse(env.pgURL)
	require.NoError(t, err)
	parsed.Path = "/" + dbName
	pool2, err := NewPgPool(ctx, parsed.String(), DefaultPgPoolConfig())
	require.NoError(t, err)
	t.Cleanup(pool2.Close)
	require.NoError(t, pool2.EnsureSchema(ctx))
	return parsed.String(), pool2
}

func runOneSyncToURL(t *testing.T, db *storage.DB, pgURL string) {
	t.Helper()
	w := NewSyncWorker(db, config.SyncConfig{Enabled: true, PostgresURL: pgURL, Interval: "1h"})
	require.NoError(t, w.Start())
	defer w.Stop()
	_, err := w.SyncNow()
	require.NoError(t, err)
}

func completeTestReview(t *testing.T, db *storage.DB, repoID int64, gitRef string, exp *storage.ExperimentAssignmentInput) *storage.ReviewJob {
	t.Helper()
	job, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: repoID, GitRef: gitRef, Agent: "test", Experiment: exp})
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `UPDATE review_jobs SET status = 'running', started_at = datetime('now') WHERE id = ?`, job.ID)
	require.NoError(t, err)
	require.NoError(t, testutil.CompleteReviewFixture(db, job.ID, "test", "prompt-"+gitRef, "output-"+gitRef))
	return job
}

func TestIntegration_ServerSwitchUploadsOwnHistoryWithoutStuckPeerRows(t *testing.T) { //nolint:paralleltest // shares PostgreSQL instance
	env := newIntegrationEnv(t)
	ctx := t.Context()
	const repoIdentity = "https://example.com/org/server-switch.git"

	dbA := env.openDB("switch-a.db")
	repoA, err := dbA.GetOrCreateRepo(t.TempDir(), repoIdentity)
	require.NoError(t, err)
	jobA := completeTestReview(t, dbA, repoA.ID, "aaa111", &storage.ExperimentAssignmentInput{
		ExperimentID: "exp-shared", DefinitionHash: "hash-shared", DefinitionJSON: `{"ratio":0.5}`,
		Arm: "default", SubjectHash: "sub-a", EffectiveConfigHash: "cfg-a", EffectiveConfigJSON: `{"agent":"test"}`,
	})
	_, err = dbA.AddCommentToJob(jobA.ID, "alice", "comment-a")
	require.NoError(t, err)
	runOneSyncToURL(t, dbA, env.pgURL)

	dbB := env.openDB("switch-b.db")
	repoB, err := dbB.GetOrCreateRepo(t.TempDir(), repoIdentity)
	require.NoError(t, err)
	runOneSyncToURL(t, dbB, env.pgURL)

	jobB := completeTestReview(t, dbB, repoB.ID, "bbb111", &storage.ExperimentAssignmentInput{
		ExperimentID: "exp-shared", DefinitionHash: "hash-shared", DefinitionJSON: `{"ratio":0.5}`,
		Arm: "experiment", SubjectHash: "sub-b", EffectiveConfigHash: "cfg-b", EffectiveConfigJSON: `{"agent":"test"}`,
	})
	_, err = dbB.AddCommentToJob(jobB.ID, "bob", "comment-on-b")
	require.NoError(t, err)
	var bPeerJobID int64
	require.NoError(t, dbB.QueryRowContext(ctx, `SELECT id FROM review_jobs WHERE uuid = ?`, *jobA.UUID).Scan(&bPeerJobID))
	_, err = dbB.AddCommentToJob(bPeerJobID, "bob", "comment-on-a")
	require.NoError(t, err)
	runOneSyncToURL(t, dbB, env.pgURL)

	// Switch Machine B to a fresh Server 2: only B's own history uploads, and
	// cached peer rows keep their synced_at markers.
	url2, pool2 := createSecondTestDatabase(t, env, "roborev_test_switch_own")
	runOneSyncToURL(t, dbB, url2)

	assert := assert.New(t)
	for _, table := range []string{"review_jobs", "reviews", "responses", "experiment_definitions", "experiment_assignments"} {
		var n int
		require.NoError(t, pool2.pool.QueryRow(ctx, "SELECT COUNT(*) FROM "+table).Scan(&n))
		assert.Equal(1, n, "Server 2 %s count", table)
	}

	machineB, err := dbB.GetMachineID()
	require.NoError(t, err)
	for _, q := range []string{
		`SELECT COUNT(*) FROM review_jobs WHERE source_machine_id != ? AND synced_at IS NULL`,
		`SELECT COUNT(*) FROM reviews r JOIN review_jobs j ON j.id = r.job_id WHERE j.source_machine_id != ? AND r.synced_at IS NULL`,
		`SELECT COUNT(*) FROM responses WHERE source_machine_id != ? AND synced_at IS NULL`,
	} {
		var stuck int
		require.NoError(t, dbB.QueryRowContext(ctx, q, machineB).Scan(&stuck))
		assert.Zero(stuck)
	}

	// Once Machine A syncs to Server 2, B's comments on A's review upload cleanly.
	runOneSyncToURL(t, dbA, url2)
	_, err = dbB.AddCommentToJob(bPeerJobID, "bob", "new-comment-after-switch")
	require.NoError(t, err)
	runOneSyncToURL(t, dbB, url2)
	var resps2 int
	require.NoError(t, pool2.pool.QueryRow(ctx, `SELECT COUNT(*) FROM responses`).Scan(&resps2))
	assert.Equal(4, resps2)
}

func TestIntegration_ServerSwitchDefersPeerCloseUntilOwnerJoins(t *testing.T) { //nolint:paralleltest // shares PostgreSQL instance
	env := newIntegrationEnv(t)
	ctx := t.Context()
	const repoIdentity = "https://example.com/org/defer-peer-close.git"

	// Machine A pushes its review to Server 1; Machine B pulls it.
	dbA := env.openDB("defer-a.db")
	repoA, err := dbA.GetOrCreateRepo(t.TempDir(), repoIdentity)
	require.NoError(t, err)
	jobA := completeTestReview(t, dbA, repoA.ID, "defer-a", nil)
	revA, err := dbA.GetReviewByJobID(jobA.ID)
	require.NoError(t, err)
	runOneSyncToURL(t, dbA, env.pgURL)

	dbB := env.openDB("defer-b.db")
	repoB, err := dbB.GetOrCreateRepo(t.TempDir(), repoIdentity)
	require.NoError(t, err)
	runOneSyncToURL(t, dbB, env.pgURL)

	// Machine B switches to fresh Server 2, closes A's review before A joins
	// Server 2, and creates its own review + comment. Machine C also pushes a
	// review to Server 2.
	url2, pool2 := createSecondTestDatabase(t, env, "roborev_test_switch_defer")
	runOneSyncToURL(t, dbB, url2)

	var bPeerJobID int64
	require.NoError(t, dbB.QueryRowContext(ctx, `SELECT id FROM review_jobs WHERE uuid = ?`, *jobA.UUID).Scan(&bPeerJobID))
	require.NoError(t, dbB.MarkReviewClosedByJobID(bPeerJobID, true))
	jobB := completeTestReview(t, dbB, repoB.ID, "defer-b", nil)
	_, err = dbB.AddCommentToJob(jobB.ID, "bob", "unrelated-comment")
	require.NoError(t, err)

	dbC := env.openDB("defer-c.db")
	repoC, err := dbC.GetOrCreateRepo(t.TempDir(), repoIdentity)
	require.NoError(t, err)
	jobC := completeTestReview(t, dbC, repoC.ID, "defer-c", nil)
	runOneSyncToURL(t, dbC, url2)

	// Sync on B succeeds: B's own review and comment upload, C's review pulls,
	// and B's close on A's review stays queued without blocking anything.
	runOneSyncToURL(t, dbB, url2)

	assert := assert.New(t)
	var bOnServer2, cOnB int
	require.NoError(t, pool2.pool.QueryRow(ctx, `SELECT COUNT(*) FROM reviews WHERE job_uuid = $1`, *jobB.UUID).Scan(&bOnServer2))
	require.NoError(t, dbB.QueryRowContext(ctx, `SELECT COUNT(*) FROM review_jobs WHERE uuid = ?`, *jobC.UUID).Scan(&cOnB))
	assert.Equal(1, bOnServer2)
	assert.Equal(1, cOnB)
	var bCommentCount int
	require.NoError(t, pool2.pool.QueryRow(ctx, `SELECT COUNT(*) FROM responses WHERE job_uuid = $1`, *jobB.UUID).Scan(&bCommentCount))
	assert.Equal(1, bCommentCount)

	// Once Machine A joins Server 2, B's queued close uploads on the next sync.
	runOneSyncToURL(t, dbA, url2)
	runOneSyncToURL(t, dbB, url2)
	var pgClosed bool
	require.NoError(t, pool2.pool.QueryRow(ctx, `SELECT closed FROM reviews WHERE uuid = $1`, revA.UUID).Scan(&pgClosed))
	assert.True(pgClosed)
}

func TestIntegration_ServerSwitchRoundTripPreservesPeerCloseAndReopen(t *testing.T) { //nolint:paralleltest // shares PostgreSQL instance
	for _, tc := range []struct {
		name           string
		initialClosed  bool
		bEditClosed    bool
		aLaterClosed   bool
		expectedClosed bool
	}{
		{"close then peer reopen", false, true, false, false},
		{"reopen then peer close", true, false, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newIntegrationEnv(t)
			ctx := t.Context()
			const repoIdentity = "https://example.com/org/roundtrip-close.git"

			dbA := env.openDB("rt-a.db")
			repoA, err := dbA.GetOrCreateRepo(t.TempDir(), repoIdentity)
			require.NoError(t, err)
			jobA := completeTestReview(t, dbA, repoA.ID, "rt-sha", nil)
			if tc.initialClosed {
				require.NoError(t, dbA.MarkReviewClosedByJobID(jobA.ID, true))
			}
			revA, err := dbA.GetReviewByJobID(jobA.ID)
			require.NoError(t, err)
			runOneSyncToURL(t, dbA, env.pgURL)

			dbB := env.openDB("rt-b.db")
			_, err = dbB.GetOrCreateRepo(t.TempDir(), repoIdentity)
			require.NoError(t, err)
			runOneSyncToURL(t, dbB, env.pgURL)
			var bJobID int64
			require.NoError(t, dbB.QueryRowContext(ctx, `SELECT id FROM review_jobs WHERE uuid = ?`, *jobA.UUID).Scan(&bJobID))
			require.NoError(t, dbB.MarkReviewClosedByJobID(bJobID, tc.bEditClosed))
			runOneSyncToURL(t, dbB, env.pgURL)

			// B switches to Server 2 while A flips the review state on Server 1.
			url2, _ := createSecondTestDatabase(t, env, "roborev_test_switch_rt")
			runOneSyncToURL(t, dbB, url2)

			runOneSyncToURL(t, dbA, env.pgURL)
			require.NoError(t, dbA.MarkReviewClosedByJobID(jobA.ID, tc.aLaterClosed))
			runOneSyncToURL(t, dbA, env.pgURL)

			// B switches back to Server 1: A's later state must win.
			runOneSyncToURL(t, dbB, env.pgURL)

			var pgClosed bool
			require.NoError(t, env.Pool.pool.QueryRow(ctx, `SELECT closed FROM reviews WHERE uuid = $1`, revA.UUID).Scan(&pgClosed))
			assert.Equal(t, tc.expectedClosed, pgClosed)
			bRev, err := dbB.GetReviewByJobID(bJobID)
			require.NoError(t, err)
			assert.Equal(t, tc.expectedClosed, bRev.Closed)
		})
	}
}

func TestIntegration_ServerSwitchManualSyncResumesPast500DeferredCloses(t *testing.T) { //nolint:paralleltest // shares PostgreSQL instance
	env := newIntegrationEnv(t)
	ctx := t.Context()
	const repoIdentity = "https://example.com/org/manual-resume-reviews.git"

	dbB := env.openDB("resume-b.db")
	repoB, err := dbB.GetOrCreateRepo(t.TempDir(), repoIdentity)
	require.NoError(t, err)
	bMachineID, err := dbB.GetMachineID()
	require.NoError(t, err)
	peerMachineID := uuid.New()

	// Seed 500 cached peer reviews with unsynced local closes whose parent jobs
	// do not exist on PostgreSQL yet (filling the 20-batch manual sync budget).
	const waitingCloses = maxPushBatches * syncBatchSize
	fixtureJSON := testutil.ReviewFixtureJSON("PASS")
	tx, err := dbB.BeginTx(ctx, nil)
	require.NoError(t, err)
	for i := range waitingCloses {
		jobUUID := uuid.New()
		revUUID := uuid.New()
		ref := fmt.Sprintf("peer-sha-%04d", i)
		res, err := tx.ExecContext(ctx, `
			INSERT INTO review_jobs (
				repo_id, git_ref, agent, status, uuid, source_machine_id,
				enqueued_at, started_at, finished_at, updated_at, synced_at
			) VALUES (?, ?, 'test', 'done', ?, ?, '2026-01-01T00:00:00Z', '2026-01-01T00:00:01Z', '2026-01-01T00:00:02Z', '2026-01-01T00:00:02Z', '2026-01-01T00:00:03Z')
		`, repoB.ID, ref, jobUUID, peerMachineID)
		require.NoError(t, err)
		jobID, err := res.LastInsertId()
		require.NoError(t, err)
		_, err = tx.ExecContext(ctx, `
			INSERT INTO reviews (
				job_id, agent, output, structured_output, closed, uuid,
				updated_by_machine_id, created_at, updated_at, synced_at, job_synced_at
			) VALUES (?, 'test', 'o', ?, 1, ?, ?, '2026-01-01T00:00:02Z', '2026-01-01T00:00:04Z', NULL, '2026-01-01T00:00:03Z')
		`, jobID, fixtureJSON, revUUID, bMachineID)
		require.NoError(t, err)
	}
	require.NoError(t, tx.Commit())

	// Add one unrelated review owned by Machine B after the 500 waiting closes.
	ownJob := completeTestReview(t, dbB, repoB.ID, "own-after-500", nil)

	worker := NewSyncWorker(dbB, config.SyncConfig{Enabled: true, PostgresURL: env.pgURL})
	worker.pgPool = env.Pool
	worker.running = true

	// First manual sync hits the 20-batch cap on the 500 waiting peer closes and
	// saves the review cursor; the second manual sync resumes past them and
	// uploads the unrelated review.
	firstStats, err := worker.SyncNow()
	require.NoError(t, err)
	assert.True(t, firstStats.UploadsRemaining)

	secondStats, err := worker.SyncNow()
	require.NoError(t, err)
	assert.Equal(t, 1, secondStats.PushedReviews)

	var pgCount int
	require.NoError(t, env.Pool.pool.QueryRow(ctx, `SELECT COUNT(*) FROM reviews WHERE job_uuid = $1`, *ownJob.UUID).Scan(&pgCount))
	assert.Equal(t, 1, pgCount)
}
