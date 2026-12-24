package daemon

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/prompt"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/pgsync"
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

	out, err := server.humaBatchJobs(t.Context(), &daemonapi.BatchJobsInput{Body: daemonapi.BatchJobsRequest{JobIDs: []int64{jobID}}})
	require.NoError(t, err)
	review := out.Body.Results[jobID].Review
	require.NotNil(t, review)
	assert.Equal(t, displayedFixPlanPrompt, review.Prompt)
}

func TestGetReviewDisplaysFixPlanPrompt(t *testing.T) {
	server, db, tmpDir := newTestServer(t)
	jobID := completedPlanFixJob(t, db, tmpDir)

	out, err := server.humaGetReview(t.Context(), &daemonapi.GetReviewInput{JobID: jobID})
	require.NoError(t, err)
	assert.Equal(t, displayedFixPlanPrompt, out.Body.Prompt)
}

func TestSharedRepositoryHistory(t *testing.T) {
	server, db, _ := newTestServer(t)
	ctx := t.Context()
	const origin = "https://example.com/team/widgets.git"
	a, err := db.GetOrCreateRepo(t.TempDir(), origin, "remote")
	require.NoError(t, err)
	fresh := testutil.NewGitRepo(t)
	fresh.Run("remote", "add", "origin", "git@example.com:team/widgets.git")
	sha := fresh.CommitFile("shared.txt", "text", "shared")
	first := testutil.CreateCompletedReview(t, db, a.ID, sha, "test", "first attempt")
	fallback := false
	lookup := func(path string, want int64) {
		t.Helper()
		result, err := server.humaGetReview(ctx, &daemonapi.GetReviewInput{JobID: -1, SHA: sha, Repo: path, RangeFallback: fallback})
		require.NoError(t, err)
		assert.Equal(t, want, result.Body.JobID)
		list, err := server.humaListJobs(ctx, &daemonapi.ListJobsInput{ID: -1, Repo: []string{path}, SharedHistory: true, GitRef: sha, RangeFallback: fallback})
		require.NoError(t, err)
		require.NotEmpty(t, list.Body.Jobs)
		assert.Equal(t, want, list.Body.Jobs[0].ID)
	}
	lookup(fresh.Root, first.ID)
	b, err := db.GetOrCreateRepo(fresh.Root, "git@example.com:team/widgets.git", "remote")
	require.NoError(t, err)
	_, duplicate, err := db.EnqueuePostCommitJob(ctx, storage.EnqueueOpts{RepoID: b.ID, GitRef: sha, JobType: storage.JobTypeReview, Agent: "test"})
	require.NoError(t, err)
	require.True(t, duplicate)
	second := testutil.CreateCompletedReview(t, db, b.ID, sha, "test", "second attempt")
	fork, err := db.GetOrCreateRepo(t.TempDir(), "https://example.com/fork/widgets.git", "remote")
	require.NoError(t, err)
	third := testutil.CreateCompletedReview(t, db, fork.ID, sha, "test", "fork attempt")
	lookup(a.RootPath, second.ID)
	lookup(b.RootPath, second.ID)
	lookup(fork.RootPath, third.ID)
	localA, err := db.GetOrCreateRepo(t.TempDir())
	require.NoError(t, err)
	localB, err := db.GetOrCreateRepo(t.TempDir())
	require.NoError(t, err)
	localJob := testutil.CreateCompletedReview(t, db, localA.ID, sha, "test", "only in the first local repository")
	lookup(localA.RootPath, localJob.ID)
	_, err = server.humaGetReview(ctx, &daemonapi.GetReviewInput{JobID: -1, SHA: sha, Repo: localB.RootPath})
	require.Error(t, err)
	lookup(b.RootPath, second.ID)
	byID, err := server.humaGetReview(ctx, &daemonapi.GetReviewInput{JobID: first.ID, Repo: fork.RootPath})
	require.NoError(t, err)
	assert.Equal(t, first.ID, byID.Body.JobID)

	rangeReview := func() int64 {
		t.Helper()
		ranged, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: a.ID, GitRef: "base.." + sha, JobType: storage.JobTypeRange, Agent: "test"})
		require.NoError(t, err)
		_, err = db.ClaimJob("worker")
		require.NoError(t, err)
		require.NoError(t, testutil.CompleteReviewFixture(db, ranged.ID, "worker", "prompt", "range review"))
		return ranged.ID
	}
	rangeReview()
	fallback = true
	lookup(b.RootPath, second.ID)
	lookup(fork.RootPath, third.ID)

	sha = fresh.CommitFile("next.txt", "next", "next")
	testutil.CreateCompletedReview(t, db, fork.ID, sha, "test", "fork only")
	lookup(b.RootPath, rangeReview())
	_, err = server.humaGetReview(ctx, &daemonapi.GetReviewInput{JobID: -1, SHA: sha, Repo: b.RootPath})
	require.Error(t, err)
	list, err := server.humaListJobs(ctx, &daemonapi.ListJobsInput{ID: -1, Repo: []string{b.RootPath}, SharedHistory: true, GitRef: sha})
	require.NoError(t, err)
	assert.Empty(t, list.Body.Jobs)
}

func TestFreshCloneFindsExactLegacyHistory(t *testing.T) {
	server, db, _ := newTestServer(t)
	ctx := t.Context()
	const origin = "https://example.com/team/widgets.git"
	fresh := testutil.NewGitRepo(t)
	fresh.AddRemote("origin", origin)
	sha := fresh.CommitFile("shared.txt", "text", "shared")

	legacy, err := pgsync.GetOrCreateRepoByIdentity(db, origin, "")
	require.NoError(t, err)
	want := testutil.CreateCompletedReview(t, db, legacy, sha, "test", "synced")
	other, err := pgsync.GetOrCreateRepoByIdentity(db, "git@example.com:team/widgets.git", "")
	require.NoError(t, err)
	testutil.CreateCompletedReview(t, db, other, sha, "test", "unknown SSH identity")
	explicit, err := db.GetOrCreateRepo(t.TempDir(), origin, "explicit")
	require.NoError(t, err)
	testutil.CreateCompletedReview(t, db, explicit.ID, sha, "test", "explicit identity")

	lookup := func() {
		t.Helper()
		list, err := server.humaListJobs(ctx, &daemonapi.ListJobsInput{ID: -1, Repo: []string{fresh.Root}, SharedHistory: true, GitRef: sha})
		require.NoError(t, err)
		if assert.Len(t, list.Body.Jobs, 1) {
			assert.Equal(t, want.ID, list.Body.Jobs[0].ID)
		}
		review, err := server.humaGetReview(ctx, &daemonapi.GetReviewInput{JobID: -1, SHA: sha, Repo: fresh.Root})
		if assert.NoError(t, err) {
			assert.Equal(t, want.ID, review.Body.JobID)
		}
	}
	lookup()
	_, err = db.GetRepoByPath(fresh.Root)
	require.ErrorIs(t, err, sql.ErrNoRows)
	owner, err := db.GetRepoByID(legacy)
	require.NoError(t, err)
	assert.Empty(t, owner.IdentitySource)

	_, err = db.GetOrCreateRepo(fresh.Root, origin, "remote")
	require.NoError(t, err)
	lookup()
}
