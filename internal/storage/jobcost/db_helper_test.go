package jobcost

import (
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
)

func setJobBranch(t *testing.T, db *storage.DB, jobID int64, branch string) {
	t.Helper()
	_, err := db.ExecContext(t.Context(), `UPDATE review_jobs SET branch = ? WHERE id = ?`, branch, jobID)
	require.NoError(t, err, "failed to set job branch: %v")
}
