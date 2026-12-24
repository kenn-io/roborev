package daemon

import (
	"encoding/json/jsontext"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

func TestRebaseDuringReviewMovesTheFinishedReview(t *testing.T) {
	server, db, repoDir := newTestServer(t)
	gitRepo := testutil.InitTestGitRepo(t, repoDir)
	oldSHA := gitRepo.HeadSHA()
	const (
		firstRebase  = "1111111111111111111111111111111111111111"
		secondRebase = "2222222222222222222222222222222222222222"
		otherBranch  = "3333333333333333333333333333333333333333"
	)
	remap := func(from, to string) {
		w := serve(server, testutil.MakeJSONRequest(t, http.MethodPost, "/api/remap", RemapRequest{
			RepoPath: repoDir,
			Mappings: []RemapMapping{{
				OldSHA: from, NewSHA: to, PatchID: "patch", Author: "Test", Subject: "rebased",
				Timestamp: time.Now().Format(time.RFC3339),
			}},
		}))
		assert.Equal(t, http.StatusOK, w.Code, w.Body.String())
	}
	repo, err := db.GetOrCreateRepo(repoDir)
	require.NoError(t, err)
	commit, err := db.GetOrCreateCommit(repo.ID, oldSHA, "Test", "original", time.Now())
	require.NoError(t, err)
	var laterID int64
	const agentName = "rebase-during-review"
	agent.RegisterForTest(t, &structuredWorkerTestAgent{
		name:   agentName,
		result: jsontext.Value(`{"schema_version":4,"summary":"No findings.","verdict":"pass","findings":[]}`),
		onPrompt: func(string, string) {
			remap(oldSHA, firstRebase)
			remap(firstRebase, secondRebase)
			remap(oldSHA, otherBranch)
			// Someone asks for the old commit again. It stays where it is.
			later, err := db.EnqueueJob(storage.EnqueueOpts{
				RepoID: repo.ID, CommitID: commit.ID, GitRef: oldSHA, Agent: "test", PatchID: "patch",
			})
			assert.NoError(t, err)
			assert.NoError(t, db.CancelJob(later.ID))
			laterID = later.ID
		},
	})
	job, err := db.EnqueueJob(storage.EnqueueOpts{
		RepoID: repo.ID, CommitID: commit.ID, GitRef: oldSHA, Agent: agentName, PatchID: "patch",
	})
	require.NoError(t, err)
	_, events := server.broadcaster.Subscribe("")

	server.workerPool.Start()

	for {
		event, ok := waitForEvent(t, events, workerStartTimeout)
		require.True(t, ok, "the review must move once it finishes")
		if event.Type == "review.remapped" {
			break
		}
	}
	moved, err := db.GetJobByID(job.ID)
	require.NoError(t, err)
	assert.Equal(t, storage.JobStatusDone, moved.Status)
	assert.Equal(t, secondRebase, moved.GitRef)
	review, err := db.GetReviewByCommitSHA(secondRebase)
	require.NoError(t, err)
	assert.Equal(t, job.ID, review.JobID)
	later, err := db.GetJobByID(laterID)
	require.NoError(t, err)
	assert.Equal(t, oldSHA, later.GitRef)
}
