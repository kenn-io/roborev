//go:build postgres

package pgsync

import (
	"os"
	"path/filepath"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/storagetest"
	"go.kenn.io/roborev/internal/testutil"
)

// TestIntegration_SyncReviewCloseNewestWins covers #2594: an older close synced
// late from one computer must not revert a newer reopen from another computer.
func TestIntegration_SyncReviewCloseNewestWins(t *testing.T) { //nolint:paralleltest // shares the roborev schema in the PostgreSQL database at TEST_POSTGRES_URL
	t.Run("older offline close does not undo newer reopen", func(t *testing.T) {
		assert := assert.New(t)
		env := newIntegrationEnv(t)
		const identity = "https://example.com/team/close-lww.git"
		a := env.setupNode("machine-a", identity, "1h")
		b := env.setupNode("machine-b", identity, "1h")

		jobA, _ := createCompletedReview(t, a.DB, a.Repo.ID, "sha-lww-1", "Alice", "Initial", "prompt", "Found an issue.")
		_, err := a.Worker.SyncNow()
		require.NoError(t, err)
		_, err = b.Worker.SyncNow()
		require.NoError(t, err)

		jobB := requireLocalJobByUUID(t, b.DB, jobA.UUID)

		// 1. On B (offline), close the review at t1.
		require.NoError(t, b.DB.MarkReviewClosedByJobID(jobB.ID, true))
		t1 := time.Now().UTC().Add(-2 * time.Minute).Truncate(time.Microsecond)
		_, err = b.DB.ExecContext(t.Context(),
			`UPDATE reviews SET closed_updated_at = ?, updated_at = ? WHERE job_id = ?`,
			storage.PreciseTimestampAt(t1), storage.PreciseTimestampAt(t1), jobB.ID)
		require.NoError(t, err)

		// 2. On A, close at t2 and reopen at t3 (newer than B's close). A syncs.
		require.NoError(t, a.DB.MarkReviewClosedByJobID(jobA.ID, true))
		require.NoError(t, a.DB.MarkReviewClosedByJobID(jobA.ID, false))
		t3 := t1.Add(time.Minute)
		_, err = a.DB.ExecContext(t.Context(),
			`UPDATE reviews SET closed_updated_at = ?, updated_at = ? WHERE job_id = ?`,
			storage.PreciseTimestampAt(t3), storage.PreciseTimestampAt(t3), jobA.ID)
		require.NoError(t, err)

		_, err = a.Worker.SyncNow()
		require.NoError(t, err)

		// Even if B's pull cursor were already past A's push timestamp, push
		// reconciliation must still restore A's winning reopen on B.
		require.NoError(t, b.DB.SetSyncState(SyncStateLastReviewCursor,
			formatTimestampIDCursor(time.Now().UTC().Add(time.Hour), 0)))

		// 3. B syncs its older close.
		_, err = b.Worker.SyncNow()
		require.NoError(t, err)
		_, err = a.Worker.SyncNow()
		require.NoError(t, err)

		var pgClosed bool
		require.NoError(t, env.Pool.pool.QueryRow(t.Context(),
			`SELECT closed FROM reviews WHERE job_uuid = $1`, jobA.UUID).Scan(&pgClosed))
		assert.False(pgClosed, "PostgreSQL must keep A's newer reopen")

		revA, err := a.DB.GetReviewByJobID(jobA.ID)
		require.NoError(t, err)
		assert.False(revA.Closed, "machine A must keep its newer reopen")

		revB, err := b.DB.GetReviewByJobID(jobB.ID)
		require.NoError(t, err)
		assert.False(revB.Closed, "machine B must converge to A's newer reopen")

		machineB, err := b.DB.GetMachineID()
		require.NoError(t, err)
		pendingB, err := GetReviewsToSync(b.DB, machineB, 10)
		require.NoError(t, err)
		assert.Empty(pendingB)
	})

	t.Run("newer offline close beats older reopen", func(t *testing.T) {
		assert := assert.New(t)
		env := newIntegrationEnv(t)
		const identity = "https://example.com/team/close-lww-newer.git"
		a := env.setupNode("machine-a", identity, "1h")
		b := env.setupNode("machine-b", identity, "1h")

		jobA, _ := createCompletedReview(t, a.DB, a.Repo.ID, "sha-lww-2", "Alice", "Initial", "prompt", "Found an issue.")
		_, err := a.Worker.SyncNow()
		require.NoError(t, err)
		_, err = b.Worker.SyncNow()
		require.NoError(t, err)

		jobB := requireLocalJobByUUID(t, b.DB, jobA.UUID)

		// A closes and reopens at t1, then syncs.
		require.NoError(t, a.DB.MarkReviewClosedByJobID(jobA.ID, true))
		require.NoError(t, a.DB.MarkReviewClosedByJobID(jobA.ID, false))
		t1 := time.Now().UTC().Add(-2 * time.Minute).Truncate(time.Microsecond)
		_, err = a.DB.ExecContext(t.Context(),
			`UPDATE reviews SET closed_updated_at = ?, updated_at = ? WHERE job_id = ?`,
			storage.PreciseTimestampAt(t1), storage.PreciseTimestampAt(t1), jobA.ID)
		require.NoError(t, err)
		_, err = a.Worker.SyncNow()
		require.NoError(t, err)

		// B closes later at t2 and syncs last.
		require.NoError(t, b.DB.MarkReviewClosedByJobID(jobB.ID, true))
		t2 := t1.Add(time.Minute)
		_, err = b.DB.ExecContext(t.Context(),
			`UPDATE reviews SET closed_updated_at = ?, updated_at = ? WHERE job_id = ?`,
			storage.PreciseTimestampAt(t2), storage.PreciseTimestampAt(t2), jobB.ID)
		require.NoError(t, err)

		_, err = b.Worker.SyncNow()
		require.NoError(t, err)
		_, err = a.Worker.SyncNow()
		require.NoError(t, err)

		revA, err := a.DB.GetReviewByJobID(jobA.ID)
		require.NoError(t, err)
		assert.True(revA.Closed)
		revB, err := b.DB.GetReviewByJobID(jobB.ID)
		require.NoError(t, err)
		assert.True(revB.Closed)
	})
}

