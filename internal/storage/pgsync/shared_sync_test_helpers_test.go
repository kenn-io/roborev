package pgsync

import (
	"database/sql"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

// syncTestHelper creates a test DB with common setup for sync ordering tests.
type syncTestHelper struct {
	t         *testing.T
	db        *storage.DB
	machineID uuid.UUID
	repo      *storage.Repo
}

func newSyncTestHelper(t *testing.T) *syncTestHelper {
	db := testutil.OpenTestDB(t)

	machineID, err := db.GetMachineID()
	require.NoError(t, err, "Failed to get machine ID")

	repo, err := db.GetOrCreateRepo(t.TempDir())
	require.NoError(t, err, "Failed to create repo")

	return &syncTestHelper{t: t, db: db, machineID: machineID, repo: repo}
}

func (h *syncTestHelper) createPendingJob(sha string) *storage.ReviewJob {
	commit, err := h.db.GetOrCreateCommit(h.repo.ID, sha, "Author", "Subject", time.Now())
	require.NoError(h.t, err, "Failed to create commit")
	job, err := h.db.EnqueueJob(storage.EnqueueOpts{RepoID: h.repo.ID, CommitID: commit.ID, GitRef: sha, Agent: "test", Reasoning: "thorough"})
	require.NoError(h.t, err, "Failed to enqueue job")
	return job
}

func (h *syncTestHelper) clearSourceMachineID(jobID int64) {
	_, err := h.db.ExecContext(h.t.Context(), `UPDATE review_jobs SET source_machine_id = NULL WHERE id = ?`, jobID)
	require.NoError(h.t, err, "Failed to clear source_machine_id")
}

func (h *syncTestHelper) clearRepoIdentity(repoID int64) {
	_, err := h.db.ExecContext(h.t.Context(), `UPDATE repos SET identity = NULL WHERE id = ?`, repoID)
	require.NoError(h.t, err, "Failed to clear identity")
}

// createCompletedJob creates a job, marks it done, and creates a review.
func (h *syncTestHelper) createCompletedJob(sha string) *storage.ReviewJob {
	commit, err := h.db.GetOrCreateCommit(h.repo.ID, sha, "Author", "Subject", time.Now())
	require.NoError(h.t, err, "Failed to create commit")
	job, err := h.db.EnqueueJob(storage.EnqueueOpts{RepoID: h.repo.ID, CommitID: commit.ID, GitRef: sha, Agent: "test", Reasoning: "thorough"})
	require.NoError(h.t, err, "Failed to enqueue job")
	claimed, err := h.db.ClaimJob("worker")
	require.NoError(h.t, err, "Failed to claim job")
	require.NotNil(h.t, claimed, "ClaimJob returned nil job")
	require.Equal(h.t, job.ID, claimed.ID, "Claimed wrong job")
	err = h.db.CompleteJobResult(
		job.ID, "test", storage.ReviewCompletion{
			StructuredOutput: testutil.ReviewFixtureJSON("output"),
			Output:           "output", Verdict: storage.VerdictFail,
		})

	require.NoError(h.t, err, "Failed to complete job")
	return job
}

func (h *syncTestHelper) setJobTimestamps(id int64, syncedAt sql.NullString, updatedAt string) {
	var err error
	if syncedAt.Valid {
		_, err = h.db.ExecContext(h.t.Context(), `UPDATE review_jobs SET synced_at = ?, updated_at = ? WHERE id = ?`, syncedAt.String, updatedAt, id)
	} else {
		_, err = h.db.ExecContext(h.t.Context(), `UPDATE review_jobs SET synced_at = NULL, updated_at = ? WHERE id = ?`, updatedAt, id)
	}
	require.NoError(h.t, err, "Failed to set job timestamps")
}
