package pgsync

import (
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
)

func setStatus(t *testing.T, db *storage.DB, jobID int64, status storage.JobStatus) {
	t.Helper()
	_, err := db.ExecContext(t.Context(), `UPDATE review_jobs SET status = ? WHERE id = ?`, string(status), jobID)
	require.NoError(t, err)
}