// TestIntegration_SyncTargetSwitchPushesRetiredMachineHistory covers #2471:
// moving to a new empty PostgreSQL database pushes reviews, comments, and
// experiments originally synced from a retired machine, without overwriting
// newer owner data if the target database already has it.
func TestIntegration_SyncTargetSwitchPushesRetiredMachineHistory(t *testing.T) { //nolint:paralleltest // shares the roborev schema in the PostgreSQL database at TEST_POSTGRES_URL
	assert := assert.New(t)
	env := newIntegrationEnv(t)
	const identity = "https://example.com/team/target-switch.git"

	retired := env.setupNode("retired", identity, "1h")
	remaining := env.setupNode("remaining", identity, "1h")

	retiredMachineID, err := retired.DB.GetMachineID()
	require.NoError(t, err)

	expInput := &storage.ExperimentAssignmentInput{
		ExperimentID:        "exp-switch",
		DefinitionHash:      "def-hash-switch",
		DefinitionJSON:      `{"ratio":0.5}`,
		Arm:                 "experiment",
		SubjectHash:         "subj-switch",
		EffectiveConfigHash: "cfg-switch",
		EffectiveConfigJSON: `{"agent":"test"}`,
	}
	commit, err := retired.DB.GetOrCreateCommit(retired.Repo.ID, "retired-commit-1", "Alice", "Retired commit", time.Now())
	require.NoError(t, err)
	retiredJob, err := retired.DB.EnqueueJob(storage.EnqueueOpts{
		RepoID:     retired.Repo.ID,
		CommitID:   commit.ID,
		GitRef:     "retired-commit-1",
		Agent:      "test",
		Experiment: expInput,
	})
	require.NoError(t, err)
	_, err = retired.DB.ClaimJob("worker")
	require.NoError(t, err)
	require.NoError(t, testutil.CompleteReviewFixture(retired.DB, retiredJob.ID, "test", "retired prompt", "Retired review."))
	require.NoError(t, retired.DB.MarkReviewClosedByJobID(retiredJob.ID, true))
	_, err = retired.DB.AddCommentToJob(retiredJob.ID, "alice", "Retired comment")
	require.NoError(t, err)

	localJob, _ := createCompletedReview(t, remaining.DB, remaining.Repo.ID, "remaining-commit-1", "Bob", "Remaining commit", "remaining prompt", "Remaining review.")

	_, err = retired.Worker.SyncNow()
	require.NoError(t, err)
	_, err = remaining.Worker.SyncNow()
	require.NoError(t, err)

	// Retire the first machine and move remaining to a brand-new empty Postgres DB.
	retired.Worker.Stop()
	remaining.Worker.Stop()

	_, err = env.Pool.pool.Exec(t.Context(), `DROP SCHEMA roborev CASCADE`)
	require.NoError(t, err)
	require.NoError(t, env.Pool.EnsureSchema(t.Context()))

	movedWorker := startSyncWorkerNoSync(t, remaining.DB, env.pgURL, "remaining", "1h")
	stats, err := movedWorker.SyncNow()
	require.NoError(t, err)
	assert.Equal(2, stats.PushedJobs)
	assert.Equal(2, stats.PushedReviews)
	assert.Equal(1, stats.PushedResponses)

	// Verify both machines' data is in the new database with original ownership preserved.
	var gotMachine uuid.UUID
	var gotClosed bool
	require.NoError(t, env.Pool.pool.QueryRow(t.Context(),
		`SELECT j.source_machine_id, r.closed FROM review_jobs j JOIN reviews r ON r.job_uuid = j.uuid WHERE j.uuid = $1`,
		retiredJob.UUID).Scan(&gotMachine, &gotClosed))
	assert.Equal(retiredMachineID, gotMachine)
	assert.True(gotClosed)

	var respMachine uuid.UUID
	var respText string
	require.NoError(t, env.Pool.pool.QueryRow(t.Context(),
		`SELECT source_machine_id, response FROM responses WHERE job_uuid = $1`,
		retiredJob.UUID).Scan(&respMachine, &respText))
	assert.Equal(retiredMachineID, respMachine)
	assert.Equal("Retired comment", respText)

	var expCount int
	require.NoError(t, env.Pool.pool.QueryRow(t.Context(),
		`SELECT COUNT(*) FROM experiment_assignments WHERE review_unit_uuid = $1`,
		retiredJob.UUID.String()).Scan(&expCount))
	assert.Equal(1, expCount)

	var localCount int
	require.NoError(t, env.Pool.pool.QueryRow(t.Context(),
		`SELECT COUNT(*) FROM review_jobs WHERE uuid = $1`, localJob.UUID).Scan(&localCount))
	assert.Equal(1, localCount)

	// Non-owner relay must not overwrite newer owner job OR review updates on an existing target DB.
	movedWorker.Stop()
	const ownerCost = `{"has_cost":true,"cost_usd":9.99}`
	_, err = env.Pool.pool.Exec(t.Context(),
		`UPDATE review_jobs SET token_usage = $1, updated_at = clock_timestamp() WHERE uuid = $2`,
		ownerCost, retiredJob.UUID)
	require.NoError(t, err)
	newerReviewJSON := testutil.ReviewFixtureJSON("Newer authoritative review from owner.")
	_, err = env.Pool.pool.Exec(t.Context(),
		`UPDATE reviews SET structured_output = $1::jsonb, updated_at = clock_timestamp() WHERE job_uuid = $2`,
		string(newerReviewJSON), retiredJob.UUID)
	require.NoError(t, err)
	// Even if remaining closes the imported review (making remaining the
	// updated_by_machine_id), switching targets must still not overwrite newer
	// owner-authored review content on PostgreSQL.
	retiredOnRemaining := requireLocalJobByUUID(t, remaining.DB, retiredJob.UUID)
	require.NoError(t, remaining.DB.MarkReviewClosedByJobID(retiredOnRemaining.ID, false))
	require.NoError(t, remaining.DB.MarkReviewClosedByJobID(retiredOnRemaining.ID, true))
	// Force remaining to think it switched to a different DB while keeping its stale cached copies.
	require.NoError(t, remaining.DB.SetSyncState(SyncStateSyncTargetID, uuid.New().String()))
	relayWorker := startSyncWorkerNoSync(t, remaining.DB, env.pgURL, "remaining", "1h")
	_, err = relayWorker.SyncNow()
	require.NoError(t, err)

	var pgCost string
	require.NoError(t, env.Pool.pool.QueryRow(t.Context(),
		`SELECT COALESCE(token_usage, '') FROM review_jobs WHERE uuid = $1`,
		retiredJob.UUID).Scan(&pgCost))
	assert.Equal(ownerCost, pgCost, "non-owner relay must not clobber existing owner job fields")

	var pgSummary string
	require.NoError(t, env.Pool.pool.QueryRow(t.Context(),
		`SELECT structured_output->>'summary' FROM reviews WHERE job_uuid = $1`,
		retiredJob.UUID).Scan(&pgSummary))
	assert.Equal("Newer authoritative review from owner.", pgSummary, "non-owner relay (even after closing) must not clobber existing review content")

	// Relaying a strictly newer parent attempt must keep the review's attempt
	// association aligned with PostgreSQL's review_jobs row so it stays visible.
	relayWorker.Stop()
	var oldPgEnqueued time.Time
	require.NoError(t, env.Pool.pool.QueryRow(t.Context(),
		`SELECT enqueued_at FROM review_jobs WHERE uuid = $1`, retiredJob.UUID).Scan(&oldPgEnqueued))
	olderAttempt := oldPgEnqueued.Add(-time.Hour).Truncate(time.Microsecond)
	_, err = env.Pool.pool.Exec(t.Context(),
		`UPDATE review_jobs SET enqueued_at = $1 WHERE uuid = $2`, olderAttempt, retiredJob.UUID)
	require.NoError(t, err)
	_, err = env.Pool.pool.Exec(t.Context(),
		`UPDATE reviews SET job_enqueued_at = $1 WHERE job_uuid = $2`, olderAttempt, retiredJob.UUID)
	require.NoError(t, err)
	require.NoError(t, remaining.DB.SetSyncState(SyncStateSyncTargetID, uuid.New().String()))
	repairRelay := startSyncWorkerNoSync(t, remaining.DB, env.pgURL, "remaining", "1h")
	_, err = repairRelay.SyncNow()
	require.NoError(t, err)
	pulledAfterRepair, _, err := env.Pool.PullReviews(t.Context(), map[uuid.UUID]struct{}{*retiredJob.UUID: {}}, "", 10)
	require.NoError(t, err)
	require.Len(t, pulledAfterRepair, 1, "relayed review must remain visible after advancing parent attempt")
}

