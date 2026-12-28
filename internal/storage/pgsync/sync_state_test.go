package pgsync

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/testutil"
)

func TestSyncWorker_StartStopStart(t *testing.T) {
	t.Parallel()
	// This test verifies that SyncWorker can be started, stopped, and restarted
	// without issues (channel reinitialization on restart).
	db := testutil.OpenTestDB(t)

	// Note: Sync is disabled by default, so Start() will fail with "sync is not enabled"
	// which is expected. We're testing that the worker handles restarts correctly
	// when enabled.

	t.Run("Start fails when sync is disabled", func(t *testing.T) {
		r := require.New(t)

		worker := NewSyncWorker(db, config.SyncConfig{Enabled: false})
		err := worker.Start()
		r.Error(err, "Expected error when starting with sync disabled")
	})

	t.Run("Start-Stop-Start cycle works", func(t *testing.T) {
		r := require.New(t)

		worker := NewSyncWorker(db, config.SyncConfig{
			Enabled:  true,
			Interval: "1s",
		})

		// First start
		err := worker.Start()
		r.NoError(err, "First Start failed: %v", err)

		// Stop
		worker.Stop()

		// Second start - this tests that channels are reinitialized
		err = worker.Start()
		r.NoError(err, "Second Start failed (channel reinit issue?): %v", err)

		// Stop again
		worker.Stop()
	})

	t.Run("Double start fails", func(t *testing.T) {
		r := require.New(t)

		worker := NewSyncWorker(db, config.SyncConfig{
			Enabled:  true,
			Interval: "1s",
		})

		err := worker.Start()
		r.NoError(err, "First Start failed: %v", err)
		defer worker.Stop()

		err = worker.Start()
		r.Error(err, "Expected error on double start")
	})
}

// A worker that was never started refuses SyncNow but treats FinalPush as
// nothing to push.
func TestSyncWorker_NotRunning(t *testing.T) {
	t.Parallel()
	worker := NewSyncWorker(testutil.OpenTestDB(t), config.SyncConfig{Enabled: true})

	_, err := worker.SyncNow()
	require.Error(t, err, "Expected error from SyncNow when worker not running")
	assert.Contains(t, err.Error(), "not running")

	require.NoError(t, worker.FinalPush(), "FinalPush should return nil when not connected")
}
