package reports

import (
	"testing"

	"github.com/stretchr/testify/require"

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

func seedRunningClassify(t *testing.T, db *storage.DB, path, sha, workerID string) int64 {
	t.Helper()
	repo := createRepo(t, db, path)
	commit := createCommit(t, db, repo.ID, sha)
	var jobID int64
	require.NoError(t, db.QueryRowContext(t.Context(), `
		INSERT INTO review_jobs
		  (repo_id, commit_id, git_ref, agent, status, job_type, review_type, source, worker_id, started_at, enqueued_at, updated_at)
		VALUES (?, ?, ?, 'auto-design', 'running', 'classify', 'design', 'auto_design', ?, datetime('now'), datetime('now'), datetime('now'))
		RETURNING id
	`, repo.ID, commit.ID, sha, workerID).Scan(&jobID))
	return jobID
}
