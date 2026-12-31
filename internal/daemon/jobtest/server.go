package jobtest

import (
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
)

// newTestServer creates a Server with a test DB and default config.
// Returns the server, DB (for seeding/assertions), and temp directory.
// SetJobStatus is a test helper to update a job's status.
func SetJobStatus(t *testing.T, db *storage.DB, jobID int64, status storage.JobStatus) {
	t.Helper()
	var query string
	switch status {
	case storage.JobStatusRunning:
		query = `UPDATE review_jobs SET status = 'running', started_at = datetime('now') WHERE id = ?`
	case storage.JobStatusDone:
		query = `UPDATE review_jobs SET status = 'done', started_at = datetime('now'), finished_at = datetime('now') WHERE id = ?`
	case storage.JobStatusFailed:
		query = `UPDATE review_jobs SET status = 'failed', started_at = datetime('now'), finished_at = datetime('now'), error = 'test error' WHERE id = ?`
	case storage.JobStatusCanceled:
		query = `UPDATE review_jobs SET status = 'canceled', started_at = datetime('now'), finished_at = datetime('now') WHERE id = ?`
	default:
		require.Condition(t, func() bool {
			return false
		}, "unsupported status in helper: %v", status)
	}
	res, err := db.ExecContext(t.Context(), query, jobID)
	require.NoError(t, err, "failed to set job status")
	rows, err := res.RowsAffected()
	require.NoError(t, err, "failed to get rows affected")
	require.EqualValues(t, 1, rows, "rows affected when setting job status")
}
