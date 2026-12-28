package storagetest

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

// CompleteTestJob is a helper that claims and completes a job.
func CompleteTestJob(t *testing.T, db *storage.DB, jobID int64, output string) {
	t.Helper()
	ClaimJob(t, db, "worker-1")
	require.NoError(t, testutil.CompleteReviewFixture(db, jobID, "codex", "prompt", output), "CompleteJob failed")
}

// SetupDBAndRepo is a helper that opens a test database and creates a repository.
func SetupDBAndRepo(t *testing.T, name string) (*storage.DB, *storage.Repo) {
	t.Helper()
	db := testutil.OpenTestDB(t)
	repo := CreateRepo(t, db, filepath.Join(t.TempDir(), name))
	return db, repo
}
