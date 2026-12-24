package review

import (
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/cmd/roborev/clitest"
	"go.kenn.io/roborev/internal/goalreview"
	"go.kenn.io/roborev/internal/storage"
)

func TestReviewWaitUsesWaitForJob(t *testing.T) {
	repo, mux := clitest.SetupTestEnvironment(t)
	repo.CommitFile("file.txt", "content", "initial commit")
	clitest.MockWaitableReview(t, mux, "No issues found.", 1)
	stdout, _, err := executeReviewCmd("--repo", repo.Dir, "--wait")
	require.NoError(t, err)
	assert.Contains(t, stdout, "No issues found.")
}

func TestGoalReviewWaitUsesWaitForJob(t *testing.T) {
	repo, mux := clitest.SetupTestEnvironment(t)
	clitest.MockEnqueueQueued(mux, "abc123")
	var polls atomic.Int32
	mux.HandleFunc("/api/jobs", func(w http.ResponseWriter, r *http.Request) {
		polls.Add(1)
		clitest.HandleJobsDone(w, r, storage.JobStatusDone)
	})
	mux.HandleFunc("/api/review", func(w http.ResponseWriter, r *http.Request) {
		clitest.RespondJSON(w, http.StatusOK, storage.Review{ID: 1, JobID: 1, Agent: "test", Output: "No issues found.", VerdictBool: new(1)})
	})
	cmd := &cobra.Command{}
	cmd.SetContext(t.Context())
	require.NoError(t, runGoalReview(cmd, repo.Dir, goalreview.AgentOptions{Agent: "test"}, false, true, true, false, nil, nil))
	assert.EqualValues(t, 1, polls.Load())
}
