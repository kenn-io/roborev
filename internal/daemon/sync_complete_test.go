package daemon

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"go.kenn.io/roborev/internal/storage"
)

func TestSyncCompletePayloadMessage(t *testing.T) {
	assert.Equal(t, "Sync completed", syncCompletePayload(&storage.SyncStats{}, true)["message"])
	assert.Equal(t, "Sync incomplete: more work is waiting. Run `roborev sync now` again or wait for the next background sync", syncCompletePayload(&storage.SyncStats{UploadsRemaining: true}, false)["message"])
}
