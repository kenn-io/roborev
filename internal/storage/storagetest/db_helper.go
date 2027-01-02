package storagetest

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
)

func BeginSeedTx(t *testing.T, db *storage.DB) *sql.Tx {
	t.Helper()
	tx, err := db.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback() })
	return tx
}

func ClaimJob(t *testing.T, db *storage.DB, workerID string) *storage.ReviewJob {
	t.Helper()
	job, err := db.ClaimJob(workerID)
	require.NoError(t, err, "Failed to claim job: %v")
	assert.NotNil(t, job, "Expected to claim a job, got nil")

	return job
}

func CreateCommit(t *testing.T, db *storage.DB, repoID int64, sha string) *storage.Commit {
	t.Helper()
	commit, err := db.GetOrCreateCommit(repoID, sha, "Author", "Subject", time.Now())
	require.NoError(t, err, "Failed to create commit: %v")

	return commit
}

func CreateJobChain(t *testing.T, db *storage.DB, repoPath, sha string) (*storage.Repo, *storage.Commit, *storage.ReviewJob) {
	t.Helper()
	repo := CreateRepo(t, db, repoPath)
	commit := CreateCommit(t, db, repo.ID, sha)
	job := EnqueueJob(t, db, repo.ID, commit.ID, sha)
	return repo, commit, job
}

// CreateLegacyRepo seeds a repo without relying on the current schema.
func CreateLegacyRepo(t *testing.T, db *storage.DB, path string) *storage.Repo {
	t.Helper()
	root, err := storage.NormalizeRepoPath(path)
	require.NoError(t, err)
	name := filepath.Base(root)
	result, err := db.ExecContext(t.Context(), `INSERT INTO repos (root_path, name) VALUES (?, ?)`, root, name)
	require.NoError(t, err)
	id, err := result.LastInsertId()
	require.NoError(t, err)
	return &storage.Repo{ID: id, RootPath: root, Name: name}
}

func CreateRepo(t *testing.T, db *storage.DB, path string) *storage.Repo {
	t.Helper()
	repo, err := db.GetOrCreateRepo(path)
	require.NoError(t, err, "Failed to create repo: %v")

	return repo
}

func EnqueueJob(t *testing.T, db *storage.DB, repoID, commitID int64, sha string) *storage.ReviewJob {
	t.Helper()
	job, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: repoID, CommitID: commitID, GitRef: sha, Agent: "codex"})
	require.NoError(t, err, "Failed to enqueue job: %v")

	return job
}

func EnqueueJobBeforeSessionCLIMigration(t *testing.T, db *storage.DB, repoID, commitID int64, sha string) *storage.ReviewJob {
	t.Helper()
	jobUUID := uuid.New()
	machineID, err := db.GetMachineID()
	require.NoError(t, err)
	result, err := db.ExecContext(t.Context(), `
		INSERT INTO review_jobs (uuid, source_machine_id, repo_id, commit_id, git_ref, agent)
		VALUES (?, ?, ?, ?, ?, 'codex')`, jobUUID, machineID, repoID, commitID, sha)
	require.NoError(t, err, "failed to seed a job before session_cli exists")
	id, err := result.LastInsertId()
	require.NoError(t, err)
	return &storage.ReviewJob{
		ID: id, RepoID: repoID, CommitID: &commitID, GitRef: sha,
		Agent: "codex", Status: storage.JobStatusQueued, UUID: &jobUUID, SourceMachineID: &machineID,
	}
}

// GetJobAgentInvoked reads the raw agent_invoked marker for a job. The
// ReviewJob model does not expose it (it gates cost eligibility, it is not a
// display field), so attempt-reset tests read the column directly.
func GetJobAgentInvoked(t *testing.T, db *storage.DB, jobID int64) bool {
	t.Helper()
	var invoked int
	require.NoError(t, db.QueryRowContext(t.Context(),
		`SELECT agent_invoked FROM review_jobs WHERE id = ?`, jobID).Scan(&invoked),
		"failed to read agent_invoked")
	return invoked == 1
}

func MustEnqueuePromptJob(t *testing.T, db *storage.DB, opts storage.EnqueueOpts) *storage.ReviewJob {
	t.Helper()
	job, err := db.EnqueueJob(opts)
	require.NoError(t, err, "Failed to enqueue prompt job: %v")

	return job
}

// SeedCost prices a job the way the worker does: an agent ran (agent_invoked
// set) and token usage is written scoped to the attempt's captured session, so
// the helper assigns a session id (via SetJobSession, defined in
// reviews_test.go) and stores the usage blob against it.
func SeedCost(t *testing.T, db *storage.DB, jobID int64, tokenUsageJSON string) {
	t.Helper()
	SetJobAgentInvoked(t, db, jobID)
	sessionID := fmt.Sprintf("sess-%d", jobID)
	SetJobSession(t, db, jobID, sessionID)
	require.NoError(t, db.SaveJobTokenUsage(jobID, sessionID, tokenUsageJSON))
}