// TestIntegration_SyncPreservesLocalRebaseOnSecondMachine covers #2771:
// rebasing a commit on a second machine keeps its synced review attached to
// the new commit across subsequent syncs.
func TestIntegration_SyncPreservesLocalRebaseOnSecondMachine(t *testing.T) { //nolint:paralleltest // shares the roborev schema in the PostgreSQL database at TEST_POSTGRES_URL
	assert := assert.New(t)
	env := newIntegrationEnv(t)
	const identity = "https://example.com/team/rebase-sync.git"

	a := env.setupNode("machine-a", identity, "1h")
	b := env.setupNode("machine-b", identity, "1h")

	commitA, err := a.DB.GetOrCreateCommit(a.Repo.ID, "old-commit-sha", "Alice", "Feature", time.Now())
	require.NoError(t, err)
	jobA, err := a.DB.EnqueueJob(storage.EnqueueOpts{
		RepoID:   a.Repo.ID,
		CommitID: commitA.ID,
		GitRef:   "old-commit-sha",
		Agent:    "test",
		PatchID:  "patch-xyz",
	})
	require.NoError(t, err)
	_, err = a.DB.ClaimJob("worker")
	require.NoError(t, err)
	require.NoError(t, testutil.CompleteReviewFixture(a.DB, jobA.ID, "test", "prompt", "Please fix nil check."))

	_, err = a.Worker.SyncNow()
	require.NoError(t, err)
	_, err = b.Worker.SyncNow()
	require.NoError(t, err)

	// Rebase cleanly on machine B (same patch_id, new SHA).
	remapped, _, err := b.DB.RemapJob(b.Repo.ID, "old-commit-sha", "rebased-commit-sha", "patch-xyz", "Alice", "Feature", time.Now())
	require.NoError(t, err)
	require.Equal(t, 1, remapped)

	// 1. Next sync on B (lookback window re-pulls A's job) must keep rebased-commit-sha.
	_, err = b.Worker.SyncNow()
	require.NoError(t, err)

	jobB := requireLocalJobByUUID(t, b.DB, jobA.UUID)
	assert.Equal("rebased-commit-sha", jobB.GitRef)
	revB, err := b.DB.ReviewByRef(t.Context(), "rebased-commit-sha", []int64{b.Repo.ID})
	require.NoError(t, err)
	assert.Equal(jobB.ID, revB.JobID)

	// 2. Machine A updates token_usage and pushes; B pulls the update while
	// still keeping its local rebased commit.
	const lateCost = `{"has_cost":true,"cost_usd":0.75}`
	storagetest.SeedCost(t, a.DB, jobA.ID, lateCost)
	_, err = a.Worker.SyncNow()
	require.NoError(t, err)
	_, err = b.Worker.SyncNow()
	require.NoError(t, err)

	jobB = requireLocalJobByUUID(t, b.DB, jobA.UUID)
	assert.Equal("rebased-commit-sha", jobB.GitRef)
	assert.Equal(lateCost, jobB.TokenUsage)
}

