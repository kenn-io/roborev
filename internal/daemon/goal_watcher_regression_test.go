package daemon

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/daemon/jobtest"
	"go.kenn.io/roborev/internal/daemon/workerpool"
	"go.kenn.io/roborev/internal/goalreview"
	"go.kenn.io/roborev/internal/prompt"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/listing"
	"go.kenn.io/roborev/internal/testutil"
)

func TestGoalWatchCancellationTracksAutomaticJob(t *testing.T) {
	for _, tc := range []struct {
		name                            string
		automaticStatus, separateStatus string
		wantRetries                     int
	}{
		{"separate canceled", "failed", "canceled", 1},
		{"automatic canceled", "canceled", "failed", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server, db, _ := newTestServer(t)
			repo := testutil.NewGitRepo(t)
			registered, err := db.GetOrCreateRepo(repo.Path())
			require.NoError(t, err)
			snapshot := goalreview.Snapshot{Source: "superpowers", Stage: "spec", Artifacts: []goalreview.Artifact{{Kind: "spec", Path: "spec.md", Content: "# Feature\n"}}}
			opts := storage.EnqueueOpts{RepoID: registered.ID, Agent: "pi", GitRef: snapshot.ID(), ReviewType: "goal", JobType: storage.JobTypeGoalReview, Prompt: goalreview.BuildPrompt(snapshot), PromptPrebuilt: true, Source: "goal_watch"}
			automatic, err := db.EnqueueJob(opts)
			require.NoError(t, err)
			retries := 0
			watcher := newGoalWatcher(goalWatchDeps{
				inspect: func(context.Context, goalCheckout) (goalWatchInput, error) {
					return goalWatchInput{enabled: true, watch: []string{"goal"}, snapshot: snapshot}, nil
				},
				completed: server.goalCompleted, pending: server.goalPending, job: db.GetJobByIDContext, succeeded: server.goalSucceeded,
				enqueue: func(context.Context, goalCheckout, goalreview.Snapshot) (pendingGoal, error) {
					retries++
					return pendingGoal{hash: snapshot.WatchID([]string{"goal"}), id: 1}, nil
				},
			})
			checkout := goalCheckout{root: repo.Path()}
			require.NoError(t, watcher.pollCheckout(t.Context(), checkout))
			old := time.Now().Add(-3 * time.Minute).Format(time.RFC3339)
			_, err = db.ExecContext(t.Context(), `UPDATE review_jobs SET status = ?, enqueued_at = ?, finished_at = ? WHERE id = ?`, tc.automaticStatus, time.Now().Add(-7*time.Minute).Format(time.RFC3339), old, automatic.ID)
			require.NoError(t, err)
			opts.Source = ""
			separate, err := db.EnqueueJob(opts)
			require.NoError(t, err)
			_, err = db.ExecContext(t.Context(), `UPDATE review_jobs SET status = ?, enqueued_at = ?, finished_at = ? WHERE id = ?`, tc.separateStatus, time.Now().Add(-5*time.Minute).Format(time.RFC3339), old, separate.ID)
			require.NoError(t, err)
			require.NoError(t, watcher.pollCheckout(t.Context(), checkout))
			require.Equal(t, tc.wantRetries, retries)
		})
	}
}

func TestGoalWatchWorkerRetriesFailedReview(t *testing.T) {
	tc := newWorkerTestContext(t, 1)
	jobtest.RegisterGoalReviewPi(t, tc.Pool.CfgGetter.Config())
	calls := 0
	tc.Pool.GoalReviewRunner = goalReviewTestRunner(func(context.Context, goalreview.Snapshot, prompt.SnapshotResult) ([]goalreview.Finding, error) {
		calls++
		if calls <= workerpool.MaxRetries+1 {
			return nil, errors.New("provider unavailable")
		}
		return nil, nil
	})
	snapshot := goalreview.Snapshot{Source: "superpowers", Stage: "spec", Artifacts: []goalreview.Artifact{{Kind: "spec", Path: "spec.md", Content: "- [ ] Task\n"}}}
	earlier, err := tc.DB.EnqueueJob(storage.EnqueueOpts{RepoID: tc.Repo.ID, Agent: "pi", GitRef: snapshot.ID(), ReviewType: "goal", JobType: storage.JobTypeGoalReview, Prompt: goalreview.BuildPrompt(snapshot), PromptPrebuilt: true})
	require.NoError(t, err)
	claimed, err := tc.DB.ClaimJob(jobtest.TestWorkerID)
	require.NoError(t, err)
	require.Equal(t, earlier.ID, claimed.ID)
	require.NoError(t, testutil.CompleteReviewFixture(tc.DB, claimed.ID, "pi", claimed.Prompt, "No issues found."))
	snapshot.Artifacts[0].Content = "- [x] Task\n"
	server := &Server{db: tc.DB}
	watcher := newGoalWatcher(goalWatchDeps{
		inspect: func(context.Context, goalCheckout) (goalWatchInput, error) {
			return goalWatchInput{enabled: true, watch: []string{"goal"}, snapshot: snapshot}, nil
		},
		completed: server.goalCompleted, pending: server.goalPending, job: tc.DB.GetJobByIDContext, succeeded: server.goalSucceeded,
		enqueue: func(_ context.Context, _ goalCheckout, s goalreview.Snapshot) (pendingGoal, error) {
			job, err := tc.DB.EnqueueJob(storage.EnqueueOpts{RepoID: tc.Repo.ID, Agent: "pi", GitRef: s.ID(), ReviewType: "goal", JobType: storage.JobTypeGoalReview, Prompt: goalreview.BuildPrompt(s), PromptPrebuilt: true, Source: "goal_watch"})
			if err != nil {
				return pendingGoal{}, err
			}
			return pendingGoal{hash: s.WatchID([]string{"goal"}), id: job.ID}, nil
		},
	})
	checkout := goalCheckout{root: tc.TmpDir}
	pending, err := watcher.deps.enqueue(t.Context(), checkout, snapshot)
	require.NoError(t, err)
	require.NoError(t, watcher.pollCheckout(t.Context(), checkout))
	var failedID int64
	for range workerpool.MaxRetries + 1 {
		job, err := tc.DB.ClaimJob(jobtest.TestWorkerID)
		require.NoError(t, err)
		require.NotNil(t, job)
		failedID = job.ID
		require.Equal(t, pending.id, failedID)
		tc.Pool.ProcessJob(jobtest.TestWorkerID, job)
	}
	tc.assertJobStatus(t, failedID, storage.JobStatusFailed)
	_, err = tc.DB.ExecContext(t.Context(), `UPDATE review_jobs SET finished_at = ? WHERE id = ?`, time.Now().Add(-3*time.Minute).Format(time.RFC3339), failedID)
	require.NoError(t, err)
	require.NoError(t, watcher.pollCheckout(t.Context(), checkout))
	job, err := tc.DB.ClaimJob(jobtest.TestWorkerID)
	require.NoError(t, err)
	require.NotNil(t, job)
	require.NotEqual(t, failedID, job.ID)
	tc.Pool.ProcessJob(jobtest.TestWorkerID, job)
	tc.assertJobStatus(t, job.ID, storage.JobStatusDone)
	require.NoError(t, watcher.pollCheckout(t.Context(), checkout))
	jobs, err := listing.ListJobs(tc.DB, "", "", 0, 0, storage.WithJobType(storage.JobTypeGoalReview))
	require.NoError(t, err)
	require.Len(t, jobs, 3)
}