// SeedJobs creates a repo at repoPath and enqueues n jobs for it,
// returning the repo and the list of created jobs.
func SeedJobs(t *testing.T, db *storage.DB, repoPath string, n int) (*storage.Repo, []*storage.ReviewJob) {
	t.Helper()
	repo := CreateRepo(t, db, repoPath)
	jobs := make([]*storage.ReviewJob, n)
	for i := range n {
		sha := fmt.Sprintf("%s-sha%d", filepath.Base(repoPath), i)
		commit := CreateCommit(t, db, repo.ID, sha)
		jobs[i] = EnqueueJob(t, db, repo.ID, commit.ID, sha)
	}
	return repo, jobs
}

func SeedJobsBeforeSessionCLIMigration(t *testing.T, db *storage.DB, repoPath string, n int) (*storage.Repo, []*storage.ReviewJob) {
	t.Helper()
	repo := CreateLegacyRepo(t, db, repoPath)
	jobs := make([]*storage.ReviewJob, n)
	for i := range n {
		sha := fmt.Sprintf("%s-sha%d", filepath.Base(repoPath), i)
		jobs[i] = EnqueueJobBeforeSessionCLIMigration(t, db, repo.ID, CreateCommit(t, db, repo.ID, sha).ID, sha)
	}
	return repo, jobs
}

// SetJobAgentInvoked marks a job as having actually invoked an agent, which is
// what cost eligibility keys on. Cost-eligible test jobs must set it; no-agent
// rows leave it unset. It writes the marker directly (like the other seed
// helpers) rather than through MarkJobAgentInvoked: that method scopes the write
// to the running attempt (status='running' + worker_id), but cost tests seed
// terminal rows that no longer satisfy that scope. The scoping itself is covered
// by TestMarkJobAgentInvoked_StaleWorkerIgnored.
func SetJobAgentInvoked(t *testing.T, db *storage.DB, jobID int64) {
	t.Helper()
	_, err := db.ExecContext(t.Context(),
		`UPDATE review_jobs SET command_line = ?, agent_invoked = 1 WHERE id = ?`,
		fmt.Sprintf("test-agent review %d", jobID), jobID)
	require.NoError(t, err, "failed to mark job agent-invoked")
}

func SetJobBranch(t *testing.T, db *storage.DB, jobID int64, branch string) {
	t.Helper()
	_, err := db.ExecContext(t.Context(), `UPDATE review_jobs SET branch = ? WHERE id = ?`, branch, jobID)
	require.NoError(t, err, "failed to set job branch: %v")
}

func SetJobStatus(t *testing.T, db *storage.DB, jobID int64, status storage.JobStatus) {
	t.Helper()
	query, ok := map[storage.JobStatus]string{
		storage.JobStatusQueued:   `UPDATE review_jobs SET status = 'queued', started_at = NULL, finished_at = NULL, error = NULL WHERE id = ?`,
		storage.JobStatusRunning:  `UPDATE review_jobs SET status = 'running', started_at = datetime('now') WHERE id = ?`,
		storage.JobStatusDone:     `UPDATE review_jobs SET status = 'done', started_at = datetime('now'), finished_at = datetime('now') WHERE id = ?`,
		storage.JobStatusFailed:   `UPDATE review_jobs SET status = 'failed', started_at = datetime('now'), finished_at = datetime('now'), error = 'test error' WHERE id = ?`,
		storage.JobStatusCanceled: `UPDATE review_jobs SET status = 'canceled', started_at = datetime('now'), finished_at = datetime('now') WHERE id = ?`,
		storage.JobStatusSkipped:  `UPDATE review_jobs SET status = 'skipped', finished_at = datetime('now') WHERE id = ?`,
		storage.JobStatusApplied:  `UPDATE review_jobs SET status = 'applied', finished_at = datetime('now') WHERE id = ?`,
		storage.JobStatusRebased:  `UPDATE review_jobs SET status = 'rebased', finished_at = datetime('now') WHERE id = ?`,
	}[status]
	require.True(t, ok, "Unknown job status: %s", status)
	res, err := db.ExecContext(t.Context(), query, jobID)
	require.NoError(t, err, "Failed to set job status to %s: %v", status)

	rows, err := res.RowsAffected()
	require.NoError(t, err, "Failed to get rows affected: %v")

	assert.EqualValues(t, 1, rows)
}

// CompleteOldFixJob gives a job the finished state that older releases saved
// for a background fix.
func CompleteOldFixJob(t *testing.T, db *storage.DB, jobID int64, output string) {
	t.Helper()
	SetJobStatus(t, db, jobID, storage.JobStatusDone)
	_, err := db.ExecContext(t.Context(),
		`INSERT INTO reviews (job_id, agent, output, uuid) VALUES (?, 'test', ?, ?)`, jobID, output, uuid.New())
	require.NoError(t, err)
}
