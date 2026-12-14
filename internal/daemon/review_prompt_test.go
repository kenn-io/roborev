package daemon

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/prompt"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

const displayedFixPlanPrompt = "## Planning Prompt\n\nplanning instructions\n\n" +
	"## Implementation Prompt\n\nimplementation instructions"

// completedPlanFixJob stores a finished plan-first fix job, whose stored
// prompt is the fix plan envelope.
func completedPlanFixJob(t *testing.T, db *storage.DB, repoPath string) int64 {
	t.Helper()
	repo, err := db.GetOrCreateRepo(repoPath)
	require.NoError(t, err)
	job, err := db.EnqueueJob(storage.EnqueueOpts{
		RepoID: repo.ID, GitRef: "a..b", Agent: "test", JobType: storage.JobTypeFix,
		Prompt: prompt.EncodeFixPlan("planning instructions", "implementation instructions"),
	})
	require.NoError(t, err)
	_, err = db.ClaimJob("worker")
	require.NoError(t, err)
	require.NoError(t, db.CompleteFixJob(job.ID, "test", "Fixed it", "patch"))
	return job.ID
}

func TestBatchJobsDisplaysFixPlanPrompt(t *testing.T) {
	server, db, tmpDir := newTestServer(t)
	jobID := completedPlanFixJob(t, db, tmpDir)

	out, err := server.humaBatchJobs(t.Context(), &BatchJobsInput{Body: BatchJobsRequest{JobIDs: []int64{jobID}}})
	require.NoError(t, err)
	review := out.Body.Results[jobID].Review
	require.NotNil(t, review)
	assert.Equal(t, displayedFixPlanPrompt, review.Prompt)
}

func TestGetReviewDisplaysFixPlanPrompt(t *testing.T) {
	server, db, tmpDir := newTestServer(t)
	jobID := completedPlanFixJob(t, db, tmpDir)

	out, err := server.humaGetReview(t.Context(), &GetReviewInput{JobID: jobID})
	require.NoError(t, err)
	assert.Equal(t, displayedFixPlanPrompt, out.Body.Prompt)
}

func TestGetReviewScopesRefByRepoButNotJobID(t *testing.T) {
	fixture := t.TempDir()
	t.Setenv("HOME", fixture)
	t.Setenv("ROBOREV_DATA_DIR", filepath.Join(fixture, "data"))
	server, db, dir := newTestServer(t)
	a, err := db.GetOrCreateRepo(filepath.Join(dir, "a"))
	require.NoError(t, err)
	b, err := db.GetOrCreateRepo(filepath.Join(dir, "b"))
	require.NoError(t, err)
	const sha = "shared-commit"
	jobA := testutil.CreateCompletedReview(t, db, a.ID, sha, "test", "review A")

	_, err = server.humaGetReview(t.Context(), &GetReviewInput{JobID: -1, SHA: sha, Repo: b.RootPath})
	require.Error(t, err)
	byID, err := server.humaGetReview(t.Context(), &GetReviewInput{JobID: jobA.ID, Repo: b.RootPath})
	require.NoError(t, err)
	assert.Equal(t, jobA.ID, byID.Body.JobID)

	jobB := testutil.CreateCompletedReview(t, db, b.ID, sha, "test", "review B")
	for _, tc := range []struct {
		repo string
		id   int64
	}{{a.RootPath, jobA.ID}, {b.RootPath, jobB.ID}} {
		got, err := server.humaGetReview(t.Context(), &GetReviewInput{JobID: -1, SHA: sha, Repo: tc.repo})
		require.NoError(t, err)
		assert.Equal(t, tc.id, got.Body.JobID)
	}
}
