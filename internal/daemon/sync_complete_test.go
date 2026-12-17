package daemon

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
)

func TestSyncCompletePayloadMessage(t *testing.T) {
	assert.Equal(t, "Sync completed", syncCompletePayload(&storage.SyncStats{}, true)["message"])
	assert.Equal(t, "Sync incomplete: more work is waiting. Run `roborev sync now` again or wait for the next background sync", syncCompletePayload(&storage.SyncStats{UploadsRemaining: true}, false)["message"])
}

func TestNamedSyncFailureReportsIncomplete(t *testing.T) {
	_, err := syncNowPayloadWorkers(t.Context(), []string{"offline", "partial", "complete"}, func(name string, _ func(storage.SyncProgress) bool) (*storage.SyncStats, error) {
		switch name {
		case "offline":
			return nil, errors.New("unavailable")
		case "partial":
			return &storage.SyncStats{UploadsRemaining: true}, nil
		default:
			return &storage.SyncStats{}, nil
		}
	}, nil)
	require.ErrorContains(t, err, "offline: unavailable")
	require.ErrorContains(t, err, "synced: complete")
	require.ErrorContains(t, err, "incomplete: partial (run sync now again or wait for background sync)")
}