// TestIntegration_SyncRecoversOwnRowsAfterBackupRestoreAndDatabaseCopy covers #2783:
// restoring a database backup or copying ~/.roborev to a second computer brings
// back reviews carrying the machine's own ID, and sync status warns when two
// computers share one machine ID.
func TestIntegration_SyncRecoversOwnRowsAfterBackupRestoreAndDatabaseCopy(t *testing.T) { //nolint:paralleltest // shares the roborev schema in the PostgreSQL database at TEST_POSTGRES_URL
	copySQLiteDB := func(t *testing.T, src *storage.DB, dstPath string) *storage.DB {
		t.Helper()
		_, err := src.ExecContext(t.Context(), `PRAGMA wal_checkpoint(TRUNCATE)`)
		require.NoError(t, err)
		var srcPath string
		require.NoError(t, src.QueryRowContext(t.Context(), `SELECT file FROM pragma_database_list WHERE name = 'main'`).Scan(&srcPath))
		data, err := os.ReadFile(srcPath)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(dstPath, data, 0o600))
		copied, err := storage.Open(dstPath)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, copied.Close()) })
		return copied
	}

	t.Run("restoring backup recovers newer own-machine reviews without false duplicate warning", func(t *testing.T) {
		assert := assert.New(t)
		env := newIntegrationEnv(t)
		const identity = "https://example.com/team/backup-restore.git"

		node := env.setupNode("laptop", identity, "1h")
		job1, _ := createCompletedReview(t, node.DB, node.Repo.ID, "sha-before-backup", "Alice", "Before backup", "p1", "Review 1.")
		_, err := node.Worker.SyncNow()
		require.NoError(t, err)

		// Take backup of reviews.db at Monday state.
		backupPath := filepath.Join(env.TmpDir, "backup.db")
		node.Worker.Stop()
		backupDB := copySQLiteDB(t, node.DB, backupPath)

		// Continue using original DB: close job1, create job2 + comment, sync to PostgreSQL.
		w1 := startSyncWorkerNoSync(t, node.DB, env.pgURL, "laptop", "1h")
		require.NoError(t, node.DB.MarkReviewClosedByJobID(job1.ID, true))
		job2, _ := createCompletedReview(t, node.DB, node.Repo.ID, "sha-after-backup", "Alice", "After backup", "p2", "Review 2.")
		_, err = node.DB.AddCommentToJob(job2.ID, "alice", "Post-backup comment")
		require.NoError(t, err)
		_, err = w1.SyncNow()
		require.NoError(t, err)
		w1.Stop()

		// Restore backup on the same computer and sync.
		restoredWorker := startSyncWorkerNoSync(t, backupDB, env.pgURL, "laptop", "1h")
		stats, err := restoredWorker.SyncNow()
		require.NoError(t, err)
		assert.Equal(1, stats.PulledJobs)
		assert.Equal(2, stats.PulledReviews) // closed update on job1 + missing review on job2
		assert.Equal(1, stats.PulledResponses)

		restoredJob2 := requireLocalJobByUUID(t, backupDB, job2.UUID)
		rev2, err := backupDB.GetReviewByJobID(restoredJob2.ID)
		require.NoError(t, err)
		assert.Equal("Review 2.", rev2.StructuredOutput["summary"])

		responses, err := backupDB.GetCommentsForJob(restoredJob2.ID)
		require.NoError(t, err)
		require.Len(t, responses, 1)
		assert.Equal("Post-backup comment", responses[0].Response)

		restoredJob1 := requireLocalJobByUUID(t, backupDB, job1.UUID)
		rev1, err := backupDB.GetReviewByJobID(restoredJob1.ID)
		require.NoError(t, err)
		assert.True(rev1.Closed)

		// Single-machine backup restore must NOT trigger a duplicate-machine warning.
		assert.Empty(restoredWorker.DuplicateMachineWarning())

		// A steady-state second sync with no new changes must report zero pulled echoes.
		repeatStats, err := restoredWorker.SyncNow()
		require.NoError(t, err)
		assert.Equal(0, repeatStats.PulledJobs)
		assert.Equal(0, repeatStats.PulledReviews)
		assert.Equal(0, repeatStats.PulledResponses)
	})

	t.Run("copied database on two active machines syncs both ways and warns", func(t *testing.T) {
		assert := assert.New(t)
		env := newIntegrationEnv(t)
		const identity = "https://example.com/team/copied-db.git"

		oldMac := env.setupNode("old-mac", identity, "1h")
		_, _ = createCompletedReview(t, oldMac.DB, oldMac.Repo.ID, "sha-shared", "Alice", "Shared", "p0", "Initial.")
		_, err := oldMac.Worker.SyncNow()
		require.NoError(t, err)

		// Copy the SQLite DB to newMac (both now have the exact same machine_id).
		newMacDB := copySQLiteDB(t, oldMac.DB, filepath.Join(env.TmpDir, "new-mac.db"))
		oldID, err := oldMac.DB.GetMachineID()
		require.NoError(t, err)
		newID, err := newMacDB.GetMachineID()
		require.NoError(t, err)
		require.Equal(t, oldID, newID)

		newMacWorker := startSyncWorkerNoSync(t, newMacDB, env.pgURL, "new-mac", "1h")
		newMacRepo, err := GetRepoByIdentity(newMacDB, identity)
		require.NoError(t, err)
		require.NotNil(t, newMacRepo)

		// Both machines create reviews after the copy and sync.
		jobOld, _ := createCompletedReview(t, oldMac.DB, oldMac.Repo.ID, "sha-from-old", "Alice", "Old Mac", "p-old", "Old Mac review.")
		jobNew, _ := createCompletedReview(t, newMacDB, newMacRepo.ID, "sha-from-new", "Alice", "New Mac", "p-new", "New Mac review.")

		_, err = oldMac.Worker.SyncNow()
		require.NoError(t, err)
		_, err = newMacWorker.SyncNow()
		require.NoError(t, err)
		_, err = oldMac.Worker.SyncNow()
		require.NoError(t, err)
		_, err = newMacWorker.SyncNow()
		require.NoError(t, err)

		// Both machines must have each other's post-copy reviews.
		gotNewOnOld := requireLocalJobByUUID(t, oldMac.DB, jobNew.UUID)
		revNewOnOld, err := oldMac.DB.GetReviewByJobID(gotNewOnOld.ID)
		require.NoError(t, err)
		assert.Equal("New Mac review.", revNewOnOld.StructuredOutput["summary"])

		gotOldOnNew := requireLocalJobByUUID(t, newMacDB, jobOld.UUID)
		revOldOnNew, err := newMacDB.GetReviewByJobID(gotOldOnNew.ID)
		require.NoError(t, err)
		assert.Equal("Old Mac review.", revOldOnNew.StructuredOutput["summary"])

		// Both machines must warn about the shared machine ID.
		assert.NotEmpty(oldMac.Worker.DuplicateMachineWarning())
		assert.NotEmpty(newMacWorker.DuplicateMachineWarning())
	})

	t.Run("alternating machines across reboots trigger host bounce warning", func(t *testing.T) {
		assert := assert.New(t)
		env := newIntegrationEnv(t)
		const identity = "https://example.com/team/host-bounce.git"

		dbA := env.openDB("host-a.db")
		_, err := dbA.GetOrCreateRepo(filepath.Join(env.TmpDir, "repo-a"), identity)
		require.NoError(t, err)

		startWithHost := func(db *storage.DB, hostHash string) *SyncWorker {
			w := NewSyncWorker(db, configForTestPG(env.pgURL, "shared"))
			w.hostHash = hostHash
			require.NoError(t, w.SetSkipInitialSync(true))
			require.NoError(t, w.Start())
			t.Cleanup(w.Stop)
			_, err := w.SyncNow()
			require.NoError(t, err)
			return w
		}

		// Machine A runs and stops.
		wA1 := startWithHost(dbA, "hash-host-a")
		assert.Empty(wA1.DuplicateMachineWarning())
		wA1.Stop()

		// Copy DB to Machine B; Machine B runs and stops (first host change alone is not a warning).
		dbB := copySQLiteDB(t, dbA, filepath.Join(env.TmpDir, "host-b.db"))
		wB1 := startWithHost(dbB, "hash-host-b")
		assert.Empty(wB1.DuplicateMachineWarning())
		wB1.Stop()

		// Machine A boots again with hash-host-a -> A-B-A alternation detected.
		wA2 := startWithHost(dbA, "hash-host-a")
		assert.NotEmpty(wA2.DuplicateMachineWarning())
	})

	t.Run("restoring unsynced backup preserves newer PostgreSQL job token usage", func(t *testing.T) {
		assert := assert.New(t)
		env := newIntegrationEnv(t)
		const identity = "https://example.com/team/unsynced-backup.git"

		node := env.setupNode("laptop", identity, "1h")
		job, _ := createCompletedReview(t, node.DB, node.Repo.ID, "sha-unsynced-backup", "Alice", "Before first upload", "p1", "Review 1.")

		// Take backup BEFORE the first upload and BEFORE token usage is captured.
		node.Worker.Stop()
		backupDB := copySQLiteDB(t, node.DB, filepath.Join(env.TmpDir, "unsynced-backup.db"))

		// Original DB records token usage and syncs to PostgreSQL.
		const capturedCost = `{"has_cost":true,"cost_usd":3.14}`
		storagetest.SeedCost(t, node.DB, job.ID, capturedCost)
		w1 := startSyncWorkerNoSync(t, node.DB, env.pgURL, "laptop", "1h")
		_, err := w1.SyncNow()
		require.NoError(t, err)
		w1.Stop()

		// Restore the unsynced backup and sync: PostgreSQL must keep capturedCost
		// and the restored backup must pull it back.
		wBackup := startSyncWorkerNoSync(t, backupDB, env.pgURL, "laptop", "1h")
		_, err = wBackup.SyncNow()
		require.NoError(t, err)

		var pgCost string
		require.NoError(t, env.Pool.pool.QueryRow(t.Context(),
			`SELECT COALESCE(token_usage, '') FROM review_jobs WHERE uuid = $1`, job.UUID,
		).Scan(&pgCost))
		assert.Equal(capturedCost, pgCost, "unsynced backup must not wipe newer same-attempt token_usage on PostgreSQL")

		restoredJob := requireLocalJobByUUID(t, backupDB, job.UUID)
		assert.Equal(capturedCost, restoredJob.TokenUsage, "restored backup must converge to PostgreSQL token_usage")
	})

	t.Run("copied databases converge on equal-timestamp opposite close edits", func(t *testing.T) {
		assert := assert.New(t)
		env := newIntegrationEnv(t)
		const identity = "https://example.com/team/copied-close-tie.git"

		mac1 := env.setupNode("mac-1", identity, "1h")
		job, _ := createCompletedReview(t, mac1.DB, mac1.Repo.ID, "sha-close-tie", "Alice", "Tie", "p1", "Issue.")
		require.NoError(t, mac1.DB.MarkReviewClosedByJobID(job.ID, true))
		future := time.Now().UTC().Add(time.Hour).Truncate(time.Microsecond)
		_, err := mac1.DB.ExecContext(t.Context(),
			`UPDATE reviews SET closed_updated_at = ?, updated_at = ? WHERE job_id = ?`,
			storage.PreciseTimestampAt(future), storage.PreciseTimestampAt(future), job.ID)
		require.NoError(t, err)
		_, err = mac1.Worker.SyncNow()
		require.NoError(t, err)

		// Copy DB to mac2 (same machine_id, same future close timestamp).
		mac2DB := copySQLiteDB(t, mac1.DB, filepath.Join(env.TmpDir, "mac-2-tie.db"))
		mac2Worker := startSyncWorkerNoSync(t, mac2DB, env.pgURL, "mac-2", "1h")
		job2 := requireLocalJobByUUID(t, mac2DB, job.UUID)

		// Both copies apply opposite edits; both advance future by +1us with the same machine_id.
		require.NoError(t, mac1.DB.MarkReviewClosedByJobID(job.ID, false))
		require.NoError(t, mac2DB.MarkReviewClosedByJobID(job2.ID, true))

		_, err = mac1.Worker.SyncNow()
		require.NoError(t, err)
		_, err = mac2Worker.SyncNow()
		require.NoError(t, err)
		_, err = mac1.Worker.SyncNow()
		require.NoError(t, err)
		_, err = mac2Worker.SyncNow()
		require.NoError(t, err)

		var pgClosed bool
		require.NoError(t, env.Pool.pool.QueryRow(t.Context(),
			`SELECT closed FROM reviews WHERE job_uuid = $1`, job.UUID,
		).Scan(&pgClosed))
		rev1, err := mac1.DB.GetReviewByJobID(job.ID)
		require.NoError(t, err)
		rev2, err := mac2DB.GetReviewByJobID(job2.ID)
		require.NoError(t, err)
		assert.Equal(pgClosed, rev1.Closed, "mac1 must match PostgreSQL")
		assert.Equal(pgClosed, rev2.Closed, "mac2 must converge to PostgreSQL")
	})

	t.Run("copied queued job completed on both machines converges to canonical review", func(t *testing.T) {
		assert := assert.New(t)
		env := newIntegrationEnv(t)
		const identity = "https://example.com/team/copied-queued-job.git"

		mac1 := env.setupNode("mac-1", identity, "1h")
		commit, err := mac1.DB.GetOrCreateCommit(mac1.Repo.ID, "sha-queued-copy", "Alice", "Queued", time.Now())
		require.NoError(t, err)
		job1, err := mac1.DB.EnqueueJob(storage.EnqueueOpts{
			RepoID:   mac1.Repo.ID,
			CommitID: commit.ID,
			GitRef:   "sha-queued-copy",
			Agent:    "test",
		})
		require.NoError(t, err)

		// Copy DB while job is still queued.
		mac2DB := copySQLiteDB(t, mac1.DB, filepath.Join(env.TmpDir, "mac-2-queued.db"))
		mac2Worker := startSyncWorkerNoSync(t, mac2DB, env.pgURL, "mac-2", "1h")
		job2 := requireLocalJobByUUID(t, mac2DB, job1.UUID)

		// Both machines independently claim and complete the copied queued job.
		_, err = mac1.DB.ClaimJob("w1")
		require.NoError(t, err)
		require.NoError(t, testutil.CompleteReviewFixture(mac1.DB, job1.ID, "test", "p", "Mac 1 review."))

		_, err = mac2DB.ClaimJob("w2")
		require.NoError(t, err)
		require.NoError(t, testutil.CompleteReviewFixture(mac2DB, job2.ID, "test", "p", "Mac 2 review."))

		_, err = mac1.Worker.SyncNow()
		require.NoError(t, err)
		_, err = mac2Worker.SyncNow()
		require.NoError(t, err)
		_, err = mac1.Worker.SyncNow()
		require.NoError(t, err)
		_, err = mac2Worker.SyncNow()
		require.NoError(t, err)

		var canonicalUUID uuid.UUID
		require.NoError(t, env.Pool.pool.QueryRow(t.Context(),
			`SELECT uuid FROM reviews WHERE job_uuid = $1 ORDER BY created_at DESC, id DESC LIMIT 1`, job1.UUID,
		).Scan(&canonicalUUID))
		rev1, err := mac1.DB.GetReviewByJobID(job1.ID)
		require.NoError(t, err)
		rev2, err := mac2DB.GetReviewByJobID(job2.ID)
		require.NoError(t, err)
		assert.Equal(canonicalUUID, *rev1.UUID, "mac1 must converge to PostgreSQL's canonical review")
		assert.Equal(canonicalUUID, *rev2.UUID, "mac2 must converge to PostgreSQL's canonical review")
	})
}

