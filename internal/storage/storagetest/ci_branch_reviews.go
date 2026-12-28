// Package storagetest holds database fixtures for the packages built on storage.
// Tests inside storage keep their own, because they cannot import this package.
package storagetest

import (
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
)

func MustBranchReview(t *testing.T, db *storage.DB) *storage.CIBranchReview {
	t.Helper()
	review, err := storage.GetCIBranchReview(t.Context(), db, "o/r", "landed")
	require.NoError(t, err)
	return review
}

func MustClaim(t *testing.T, db *storage.DB, review storage.CIBranchReview) bool {
	t.Helper()
	claimed, err := storage.ClaimCIBranchReviewStatus(t.Context(), db, review, time.Minute)
	require.NoError(t, err)
	return claimed
}

// PublishBranchResult records and publishes the current run's result.
func PublishBranchResult(t *testing.T, db *storage.DB, state, description string) {
	t.Helper()
	require.NoError(t, storage.SetCIBranchReviewFinalStatus(t.Context(), db, *MustBranchReview(t, db), state, description))
	review := MustBranchReview(t, db)
	require.True(t, MustClaim(t, db, *review))
	require.NoError(t, storage.FinishCIBranchReviewStatus(t.Context(), db, *review, true))
}

// RerunBranchReview reruns sourceJobID's panel as the rerun API does: the
// replacement's jobs share one fresh panel run.
func RerunBranchReview(t *testing.T, db *storage.DB, repoID, sourceJobID int64) *storage.ReviewJob {
	t.Helper()
	replacement, err := TryRerunBranchReview(db, repoID, sourceJobID)
	require.NoError(t, err)
	require.NotNil(t, replacement.PanelRunUUID)
	return replacement
}

func TryRerunBranchReview(db *storage.DB, repoID, sourceJobID int64) (*storage.ReviewJob, error) {
	run := uuid.New()
	members := []storage.EnqueueOpts{{RepoID: repoID, GitRef: "parent..landed", Agent: "test", Source: storage.JobSourceCIBranch, PanelRunUUID: &run}}
	synthesis := storage.EnqueueOpts{RepoID: repoID, GitRef: "parent..landed", Agent: "test", Source: storage.JobSourceCIBranch, PanelRunUUID: &run}
	_, replacement, _, err := storage.EnqueuePanelRerun(db, members, synthesis, uuid.New(), sourceJobID)
	return replacement, err
}
