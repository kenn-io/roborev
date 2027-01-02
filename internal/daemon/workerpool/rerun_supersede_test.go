package workerpool

import (
	"fmt"
	"testing"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/daemon/jobtest"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

func TestRerunCompletionBroadcastsSuppressedCloseEvent(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	tc := newWorkerTestContext(t, 1)

	sha := testutil.GetHeadSHA(t, tc.TmpDir)
	orig := tc.createAndClaimJob(t, sha, jobtest.TestWorkerID)
	require.NoError(t, testutil.CompleteReviewFixture(tc.DB, orig.ID, "test", "prompt", "Original finding."))

	rerun, replayed, err := tc.DB.EnqueueRerunJob(t.Context(), orig.ID, storage.EnqueueOpts{
		RepoID:   orig.RepoID,
		CommitID: orig.CommitIDValue(),
		GitRef:   orig.GitRef,
		Agent:    "test",
	}, uuid.Nil(), nil)
	require.NoError(t, err)
	require.False(t, replayed)
	require.NotEqual(t, orig.ID, rerun.ID)

	claimed, err := tc.DB.ClaimJob(jobtest.TestWorkerID)
	require.NoError(t, err)
	require.NotNil(t, claimed)
	require.Equal(t, rerun.ID, claimed.ID)

	subID, ch := tc.Broadcaster.Subscribe("")
	defer tc.Broadcaster.Unsubscribe(subID)

	tc.Pool.ProcessJob(jobtest.TestWorkerID, claimed)

	var seen []daemonapi.Event
	for len(ch) > 0 {
		seen = append(seen, <-ch)
	}

	var closedEvent *daemonapi.Event
	for i := range seen {
		if seen[i].Type == "review.closed" && seen[i].JobID == orig.ID {
			closedEvent = &seen[i]
		}
	}
	require.NotNil(t, closedEvent, "completing a rerun must broadcast review.closed for the superseded job; got %+v", seen)
	assert.True(closedEvent.SuppressHooks, "automatic supersede close must set SuppressHooks=true so closing hooks do not fire")

	origRev, err := tc.DB.GetReviewByJobID(orig.ID)
	require.NoError(t, err)
	assert.True(origRev.Closed)

	comments, err := tc.DB.GetCommentsForJob(orig.ID)
	require.NoError(t, err)
	require.Len(t, comments, 1)
	assert.Equal("roborev-rerun", comments[0].Responder)
	assert.Equal(fmt.Sprintf("Superseded by rerun job %d", rerun.ID), comments[0].Response)
}
