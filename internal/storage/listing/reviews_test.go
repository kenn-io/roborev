package listing

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/storagetest"
	"go.kenn.io/roborev/internal/testutil"
)

func createCompletedJob(t *testing.T, db *storage.DB, opts storage.EnqueueOpts, output string) *storage.ReviewJob {
	t.Helper()
	job, err := db.EnqueueJob(opts)
	require.NoError(t, err)
	claimed := storagetest.ClaimJob(t, db, "test-worker")
	require.Equal(t, job.ID, claimed.ID)
	require.NoError(t, testutil.CompleteReviewFixture(db, job.ID, opts.Agent, "prompt", output))
	return job
}

func TestRefLookupIgnoresAutomaticDesignReviews(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)
	repo := storagetest.CreateRepo(t, db, t.TempDir())
	ids := []int64{repo.ID}
	const ref = "abc123"
	opts := storage.EnqueueOpts{RepoID: repo.ID, GitRef: ref, Agent: "test", JobType: storage.JobTypeReview}
	code := createCompletedJob(t, db, opts, "Findings: missing validation")
	opts.Source = storage.JobSourceAutoDesign
	opts.ReviewType = "design"
	design, err := db.EnqueueJob(opts)
	require.NoError(t, err)

	checkLookup := func(t *testing.T) {
		t.Helper()
		review, err := db.ReviewByRef(t.Context(), ref, ids)
		require.NoError(t, err)
		assert.Equal(t, code.ID, review.JobID)
		jobs, err := ListJobs(db, "", "", 1, 0, storage.WithRepoIDs(ids), storage.WithHistoryCheckout(repo.ID), storage.WithGitRef(ref))
		require.NoError(t, err)
		require.Len(t, jobs, 1)
		assert.Equal(t, code.ID, jobs[0].ID)
	}
	t.Run("queued", checkLookup)
	claimed, err := db.ClaimJob("test-worker")
	require.NoError(t, err)
	require.NotNil(t, claimed)
	require.Equal(t, design.ID, claimed.ID)
	require.NoError(t, testutil.CompleteReviewFixture(db, design.ID, opts.Agent, "prompt", "No issues found."))
	t.Run("done", checkLookup)

	history, err := db.GetAllReviewsForGitRef(t.Context(), ref, ids)
	require.NoError(t, err)
	assert.Len(t, history, 2)
}

func TestRefLookupRangeFallbackIgnoresAutomaticDesignReviews(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)
	repo := storagetest.CreateRepo(t, db, t.TempDir())
	ids := []int64{repo.ID}
	const tip = "def456"
	rangeOpts := storage.EnqueueOpts{RepoID: repo.ID, GitRef: "abc123.." + tip, Agent: "test", JobType: storage.JobTypeRange}
	code := createCompletedJob(t, db, rangeOpts, "Findings: missing validation")
	rangeOpts.Source, rangeOpts.ReviewType = storage.JobSourceAutoDesign, "design"
	createCompletedJob(t, db, rangeOpts, "No issues found.")
	createCompletedJob(t, db, storage.EnqueueOpts{
		RepoID: repo.ID, GitRef: tip, Agent: "test", JobType: storage.JobTypeReview,
		Source: storage.JobSourceAutoDesign, ReviewType: "design",
	}, "No issues found.")

	review, err := db.LookupReviewByRef(t.Context(), tip, ids, true)
	require.NoError(t, err)
	assert.Equal(t, code.ID, review.JobID)
	jobs, err := ListJobs(db, "", "", 0, 0, storage.WithRepoIDs(ids), storage.WithHistoryCheckout(repo.ID), storage.WithGitRef(tip), storage.WithRangeFallback())
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	assert.Equal(t, code.ID, jobs[0].ID)
}
