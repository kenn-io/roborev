//go:build postgres

package daemon

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/pgsync"
)

func TestIntegration_SyncStatusWarnsOnDuplicateMachineID(t *testing.T) { //nolint:paralleltest // shares the PostgreSQL schema
	postgresURL := os.Getenv("TEST_POSTGRES_URL")
	if postgresURL == "" {
		postgresURL = "postgres://roborev_test:roborev_test_password@localhost:5433/roborev_test"
	}
	pool, err := pgsync.NewPgPool(t.Context(), postgresURL, pgsync.DefaultPgPoolConfig())
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	_, err = pool.Pool().Exec(t.Context(), "DROP SCHEMA IF EXISTS roborev CASCADE")
	require.NoError(t, err)
	require.NoError(t, pool.EnsureSchema(t.Context()))

	server, db1, dir := newTestServer(t)
	cfg := config.DefaultConfig()
	cfg.Sync.Enabled = true
	cfg.Sync.PostgresURL = postgresURL
	cfg.Sync.MachineName = "machine-one"
	cfg.Sync.Interval = "1h"
	server.configWatcher.CfgMu.Lock()
	server.configWatcher.Cfg = cfg
	server.configWatcher.CfgMu.Unlock()

	worker1 := pgsync.NewSyncWorker(db1, cfg.Sync)
	server.SetSyncWorker(worker1)
	require.NoError(t, worker1.SetSkipInitialSync(true))
	require.NoError(t, worker1.Start())
	t.Cleanup(worker1.Stop)
	_, err = worker1.SyncNow()
	require.NoError(t, err)

	// Copy db1 to simulate copying ~/.roborev to a second active machine with the same machine_id.
	_, err = db1.ExecContext(t.Context(), `PRAGMA wal_checkpoint(TRUNCATE)`)
	require.NoError(t, err)
	var db1Path string
	require.NoError(t, db1.QueryRowContext(t.Context(), `SELECT file FROM pragma_database_list WHERE name = 'main'`).Scan(&db1Path))
	raw, err := os.ReadFile(db1Path)
	require.NoError(t, err)
	db2Path := filepath.Join(dir, "copied.db")
	require.NoError(t, os.WriteFile(db2Path, raw, 0o600))
	db2, err := storage.Open(db2Path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db2.Close()) })

	cfg2 := cfg.Sync
	cfg2.MachineName = "machine-two"
	worker2 := pgsync.NewSyncWorker(db2, cfg2)
	require.NoError(t, worker2.SetSkipInitialSync(true))
	require.NoError(t, worker2.Start())
	t.Cleanup(worker2.Stop)
	_, err = worker2.SyncNow()
	require.NoError(t, err)

	// Sync worker1 again so it observes the takeover from worker2.
	_, err = worker1.SyncNow()
	require.NoError(t, err)

	response := serveHuma(t, server, http.MethodGet, "/api/sync/status", nil)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	var result daemonapi.SyncStatusOutput
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result.Body))
	assert.Contains(t, result.Body.Warnings, worker1.DuplicateMachineWarning())
	assert.NotEmpty(t, worker1.DuplicateMachineWarning())
}
