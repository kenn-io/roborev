package storagetest

import (
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
)

func SeedRunningClassify(t *testing.T, db *storage.DB, path, sha, workerID string) int64 {
	t.Helper()
	repo := CreateRepo(t, db, path)
	commit := CreateCommit(t, db, repo.ID, sha)
	var jobID int64
	require.NoError(t, db.QueryRowContext(t.Context(), `
		INSERT INTO review_jobs
		  (repo_id, commit_id, git_ref, agent, status, job_type, review_type, source, worker_id, started_at, enqueued_at, updated_at)
		VALUES (?, ?, ?, 'auto-design', 'running', 'classify', 'design', 'auto_design', ?, datetime('now'), datetime('now'), datetime('now'))
		RETURNING id
	`, repo.ID, commit.ID, sha, workerID).Scan(&jobID))
	return jobID
}
