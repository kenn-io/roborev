package listing

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/storagetest"
	"go.kenn.io/roborev/internal/testutil"
)

func TestApplyJobVerdictForSynthesis(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	db := testutil.OpenTestDB(t)

	repo := storagetest.CreateRepo(t, db, "/tmp/panel-verdict")
	runUUID := storagetest.TestUUID("run-1")
	synth, err := db.EnqueueJob(storage.EnqueueOpts{
		RepoID: repo.ID, GitRef: "abc123..abc123", Agent: "test",
		JobType: storage.JobTypeSynthesis, PanelRunUUID: &runUUID, PanelRole: "synthesis",
	})
	require.NoError(t, err)

	// Move to running so CompleteJob persists the review + verdict.
	_, err = db.ExecContext(t.Context(), `UPDATE review_jobs SET status='running', worker_id='w1' WHERE id=?`, synth.ID)
	require.NoError(t, err)
	require.NoError(t, testutil.CompleteReviewFixture(db, synth.ID, "test", "prompt", "Critical — boom"))

	got, err := db.GetJobByID(synth.ID)
	require.NoError(t, err)
	jobs, err := ListJobs(db, "", "", 0, 0)
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	// ListJobs applies the verdict; synthesis must be verdict-bearing.
	require.NotNil(t, jobs[0].Verdict, "synthesis verdict must be set")
	assert.Equal("F", *jobs[0].Verdict)
	assert.Equal(storage.JobTypeSynthesis, got.JobType)
}

func TestWithPanelRunAndExcludeMembers(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	db := testutil.OpenTestDB(t)
	repo := storagetest.CreateRepo(t, db, "/tmp/panel-list")
	synth, members := storagetest.EnqueuePanelRun(t, db, repo.ID, "run-1", 2)
	// A plain non-panel review in the same repo.
	commit := storagetest.CreateCommit(t, db, repo.ID, "plain1")
	plain, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: repo.ID, CommitID: commit.ID, GitRef: "plain1", Agent: "test", JobType: storage.JobTypeReview})
	require.NoError(t, err)

	// Default-style listing excludes members -> synthesis + plain only.
	parentsOnly, err := ListJobs(db, "", "", 0, 0, storage.WithExcludePanelRole("member"))
	require.NoError(t, err)
	ids := map[int64]bool{}
	for _, j := range parentsOnly {
		ids[j.ID] = true
	}
	assert.True(ids[synth.ID], "synthesis present")
	assert.True(ids[plain.ID], "plain review present")
	assert.False(ids[members[0].ID], "member 0 excluded")
	assert.False(ids[members[1].ID], "member 1 excluded")

	// WithPanelRun returns exactly the run's members + synthesis.
	runJobs, err := ListJobs(db, "", "", 0, 0, storage.WithPanelRun(storagetest.TestUUID("run-1")))
	require.NoError(t, err)
	assert.Len(runJobs, 3) // 2 members + synthesis
	for _, j := range runJobs {
		assert.Equal(storagetest.TestUUIDPtr("run-1"), j.PanelRunUUID)
	}
}

// TestJobReadPathsReturnNonVoting verifies every job read path hydrates the
// synced non_voting column: the shared column lists guarantee a new job column
// cannot be missed by one query and silently read as false.
func TestJobReadPathsReturnNonVoting(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	db := testutil.OpenTestDB(t)
	repo := storagetest.CreateRepo(t, db, "/tmp/read-paths")
	commit := storagetest.CreateCommit(t, db, repo.ID, "abc123")
	runID := storagetest.TestUUID("run-read-paths")
	observer, err := db.EnqueueJob(storage.EnqueueOpts{
		RepoID: repo.ID, CommitID: commit.ID, GitRef: "abc123", Agent: "test",
		JobType: storage.JobTypeReview, PanelRunUUID: &runID, PanelRole: "member",
		PanelName: "trial", PanelMemberName: "observer", PanelMemberIndex: 0, NonVoting: true,
	})
	require.NoError(t, err)

	claimed, err := db.ClaimJob("worker")
	require.NoError(t, err)
	require.NotNil(t, claimed)
	assert.True(claimed.NonVoting, "ClaimJob")
	require.NoError(t, db.CompleteJob(claimed.ID, "test",
		`{"schema_version":2,"summary":"ok","verdict":"pass","findings":[]}`))

	byID, err := db.GetJobByID(observer.ID)
	require.NoError(t, err)
	assert.True(byID.NonVoting, "GetJobByID")

	listed, err := ListJobs(db, "", "", 10, 0)
	require.NoError(t, err)
	require.Len(t, listed, 1)
	assert.True(listed[0].NonVoting, "ListJobs")

	members, err := db.GetPanelMembers(runID)
	require.NoError(t, err)
	require.Len(t, members, 1)
	assert.True(members[0].NonVoting, "GetPanelMembers")

	voting, err := db.GetPanelMemberReviews(runID)
	require.NoError(t, err)
	assert.Empty(voting, "GetPanelMemberReviews returns voting members only")

	review, err := db.GetReviewByJobID(observer.ID)
	require.NoError(t, err)
	require.NotNil(t, review.Job)
	assert.True(review.Job.NonVoting, "GetReviewByJobID")
	assert.True(strings.HasPrefix(review.Output, storage.NonVotingBanner), "banner composed at read time")

	batch, err := db.GetJobsWithReviewsByIDs([]int64{observer.ID})
	require.NoError(t, err)
	assert.True(batch[observer.ID].Job.NonVoting, "GetJobsWithReviewsByIDs")
}
