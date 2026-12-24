package workerpool

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/daemon/joblog"
	"go.kenn.io/roborev/internal/daemon/jobtest"
	"go.kenn.io/roborev/internal/goalreview"
	"go.kenn.io/roborev/internal/prompt"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/jobcost"
	"go.kenn.io/roborev/internal/tokens"
)

func goalReviewTestRunner(run func(context.Context, goalreview.Snapshot, prompt.SnapshotResult) ([]goalreview.Finding, error)) GoalReviewRunner {
	return func(ctx context.Context, _ agent.Agent, _ string, snapshot goalreview.Snapshot, prepared prompt.SnapshotResult, _ io.Writer) ([]goalreview.Finding, error) {
		return run(ctx, snapshot, prepared)
	}
}

func TestJobEventTypeFallsBackWhenJobMetadataIsUnavailable(t *testing.T) {
	assert.Equal(t, "review.canceled", JobEventType(nil, "canceled"))
}

func TestGoalWorkerRejectsMissingOrChangedFrozenEvidence(t *testing.T) {
	for _, missing := range []bool{false, true} {
		t.Run(fmt.Sprint(missing), func(t *testing.T) {
			c := newWorkerTestContext(t, 1)
			jobtest.RegisterGoalReviewPi(t, c.Pool.CfgGetter.Config())
			reviewInvoked := false
			c.Pool.GoalReviewRunner = goalReviewTestRunner(func(_ context.Context, _ goalreview.Snapshot, _ prompt.SnapshotResult) ([]goalreview.Finding, error) {
				reviewInvoked = true
				return nil, nil
			})
			snapshot := goalreview.Snapshot{Source: "superpowers", Stage: "spec", Artifacts: []goalreview.Artifact{{Kind: "spec", Path: "spec.md", Content: "# Frozen\n"}}}
			prompt := goalreview.BuildPrompt(snapshot)
			if missing {
				prompt = ""
			}
			job, err := c.DB.EnqueueJob(storage.EnqueueOpts{RepoID: c.Repo.ID, GitRef: "incorrect-digest", Agent: "pi", ReviewType: "goal", JobType: storage.JobTypeGoalReview, Prompt: prompt, PromptPrebuilt: true})
			require.NoError(t, err)
			for range MaxRetries + 1 {
				claimed, err := c.DB.ClaimJob(jobtest.TestWorkerID)
				require.NoError(t, err)
				require.NotNil(t, claimed)
				c.Pool.ProcessJob(jobtest.TestWorkerID, claimed)
			}
			failed, err := c.DB.GetJobByID(job.ID)
			require.NoError(t, err)
			assert.Equal(t, storage.JobStatusFailed, failed.Status)
			assert.Contains(t, failed.Error, "frozen")
			assert.False(t, reviewInvoked, "invalid frozen evidence cannot fall through to a schema review")
		})
	}
}

func TestGoalWorkerUpdateInterruptionGuardsSuccessfulCompletion(t *testing.T) {
	c := newWorkerTestContext(t, 1)
	jobtest.RegisterGoalReviewPi(t, c.Pool.CfgGetter.Config())
	snapshot := goalreview.Snapshot{Source: "superpowers", Stage: "spec", Artifacts: []goalreview.Artifact{{Kind: "spec", Path: "spec.md", Content: "# Frozen\n"}}}
	job, err := c.DB.EnqueueJob(storage.EnqueueOpts{
		RepoID: c.Repo.ID, Agent: "pi", GitRef: snapshot.ID(), ReviewType: "goal",
		JobType: storage.JobTypeGoalReview, Prompt: goalreview.BuildPrompt(snapshot), PromptPrebuilt: true,
	})
	require.NoError(t, err)
	claimed, err := c.DB.ClaimJob(jobtest.TestWorkerID)
	require.NoError(t, err)
	require.Equal(t, job.ID, claimed.ID)

	started := make(chan struct{})
	finish := make(chan struct{})
	c.Pool.GoalReviewRunner = goalReviewTestRunner(func(context.Context, goalreview.Snapshot, prompt.SnapshotResult) ([]goalreview.Finding, error) {
		close(started)
		<-finish
		return nil, nil
	})
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.Pool.ProcessJob(jobtest.TestWorkerID, claimed)
	}()
	require.True(t, jobtest.WaitForUpdateSignal(started, jobtest.WorkerStartTimeout), "goal review did not start")
	c.Pool.InterruptJobsForUpdate([]int64{job.ID})
	close(finish)
	require.True(t, jobtest.WaitForUpdateSignal(done, 5*time.Second), "goal review did not unwind")

	stored, err := c.DB.GetJobByID(job.ID)
	require.NoError(t, err)
	assert.Equal(t, storage.JobStatusQueued, stored.Status)
	assert.Zero(t, stored.RetryCount)
	_, err = c.DB.GetReviewByJobID(job.ID)
	assert.Error(t, err, "an update-interrupted result must not be persisted")
}

