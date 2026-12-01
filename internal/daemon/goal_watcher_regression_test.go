package daemon

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/roborev/internal/goalreview"
	"go.kenn.io/roborev/internal/prompt"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

func TestReviewStartupPendingAfterEarlierEquivalentSuccess(t *testing.T) {
	s, db, _ := newTestServer(t)
	repo := testutil.NewGitRepo(t)
	registered, err := db.GetOrCreateRepo(repo.Path())
	require.NoError(t, err)
	a := goalreview.Snapshot{Source: "superpowers", Stage: "spec", Artifacts: []goalreview.Artifact{{Kind: "spec", Path: "spec.md", Content: "- [ ] Task\n"}}}
	b := a
	b.Artifacts = append([]goalreview.Artifact(nil), a.Artifacts...)
	b.Artifacts[0].Content = "- [x] Task\n"
	opts := storage.EnqueueOpts{RepoID: registered.ID, Agent: "pi", GitRef: a.ID(), ReviewType: "goal", JobType: storage.JobTypeGoalReview, Prompt: goalreview.BuildPrompt(a), PromptPrebuilt: true}
	completed, err := db.EnqueueJob(opts)
	require.NoError(t, err)
	claimed, err := db.ClaimJob("worker")
	require.NoError(t, err)
	require.Equal(t, completed.ID, claimed.ID)
	require.NoError(t, testutil.CompleteReviewFixture(db, claimed.ID, "pi", claimed.Prompt, "No issues found."))
	opts.GitRef = b.ID()
	opts.Prompt = goalreview.BuildPrompt(b)
	opts.Source = "goal_watch"
	pending, err := db.EnqueueJob(opts)
	require.NoError(t, err)
	count := 0
	w := newGoalWatcher(goalWatchDeps{
		inspect: func(context.Context, goalCheckout) (goalWatchInput, error) {
			return goalWatchInput{enabled: true, watch: []string{"goal"}, snapshot: b}, nil
		},
		completed: s.goalCompleted, pending: s.goalPending, job: db.GetJobByIDContext, succeeded: s.goalSucceeded,
		enqueue: func(context.Context, goalCheckout, goalreview.Snapshot) (pendingGoal, error) {
			count++
			return pendingGoal{hash: b.WatchID([]string{"goal"}), ref: b.ID()}, nil
		},
	})
	require.NoError(t, w.pollCheckout(t.Context(), goalCheckout{root: repo.Path()}))
	claimed, err = db.ClaimJob("worker")
	require.NoError(t, err)
	require.Equal(t, pending.ID, claimed.ID)
	_, err = db.FailJob(pending.ID, "worker", "provider down")
	require.NoError(t, err)
	_, err = db.Exec(`UPDATE review_jobs SET finished_at = ? WHERE id = ?`, time.Now().Add(-3*time.Minute).Format(time.RFC3339), pending.ID)
	require.NoError(t, err)
	require.NoError(t, w.pollCheckout(t.Context(), goalCheckout{root: repo.Path()}))
	require.Equal(t, 1, count, "pending automatic review must retry after failure")
}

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
					return pendingGoal{hash: snapshot.WatchID([]string{"goal"}), ref: snapshot.ID()}, nil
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
	registerGoalReviewPi(t, tc.Pool.cfgGetter.Config())
	calls := 0
	tc.Pool.goalReviewRunner = goalReviewTestRunner(func(context.Context, goalreview.Snapshot, prompt.SnapshotResult) ([]goalreview.Finding, error) {
		calls++
		if calls <= maxRetries+1 {
			return nil, errors.New("provider unavailable")
		}
		return nil, nil
	})
	snapshot := goalreview.Snapshot{Source: "superpowers", Stage: "spec", Artifacts: []goalreview.Artifact{{Kind: "spec", Path: "spec.md", Content: "# Feature\n"}}}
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
			return pendingGoal{hash: s.WatchID([]string{"goal"}), ref: s.ID(), id: job.ID}, nil
		},
	})
	checkout := goalCheckout{root: tc.TmpDir}
	require.NoError(t, watcher.pollCheckout(t.Context(), checkout))
	var failedID int64
	for range maxRetries + 1 {
		job, err := tc.DB.ClaimJob(testWorkerID)
		require.NoError(t, err)
		require.NotNil(t, job)
		failedID = job.ID
		tc.Pool.processJob(testWorkerID, job)
	}
	tc.assertJobStatus(t, failedID, storage.JobStatusFailed)
	_, err := tc.DB.ExecContext(t.Context(), `UPDATE review_jobs SET finished_at = ? WHERE id = ?`, time.Now().Add(-3*time.Minute).Format(time.RFC3339), failedID)
	require.NoError(t, err)
	require.NoError(t, watcher.pollCheckout(t.Context(), checkout))
	job, err := tc.DB.ClaimJob(testWorkerID)
	require.NoError(t, err)
	require.NotNil(t, job)
	require.NotEqual(t, failedID, job.ID)
	tc.Pool.processJob(testWorkerID, job)
	tc.assertJobStatus(t, job.ID, storage.JobStatusDone)
	require.NoError(t, watcher.pollCheckout(t.Context(), checkout))
	jobs, err := tc.DB.ListJobs("", "", 0, 0, storage.WithJobType(storage.JobTypeGoalReview))
	require.NoError(t, err)
	require.Len(t, jobs, 2)
}
