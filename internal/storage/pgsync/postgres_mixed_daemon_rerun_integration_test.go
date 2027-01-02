//go:build postgres

package pgsync

import (
	"fmt"
	"testing"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

// TestIntegrationMixedDaemonRerunSync verifies coexistence on a shared
// PostgreSQL server when a new daemon creates new-job reruns (auto-closing the
// superseded review with a note on success) alongside an older daemon that
// still performs in-place reruns.
func TestIntegrationMixedDaemonRerunSync(t *testing.T) { //nolint:paralleltest // shares the roborev schema in the PostgreSQL database at TEST_POSTGRES_URL
	assert := assert.New(t)
	env := newIntegrationEnv(t)
	oldNode := env.setupNode("older-daemon", "mixed-rerun-repo", "1h")
	newNode := env.setupNode("newer-daemon", "mixed-rerun-repo", "1h")

	// 1. Older daemon runs job 1 and syncs to PostgreSQL; new daemon pulls it.
	job1Old, _ := createCompletedReview(t, oldNode.DB, oldNode.Repo.ID, "abc123", "Author", "Subject", "old prompt", "Old finding.")
	_, err := oldNode.Worker.SyncNow()
	require.NoError(t, err)
	_, err = newNode.Worker.SyncNow()
	require.NoError(t, err)

	job1OnNew := requireLocalJobByUUID(t, newNode.DB, job1Old.UUID)

	// 2. New daemon reruns job 1 -> creates job 2 (new UUID), which fails.
	// Syncing failed job 2 must leave job 1 and its review open on both nodes.
	job2, _, err := newNode.DB.EnqueueRerunJob(t.Context(), job1OnNew.ID, storage.EnqueueOpts{
		RepoID:   newNode.Repo.ID,
		CommitID: *job1OnNew.CommitID,
		GitRef:   job1OnNew.GitRef,
		Agent:    job1OnNew.Agent,
	}, uuid.Nil(), nil)
	require.NoError(t, err)
	require.NotEqual(t, *job1Old.UUID, *job2.UUID)
	claimed2, err := newNode.DB.ClaimJob("new-worker")
	require.NoError(t, err)
	require.Equal(t, job2.ID, claimed2.ID)
	changed, err := newNode.DB.FailJob(job2.ID, "new-worker", "transient failure")
	require.NoError(t, err)
	require.True(t, changed)

	_, err = newNode.Worker.SyncNow()
	require.NoError(t, err)
	_, err = oldNode.Worker.SyncNow()
	require.NoError(t, err)

	rev1OldAfterFail, err := oldNode.DB.GetReviewByJobID(job1Old.ID)
	require.NoError(t, err)
	assert.False(rev1OldAfterFail.Closed, "failed new-job rerun must not close review 1 on older daemon")

	// 3. New daemon reruns failed job 2 -> creates job 3 (new UUID), which
	// succeeds, closing review 1 with a note pointing at job 3.
	job3, _, err := newNode.DB.EnqueueRerunJob(t.Context(), job2.ID, storage.EnqueueOpts{
		RepoID:   newNode.Repo.ID,
		CommitID: *job1OnNew.CommitID,
		GitRef:   job1OnNew.GitRef,
		Agent:    job1OnNew.Agent,
	}, uuid.Nil(), nil)
	require.NoError(t, err)
	claimed3, err := newNode.DB.ClaimJob("new-worker")
	require.NoError(t, err)
	require.Equal(t, job3.ID, claimed3.ID)
	closedSourceID, err := newNode.DB.CompleteJobResultWithSuperseded(t.Context(), job3.ID, "test", storage.ReviewCompletion{
		StructuredOutput: testutil.ReviewFixtureJSON("Clean rerun."),
	})
	require.NoError(t, err)
	assert.Equal(job1OnNew.ID, closedSourceID)

	_, err = newNode.Worker.SyncNow()
	require.NoError(t, err)
	_, err = oldNode.Worker.SyncNow()
	require.NoError(t, err)

	// Older daemon sees job 3 + review 3, review 1 closed, and the rerun note.
	job3OnOld := requireLocalJobByUUID(t, oldNode.DB, job3.UUID)
	rev3OnOld, err := oldNode.DB.GetReviewByJobID(job3OnOld.ID)
	require.NoError(t, err)
	assert.False(rev3OnOld.Closed)
	assert.Equal("Clean rerun.", rev3OnOld.StructuredOutput["summary"])

	rev1OnOld, err := oldNode.DB.GetReviewByJobID(job1Old.ID)
	require.NoError(t, err)
	assert.True(rev1OnOld.Closed, "older daemon must receive closure of superseded review 1")
	commentsOnOld, err := oldNode.DB.GetCommentsForJob(job1Old.ID)
	require.NoError(t, err)
	require.Len(t, commentsOnOld, 1)
	assert.Equal("roborev-rerun", commentsOnOld[0].Responder)
	assert.Equal(fmt.Sprintf("Superseded by rerun job %d", job3.ID), commentsOnOld[0].Response)

	// 4. Older daemon runs a legacy in-place rerun on job 1 and syncs back;
	// new daemon pulls it cleanly without disturbing job 3 or its review.
	simulateLegacyInPlaceRerun(t, oldNode.DB, job1Old.ID, "test")
	claimedLegacy, err := oldNode.DB.ClaimJob("old-worker-2")
	require.NoError(t, err)
	require.Equal(t, job1Old.ID, claimedLegacy.ID)
	require.NoError(t, oldNode.DB.CompleteJobResult(job1Old.ID, "test", storage.ReviewCompletion{
		StructuredOutput: testutil.ReviewFixtureJSON("Legacy in-place rerun."),
	}))

	_, err = oldNode.Worker.SyncNow()
	require.NoError(t, err)
	_, err = newNode.Worker.SyncNow()
	require.NoError(t, err)

	rev1OnNewAfterLegacy, err := newNode.DB.GetReviewByJobID(job1OnNew.ID)
	require.NoError(t, err)
	assert.Equal("Legacy in-place rerun.", rev1OnNewAfterLegacy.StructuredOutput["summary"])

	rev3StillOnNew, err := newNode.DB.GetReviewByJobID(job3.ID)
	require.NoError(t, err)
	assert.Equal("Clean rerun.", rev3StillOnNew.StructuredOutput["summary"])
}