func TestGoalWorkerFallsBackToMainRepoWhenWorktreeWasRemoved(t *testing.T) {
	c := newWorkerTestContext(t, 1)
	jobtest.RegisterGoalReviewPi(t, c.Pool.CfgGetter.Config())
	snapshot := goalreview.Snapshot{Source: "superpowers", Stage: "spec", Artifacts: []goalreview.Artifact{{Kind: "spec", Path: "spec.md", Content: "# Frozen\n"}}}
	removedWorktree := filepath.Join(t.TempDir(), "removed-worktree")
	require.NoError(t, os.Mkdir(removedWorktree, 0o700))
	require.NoError(t, os.RemoveAll(removedWorktree))
	job, err := c.DB.EnqueueJob(storage.EnqueueOpts{
		RepoID: c.Repo.ID, GitRef: snapshot.ID(), Agent: "pi", ReviewType: "goal",
		JobType: storage.JobTypeGoalReview, Prompt: goalreview.BuildPrompt(snapshot), PromptPrebuilt: true,
		WorktreePath: removedWorktree,
	})
	require.NoError(t, err)
	var runnerRepo string
	c.Pool.GoalReviewRunner = func(_ context.Context, _ agent.Agent, repoPath string, _ goalreview.Snapshot, _ prompt.SnapshotResult, _ io.Writer) ([]goalreview.Finding, error) {
		runnerRepo = repoPath
		return nil, nil
	}
	claimed, err := c.DB.ClaimJob(jobtest.TestWorkerID)
	require.NoError(t, err)
	require.NotNil(t, claimed)
	require.Equal(t, job.ID, claimed.ID)
	c.Pool.processGoalReview(t.Context(), jobtest.TestWorkerID, claimed, c.Pool.CfgGetter.Config())

	completed, err := c.DB.GetJobByID(job.ID)
	require.NoError(t, err)
	assert.Equal(t, storage.JobStatusDone, completed.Status)
	assert.Equal(t, c.Repo.RootPath, runnerRepo)
}

