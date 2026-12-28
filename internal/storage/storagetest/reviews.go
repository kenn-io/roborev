package storagetest

import (
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
)

func SetJobSession(t *testing.T, db *storage.DB, jobID int64, sessionID string) {
	t.Helper()
	_, err := db.ExecContext(t.Context(), `UPDATE review_jobs SET session_id = ? WHERE id = ?`, sessionID, jobID)
	require.NoError(t, err)
}
