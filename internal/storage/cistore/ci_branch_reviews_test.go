package cistore

import (
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/storagetest"
	"go.kenn.io/roborev/internal/testutil"
)

func TestCIBranchReviewStatusIsSentOnce(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	db := testutil.OpenTestDB(t)

	require.NoError(t, RecordCIBranchCommitOutcome(t.Context(), db, "o/r", "main", "landed", "error", "could not queue"))
	review, err := GetCIBranchReview(t.Context(), db, "o/r", "landed")
	require.NoError(t, err)
	require.NotNil(t, review)

	claimed, err := ClaimCIBranchReviewStatus(t.Context(), db, *review, time.Minute)
	require.NoError(t, err)
	require.True(t, claimed)
	again, err := ClaimCIBranchReviewStatus(t.Context(), db, *review, time.Minute)
	require.NoError(t, err)
	assert.False(again, "a claimed status is not sent by a second poller")

	require.NoError(t, FinishCIBranchReviewStatus(t.Context(), db, *review, false))
	retry, err := ClaimCIBranchReviewStatus(t.Context(), db, *review, time.Minute)
	require.NoError(t, err)
	assert.True(retry, "a failed send is retried")
	require.NoError(t, FinishCIBranchReviewStatus(t.Context(), db, *review, true))
	done, err := ClaimCIBranchReviewStatus(t.Context(), db, *review, time.Minute)
	require.NoError(t, err)
	assert.False(done, "a sent status is not sent again")
}

func TestRerunCIBranchReviewPublishesReplacementResult(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	db := testutil.OpenTestDB(t)

	repo := storagetest.CreateRepo(t, db, "/tmp/ci-branch-review-rerun")
	members := []storage.EnqueueOpts{{RepoID: repo.ID, GitRef: "parent..landed", Agent: "test"}}
	synthesis := storage.EnqueueOpts{RepoID: repo.ID, GitRef: "parent..landed", Agent: "test"}
	_, original, err := CreateCIBranchReviewRun(t.Context(), db, "o/r", "main", "landed", members, synthesis)
	require.NoError(t, err)
	publishBranchResult(t, db, "error", "Review failed")
	replacement := rerunBranchReview(t, db, repo.ID, original.ID)

	review := mustBranchReview(t, db)
	require.NotNil(t, review.SynthesisJobID)
	assert.Equal(replacement.ID, *review.SynthesisJobID, "the rerun's result owns the commit status")
	require.NotNil(t, review.PanelRunUUID)
	assert.Equal(*replacement.PanelRunUUID, *review.PanelRunUUID, "the review follows the rerun's jobs")
	assert.NotEqual(*original.PanelRunUUID, *review.PanelRunUUID)
	assert.Empty(review.FinalState, "the earlier failure no longer stands as the result")
	require.NoError(t, SetCIBranchReviewFinalStatus(t.Context(), db, *review, "success", "No issues found"))
	assert.True(mustClaim(t, db, *review), "the replacement result is published")
}

func TestReplacedCIBranchReviewRunCannotPublish(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	db := testutil.OpenTestDB(t)

	repo := storagetest.CreateRepo(t, db, "/tmp/ci-branch-review-replaced")
	_, original, err := CreateCIBranchReviewRun(t.Context(), db, "o/r", "main", "landed",
		[]storage.EnqueueOpts{{RepoID: repo.ID, GitRef: "parent..landed", Agent: "test"}},
		storage.EnqueueOpts{RepoID: repo.ID, GitRef: "parent..landed", Agent: "test"})
	require.NoError(t, err)
	publishBranchResult(t, db, "success", "No issues found")
	stale := mustBranchReview(t, db)
	replacement := rerunBranchReview(t, db, repo.ID, original.ID)
	current := mustBranchReview(t, db)
	require.NotNil(t, current.PanelRunUUID)
	require.Equal(t, *replacement.PanelRunUUID, *current.PanelRunUUID)

	// The first run's late result and publisher both act on the old run.
	require.NoError(t, SetCIBranchReviewFinalStatus(t.Context(), db, *stale, "error", "Review failed"))
	assert.Empty(mustBranchReview(t, db).FinalState, "a replaced run cannot record the rerun's result")
	claimed, err := ClaimCIBranchReviewStatus(t.Context(), db, *stale, time.Minute)
	require.NoError(t, err)
	assert.False(claimed, "a replaced run's result is not published")

	require.NoError(t, SetCIBranchReviewFinalStatus(t.Context(), db, *current, "success", "No issues found"))
	require.ErrorIs(t, FinishCIBranchReviewStatus(t.Context(), db, *stale, true), ErrCIBranchReviewReplaced)
	assert.True(mustClaim(t, db, *current), "the rerun's result is still unpublished")
}