func TestGoalWorkerAcceptsOversizedFrozenPrompt(t *testing.T) {
	c := newWorkerTestContext(t, 1)
	jobtest.RegisterGoalReviewPi(t, c.Pool.CfgGetter.Config())
	c.Pool.CfgGetter.Config().DefaultMaxPromptSize = 1024
	largeContent := strings.Repeat("complete intent evidence\n", 50000) + "last captured requirement\n"
	snapshot := goalreview.Snapshot{Source: "superpowers", Stage: "spec", Artifacts: []goalreview.Artifact{{Kind: "spec", Path: "spec.md", Content: largeContent}}}
	fullPrompt := goalreview.BuildPrompt(snapshot)
	require.Greater(t, len(fullPrompt), 1024)
	job, err := c.DB.EnqueueJob(storage.EnqueueOpts{
		RepoID: c.Repo.ID, Agent: "pi", GitRef: snapshot.ID(), ReviewType: "goal",
		JobType: storage.JobTypeGoalReview, Prompt: fullPrompt, PromptPrebuilt: true,
	})
	require.NoError(t, err)
	c.Pool.GoalReviewRunner = goalReviewTestRunner(func(_ context.Context, _ goalreview.Snapshot, prepared prompt.SnapshotResult) ([]goalreview.Finding, error) {
		complete := prepared.Prompt
		if prepared.FilePath != "" {
			data, readErr := os.ReadFile(prepared.FilePath)
			require.NoError(t, readErr)
			complete = string(data)
		}
		assert.Contains(t, complete, "last captured requirement")
		return nil, nil
	})
	claimed, err := c.DB.ClaimJob(jobtest.TestWorkerID)
	require.NoError(t, err)
	require.NotNil(t, claimed)
	c.Pool.processGoalReview(t.Context(), jobtest.TestWorkerID, claimed, c.Pool.CfgGetter.Config())

	completed, err := c.DB.GetJobByID(job.ID)
	require.NoError(t, err)
	assert.Equal(t, storage.JobStatusDone, completed.Status)
	review, err := c.DB.GetReviewByJobID(job.ID)
	require.NoError(t, err)
	assert.Equal(t, fullPrompt, review.Prompt)
}

func TestGoalWorkerFrozenEvidence(t *testing.T) {
	c := newWorkerTestContext(t, 1)
	c.Pool.CfgGetter.Config().AutoClosePassingReviews = true
	jobtest.RegisterGoalReviewPi(t, c.Pool.CfgGetter.Config())
	jobtest.GoalArtifacts(t, c.TmpDir)
	snapshot := goalreview.Snapshot{Source: "superpowers", Stage: "spec", Artifacts: []goalreview.Artifact{{Kind: "spec", Path: "spec.md", Content: "# Frozen design\n"}}}
	job, err := c.DB.EnqueueJob(storage.EnqueueOpts{RepoID: c.Repo.ID, GitRef: snapshot.ID(), Agent: "pi", ReviewType: "goal", JobType: storage.JobTypeGoalReview, Prompt: goalreview.BuildPrompt(snapshot), PromptPrebuilt: true})
	require.NoError(t, err)
	c.Pool.GoalReviewRunner = goalReviewTestRunner(func(_ context.Context, _ goalreview.Snapshot, _ prompt.SnapshotResult) ([]goalreview.Finding, error) {
		return nil, nil
	})
	require.NoError(t, os.RemoveAll(filepath.Join(c.TmpDir, "docs")))
	subscriberID, events := c.Broadcaster.Subscribe("")
	defer c.Broadcaster.Unsubscribe(subscriberID)
	claimed, err := c.DB.ClaimJob(jobtest.TestWorkerID)
	require.NoError(t, err)
	require.Equal(t, job.ID, claimed.ID)
	c.Pool.ProcessJob(jobtest.TestWorkerID, claimed)
	completed, err := c.DB.GetJobByID(job.ID)
	require.NoError(t, err)
	assert.Equal(t, storage.JobStatusDone, completed.Status)
	review, err := c.DB.GetReviewByJobID(job.ID)
	require.NoError(t, err)
	assert.Contains(t, review.Output, "No issues found.")
	assert.Equal(t, storage.VerdictPass, review.Verdict())
	assert.NotEmpty(t, review.StructuredOutput, "goal findings must retain their structured representation")
	assert.Equal(t, job.Prompt, review.Prompt)
	require.NotEmpty(t, events)
	require.Equal(t, "goal_review.started", (<-events).Type)
	assertCompletionEvents(t, events, job.ID, "goal_review", true)
}

