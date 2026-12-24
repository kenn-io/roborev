package listing

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/storagetest"
	"go.kenn.io/roborev/internal/testutil"
)

// TestJobColumnsRoundTrip verifies the backup, min-severity, and panel
// columns survive enqueue and every loader that builds a full ReviewJob.
func TestJobColumnsRoundTrip(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)
	repo := storagetest.CreateRepo(t, db, "/tmp/job-columns-rt")
	commit := storagetest.CreateCommit(t, db, repo.ID, "abc123")
	runUUID := storagetest.TestUUID("run-1")
	const configJSON = `{"agent":"test","review_type":"security"}`

	enqueued, err := db.EnqueueJob(storage.EnqueueOpts{
		RepoID: repo.ID, CommitID: commit.ID, GitRef: "abc123", Agent: "test",
		JobType: storage.JobTypeReview, ReviewType: "security",
		BackupAgent: "claude-code", BackupModel: "opus", MinSeverity: "high",
		PanelRunUUID: &runUUID, PanelRole: "member", PanelName: "branch_final",
		PanelMemberName: "security", PanelMemberIndex: 1, PanelMemberConfigJSON: configJSON,
	})
	require.NoError(t, err)
	assert.False(t, enqueued.ClaimBlocked, "members are never claim_blocked")
	byID, err := db.GetJobByID(enqueued.ID)
	require.NoError(t, err)
	listed, err := ListJobs(db, "", "", 0, 0)
	require.NoError(t, err)
	require.Len(t, listed, 1)
	claimed := storagetest.ClaimJob(t, db, "worker-1")

	for name, job := range map[string]*storage.ReviewJob{
		"EnqueueJob": enqueued, "GetJobByID": byID, "ListJobs": &listed[0], "ClaimJob": claimed,
	} {
		t.Run(name, func(t *testing.T) {
			assert := assert.New(t)
			assert.Equal("claude-code", job.BackupAgent)
			assert.Equal("opus", job.BackupModel)
			assert.Equal("high", job.MinSeverity)
			assert.Equal(&runUUID, job.PanelRunUUID)
			assert.Equal("member", job.PanelRole)
			assert.Equal("branch_final", job.PanelName)
			assert.Equal("security", job.PanelMemberName)
			assert.Equal(1, job.PanelMemberIndex)
			assert.JSONEq(configJSON, job.PanelMemberConfigJSON)
		})
	}

	plain, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: repo.ID, CommitID: commit.ID, GitRef: "def456", Agent: "test"})
	require.NoError(t, err)
	assert.Empty(t, plain.MinSeverity, "an unset min severity stays empty")
}

// Listings treat a non-NULL verdict_bool as proof that a non-empty review
// output exists (so they can skip reading the output column). An empty or
// unknown-verdict completion must therefore leave verdict_bool NULL, matching
// CompleteJob.
func TestCompleteFixJobLeavesVerdictNull(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)
	repo := storagetest.CreateRepo(t, db, "/tmp/fix-output-repo")
	job, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: repo.ID, GitRef: "fix456", Agent: "test", JobType: storage.JobTypeFix})
	require.NoError(t, err)
	storagetest.ClaimJob(t, db, "w1")
	require.NoError(t, db.CompleteFixJob(job.ID, "test", "Fixed it", "patch content"))

	var verdict sql.NullInt64
	require.NoError(t, db.QueryRowContext(t.Context(), "SELECT verdict_bool FROM reviews WHERE job_id = ?", job.ID).Scan(&verdict))
	assert.False(t, verdict.Valid)

	jobs, err := ListJobs(db, "done", "", 0, 0, storage.WithJobType(storage.JobTypeFix))
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	require.Equal(t, job.ID, jobs[0].ID)
	assert.Nil(t, jobs[0].Verdict)
}
