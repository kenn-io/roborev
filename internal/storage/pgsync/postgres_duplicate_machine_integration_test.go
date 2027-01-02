//go:build postgres

package pgsync

import (
	"path/filepath"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/storage"
)

func TestIntegration_DuplicateMachineIDWarning(t *testing.T) { //nolint:paralleltest // shares the PostgreSQL schema
	ctx := t.Context()
	pg := openTestPgPool(t)
	defer pg.Close()

	pgURL := getTestPostgresURL(t)
	sharedMachineID := uuid.New()

	openDBWithMachineID := func(name string, machineID uuid.UUID) *storage.DB {
		t.Helper()
		db, err := storage.Open(filepath.Join(t.TempDir(), name+".db"))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, db.Close()) })
		require.NoError(t, db.SetSyncState(storage.SyncStateMachineID, machineID.String())) //nolint:forbidigo // sync_state TEXT value boundary
		return db
	}

	startWorker := func(db *storage.DB, machineName string) *SyncWorker {
		t.Helper()
		cfg := config.SyncConfig{
			Enabled:     true,
			PostgresURL: pgURL,
			MachineName: machineName,
		}
		w := NewSyncWorker(db, cfg)
		require.NoError(t, w.SetSkipInitialSync(true))
		require.NoError(t, w.Start())
		t.Cleanup(func() { w.Stop() })
		_, err := w.connect(ctx, 10*time.Second)
		require.NoError(t, err)
		return w
	}

	// 1. Single active daemon syncs without warning.
	dbA := openDBWithMachineID("machine-a", sharedMachineID)
	workerA1 := startWorker(dbA, "host-a")
	_, err := workerA1.SyncNowWithProgress(ctx, nil)
	require.NoError(t, err)
	assert.Empty(t, workerA1.DuplicateMachineWarning())

	// 2. Normal daemon restart with the same machine_id stays quiet.
	workerA1.Stop()
	workerA2 := startWorker(dbA, "host-a")
	_, err = workerA2.SyncNowWithProgress(ctx, nil)
	require.NoError(t, err)
	assert.Empty(t, workerA2.DuplicateMachineWarning())

	// 3. A second concurrent daemon sharing the same machine_id triggers the
	// warning on both daemons once they sync concurrently.
	dbB := openDBWithMachineID("machine-b-copy", sharedMachineID)
	workerB := startWorker(dbB, "host-b")
	assert.Empty(t, workerB.DuplicateMachineWarning(), "connect alone stays quiet until concurrent activity is observed")

	_, err = workerA2.SyncNowWithProgress(ctx, nil)
	require.NoError(t, err)
	assert.NotEmpty(t, workerA2.DuplicateMachineWarning(), "first active daemon should warn once second daemon claimed its machine_id")

	_, err = workerB.SyncNowWithProgress(ctx, nil)
	require.NoError(t, err)
	assert.NotEmpty(t, workerB.DuplicateMachineWarning(), "second active daemon should also warn")

	// 4. Older v29 daemon (which only calls RegisterMachine and ignores
	// machine_instances) can share the same v29 PostgreSQL server freely.
	oldMachineID := uuid.New()
	require.NoError(t, pg.RegisterMachine(ctx, oldMachineID, "old-v29-host"))
	var schemaVer int
	require.NoError(t, pg.Pool().QueryRow(ctx, `SELECT MAX(version) FROM schema_version`).Scan(&schemaVer))
	assert.Equal(t, 29, schemaVer, "machine_instances must not bump pgSchemaVersion past v29")

	// 5. After the duplicate daemon stops and 24 hours pass, the warning clears.
	workerB.Stop()
	_, err = pg.Pool().Exec(ctx, `
		UPDATE machine_instances
		SET last_seen_at = NOW() - INTERVAL '25 hours',
		    duplicate_detected_at = NOW() - INTERVAL '25 hours'
		WHERE machine_id = $1
	`, sharedMachineID)
	require.NoError(t, err)

	_, err = workerA2.SyncNowWithProgress(ctx, nil)
	require.NoError(t, err)
	assert.Empty(t, workerA2.DuplicateMachineWarning(), "warning should clear once 24h have passed with a single active daemon")

	// 6. Missing machine_instances table (for example a role without CREATE
	// privilege) degrades to no warning without failing sync.
	_, err = pg.Pool().Exec(ctx, `DROP TABLE machine_instances`)
	require.NoError(t, err)
	dup, err := pg.RegisterMachineInstance(ctx, sharedMachineID, "host-a", uuid.New())
	require.NoError(t, err)
	assert.False(t, dup)
	dup, err = pg.TouchMachineInstance(ctx, sharedMachineID, "host-a", uuid.New())
	require.NoError(t, err)
	assert.False(t, dup)
}