func TestGoalWorkerRecordsUsageAndFindings(t *testing.T) {
	c := newWorkerTestContext(t, 1)
	jobtest.RegisterGoalReviewPi(t, c.Pool.CfgGetter.Config())
	snapshot := goalreview.Snapshot{Source: "superpowers", Stage: "spec", Artifacts: []goalreview.Artifact{{Kind: "spec", Path: "spec.md", Content: "# Feature\n"}}}
	job, err := c.DB.EnqueueJob(storage.EnqueueOpts{RepoID: c.Repo.ID, Agent: "pi", GitRef: snapshot.ID(), JobType: storage.JobTypeGoalReview, ReviewType: "goal", Prompt: goalreview.BuildPrompt(snapshot), PromptPrebuilt: true})
	require.NoError(t, err)
	c.Pool.GoalReviewRunner = func(_ context.Context, _ agent.Agent, _ string, _ goalreview.Snapshot, _ prompt.SnapshotResult, out io.Writer) ([]goalreview.Finding, error) {
		start := `{"type":"message_start","message":{"role":"assistant"}}` + "\n"
		delta := `{"type":"message_update","usage":{"input":100,"output":20},"assistantMessageEvent":{"type":"text_delta","delta":"x"}}` + "\n"
		_, err := io.WriteString(out, start+delta+delta+`{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"Checking goal evidence"}],"usage":{"input":100,"output":20,"cacheRead":10,"cacheWrite":5,"cost":{"total":0.25}}}}`+"\n")
		return []goalreview.Finding{{Severity: "high", Message: "Missing failure behavior", Fix: "Specify the response to invalid input.", Location: goalreview.Location{File: "spec.md", Line: 1}}}, err
	}
	claimed, err := c.DB.ClaimJob(jobtest.TestWorkerID)
	require.NoError(t, err)
	require.NotNil(t, claimed)
	c.Pool.ProcessJob(jobtest.TestWorkerID, claimed)
	logBytes, err := os.ReadFile(joblog.JobLogPath(job.ID))
	require.NoError(t, err)
	assert.Contains(t, string(logBytes), `{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"x"}}`)
	stored, err := c.DB.GetJobByID(job.ID)
	require.NoError(t, err)
	usage := tokens.ParseJSON(stored.TokenUsage)
	require.NotNil(t, usage)
	assert.Equal(t, int64(100), usage.InputTokens)
	assert.Equal(t, int64(20), usage.OutputTokens)
	assert.True(t, usage.HasCost)
	assert.InDelta(t, 0.25, usage.CostUSD, 1e-9)
	spend, err := jobcost.GetBudgetSpend(c.DB, time.Now())
	require.NoError(t, err)
	assert.InDelta(t, 0.25, spend.TotalUSD, 1e-9)
	review, err := c.DB.GetReviewByJobIDWithFindingCounts(job.ID)
	require.NoError(t, err)
	require.NotNil(t, review.Job.FindingCounts)
	assert.Equal(t, 1, review.Job.FindingCounts.High)
	log, err := os.ReadFile(joblog.JobLogPath(job.ID))
	require.NoError(t, err)
	assert.Contains(t, string(log), "Checking goal evidence")
}

func TestGoalWorkerFailsWithoutRerunWhenResultCannotBeStored(t *testing.T) {
	c := newWorkerTestContext(t, 1)
	jobtest.RegisterGoalReviewPi(t, c.Pool.CfgGetter.Config())
	c.Pool.GoalReviewRunner = goalReviewTestRunner(func(context.Context, goalreview.Snapshot, prompt.SnapshotResult) ([]goalreview.Finding, error) {
		return nil, nil
	})
	_, err := c.DB.ExecContext(t.Context(), `CREATE TRIGGER reject_review_insert BEFORE INSERT ON reviews
		BEGIN SELECT RAISE(ABORT, 'database or disk is full'); END`)
	require.NoError(t, err)
	snapshot := goalreview.Snapshot{Source: "superpowers", Stage: "spec", Artifacts: []goalreview.Artifact{{Kind: "spec", Path: "spec.md", Content: "# Frozen\n"}}}
	job, err := c.DB.EnqueueJob(storage.EnqueueOpts{
		RepoID: c.Repo.ID, Agent: "pi", GitRef: snapshot.ID(), ReviewType: "goal",
		JobType: storage.JobTypeGoalReview, Prompt: goalreview.BuildPrompt(snapshot), PromptPrebuilt: true,
	})
	require.NoError(t, err)
	claimed, err := c.DB.ClaimJob(jobtest.TestWorkerID)
	require.NoError(t, err)
	require.Equal(t, job.ID, claimed.ID)

	c.Pool.ProcessJob(jobtest.TestWorkerID, claimed)

	stored := c.assertJobStatus(t, job.ID, storage.JobStatusFailed)
	assert.Zero(t, stored.RetryCount)
	assert.Contains(t, stored.Error, "store goal review: ")
	assert.Contains(t, stored.Error, "database or disk is full")
}

