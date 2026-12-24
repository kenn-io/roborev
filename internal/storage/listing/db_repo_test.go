package listing

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/storagetest"
	"go.kenn.io/roborev/internal/testutil"
)

func TestBranchPersistence(t *testing.T) {
	t.Parallel()
	t.Run("EnqueueJob stores branch", func(t *testing.T) {
		db := testutil.OpenTestDB(t)

		repo := storagetest.CreateRepo(t, db, "/tmp/branch-test-repo")
		commit := storagetest.CreateCommit(t, db, repo.ID, "branch123")

		job, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: repo.ID, CommitID: commit.ID, GitRef: "branch123", Branch: "feature/test-branch", Agent: "codex"})
		require.NoError(t, err, "EnqueueJob failed: %v")

		assert.Equal(t, "feature/test-branch", job.Branch)
	})

	t.Run("GetJobByID returns branch", func(t *testing.T) {
		db := testutil.OpenTestDB(t)

		repo := storagetest.CreateRepo(t, db, "/tmp/branch-test-repo")
		commit := storagetest.CreateCommit(t, db, repo.ID, "branch123")

		job, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: repo.ID, CommitID: commit.ID, GitRef: "branch456", Branch: "main", Agent: "codex"})
		require.NoError(t, err, "EnqueueJob failed: %v")

		fetched, err := db.GetJobByID(job.ID)
		require.NoError(t, err, "GetJobByID failed: %v")

		assert.Equal(t, "main", fetched.Branch)
	})

	t.Run("ListJobs returns branch", func(t *testing.T) {
		db := testutil.OpenTestDB(t)

		repo := storagetest.CreateRepo(t, db, "/tmp/branch-test-repo")
		commit := storagetest.CreateCommit(t, db, repo.ID, "branch123")

		_, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: repo.ID, CommitID: commit.ID, GitRef: "branch789", Branch: "develop", Agent: "codex"})
		require.NoError(t, err, "EnqueueJob failed: %v")

		jobs, err := ListJobs(db, "", "", 100, 0)
		require.NoError(t, err, "ListJobs failed: %v")

		require.Len(t, jobs, 1)
		assert.Equal(t, "develop", jobs[0].Branch)
	})

	t.Run("ClaimJob returns branch", func(t *testing.T) {
		db := testutil.OpenTestDB(t)

		repo := storagetest.CreateRepo(t, db, "/tmp/branch-test-repo")
		commit := storagetest.CreateCommit(t, db, repo.ID, "branch123")

		job, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: repo.ID, CommitID: commit.ID, GitRef: "branchclaim", Branch: "release/v1", Agent: "codex"})
		require.NoError(t, err, "EnqueueJob failed: %v")

		claimed, err := db.ClaimJob("test-worker")
		require.NoError(t, err, "ClaimJob failed: %v")

		require.NotNil(t, claimed)
		assert.Equal(t, job.ID, claimed.ID)
		assert.Equal(t, "release/v1", claimed.Branch)
	})

	t.Run("empty branch is allowed", func(t *testing.T) {
		db := testutil.OpenTestDB(t)

		repo := storagetest.CreateRepo(t, db, "/tmp/branch-test-repo")
		commit := storagetest.CreateCommit(t, db, repo.ID, "branch123")

		job, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: repo.ID, CommitID: commit.ID, GitRef: "nobranch", Agent: "codex"})
		require.NoError(t, err, "EnqueueJob with empty branch failed: %v")

		assert.Empty(t, job.Branch)
	})

	t.Run("UpdateJobBranch backfills empty branch", func(t *testing.T) {
		db := testutil.OpenTestDB(t)

		repo := storagetest.CreateRepo(t, db, "/tmp/branch-test-repo")
		commit := storagetest.CreateCommit(t, db, repo.ID, "branch123")

		// Create job with empty branch
		job, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: repo.ID, CommitID: commit.ID, GitRef: "updatebranch", Agent: "codex"})
		require.NoError(t, err, "EnqueueJob failed: %v")

		assert.Empty(t, job.Branch)

		// Update the branch
		rowsAffected, err := db.UpdateJobBranch(job.ID, "feature/backfilled")
		require.NoError(t, err, "UpdateJobBranch failed: %v")

		assert.EqualValues(t, 1, rowsAffected)

		// Verify the branch was updated
		fetched, err := db.GetJobByID(job.ID)
		require.NoError(t, err, "GetJobByID failed: %v")

		assert.Equal(t, "feature/backfilled", fetched.Branch)
	})

	t.Run("UpdateJobBranch does not overwrite existing branch", func(t *testing.T) {
		db := testutil.OpenTestDB(t)

		repo := storagetest.CreateRepo(t, db, "/tmp/branch-test-repo")
		commit := storagetest.CreateCommit(t, db, repo.ID, "branch123")

		// Create job with existing branch
		job, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: repo.ID, CommitID: commit.ID, GitRef: "nooverwrite", Branch: "original-branch", Agent: "codex"})
		require.NoError(t, err, "EnqueueJob failed: %v")

		// Try to update - should not change existing branch
		rowsAffected, err := db.UpdateJobBranch(job.ID, "new-branch")
		require.NoError(t, err, "UpdateJobBranch failed: %v")

		assert.EqualValues(t, 0, rowsAffected)

		// Verify the branch was NOT changed
		fetched, err := db.GetJobByID(job.ID)
		require.NoError(t, err, "GetJobByID failed: %v")

		assert.Equal(t, "original-branch", fetched.Branch)
	})
}
