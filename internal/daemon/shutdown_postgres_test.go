//go:build postgres

package daemon

import (
	"bytes"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

func TestIntegration_StopPushesAfterHungHook(t *testing.T) { //nolint:paralleltest // shares the PostgreSQL schema
	if runtime.GOOS == "windows" {
		t.Skip("requires sh")
	}
	postgresURL := os.Getenv("TEST_POSTGRES_URL")
	if postgresURL == "" {
		postgresURL = "postgres://roborev_test:roborev_test_password@localhost:5433/roborev_test"
	}
	pool, err := storage.NewPgPool(t.Context(), postgresURL, storage.DefaultPgPoolConfig())
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	_, err = pool.Pool().Exec(t.Context(), "DROP SCHEMA IF EXISTS roborev CASCADE")
	require.NoError(t, err)
	require.NoError(t, pool.EnsureSchema(t.Context()))
	server, db, tmpDir := newTestServer(t)
	worker := storage.NewSyncWorker(db, config.SyncConfig{Enabled: true, PostgresURL: postgresURL, MachineName: "shutdown-test", Interval: "1h"})
	server.SetSyncWorker(worker)
	require.NoError(t, worker.SetSkipInitialSync(true))
	require.NoError(t, worker.Start())
	t.Cleanup(worker.Stop)
	require.Eventually(t, func() bool { healthy, _ := worker.HealthCheck(); return healthy }, 5*time.Second, 10*time.Millisecond)
	repo, err := db.GetOrCreateRepo(tmpDir, "https://example.com/shutdown.git")
	require.NoError(t, err)
	job, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: repo.ID, GitRef: "main", Agent: "test"})
	require.NoError(t, err)
	_, err = db.ClaimJob("worker")
	require.NoError(t, err)
	require.NoError(t, testutil.CompleteReviewFixture(db, job.ID, "test", "", "No issues found."))
	marker := filepath.Join(t.TempDir(), "started")
	command := fmt.Sprintf("echo started > %s; sleep 5 & wait", ShellEscape(marker))
	var logs bytes.Buffer
	server.hookRunner.logger = log.New(&logs, "", 0)
	server.hookRunner.shutdownGrace = 200 * time.Millisecond
	server.hookRunner.cfgGetter = NewStaticConfig(&config.Config{Hooks: []config.HookConfig{{Event: "review.completed", Command: command}}})
	server.broadcaster.Broadcast(Event{Type: "review.completed"})
	require.Eventually(t, func() bool { _, err := os.Stat(marker); return err == nil }, 3*time.Second, 10*time.Millisecond)
	done := make(chan error, 1)
	go func() { done <- server.Stop() }()
	var stopErr error
	require.Eventually(t, func() bool {
		select {
		case stopErr = <-done:
			return true
		default:
			return false
		}
	}, 5*time.Second, 10*time.Millisecond)
	require.NoError(t, stopErr)
	assert.Contains(t, logs.String(), fmt.Sprintf("Hook stopped at shutdown (cmd=%q", command))
	var count int
	require.NoError(t, pool.Pool().QueryRow(t.Context(), "SELECT count(*) FROM roborev.review_jobs WHERE uuid = $1", job.UUID).Scan(&count))
	assert.Equal(t, 1, count)
}