func TestGoalReviewTimeoutFailsOver(t *testing.T) {
	c := newWorkerTestContext(t, 1)
	cfg := c.Pool.CfgGetter.Config()
	jobtest.RegisterGoalReviewPi(t, cfg)
	original, err := agent.Get("claude-code")
	require.NoError(t, err)
	agent.Register(agent.NewClaudeAgent(cfg.PiCmd))
	t.Cleanup(func() { agent.Register(original) })
	cfg.ClaudeCodeCmd = cfg.PiCmd
	require.NoError(t, os.WriteFile(filepath.Join(c.TmpDir, ".roborev.toml"), []byte("job_timeout_minutes = 2\n"), 0o600))
	snapshot := goalreview.Snapshot{Source: "superpowers", Stage: "spec", Artifacts: []goalreview.Artifact{{Kind: "spec", Path: "spec.md", Content: "# Frozen\n"}}}
	_, err = c.DB.EnqueueJob(storage.EnqueueOpts{RepoID: c.Repo.ID, Agent: "pi", BackupAgent: "claude-code", GitRef: snapshot.ID(), ReviewType: "goal", JobType: storage.JobTypeGoalReview, Prompt: goalreview.BuildPrompt(snapshot), PromptPrebuilt: true})
	require.NoError(t, err)
	calls := 0
	c.Pool.GoalReviewRunner = goalReviewTestRunner(func(ctx context.Context, _ goalreview.Snapshot, _ prompt.SnapshotResult) ([]goalreview.Finding, error) {
		calls++
		<-ctx.Done()
		return nil, &goalreview.ExecutionError{Err: errors.New("signal: killed")}
	})
	claimed, err := c.DB.ClaimJob(jobtest.TestWorkerID)
	require.NoError(t, err)
	assertTimeoutFailsOver(t, c, claimed, "claude-code", &calls)
}

func TestGoalReviewSuccessClearsSignInNeeded(t *testing.T) {
	c := newWorkerTestContext(t, 1)
	jobtest.RegisterGoalReviewPi(t, c.Pool.CfgGetter.Config())
	agent.MarkSignInNeeded("pi", "pi")
	t.Cleanup(func() { agent.ClearSignInNeeded("pi") })
	snapshot := goalreview.Snapshot{Source: "superpowers", Stage: "spec", Artifacts: []goalreview.Artifact{{Kind: "spec", Path: "spec.md", Content: "# Feature\n"}}}
	_, err := c.DB.EnqueueJob(storage.EnqueueOpts{RepoID: c.Repo.ID, Agent: "pi", GitRef: snapshot.ID(), JobType: storage.JobTypeGoalReview, ReviewType: "goal", Prompt: goalreview.BuildPrompt(snapshot), PromptPrebuilt: true})
	require.NoError(t, err)
	c.Pool.GoalReviewRunner = func(context.Context, agent.Agent, string, goalreview.Snapshot, prompt.SnapshotResult, io.Writer) ([]goalreview.Finding, error) {
		return nil, nil
	}
	claimed, err := c.DB.ClaimJob(jobtest.TestWorkerID)
	require.NoError(t, err)
	require.NotNil(t, claimed)
	c.Pool.ProcessJob(jobtest.TestWorkerID, claimed)
	assert.False(t, agent.SignInNeeded("pi"))
}
