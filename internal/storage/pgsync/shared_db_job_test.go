package pgsync

import (
	"testing"

	"go.kenn.io/roborev/internal/storage"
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
	db := openTestDB(t)

	repo, commit, job := createJobChain(t, db, repoPath, gitRef)
	return jobEnv{
		db:     db,
		repo:   repo,
		commit: commit,
		job:    job,
	}
}
