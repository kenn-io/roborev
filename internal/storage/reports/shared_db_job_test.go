package reports

import (
	"testing"

	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/storagetest"
	"go.kenn.io/roborev/internal/testutil"
)

type jobEnv struct {
	db     *storage.DB
	repo   *storage.Repo
	commit *storage.Commit
	job    *storage.ReviewJob
}

func setupJobEnv(
	t *testing.T, repoPath, gitRef string,
) jobEnv {
	t.Helper()
	db := testutil.OpenTestDB(t)

	repo, commit, job := storagetest.CreateJobChain(t, db, repoPath, gitRef)
	return jobEnv{
		db:     db,
		repo:   repo,
		commit: commit,
		job:    job,
	}
}