func TestGetTimedOutCIBranchReviewRunsSelectsHungUnfinishedReviews(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)

	repo := storagetest.CreateRepo(t, db, "/tmp/ci-branch-review-timeout")
	seed := func(sha string) *storage.ReviewJob {
		t.Helper()
		members := []storage.EnqueueOpts{{RepoID: repo.ID, GitRef: "p.." + sha, Agent: "test"}}
		_, synth, err := CreateCIBranchReviewRun(t.Context(), db, "o/r", "main", sha, members,
			storage.EnqueueOpts{RepoID: repo.ID, GitRef: "p.." + sha, Agent: "test"})
		require.NoError(t, err)
		return synth
	}
	hung, recent, finished := seed("hung"), seed("recent"), seed("finished")
	for _, run := range []struct {
		synth *storage.ReviewJob
		age   string
	}{{hung, "-2 hours"}, {recent, "-1 minutes"}, {finished, "-2 hours"}} {
		_, err := db.ExecContext(t.Context(), `UPDATE review_jobs SET status = 'running',
			started_at = datetime('now', ?) WHERE panel_run_uuid = ? AND panel_role = 'member'`,
			run.age, run.synth.PanelRunUUID)
		require.NoError(t, err)
	}
	finishedReview, err := GetCIBranchReviewBySynthesisJobID(t.Context(), db, finished.ID)
	require.NoError(t, err)
	require.NoError(t, SetCIBranchReviewFinalStatus(t.Context(), db, *finishedReview, "error", "Review canceled"))

	runs, err := GetTimedOutCIBranchReviewRuns(t.Context(), db, "o/r", time.Hour)
	require.NoError(t, err)
	assert.Equal(t, []uuid.UUID{*hung.PanelRunUUID}, runs)
}

func mustBranchReview(t *testing.T, db *storage.DB) *CIBranchReview {
	t.Helper()
	review, err := GetCIBranchReview(t.Context(), db, "o/r", "landed")
	require.NoError(t, err)
	return review
}

func mustClaim(t *testing.T, db *storage.DB, review CIBranchReview) bool {
	t.Helper()
	claimed, err := ClaimCIBranchReviewStatus(t.Context(), db, review, time.Minute)
	require.NoError(t, err)
	return claimed
}

// publishBranchResult records and publishes the current run's result.
func publishBranchResult(t *testing.T, db *storage.DB, state, description string) {
	t.Helper()
	require.NoError(t, SetCIBranchReviewFinalStatus(t.Context(), db, *mustBranchReview(t, db), state, description))
	review := mustBranchReview(t, db)
	require.True(t, mustClaim(t, db, *review))
	require.NoError(t, FinishCIBranchReviewStatus(t.Context(), db, *review, true))
}

// rerunBranchReview reruns sourceJobID's panel as the rerun API does: the
// replacement's jobs share one fresh panel run.
func rerunBranchReview(t *testing.T, db *storage.DB, repoID, sourceJobID int64) *storage.ReviewJob {
	t.Helper()
	replacement, err := tryRerunBranchReview(db, repoID, sourceJobID)
	require.NoError(t, err)
	require.NotNil(t, replacement.PanelRunUUID)
	return replacement
}

func tryRerunBranchReview(db *storage.DB, repoID, sourceJobID int64) (*storage.ReviewJob, error) {
	run := uuid.New()
	members := []storage.EnqueueOpts{{RepoID: repoID, GitRef: "parent..landed", Agent: "test", Source: storage.JobSourceCIBranch, PanelRunUUID: &run}}
	synthesis := storage.EnqueueOpts{RepoID: repoID, GitRef: "parent..landed", Agent: "test", Source: storage.JobSourceCIBranch, PanelRunUUID: &run}
	_, replacement, _, err := EnqueuePanelRerun(db, members, synthesis, uuid.New(), sourceJobID)
	return replacement, err
}
