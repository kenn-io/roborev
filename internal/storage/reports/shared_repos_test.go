package reports

import (
	"path/filepath"
	"testing"

	"go.kenn.io/roborev/internal/storage"
)

// setupDBAndRepo is a helper that opens a test database and creates a repository.
func setupDBAndRepo(t *testing.T, name string) (*storage.DB, *storage.Repo) {
	t.Helper()
	db := openTestDB(t)
	repo := createRepo(t, db, filepath.Join(t.TempDir(), name))
	return db, repo
}
