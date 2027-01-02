//go:build postgres

package pgsync

import (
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

type assignmentPushFixture struct {
	env       *integrationEnv
	db        *storage.DB
	worker    *SyncWorker
	machineID uuid.UUID
}

func newAssignmentPushFixture(t *testing.T, assignments int) assignmentPushFixture {
	t.Helper()
	env := newIntegrationEnv(t)
	db := env.openDB("assignments.db")
	seedLocalAssignments(t, db, assignments)
	machineID, err := db.GetMachineID()
	require.NoError(t, err)
	return assignmentPushFixture{env, db, NewSyncWorker(db, config.SyncConfig{}), machineID}
}

func (f assignmentPushFixture) push(t *testing.T) error {
	t.Helper()
	_, err := f.worker.pushChangesWithStats(t.Context(), f.env.Pool, &pushCursor{})
	return err
}

func (f assignmentPushFixture) unsynced(t *testing.T) []storage.SyncableExperimentAssignment {
	t.Helper()
	pending, err := f.db.GetExperimentAssignmentsToSync(t.Context(), f.machineID, 1000)
	require.NoError(t, err)
	return pending
}

func TestIntegration_ExperimentAssignmentPushResendsAfterLostMarks(t *testing.T) { //nolint:paralleltest // shares the PostgreSQL schema
	f := newAssignmentPushFixture(t, syncBatchSize+2)
	original := f.unsynced(t)[0]
	require.NoError(t, f.push(t))
	f.env.assertPgCount("experiment_assignments", syncBatchSize+2)
	require.Empty(t, f.unsynced(t))
	var transactions int
	require.NoError(t, f.env.Pool.pool.QueryRow(t.Context(),
		`SELECT count(DISTINCT xmin::text) FROM experiment_assignments`).Scan(&transactions))
	assert.Equal(t, 2, transactions, "one transaction for each page")

	// PostgreSQL committed, but the daemon stopped before recording it.
	_, err := f.db.ExecContext(t.Context(), `UPDATE experiment_assignments SET synced_at = NULL`)
	require.NoError(t, err)
	require.NoError(t, f.push(t))
	f.env.assertPgCount("experiment_assignments", syncBatchSize+2)
	assert.Empty(t, f.unsynced(t))

	var stored storage.SyncableExperimentAssignment
	require.NoError(t, f.env.Pool.pool.QueryRow(t.Context(), `
		SELECT review_unit_kind, review_unit_uuid::uuid, experiment_id, arm, subject_hash,
		       effective_config_hash, effective_config_json, assigned_at, source_machine_id
		FROM experiment_assignments WHERE review_unit_uuid = $1::uuid::text`, original.ReviewUnitUUID).Scan(
		&stored.ReviewUnitKind, &stored.ReviewUnitUUID, &stored.ExperimentID, &stored.Arm, &stored.SubjectHash,
		&stored.EffectiveConfigHash, &stored.EffectiveConfigJSON, &stored.AssignedAt, &stored.SourceMachineID))
	stored.AssignedAt = stored.AssignedAt.UTC()
	original.AssignedAt = original.AssignedAt.UTC()
	assert.Equal(t, original, stored)
}

func TestIntegration_ExperimentAssignmentPushSkipsRefusedRow(t *testing.T) { //nolint:paralleltest // shares the PostgreSQL schema
	total := syncBatchSize + 3
	f := newAssignmentPushFixture(t, total)
	refused := f.unsynced(t)[2]
	conflicting := refused
	conflicting.SubjectHash = "another-subject"
	_, err := f.env.Pool.pool.Exec(t.Context(), `INSERT INTO experiment_definitions
		(experiment_id, definition_hash, definition_json, first_seen_at, source_machine_id)
		VALUES ($1, 'definition', '{}', now(), $2)`, refused.ExperimentID, f.machineID)
	require.NoError(t, err)
	_, err = f.env.Pool.UpsertExperimentAssignments(t.Context(), []storage.SyncableExperimentAssignment{conflicting})
	require.NoError(t, err)

	// One refused assignment must not stop later assignments across pages or
	// unrelated jobs, reviews, and comments.
	repo, err := f.db.GetOrCreateRepo(t.TempDir(), "https://example.com/org/exp-assignment-skip.git")
	require.NoError(t, err)
	job, err := f.db.EnqueueJob(storage.EnqueueOpts{RepoID: repo.ID, GitRef: "deadbeef1", Agent: "test"})
	require.NoError(t, err)
	_, err = f.db.ExecContext(t.Context(), `UPDATE review_jobs SET status = 'running', started_at = datetime('now') WHERE id = ?`, job.ID)
	require.NoError(t, err)
	require.NoError(t, testutil.CompleteReviewFixture(f.db, job.ID, "test", "prompt", "ok"))
	_, err = f.db.AddCommentToJob(job.ID, "user", "still uploads")
	require.NoError(t, err)

	f.worker.pgPool = f.env.Pool
	require.NoError(t, f.worker.doSync(t.Context()))

	pending := f.unsynced(t)
	require.Len(t, pending, 1, "only the refused assignment stays unsynced")
	assert.Equal(t, refused, pending[0])
	f.env.assertPgCount("experiment_assignments", total) // total-1 local + 1 conflicting server row
	f.env.assertPgCount("review_jobs", 1)
	f.env.assertPgCount("reviews", 1)
	f.env.assertPgCount("responses", 1)

	_, err = f.env.Pool.pool.Exec(t.Context(), `DELETE FROM experiment_assignments WHERE subject_hash = 'another-subject'`)
	require.NoError(t, err)
	require.NoError(t, f.push(t))
	assert.Empty(t, f.unsynced(t))
	f.env.assertPgCount("experiment_assignments", total)
}

func TestIntegration_ConflictingExperimentDefinitionDoesNotBlockUploadsAndPulls(t *testing.T) { //nolint:paralleltest // shares the PostgreSQL schema
	env := newIntegrationEnv(t)
	ctx := t.Context()

	// Machine A (representing a peer or older daemon already on PG v30) pushes
	// a definition, an assignment under it, a valid non-conflicting experiment,
	// and a normal review.
	dbA := env.openDB("machine-a.db")
	repoA, err := dbA.GetOrCreateRepo(t.TempDir(), "https://example.com/org/exp-conflict-shared.git")
	require.NoError(t, err)

	completeJob := func(db *storage.DB, opts storage.EnqueueOpts, prompt, output string) *storage.ReviewJob {
		t.Helper()
		job, err := db.EnqueueJob(opts)
		require.NoError(t, err)
		_, err = db.ExecContext(ctx, `UPDATE review_jobs SET status = 'running', started_at = datetime('now') WHERE id = ?`, job.ID)
		require.NoError(t, err)
		require.NoError(t, testutil.CompleteReviewFixture(db, job.ID, "test", prompt, output))
		job, err = db.GetJobByID(job.ID)
		require.NoError(t, err)
		return job
	}

	jobAConflict := completeJob(dbA, storage.EnqueueOpts{
		RepoID: repoA.ID, GitRef: "aaa111", Agent: "test",
		Experiment: &storage.ExperimentAssignmentInput{
			ExperimentID: "exp-shared", DefinitionHash: "hash-a",
			DefinitionJSON: `{"ratio":0.5}`, Arm: "experiment",
			SubjectHash: "sub-a1", EffectiveConfigHash: "cfg-a1",
			EffectiveConfigJSON: `{"agent":"test"}`,
		},
	}, "prompt-a1", "output-a1")

	jobAOk := completeJob(dbA, storage.EnqueueOpts{
		RepoID: repoA.ID, GitRef: "aaa222", Agent: "test",
		Experiment: &storage.ExperimentAssignmentInput{
			ExperimentID: "exp-from-a", DefinitionHash: "hash-from-a",
			DefinitionJSON: `{"ratio":0.25}`, Arm: "default",
			SubjectHash: "sub-a2", EffectiveConfigHash: "cfg-a2",
			EffectiveConfigJSON: `{"agent":"test"}`,
		},
	}, "prompt-a2", "output-a2")

	workerA := NewSyncWorker(dbA, config.SyncConfig{})
	workerA.pgPool = env.Pool
	require.NoError(t, workerA.doSync(ctx))

	// Machine B has a conflicting local definition for "exp-shared" plus a valid
	// local experiment ("exp-from-b") and a normal job/review/comment.
	dbB := env.openDB("machine-b.db")
	machineB, err := dbB.GetMachineID()
	require.NoError(t, err)
	repoB, err := dbB.GetOrCreateRepo(t.TempDir(), "https://example.com/org/exp-conflict-shared.git")
	require.NoError(t, err)

	completeJob(dbB, storage.EnqueueOpts{
		RepoID: repoB.ID, GitRef: "bbb111", Agent: "test",
		Experiment: &storage.ExperimentAssignmentInput{
			ExperimentID: "exp-shared", DefinitionHash: "hash-b",
			DefinitionJSON: `{"ratio":0.9}`, Arm: "experiment",
			SubjectHash: "sub-b1", EffectiveConfigHash: "cfg-b1",
			EffectiveConfigJSON: `{"agent":"test"}`,
		},
	}, "prompt-b1", "output-b1")

	jobBOk := completeJob(dbB, storage.EnqueueOpts{
		RepoID: repoB.ID, GitRef: "bbb222", Agent: "test",
		Experiment: &storage.ExperimentAssignmentInput{
			ExperimentID: "exp-from-b", DefinitionHash: "hash-from-b",
			DefinitionJSON: `{"ratio":0.1}`, Arm: "experiment",
			SubjectHash: "sub-b2", EffectiveConfigHash: "cfg-b2",
			EffectiveConfigJSON: `{"agent":"test"}`,
		},
	}, "prompt-b2", "output-b2")
	_, err = dbB.AddCommentToJob(jobBOk.ID, "user", "b-comment")
	require.NoError(t, err)

	workerB := NewSyncWorker(dbB, config.SyncConfig{})
	workerB.pgPool = env.Pool
	require.NoError(t, workerB.doSync(ctx))

	// PostgreSQL keeps Machine A's definition for exp-shared and does not store
	// Machine B's mismatched assignment for exp-shared, while accepting Machine B's
	// valid experiment, jobs, reviews, and comment.
	var pgHash string
	require.NoError(t, env.Pool.pool.QueryRow(ctx,
		`SELECT definition_hash FROM experiment_definitions WHERE experiment_id = 'exp-shared'`).Scan(&pgHash))
	assert.Equal(t, "hash-a", pgHash)

	var bConflictCount int
	require.NoError(t, env.Pool.pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM experiment_assignments WHERE experiment_id = 'exp-shared' AND source_machine_id = $1`,
		machineB).Scan(&bConflictCount))
	assert.Equal(t, 0, bConflictCount, "assignment for refused definition must not upload under peer definition")

	var defCount int
	require.NoError(t, env.Pool.pool.QueryRow(ctx, `SELECT COUNT(*) FROM experiment_definitions`).Scan(&defCount))
	assert.Equal(t, 3, defCount)                   // exp-shared (A), exp-from-a, exp-from-b
	env.assertPgCount("experiment_assignments", 3) // A's exp-shared, A's exp-from-a, B's exp-from-b
	env.assertPgCount("review_jobs", 4)
	env.assertPgCount("reviews", 4)
	env.assertPgCount("responses", 1)

	// Machine B pulled Machine A's non-conflicting experiment and reviews while
	// skipping Machine A's conflicting exp-shared definition and assignment.
	pulledAOkAssignments, err := dbB.GetExperimentAssignments(storage.ReviewUnitJob, *jobAOk.UUID)
	require.NoError(t, err)
	require.Len(t, pulledAOkAssignments, 1)
	assert.Equal(t, "exp-from-a", pulledAOkAssignments[0].ID)

	pulledAConflictAssignments, err := dbB.GetExperimentAssignments(storage.ReviewUnitJob, *jobAConflict.UUID)
	require.NoError(t, err)
	assert.Empty(t, pulledAConflictAssignments, "peer assignment for conflicting definition must not attach to local definition")

	// Machine A (even on an older daemon without conflict skipping) pulls Machine B's
	// valid exp-from-b experiment, jobs, reviews, and comments cleanly because Machine B
	// never uploaded any conflicting definition or assignment.
	_, err = workerA.pullChangesWithStats(ctx, env.Pool)
	require.NoError(t, err)
	pulledBOkAssignments, err := dbA.GetExperimentAssignments(storage.ReviewUnitJob, *jobBOk.UUID)
	require.NoError(t, err)
	require.Len(t, pulledBOkAssignments, 1)
	assert.Equal(t, "exp-from-b", pulledBOkAssignments[0].ID)
}

func TestIntegration_ExperimentAssignmentsRejectTwoExperimentsPerUnit(t *testing.T) { //nolint:paralleltest // shares the PostgreSQL schema
	f := newAssignmentPushFixture(t, 1)
	first := f.unsynced(t)[0]
	require.NoError(t, f.push(t))
	_, err := f.env.Pool.pool.Exec(t.Context(), `INSERT INTO experiment_definitions
		SELECT 'other-v1', definition_hash, definition_json, first_seen_at, source_machine_id FROM experiment_definitions`)
	require.NoError(t, err)

	t.Run("one batch", func(t *testing.T) {
		a := first
		a.ReviewUnitUUID = storagetest.TestUUID("two-experiments")
		b := a
		b.ExperimentID = "other-v1"
		stored, err := f.env.Pool.UpsertExperimentAssignments(t.Context(), []storage.SyncableExperimentAssignment{a, b})
		require.ErrorIs(t, err, errSyncRowRejected)
		assert.Equal(t, 1, stored)
	})
	t.Run("concurrent pushes", func(t *testing.T) {
		ctx := t.Context()
		a := first
		a.ReviewUnitUUID = storagetest.TestUUID("concurrent-experiments")
		b := a
		b.ExperimentID = "other-v1"
		tx, err := f.env.Pool.pool.Begin(ctx)
		require.NoError(t, err)
		defer func() { _ = tx.Rollback(ctx) }()
		_, err = tx.Exec(ctx, pgLockReviewUnitsSQL, []string{a.ReviewUnitKind}, []uuid.UUID{a.ReviewUnitUUID})
		require.NoError(t, err)
		_, err = tx.Exec(ctx, pgInsertExperimentAssignmentsSQL, []string{a.ReviewUnitKind}, []uuid.UUID{a.ReviewUnitUUID},
			[]string{a.ExperimentID}, []string{a.Arm}, []string{a.SubjectHash}, []string{a.EffectiveConfigHash},
			[]string{a.EffectiveConfigJSON}, []time.Time{a.AssignedAt}, []uuid.UUID{a.SourceMachineID})
		require.NoError(t, err)

		result := make(chan error, 1)
		go func() {
			_, err := f.env.Pool.UpsertExperimentAssignments(ctx, []storage.SyncableExperimentAssignment{b})
			result <- err
		}()
		// PostgreSQL's lock wait runs outside synctest.
		require.Eventually(t, func() bool {
			var waiting bool
			err := f.env.Pool.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_locks WHERE locktype = 'advisory' AND NOT granted)`).Scan(&waiting)
			return err == nil && waiting
		}, 10*time.Second, 10*time.Millisecond)
		require.NoError(t, tx.Commit(ctx))
		require.ErrorIs(t, <-result, errSyncRowRejected)
	})
}
