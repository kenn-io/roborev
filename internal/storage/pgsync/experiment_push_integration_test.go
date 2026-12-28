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

func TestIntegration_ExperimentAssignmentPushStopsAtRefusedRow(t *testing.T) { //nolint:paralleltest // shares the PostgreSQL schema
	f := newAssignmentPushFixture(t, 5)
	refused := f.unsynced(t)[2]
	conflicting := refused
	conflicting.SubjectHash = "another-subject"
	_, err := f.env.Pool.pool.Exec(t.Context(), `INSERT INTO experiment_definitions
		(experiment_id, definition_hash, definition_json, first_seen_at, source_machine_id)
		VALUES ($1, 'definition', '{}', now(), $2)`, refused.ExperimentID, f.machineID)
	require.NoError(t, err)
	_, err = f.env.Pool.UpsertExperimentAssignments(t.Context(), []storage.SyncableExperimentAssignment{conflicting})
	require.NoError(t, err)

	err = f.push(t)
	require.ErrorIs(t, err, errSyncRowRejected)
	require.ErrorContains(t, err, refused.ReviewUnitUUID.String())
	pending := f.unsynced(t)
	require.Len(t, pending, 3, "rows older than the refused one are uploaded and marked")
	assert.Equal(t, refused, pending[0])
	f.env.assertPgCount("experiment_assignments", 3)

	_, err = f.env.Pool.pool.Exec(t.Context(), `DELETE FROM experiment_assignments WHERE subject_hash = 'another-subject'`)
	require.NoError(t, err)
	require.NoError(t, f.push(t))
	assert.Empty(t, f.unsynced(t))
	f.env.assertPgCount("experiment_assignments", 5)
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
