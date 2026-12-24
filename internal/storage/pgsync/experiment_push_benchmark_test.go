//go:build postgres

package pgsync

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

// BenchmarkIntegration_ExperimentAssignmentPush times one push step. "first"
// uploads every assignment to an empty database, "resend" uploads them again
// after their local marks were lost, and "idle" has nothing to upload.
func BenchmarkIntegration_ExperimentAssignmentPush(b *testing.B) {
	for _, size := range []int{1000, 10000} {
		for _, mode := range []string{"first", "resend", "idle"} {
			b.Run(fmt.Sprintf("%s/assignments=%d", mode, size), func(b *testing.B) {
				env := newIntegrationEnv(b)
				db := testutil.OpenTestDB(b)
				seedLocalAssignments(b, db, size)
				worker := NewSyncWorker(db, config.SyncConfig{})
				push := func() {
					_, err := worker.pushChangesWithStats(b.Context(), env.Pool, &pushCursor{})
					require.NoError(b, err)
				}
				if mode == "idle" {
					_, err := db.ExecContext(b.Context(), `UPDATE experiment_assignments SET synced_at = assigned_at`)
					require.NoError(b, err)
				} else {
					push()
				}
				for b.Loop() {
					b.StopTimer()
					if mode == "first" {
						_, err := env.Pool.pool.Exec(b.Context(), `TRUNCATE experiment_assignments`)
						require.NoError(b, err)
					}
					if mode != "idle" {
						_, err := db.ExecContext(b.Context(), `UPDATE experiment_assignments SET synced_at = NULL`)
						require.NoError(b, err)
					}
					b.StartTimer()
					push()
				}
			})
		}
	}
}

// seedLocalAssignments stores unsynced assignments owned by this machine, each
// with a 2 KB effective configuration.
func seedLocalAssignments(tb testing.TB, db *storage.DB, count int) {
	tb.Helper()
	machineID, err := db.GetMachineID()
	require.NoError(tb, err)
	at := time.Date(2026, 8, 18, 12, 0, 0, 0, time.UTC).Format(time.RFC3339)
	_, err = db.ExecContext(tb.Context(), `INSERT INTO experiment_definitions
		(experiment_id, definition_hash, definition_json, first_seen_at, source_machine_id)
		VALUES ('push-v1', 'definition', '{}', ?, ?)`, at, machineID)
	require.NoError(tb, err)
	_, err = db.ExecContext(tb.Context(), `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < ?)
		INSERT INTO experiment_assignments
		(review_unit_kind, review_unit_uuid, experiment_id, arm, subject_hash,
		 effective_config_hash, effective_config_json, assigned_at, source_machine_id)
		SELECT 'job', printf('%08x-0000-4000-8000-%012x', (i * 2654435761) & 4294967295, i), 'push-v1',
			CASE i % 2 WHEN 0 THEN 'default' ELSE 'experiment' END, 'subject-' || i, 'config-' || i,
			json_object('plan', hex(zeroblob(1000)), 'unit', i),
			strftime('%Y-%m-%dT%H:%M:%SZ', ?, '+' || i || ' seconds'), ? FROM n`, count, at, machineID)
	require.NoError(tb, err)
}