// TestIntegration_SyncClockSkewAndMetadataNoOpDoNotLoop covers clock skew
// resilience and no-op metadata pushes: a PostgreSQL clock ahead of local time
// must not trigger repeated MetadataOnly review uploads or false pull counts.
func TestIntegration_SyncClockSkewAndMetadataNoOpDoNotLoop(t *testing.T) { //nolint:paralleltest // shares the roborev schema in the PostgreSQL database at TEST_POSTGRES_URL
	assert := assert.New(t)
	env := newIntegrationEnv(t)
	const identity = "https://example.com/team/clock-skew.git"

	node := env.setupNode("skewed-laptop", identity, "1h")
	job, _ := createCompletedReview(t, node.DB, node.Repo.ID, "sha-skew-1", "Alice", "Skew", "p1", "Looks good.")
	_, err := node.Worker.SyncNow()
	require.NoError(t, err)

	// Simulate PostgreSQL clock being 1 hour ahead on an update to this machine's job.
	_, err = env.Pool.pool.Exec(t.Context(),
		`UPDATE review_jobs SET token_usage = $1, updated_at = clock_timestamp() + interval '1 hour' WHERE uuid = $2`,
		`{"has_cost":true,"cost_usd":0.5}`, job.UUID)
	require.NoError(t, err)

	// First sync pulls the token_usage update.
	_, err = node.Worker.SyncNow()
	require.NoError(t, err)

	// Two consecutive idle syncs must push 0 and pull 0 with no pending uploads left.
	for i := range 2 {
		stats, err := node.Worker.SyncNow()
		require.NoError(t, err)
		assert.Equal(0, stats.PushedJobs, "idle sync %d pushed jobs", i)
		assert.Equal(0, stats.PushedReviews, "idle sync %d pushed reviews", i)
		assert.Equal(0, stats.PulledJobs, "idle sync %d pulled jobs", i)
		assert.Equal(0, stats.PulledReviews, "idle sync %d pulled reviews", i)
	}

	// Trigger a no-op MetadataOnly review push (parent re-acknowledged with same attempt).
	_, err = node.DB.ExecContext(t.Context(), `UPDATE review_jobs SET synced_at = NULL WHERE id = ?`, job.ID)
	require.NoError(t, err)
	metaStats, err := node.Worker.SyncNow()
	require.NoError(t, err)
	assert.Equal(0, metaStats.PulledReviews, "no-op metadata push must not cause a false review pull")

	// A future local job updated_at must stop re-uploading after one sync.
	futureLocal := storage.PreciseTimestampAt(time.Now().UTC().Add(time.Hour))
	_, err = node.DB.ExecContext(t.Context(), `UPDATE review_jobs SET updated_at = ? WHERE id = ?`, futureLocal, job.ID)
	require.NoError(t, err)
	_, err = node.Worker.SyncNow()
	require.NoError(t, err)
	afterFuture, err := node.Worker.SyncNow()
	require.NoError(t, err)
	assert.Equal(0, afterFuture.PushedJobs, "future local job timestamp must not cause repeated uploads")
	assert.Equal(0, afterFuture.PushedReviews, "future local job timestamp must not cause repeated review uploads")
}

func configForTestPG(pgURL, machineName string) config.SyncConfig {
	return config.SyncConfig{
		Enabled:     true,
		PostgresURL: pgURL,
		MachineName: machineName,
		Interval:    "1h",
	}
}
