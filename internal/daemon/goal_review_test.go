package daemon

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon/jobtest"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/goalreview"
	"go.kenn.io/roborev/internal/prompt"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

func TestRunningGoalReviewCancellationBroadcastsOnce(t *testing.T) {
	server, db, repoPath := newTestServer(t)
	testutil.InitTestGitRepo(t, repoPath)
	jobtest.RegisterGoalReviewPi(t, server.configWatcher.Config())

	repo, err := db.GetOrCreateRepo(repoPath)
	require.NoError(t, err)
	snapshot := goalreview.Snapshot{
		Source: "superpowers",
		Stage:  "spec",
		Artifacts: []goalreview.Artifact{{
			Kind: "spec", Path: "docs/superpowers/specs/feature-design.md", Content: "# Feature\n",
		}},
	}
	job, err := db.EnqueueJob(storage.EnqueueOpts{
		RepoID: repo.ID, Agent: "pi", GitRef: snapshot.ID(), ReviewType: config.ReviewTypeGoal,
		JobType: storage.JobTypeGoalReview, Prompt: goalreview.BuildPrompt(snapshot), PromptPrebuilt: true,
	})
	require.NoError(t, err)
	claimed, err := db.ClaimJob("goal-review-cancel-worker")
	require.NoError(t, err)
	require.NotNil(t, claimed)
	require.Equal(t, job.ID, claimed.ID)

	started := make(chan struct{})
	finished := make(chan struct{})
	server.workerPool.GoalReviewRunner = goalReviewTestRunner(func(ctx context.Context, _ goalreview.Snapshot, _ prompt.SnapshotResult) ([]goalreview.Finding, error) {
		close(started)
		<-ctx.Done()
		return nil, ctx.Err()
	})
	go func() {
		defer close(finished)
		server.workerPool.ProcessJob("goal-review-cancel-worker", claimed)
	}()
	t.Cleanup(func() {
		server.workerPool.CancelJob(job.ID)
		<-finished
	})

	// Wall-clock wait: the worker must complete its SQLite claim before running the gated agent.
	require.True(t, jobtest.WaitForUpdateSignal(started, jobtest.WorkerStartTimeout), "goal review did not start")
	_, events := server.broadcaster.Subscribe("")
	_, err = server.humaCancelJob(t.Context(), &daemonapi.CancelJobInput{
		Body: daemonapi.CancelJobRequest{JobID: job.ID},
	})
	require.NoError(t, err)
	// Wall-clock wait: the canceled worker must finish its SQLite transition before event count is checked.
	require.True(t, jobtest.WaitForUpdateSignal(finished, 5*time.Second), "canceled goal review did not finish")

	require.Len(t, events, 1)
	event := <-events
	assert.Equal(t, "goal_review.canceled", event.Type)
	assert.Equal(t, job.ID, event.JobID)
}

func TestGoalEnqueueFrozen(t *testing.T) {
	server, db, _ := newTestServer(t)
	jobtest.RegisterGoalReviewPi(t, server.configWatcher.Config())
	repo := testutil.NewGitRepo(t)
	jobtest.GoalArtifacts(t, repo.Path())
	job := enqueueViaHTTP(t, server, daemonapi.EnqueueRequest{RepoPath: repo.Path(), ReviewType: config.ReviewTypeGoal, Agent: "pi"})
	assert.Equal(t, storage.JobTypeGoalReview, job.JobType)
	assert.Zero(t, job.CommitIDValue())
	snapshot, err := goalreview.ParseSnapshot(job.Prompt)
	require.NoError(t, err)
	assert.Equal(t, snapshot.ID(), job.GitRef)
	require.NoError(t, os.RemoveAll(filepath.Join(repo.Path(), "docs")))
	require.NoError(t, db.CancelJob(job.ID))
	rr := serveHuma(t, server, http.MethodPost, "/api/job/rerun", fmt.Appendf(nil, `{"job_id":%d}`, job.ID))
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	var rerunResp struct {
		JobID int64 `json:"job_id"`
	}
	testutil.DecodeJSON(t, rr, &rerunResp)
	require.NotEqual(t, job.ID, rerunResp.JobID)
	rerun, err := db.GetJobByID(rerunResp.JobID)
	require.NoError(t, err)
	assert.Equal(t, job.Prompt, rerun.Prompt)
}

func TestGoalEnqueueAcceptsAndPreservesOversizedArtifactPrompt(t *testing.T) {
	server, db, _ := newTestServer(t)
	jobtest.RegisterGoalReviewPi(t, server.configWatcher.Config())
	repo := testutil.NewGitRepo(t)
	jobtest.GoalArtifacts(t, repo.Path())
	marker := "final line from the complete artifact"
	largeArtifact := strings.Repeat("complete intent evidence for review\n", 40000) + marker + "\n"
	specPath := filepath.Join(repo.Path(), "docs/superpowers/specs/feature-design.md")
	require.NoError(t, os.WriteFile(specPath, []byte(largeArtifact), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(repo.Path(), ".roborev.toml"),
		[]byte("review_agent = \"pi\"\ndefault_max_prompt_size = 204800\n"), 0o600))

	job := enqueueViaHTTP(t, server, daemonapi.EnqueueRequest{RepoPath: repo.Path(), ReviewType: "goal", Agent: "pi"})
	stored, err := db.GetJobByID(job.ID)
	require.NoError(t, err)
	snapshot, err := goalreview.ParseSnapshot(stored.Prompt)
	require.NoError(t, err)
	assert.Contains(t, goalreview.BuildPrompt(snapshot), marker)
	assert.Greater(t, len(goalreview.BuildPrompt(snapshot)), config.DefaultMaxPromptSize)
}

func TestGoalEnqueueRejectsUnsafeInputs(t *testing.T) {
	server, _, _ := newTestServer(t)
	repo := testutil.NewGitRepo(t)
	for _, req := range []daemonapi.EnqueueRequest{
		{RepoPath: repo.Path(), ReviewType: "goal", Agent: "test", CustomPrompt: "override"},
		{RepoPath: repo.Path(), ReviewType: "goal", Agent: "test", Agentic: true},
		{RepoPath: repo.Path(), ReviewType: "goal", Agent: "test", GitRef: "HEAD"},
		{RepoPath: repo.Path(), ReviewType: "goal", Agent: "test", Panel: "none"},
		{RepoPath: repo.Path(), Agent: "test", GitRef: "HEAD", SpecFile: new("spec.md")},
	} {
		w := enqueueRaw(t, server, req)
		assert.Equal(t, 400, w.Code, w.Body.String())
	}
}
