package workerpool

import (
	"encoding/json/jsontext"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/daemon/jobtest"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/storage"
)

const noFindings = `{"schema_version":4,"summary":"No findings.","verdict":"pass","findings":[]}`

func TestRebaseDuringReviewMovesTheFinishedReview(t *testing.T) {
	tc := newWorkerTestContext(t, 1)
	oldSHA := tc.GitRepo.HeadSHA()
	const (
		firstRebase  = "1111111111111111111111111111111111111111"
		secondRebase = "2222222222222222222222222222222222222222"
		otherBranch  = "3333333333333333333333333333333333333333"
	)
	remap := func(from, to string) {
		_, err := tc.Pool.RemapReviews(tc.Repo.ID, daemonapi.RemapMapping{
			OldSHA: from, NewSHA: to, PatchID: "patch", Author: "Test", Subject: "rebased",
		}, time.Now())
		assert.NoError(t, err)
	}
	commit, err := tc.DB.GetOrCreateCommit(tc.Repo.ID, oldSHA, "Test", "original", time.Now())
	require.NoError(t, err)
	var laterID int64
	const agentName = "rebase-during-review"
	agent.RegisterForTest(t, &jobtest.StructuredWorkerTestAgent{
		NameValue: agentName,
		Result:    jsontext.Value(noFindings),
		OnPrompt: func(string, string) {
			remap(oldSHA, firstRebase)
			remap(firstRebase, secondRebase)
			remap(oldSHA, otherBranch)
			// Someone asks for the old commit again. It stays where it is.
			later, err := tc.DB.EnqueueJob(storage.EnqueueOpts{
				RepoID: tc.Repo.ID, CommitID: commit.ID, GitRef: oldSHA, Agent: "test", PatchID: "patch",
			})
			assert.NoError(t, err)
			assert.NoError(t, tc.DB.CancelJob(later.ID))
			laterID = later.ID
		},
	})
	job, err := tc.DB.EnqueueJob(storage.EnqueueOpts{
		RepoID: tc.Repo.ID, CommitID: commit.ID, GitRef: oldSHA, Agent: agentName, PatchID: "patch",
	})
	require.NoError(t, err)
	_, events := tc.Broadcaster.Subscribe("")
	tc.Pool.Start()
	defer tc.Pool.Stop()

	// The review must move once it finishes, or this never returns.
	for event := range events {
		if event.Type == "review.remapped" {
			break
		}
	}
	assert.Equal(t, secondRebase, tc.assertJobStatus(t, job.ID, storage.JobStatusDone).GitRef)
	review, err := tc.DB.GetReviewByCommitSHA(secondRebase)
	require.NoError(t, err)
	assert.Equal(t, job.ID, review.JobID)
	later, err := tc.DB.GetJobByID(laterID)
	require.NoError(t, err)
	assert.Equal(t, oldSHA, later.GitRef)
}

// Two branches can share a commit. The second rebase can arrive after the
// review ended and before its worker has moved it.
func TestFirstRebaseWinsBeforeAnEndedReviewMoves(t *testing.T) {
	tc := newWorkerTestContext(t, 1)
	remap := func(from, to string) int {
		n, err := tc.Pool.RemapReviews(tc.Repo.ID, daemonapi.RemapMapping{
			OldSHA: from, NewSHA: to, PatchID: "patch", Author: "Test", Subject: "rebased",
		}, time.Now())
		require.NoError(t, err)
		return n
	}
	running := tc.createAndClaimJob(t, "shared", "worker")
	assert.Zero(t, remap("shared", "first"))
	require.NoError(t, tc.DB.CompleteJob(running.ID, "test", noFindings))
	later := tc.createJob(t, "shared")

	assert.Equal(t, 1, remap("shared", "second"), "only the later review moves")
	tc.Pool.applyPendingRemap(running)

	assert.Equal(t, "first", tc.assertJobStatus(t, running.ID, storage.JobStatusDone).GitRef)
	assert.Equal(t, "second", tc.assertJobStatus(t, later.ID, storage.JobStatusQueued).GitRef)
}
