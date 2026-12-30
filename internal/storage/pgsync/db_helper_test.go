package pgsync

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
)

// markReviewSynced acknowledges a review as pushed without the snapshot
// checks MarkReviewsSynced applies.
func markReviewSynced(t *testing.T, db *storage.DB, reviewID int64) {
	t.Helper()
	_, err := db.ExecContext(t.Context(), `UPDATE reviews SET synced_at = ? WHERE id = ?`, storage.PreciseTimestampAt(time.Now()), reviewID)
	require.NoError(t, err)
}
