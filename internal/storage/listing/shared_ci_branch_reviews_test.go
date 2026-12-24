// Package storagetest holds database fixtures for the packages built on storage.
// Tests inside storage keep their own, because they cannot import this package.
package listing

import (
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/cistore"
)

func mustBranchReview(t *testing.T, db *storage.DB) *cistore.CIBranchReview {
	t.Helper()
	review, err := cistore.GetCIBranchReview(t.Context(), db, "o/r", "landed")
	require.NoError(t, err)
	return review
}

func mustClaim(t *testing.T, db *storage.DB, review cistore.CIBranchReview) bool {
	t.Helper()
	claimed, err := cistore.ClaimCIBranchReviewStatus(t.Context(), db, review, time.Minute)
	require.NoError(t, err)
	return claimed
}

// publishBranchResult records and publishes the current run's result.
func publishBranchResult(t *testing.T, db *storage.DB, state, description string) {
	t.Helper()
	require.NoError(t, cistore.SetCIBranchReviewFinalStatus(t.Context(), db, *mustBranchReview(t, db), state, description))
	review := mustBranchReview(t, db)
	require.True(t, mustClaim(t, db, *review))
	require.NoError(t, cistore.FinishCIBranchReviewStatus(t.Context(), db, *review, true))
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
	_, replacement, _, err := cistore.EnqueuePanelRerun(db, members, synthesis, uuid.New(), sourceJobID)
	return replacement, err
}
