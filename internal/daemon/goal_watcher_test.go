package daemon

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/goalreview"
	"go.kenn.io/roborev/internal/kata"
	"go.kenn.io/roborev/internal/prompt"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

func canonicalGoalCheckoutPaths(t *testing.T, paths []string) []string {
	t.Helper()
	canonical := make([]string, len(paths))
	for i, path := range paths {
		resolved, err := filepath.EvalSymlinks(path)
		require.NoError(t, err)
		canonical[i] = resolved
	}
	return canonical
}

func goalCheckoutPaths(checkouts []goalCheckout) []string {
	paths := make([]string, len(checkouts))
	for i, checkout := range checkouts {
		paths[i] = checkout.root
	}
	return paths
}

func TestGoalWatchCoalescesAndRetries(t *testing.T) {
	root := "checkout"
	snapshot := goalreview.Snapshot{Source: "superpowers", Stage: "spec", Artifacts: []goalreview.Artifact{{Kind: "spec", Path: "spec.md", Content: "# Feature\n"}}}
	pending := false
	var pendingHash string
	admitted := 0
	enqueueErr := errors.New("queue unavailable")
	captureErr := error(nil)
	enabled := true
	var reported []error
	watcher := newGoalWatcher(goalWatchDeps{
		checkouts: func(context.Context) ([]goalCheckout, error) {
			return []goalCheckout{{root: root, configRoot: root}}, nil
		},
		inspect: func(context.Context, goalCheckout) (goalWatchInput, error) {
			return goalWatchInput{enabled: enabled, watch: []string{"goal", "kata_graph"}, snapshot: snapshot}, captureErr
		},
		completed: func(string, []string) (string, error) { return "", nil },
		pending: func(string, []string) ([]pendingGoal, error) {
			if pending {
				return []pendingGoal{{hash: pendingHash}}, nil
			}
			return nil, nil
		},
		enqueue: func(_ context.Context, _ goalCheckout, admittedSnapshot goalreview.Snapshot) (pendingGoal, error) {
			if enqueueErr != nil {
				return pendingGoal{}, enqueueErr
			}
			admitted++
			pending = true
			pendingHash = admittedSnapshot.WatchID([]string{"goal", "kata_graph"})
			return pendingGoal{hash: pendingHash}, nil
		},
		report: func(_ string, err error) { reported = append(reported, err) },
	})
	watcher.poll(t.Context())
	assert.Zero(t, admitted)
	require.Len(t, reported, 1)
	enqueueErr = nil
	watcher.poll(t.Context())
	assert.Equal(t, 1, admitted)
	snapshot.Artifacts[0].Content += "More requirements\n"
	watcher.poll(t.Context())
	assert.Equal(t, 1, admitted)
	pending = false
	watcher.poll(t.Context())
	assert.Equal(t, 2, admitted)
	pending = false
	captureErr = errors.New("ambiguous history")
	watcher.poll(t.Context())
	assert.Equal(t, 2, admitted)
	captureErr = nil
	watcher.poll(t.Context())
	assert.Equal(t, 2, admitted)
	enabled = false
	watcher.poll(t.Context())
	assert.Empty(t, watcher.fingerprints)
}

func TestGoalWatchDoesNotEnqueueSnapshotAlreadyPendingAtStartup(t *testing.T) {
	root := "checkout"
	snapshot := goalreview.Snapshot{Source: "superpowers", Stage: "spec", Artifacts: []goalreview.Artifact{{Kind: "spec", Path: "spec.md", Content: "# Feature\n"}}}
	pending := true
	pendingHash := snapshot.WatchID([]string{"goal"})
	enqueued := 0
	watcher := newGoalWatcher(goalWatchDeps{
		checkouts: func(context.Context) ([]goalCheckout, error) {
			return []goalCheckout{{root: root, configRoot: root}}, nil
		},
		inspect: func(context.Context, goalCheckout) (goalWatchInput, error) {
			return goalWatchInput{enabled: true, watch: []string{"goal"}, snapshot: snapshot}, nil
		},
		completed: func(string, []string) (string, error) { return "", nil },
		pending: func(string, []string) ([]pendingGoal, error) {
			if pending {
				return []pendingGoal{{hash: pendingHash}}, nil
			}
			return nil, nil
		},
		enqueue: func(_ context.Context, _ goalCheckout, enqueuedSnapshot goalreview.Snapshot) (pendingGoal, error) {
			enqueued++
			return pendingGoal{hash: enqueuedSnapshot.WatchID([]string{"goal"})}, nil
		},
		report: func(string, error) {},
	})

	watcher.poll(t.Context())
	assert.Zero(t, enqueued)
	snapshot.Artifacts[0].Content += "Changed while the first review is pending\n"
	watcher.poll(t.Context())
	assert.Zero(t, enqueued, "a changed snapshot waits for the pending review")
	pending = false
	watcher.poll(t.Context())
	assert.Equal(t, 1, enqueued, "the changed snapshot should be reviewed after the pending one finishes")
}

func TestGoalWatchDoesNotRepeatCompletedSnapshotAfterRestart(t *testing.T) {
	server, db, _ := newTestServer(t)
	repo := testutil.NewGitRepo(t)
	registered, err := db.GetOrCreateRepo(repo.Path())
	require.NoError(t, err)
	snapshot := goalreview.Snapshot{Source: "superpowers", Stage: "spec", Artifacts: []goalreview.Artifact{{Kind: "spec", Path: "spec.md", Content: "# Feature\n"}}}
	deps := goalWatchDeps{
		checkouts: func(context.Context) ([]goalCheckout, error) {
			return []goalCheckout{{root: repo.Path(), configRoot: repo.Path()}}, nil
		},
		inspect: func(context.Context, goalCheckout) (goalWatchInput, error) {
			return goalWatchInput{enabled: true, watch: []string{"goal"}, snapshot: snapshot}, nil
		},
		pending:   server.goalPending,
		completed: server.goalCompleted,
		enqueue: func(_ context.Context, _ goalCheckout, snapshot goalreview.Snapshot) (pendingGoal, error) {
			_, err := db.EnqueueJob(storage.EnqueueOpts{
				RepoID: registered.ID, Agent: "pi", GitRef: snapshot.ID(), ReviewType: "goal",
				JobType: storage.JobTypeGoalReview, Prompt: goalreview.BuildPrompt(snapshot), PromptPrebuilt: true,
			})
			return pendingGoal{hash: snapshot.WatchID([]string{"goal"})}, err
		},
		report: func(_ string, err error) { require.NoError(t, err) },
	}
	newGoalWatcher(deps).poll(t.Context())
	job, err := db.ClaimJob("worker")
	require.NoError(t, err)
	require.NotNil(t, job)
	require.NoError(t, testutil.CompleteReviewFixture(db, job.ID, "pi", job.Prompt, "No issues found."))

	watcher := newGoalWatcher(deps)
	watcher.poll(t.Context())
	jobs, err := db.ListJobs("", "", 0, 0, storage.WithJobType(storage.JobTypeGoalReview))
	require.NoError(t, err)
	assert.Len(t, jobs, 1, "restarting must not review unchanged completed evidence again")
	snapshot.Artifacts[0].Content += "New requirement\n"
	watcher.poll(t.Context())
	jobs, err = db.ListJobs("queued", "", 0, 0, storage.WithJobType(storage.JobTypeGoalReview))
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	assert.Equal(t, snapshot.ID(), jobs[0].GitRef, "changed evidence still needs review")
}

func TestGoalWatchReportsErrorAgainOnlyAfterRecovery(t *testing.T) {
	for _, stage := range []string{"checkouts", "inspect", "pending", "enqueue"} {
		t.Run(stage, func(t *testing.T) {
			failure := errors.New("service unavailable")
			var reported []error
			deps := goalWatchDeps{
				checkouts: func(context.Context) ([]goalCheckout, error) {
					if stage == "checkouts" && failure != nil {
						return nil, failure
					}
					return []goalCheckout{{root: "checkout"}}, nil
				},
				inspect: func(context.Context, goalCheckout) (goalWatchInput, error) {
					input := goalWatchInput{enabled: true, watch: []string{"goal"}, snapshot: goalreview.Snapshot{Source: "superpowers"}}
					if stage == "inspect" {
						return input, failure
					}
					return input, nil
				},
				completed: func(string, []string) (string, error) { return "", nil },
				pending: func(string, []string) ([]pendingGoal, error) {
					if stage == "pending" {
						return nil, failure
					}
					return nil, nil
				},
				enqueue: func(context.Context, goalCheckout, goalreview.Snapshot) (pendingGoal, error) {
					if stage == "enqueue" {
						return pendingGoal{}, failure
					}
					return pendingGoal{}, nil
				},
				report: func(_ string, err error) { reported = append(reported, err) },
			}
			watcher := newGoalWatcher(deps)
			watcher.poll(t.Context())
			watcher.poll(t.Context())
			assert.Len(t, reported, 1)
			failure = nil
			watcher.poll(t.Context())
			failure = errors.New("service unavailable")
			watcher.poll(t.Context())
			watcher.poll(t.Context())
			assert.Len(t, reported, 2)
		})
	}
}

func TestGoalWatchSkipsDiscoveryWhenDisabled(t *testing.T) {
	for _, contents := range []string{"", "[goal_review]\nenabled = false\nwatch = [\"goal\"]\n", "[goal_review]\nenabled = true\nwatch = []\n"} {
		t.Run(contents, func(t *testing.T) {
			server, db, _ := newTestServer(t)
			root := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(root, ".roborev.toml"), []byte(contents), 0o600))
			_, err := db.GetOrCreateRepo(root)
			require.NoError(t, err)
			roots, err := server.goalCheckouts(t.Context())
			require.NoError(t, err)
			assert.Empty(t, roots)
			assert.Empty(t, server.errorLog.Recent(), "disabled repositories must not run git discovery")
		})
	}
}

func TestGoalWatchWaitsForAutoDiscoveredSpec(t *testing.T) {
	server, db, _ := newTestServer(t)
	registerGoalReviewPi(t, server.configWatcher.Config())
	repo := testutil.NewGitRepo(t)
	repo.CommitFile(".roborev.toml", "review_agent = \"pi\"\n[goal_review]\nenabled = true\nwatch = [\"goal\"]\n", "configure watcher")
	_, err := db.GetOrCreateRepo(repo.Path())
	require.NoError(t, err)
	watcher := server.newGoalWatcher()
	watcher.poll(t.Context())
	assert.Empty(t, server.errorLog.Recent(), "no auto-discovered spec means the watcher is idle")
	jobs, err := db.ListJobs("", "", 0, 0, storage.WithJobType(storage.JobTypeGoalReview))
	require.NoError(t, err)
	assert.Empty(t, jobs)
	manual, err := server.enqueueGoalReview(t.Context(), EnqueueRequest{RepoPath: repo.Path()})
	require.NoError(t, err)
	assert.Equal(t, 400, manual.Status, "manual review still needs a spec")
	goalArtifacts(t, repo.Path())
	watcher.poll(t.Context())
	jobs, err = db.ListJobs("queued", "", 0, 0, storage.WithJobType(storage.JobTypeGoalReview))
	require.NoError(t, err)
	assert.Len(t, jobs, 1)
}

func TestGoalWatchEnqueuesInspectedSnapshot(t *testing.T) {
	server, db, _ := newTestServer(t)
	registerGoalReviewPi(t, server.configWatcher.Config())
	repo := testutil.NewGitRepo(t)
	repo.CommitFile(".roborev.toml", "review_agent = \"pi\"\n[goal_review]\nenabled = true\nwatch = [\"goal\"]\n", "configure watcher")
	goalArtifacts(t, repo.Path())
	_, err := db.GetOrCreateRepo(repo.Path())
	require.NoError(t, err)
	watcher := server.newGoalWatcher()
	enqueue := watcher.deps.enqueue
	watcher.deps.enqueue = func(ctx context.Context, checkout goalCheckout, snapshot goalreview.Snapshot) (pendingGoal, error) {
		require.NoError(t, os.WriteFile(filepath.Join(repo.Path(), "docs/superpowers/specs/feature-design.md"), []byte("# Changed after inspection\n"), 0o600))
		return enqueue(ctx, checkout, snapshot)
	}
	watcher.poll(t.Context())
	jobs, err := db.ListJobs("queued", "", 0, 0, storage.WithJobType(storage.JobTypeGoalReview))
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	snapshot, err := goalreview.ParseSnapshot(jobs[0].Prompt)
	require.NoError(t, err)
	require.Contains(t, snapshot.Artifacts, goalreview.Artifact{Kind: "spec", Path: "docs/superpowers/specs/feature-design.md", Content: "# Feature\n"})
}

func TestGoalPendingReturnsFrozenSnapshotWatchID(t *testing.T) {
	server, db, _ := newTestServer(t)
	repo := testutil.NewGitRepo(t)
	registered, err := db.GetOrCreateRepo(repo.Path())
	require.NoError(t, err)
	snapshot := goalreview.Snapshot{Source: "superpowers", Stage: "spec", Artifacts: []goalreview.Artifact{{Kind: "spec", Path: "spec.md", Content: "# Frozen\n"}}}
	_, err = db.EnqueueJob(storage.EnqueueOpts{
		RepoID: registered.ID, Agent: "pi", GitRef: snapshot.ID(), ReviewType: "goal",
		JobType: storage.JobTypeGoalReview, Prompt: goalreview.BuildPrompt(snapshot), PromptPrebuilt: true,
	})
	require.NoError(t, err)
	_, err = db.EnqueueJob(storage.EnqueueOpts{
		RepoID: registered.ID, Agent: "pi", GitRef: "hypothetical", ReviewType: "goal",
		JobType: storage.JobTypeGoalReview, Prompt: "Candidate evidence", PromptPrebuilt: true, Source: "goal_gate",
	})
	require.NoError(t, err)

	pending, err := server.goalPending(repo.Path(), []string{"goal"})
	require.NoError(t, err)
	assert.Equal(t, []pendingGoal{{hash: snapshot.WatchID([]string{"goal"})}}, pending)
}

func TestGoalWatchInspectUsesCallerContextWithoutAddingDeadline(t *testing.T) {
	deadlineAdded := false
	watcher := newGoalWatcher(goalWatchDeps{
		checkouts: func(context.Context) ([]goalCheckout, error) {
			return []goalCheckout{{root: "checkout"}}, nil
		},
		inspect: func(ctx context.Context, _ goalCheckout) (goalWatchInput, error) {
			_, deadlineAdded = ctx.Deadline()
			return goalWatchInput{}, nil
		},
		completed: func(string, []string) (string, error) { return "", nil },
		pending:   func(string, []string) ([]pendingGoal, error) { return nil, nil },
		enqueue: func(context.Context, goalCheckout, goalreview.Snapshot) (pendingGoal, error) {
			return pendingGoal{}, nil
		},
		report: func(string, error) {},
	})

	watcher.poll(t.Context())
	assert.False(t, deadlineAdded, "inspection should run until the watcher is canceled")
}

func TestGoalWatchDiscoversWorktreesDespiteInvalidRepo(t *testing.T) {
	server, db, _ := newTestServer(t)
	invalid := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(invalid, ".roborev.toml"), []byte("[goal_review]\nenabled = true\nwatch = [\"goal\"]\n"), 0o600))
	_, err := db.GetOrCreateRepo(invalid)
	require.NoError(t, err)
	repo := testutil.NewGitRepo(t)
	repo.CommitFile(".roborev.toml", "[goal_review]\nenabled = true\nwatch = [\"goal\"]\n", "configure watcher")
	_, err = db.GetOrCreateRepo(repo.Path())
	require.NoError(t, err)
	repo.RunGit("commit", "--allow-empty", "-m", "Initial test commit")
	linked := filepath.Join(t.TempDir(), "linked")
	repo.RunGit("worktree", "add", "--detach", linked)
	roots, err := server.goalCheckouts(t.Context())
	require.NoError(t, err)
	var discovered []string
	for _, checkout := range roots {
		if checkout.err == nil {
			discovered = append(discovered, checkout.root)
		}
	}
	assert.ElementsMatch(t,
		canonicalGoalCheckoutPaths(t, []string{repo.Path(), linked}),
		canonicalGoalCheckoutPaths(t, discovered),
	)
	watcher := server.newGoalWatcher()
	watcher.poll(t.Context())
	watcher.poll(t.Context())
	require.Len(t, server.errorLog.Recent(), 1, "a persistent git discovery error should be reported once")
	assert.Contains(t, server.errorLog.Recent()[0].Message, "list goal review checkouts")
}

func TestGoalWatchUsesRegisteredCheckoutConfig(t *testing.T) {
	server, db, _ := newTestServer(t)
	registerGoalReviewPi(t, server.configWatcher.Config())
	repo := testutil.NewGitRepo(t)
	repo.CommitFile(".roborev.toml", "review_agent = \"pi\"\n[goal_review]\nenabled = true\nwatch = [\"goal\"]\n", "configure automatic goal review")
	linked := filepath.Join(t.TempDir(), "linked")
	repo.RunGit("worktree", "add", "--detach", linked)
	goalArtifacts(t, repo.Path())
	goalArtifacts(t, linked)
	linkedSpec := filepath.Join(linked, "docs/superpowers/specs/feature-design.md")
	require.NoError(t, os.WriteFile(linkedSpec, []byte("# Linked checkout feature\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(linked, ".roborev.toml"),
		[]byte("review_agent = \"untrusted-agent\"\n[goal_review]\nenabled = false\nwatch = [\"goal\"]\n"), 0o600))
	_, err := db.GetOrCreateRepo(repo.Path())
	require.NoError(t, err)

	subscriberID, events := server.broadcaster.Subscribe("")
	defer server.broadcaster.Unsubscribe(subscriberID)
	ctx, cancel := context.WithCancel(t.Context())
	server.startGoalWatcher(ctx)
	t.Cleanup(func() {
		cancel()
		server.stopGoalWatcher()
	})

	rootQueued, linkedQueued := false, false
	var watchErr error
	timedOut := false
	// The initial poll launches git and Kata subprocesses before persisting each job.
	timer := time.NewTimer(10 * time.Second)
	defer timer.Stop()
	for (!rootQueued || !linkedQueued) && watchErr == nil && !timedOut {
		select {
		case event := <-events:
			if event.Type == "goal_review.watch_error" {
				watchErr = errors.New(event.Error)
				continue
			}
			if event.Type != "goal_review.enqueued" {
				continue
			}
			if event.WorktreePath == "" {
				rootQueued = true
				continue
			}
			resolved, err := filepath.EvalSymlinks(event.WorktreePath)
			require.NoError(t, err)
			linkedResolved, err := filepath.EvalSymlinks(linked)
			require.NoError(t, err)
			linkedQueued = resolved == linkedResolved
		case <-timer.C:
			timedOut = true
		}
	}
	require.NoError(t, watchErr, "watcher must ignore linked-checkout config")
	assert.False(t, timedOut)
	assert.True(t, rootQueued)
	assert.True(t, linkedQueued)

	jobs, err := db.ListJobs("queued", "", 0, 0, storage.WithJobType(storage.JobTypeGoalReview))
	require.NoError(t, err)
	require.Len(t, jobs, 2)
	for _, job := range jobs {
		assert.Equal(t, "pi", job.Agent)
	}
}

func TestGoalWatchStopJoinsActivePoll(t *testing.T) {
	server, _, _ := newTestServer(t)
	ctx, cancel := context.WithCancel(t.Context())
	server.startGoalWatcher(ctx)
	server.goalWatchMu.Lock()
	done := server.goalWatchDone
	server.goalWatchMu.Unlock()
	cancel()
	stopped := make(chan struct{})
	go func() { server.stopGoalWatcher(); close(stopped) }()
	require.Eventually(t, func() bool {
		select {
		case <-stopped:
			return true
		default:
			return false
		}
	}, 5*time.Second, time.Millisecond)
	joined := false
	select {
	case <-done:
		joined = true
	default:
	}
	assert.True(t, joined, "stop must join the polling goroutine")
	assert.Nil(t, server.goalWatchCancel)
}

func TestGoalWatchStagesAndCheckboxes(t *testing.T) {
	snapshot := goalreview.Snapshot{Source: "superpowers", Stage: "spec", Artifacts: []goalreview.Artifact{{Kind: "spec", Path: "spec.md", Content: "# Feature\n"}}}
	roots := []goalCheckout{{root: "main", configRoot: "main"}, {root: "linked", configRoot: "main"}}
	calls := map[string]int{}
	watcher := newGoalWatcher(goalWatchDeps{
		checkouts: func(context.Context) ([]goalCheckout, error) { return roots, nil },
		inspect: func(context.Context, goalCheckout) (goalWatchInput, error) {
			return goalWatchInput{enabled: true, watch: []string{"goal"}, snapshot: snapshot}, nil
		},
		completed: func(string, []string) (string, error) { return "", nil },
		pending:   func(string, []string) ([]pendingGoal, error) { return nil, nil },
		enqueue: func(_ context.Context, checkout goalCheckout, s goalreview.Snapshot) (pendingGoal, error) {
			calls[checkout.root]++
			return pendingGoal{hash: s.WatchID([]string{"goal"})}, nil
		},
		report: func(string, error) {},
	})
	watcher.poll(t.Context())
	assert.Equal(t, map[string]int{"main": 1, "linked": 1}, calls)
	snapshot.Stage = "plan"
	snapshot.Artifacts = append(snapshot.Artifacts, goalreview.Artifact{Kind: "plan", Path: "plan.md", Content: "**Goal:** Feature\n### Task 1: Work\n- [ ] Test\n"})
	watcher.poll(t.Context())
	assert.Equal(t, map[string]int{"main": 2, "linked": 2}, calls)
	snapshot.Artifacts[1].Content = "**Goal:** Feature\n### Task 1: Work\n- [x] Test\n"
	watcher.poll(t.Context())
	assert.Equal(t, map[string]int{"main": 2, "linked": 2}, calls)
	roots = roots[:1]
	watcher.poll(t.Context())
	assert.NotContains(t, watcher.fingerprints, "linked")
}

func TestGoalWatchSelectedComponents(t *testing.T) {
	for _, watch := range [][]string{{"goal"}, {"kata_graph"}, {}} {
		t.Run(strings.Join(watch, "+"), func(t *testing.T) {
			snapshot := goalreview.Snapshot{Source: "superpowers", Stage: "spec", Artifacts: []goalreview.Artifact{{Kind: "spec", Path: "spec.md", Content: "# Feature\n"}}}
			calls := 0
			watcher := newGoalWatcher(goalWatchDeps{
				checkouts: func(context.Context) ([]goalCheckout, error) {
					return []goalCheckout{{root: "checkout", configRoot: "registered"}}, nil
				},
				inspect: func(context.Context, goalCheckout) (goalWatchInput, error) {
					return goalWatchInput{enabled: true, watch: watch, snapshot: snapshot}, nil
				},
				completed: func(string, []string) (string, error) { return "", nil },
				pending:   func(string, []string) ([]pendingGoal, error) { return nil, nil },
				enqueue: func(_ context.Context, _ goalCheckout, s goalreview.Snapshot) (pendingGoal, error) {
					calls++
					return pendingGoal{hash: s.WatchID(watch)}, nil
				},
				report: func(string, error) {},
			})
			watcher.poll(t.Context())
			initial := 0
			if len(watch) != 0 {
				initial = 1
			}
			assert.Equal(t, initial, calls)
			snapshot.Artifacts[0].Content += "Additional requirement\n"
			watcher.poll(t.Context())
			afterArtifact := initial
			if slices.Contains(watch, "goal") {
				afterArtifact++
			}
			assert.Equal(t, afterArtifact, calls)
			snapshot.Project = "project"
			snapshot.Issues = []kata.Issue{{ShortID: "aaaa", Title: "Task", Body: "Requirement", Status: "open"}}
			watcher.poll(t.Context())
			afterGraph := afterArtifact
			if slices.Contains(watch, "kata_graph") {
				afterGraph++
			}
			assert.Equal(t, afterGraph, calls)
		})
	}
}

func TestGoalWatchSkipsBareRepositoryAndKeepsLinkedCheckout(t *testing.T) {
	server, db, _ := newTestServer(t)
	repo := testutil.NewGitRepo(t)
	repo.RunGit("commit", "--allow-empty", "-m", "Initial test commit")
	bare := filepath.Join(t.TempDir(), "bare.git")
	repo.RunGit("clone", "--bare", repo.Path(), bare)
	require.NoError(t, os.WriteFile(filepath.Join(bare, ".roborev.toml"), []byte("[goal_review]\nenabled = true\nwatch = [\"goal\"]\n"), 0o600))
	linked := filepath.Join(t.TempDir(), "linked")
	repo.RunGit("-C", bare, "worktree", "add", "--detach", linked)
	_, err := db.GetOrCreateRepo(bare)
	require.NoError(t, err)
	roots, err := server.goalCheckouts(t.Context())
	require.NoError(t, err)
	assert.Equal(
		t,
		canonicalGoalCheckoutPaths(t, []string{linked}),
		canonicalGoalCheckoutPaths(t, goalCheckoutPaths(roots)),
	)
}

func TestGoalWatchRetriesFailedSnapshot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		snapshot := goalreview.Snapshot{Source: "superpowers", Stage: "spec", Artifacts: []goalreview.Artifact{{Kind: "spec", Path: "spec.md", Content: "# Feature\n"}}}
		var job *storage.ReviewJob
		count := 0
		w := newGoalWatcher(goalWatchDeps{
			inspect: func(context.Context, goalCheckout) (goalWatchInput, error) {
				return goalWatchInput{enabled: true, watch: []string{"goal"}, snapshot: snapshot}, nil
			},
			completed: func(string, []string) (string, error) { return "", nil },
			pending:   func(string, []string) ([]pendingGoal, error) { return nil, nil },
			latest:    func(string, string) (*storage.ReviewJob, error) { return job, nil },
			report:    func(string, error) {},
			enqueue: func(_ context.Context, _ goalCheckout, s goalreview.Snapshot) (pendingGoal, error) {
				count++
				job = &storage.ReviewJob{Status: storage.JobStatusQueued}
				return pendingGoal{hash: s.WatchID([]string{"goal"}), ref: s.ID()}, nil
			},
		})
		poll := func() { require.NoError(t, w.pollCheckout(t.Context(), goalCheckout{root: "checkout"})) }
		poll()
		require.Equal(t, 1, count)
		for attempt, delay := range []time.Duration{2 * time.Minute, 4 * time.Minute} {
			now := time.Now()
			job.Status = storage.JobStatusFailed
			job.FinishedAt = &now
			time.Sleep(delay - time.Second)
			poll()
			assert.Equal(t, attempt+1, count)
			time.Sleep(time.Second)
			poll()
			assert.Equal(t, attempt+2, count)
		}
		now := time.Now()
		job.Status = storage.JobStatusFailed
		job.FinishedAt = &now
		time.Sleep(8 * time.Minute)
		poll()
		assert.Equal(t, 3, count)
	})
}

func TestGoalWatchPendingStartupAndTerminalStates(t *testing.T) {
	for _, status := range []storage.JobStatus{storage.JobStatusQueued, storage.JobStatusRunning, storage.JobStatusDone, storage.JobStatusCanceled} {
		t.Run(string(status), func(t *testing.T) {
			snapshot := goalreview.Snapshot{Source: "superpowers", Stage: "spec"}
			pending := []pendingGoal{{hash: snapshot.WatchID([]string{"goal"}), ref: snapshot.ID()}}
			job := &storage.ReviewJob{Status: status}
			enqueued := 0
			w := newGoalWatcher(goalWatchDeps{
				inspect: func(context.Context, goalCheckout) (goalWatchInput, error) {
					return goalWatchInput{enabled: true, watch: []string{"goal"}, snapshot: snapshot}, nil
				},
				completed: func(string, []string) (string, error) { return "", nil },
				pending:   func(string, []string) ([]pendingGoal, error) { return pending, nil },
				latest:    func(string, string) (*storage.ReviewJob, error) { return job, nil },
				enqueue: func(context.Context, goalCheckout, goalreview.Snapshot) (pendingGoal, error) {
					enqueued++
					return pendingGoal{}, nil
				},
			})
			checkout := goalCheckout{root: "checkout"}
			require.NoError(t, w.pollCheckout(t.Context(), checkout))
			pending = nil
			require.NoError(t, w.pollCheckout(t.Context(), checkout))
			assert.Zero(t, enqueued)
			if status == storage.JobStatusDone || status == storage.JobStatusCanceled {
				assert.Empty(t, w.retries)
			}
		})
	}
}

func TestGoalLatestUsesEnqueueTimeAndCheckout(t *testing.T) {
	server, db, _ := newTestServer(t)
	repo := testutil.NewGitRepo(t)
	registered, err := db.GetOrCreateRepo(repo.Path())
	require.NoError(t, err)
	snapshot := goalreview.Snapshot{Source: "superpowers", Stage: "spec"}
	opts := storage.EnqueueOpts{RepoID: registered.ID, Agent: "pi", GitRef: snapshot.ID(), ReviewType: "goal", JobType: storage.JobTypeGoalReview, Prompt: goalreview.BuildPrompt(snapshot), PromptPrebuilt: true}
	older, err := db.EnqueueJob(opts)
	require.NoError(t, err)
	claimed, err := db.ClaimJob("worker")
	require.NoError(t, err)
	require.Equal(t, older.ID, claimed.ID)
	_, err = db.FailJob(older.ID, "worker", "provider failed")
	require.NoError(t, err)
	opts.Source = "goal_watch"
	newer, err := db.EnqueueJob(opts)
	require.NoError(t, err)
	claimed, err = db.ClaimJob("worker")
	require.NoError(t, err)
	require.Equal(t, newer.ID, claimed.ID)
	_, err = db.FailJob(newer.ID, "worker", "provider failed")
	require.NoError(t, err)
	require.NoError(t, db.ReenqueueJob(older.ID, storage.ReenqueueOpts{}))
	claimed, err = db.ClaimJob("worker")
	require.NoError(t, err)
	require.NoError(t, testutil.CompleteReviewFixture(db, claimed.ID, "pi", claimed.Prompt, "No issues found."))
	opts.Source = "goal_gate"
	_, err = db.EnqueueJob(opts)
	require.NoError(t, err)
	opts.Source = "goal_watch"
	opts.WorktreePath = filepath.Join(t.TempDir(), "other")
	_, err = db.EnqueueJob(opts)
	require.NoError(t, err)
	latest, err := server.goalLatest(repo.Path(), snapshot.ID())
	require.NoError(t, err)
	require.NotNil(t, latest)
	assert.Equal(t, older.ID, latest.ID)
	assert.Equal(t, storage.JobStatusDone, latest.Status)
}

func TestGoalWatchRetriesThroughWorker(t *testing.T) {
	c := newWorkerTestContext(t, 1)
	registerGoalReviewPi(t, c.Pool.cfgGetter.Config())
	snapshot := goalreview.Snapshot{Source: "superpowers", Stage: "spec", Artifacts: []goalreview.Artifact{{Kind: "spec", Path: "spec.md", Content: "# Feature\n"}}}
	fail := true
	c.Pool.goalReviewRunner = goalReviewTestRunner(func(context.Context, goalreview.Snapshot, prompt.SnapshotResult) ([]goalreview.Finding, error) {
		if fail {
			return nil, errors.New("provider unavailable")
		}
		return nil, nil
	})
	server := &Server{db: c.DB}
	w := newGoalWatcher(goalWatchDeps{
		inspect: func(context.Context, goalCheckout) (goalWatchInput, error) {
			return goalWatchInput{enabled: true, watch: []string{"goal"}, snapshot: snapshot}, nil
		},
		completed: server.goalCompleted, pending: server.goalPending, latest: server.goalLatest,
		enqueue: func(_ context.Context, _ goalCheckout, s goalreview.Snapshot) (pendingGoal, error) {
			_, err := c.DB.EnqueueJob(storage.EnqueueOpts{RepoID: c.Repo.ID, Agent: "pi", GitRef: s.ID(), ReviewType: "goal", JobType: storage.JobTypeGoalReview, Prompt: goalreview.BuildPrompt(s), PromptPrebuilt: true, Source: "goal_watch"})
			return pendingGoal{hash: s.WatchID([]string{"goal"}), ref: s.ID()}, err
		},
	})
	checkout := goalCheckout{root: c.TmpDir}
	require.NoError(t, w.pollCheckout(t.Context(), checkout))
	for range maxRetries + 1 {
		job, err := c.DB.ClaimJob(testWorkerID)
		require.NoError(t, err)
		require.NotNil(t, job)
		c.Pool.processJob(testWorkerID, job)
	}
	jobs, err := c.DB.ListJobs("", "", 0, 0, storage.WithJobType(storage.JobTypeGoalReview))
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	require.Equal(t, storage.JobStatusFailed, jobs[0].Status)
	_, err = c.DB.ExecContext(t.Context(), `UPDATE review_jobs SET finished_at = ? WHERE id = ?`, time.Now().Add(-3*time.Minute).Format(time.RFC3339Nano), jobs[0].ID)
	require.NoError(t, err)
	fail = false
	require.NoError(t, w.pollCheckout(t.Context(), checkout))
	job, err := c.DB.ClaimJob(testWorkerID)
	require.NoError(t, err)
	require.NotNil(t, job)
	c.Pool.processJob(testWorkerID, job)
	completed, err := c.DB.GetJobByID(job.ID)
	require.NoError(t, err)
	assert.Equal(t, storage.JobStatusDone, completed.Status)
	require.NoError(t, w.pollCheckout(t.Context(), checkout))
	jobs, err = c.DB.ListJobs("", "", 0, 0, storage.WithJobType(storage.JobTypeGoalReview))
	require.NoError(t, err)
	assert.Len(t, jobs, 2)
}

func TestGoalWatchTracksOnlyAutomaticPending(t *testing.T) {
	snapshot := goalreview.Snapshot{Source: "superpowers", Stage: "spec"}
	hash := snapshot.WatchID([]string{"goal"})
	now := time.Now().Add(-3 * time.Minute)
	job := &storage.ReviewJob{Status: storage.JobStatusFailed, FinishedAt: &now}
	pending := []pendingGoal{{hash: hash}}
	enqueued := 0
	w := newGoalWatcher(goalWatchDeps{
		inspect: func(context.Context, goalCheckout) (goalWatchInput, error) {
			return goalWatchInput{enabled: true, watch: []string{"goal"}, snapshot: snapshot}, nil
		},
		completed: func(string, []string) (string, error) { return "", nil },
		pending:   func(string, []string) ([]pendingGoal, error) { return pending, nil },
		latest:    func(string, string) (*storage.ReviewJob, error) { return job, nil },
		enqueue: func(context.Context, goalCheckout, goalreview.Snapshot) (pendingGoal, error) {
			enqueued++
			return pendingGoal{hash: hash, ref: snapshot.ID()}, nil
		},
	})
	checkout := goalCheckout{root: "checkout"}
	require.NoError(t, w.pollCheckout(t.Context(), checkout))
	pending = nil
	require.NoError(t, w.pollCheckout(t.Context(), checkout))
	assert.Zero(t, enqueued)
	delete(w.fingerprints, checkout.root)
	pending = []pendingGoal{{hash: hash, ref: snapshot.ID()}}
	require.NoError(t, w.pollCheckout(t.Context(), checkout))
	pending = []pendingGoal{{hash: hash}}
	require.NoError(t, w.pollCheckout(t.Context(), checkout))
	pending = nil
	require.NoError(t, w.pollCheckout(t.Context(), checkout))
	assert.Equal(t, 1, enqueued)
}

func TestGoalWatchSeparateSuccessPreventsRetry(t *testing.T) {
	for _, checkboxChange := range []bool{false, true} {
		t.Run(fmt.Sprint(checkboxChange), func(t *testing.T) {
			server, db, _ := newTestServer(t)
			repo := testutil.NewGitRepo(t)
			registered, err := db.GetOrCreateRepo(repo.Path())
			require.NoError(t, err)
			snapshot := goalreview.Snapshot{Source: "superpowers", Stage: "spec", Artifacts: []goalreview.Artifact{{Kind: "spec", Path: "spec.md", Content: "- [ ] Task\n"}}}
			enqueue := func(s goalreview.Snapshot, source string) *storage.ReviewJob {
				job, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: registered.ID, Agent: "pi", GitRef: s.ID(), ReviewType: "goal", JobType: storage.JobTypeGoalReview, Prompt: goalreview.BuildPrompt(s), PromptPrebuilt: true, Source: source})
				require.NoError(t, err)
				return job
			}
			succeed := func(s goalreview.Snapshot) {
				job := enqueue(s, "manual")
				claimed, err := db.ClaimJob("worker")
				require.NoError(t, err)
				require.Equal(t, job.ID, claimed.ID)
				require.NoError(t, testutil.CompleteReviewFixture(db, claimed.ID, "pi", claimed.Prompt, "No issues found."))
			}
			w := newGoalWatcher(goalWatchDeps{
				inspect: func(context.Context, goalCheckout) (goalWatchInput, error) {
					return goalWatchInput{enabled: true, watch: []string{"goal"}, snapshot: snapshot}, nil
				},
				completed: func(string, []string) (string, error) { return "", nil },
				pending: func(root string, watch []string) ([]pendingGoal, error) {
					items, err := server.goalPending(root, watch)
					if !checkboxChange {
						succeed(snapshot)
					}
					return items, err
				},
				latest: server.goalLatest, succeeded: server.goalSucceeded,
				enqueue: func(_ context.Context, _ goalCheckout, s goalreview.Snapshot) (pendingGoal, error) {
					enqueue(s, "goal_watch")
					return pendingGoal{hash: s.WatchID([]string{"goal"}), ref: s.ID()}, nil
				},
			})
			checkout := goalCheckout{root: repo.Path()}
			require.NoError(t, w.pollCheckout(t.Context(), checkout))
			claimed, err := db.ClaimJob("worker")
			require.NoError(t, err)
			require.NotNil(t, claimed)
			_, err = db.FailJob(claimed.ID, "worker", "provider unavailable")
			require.NoError(t, err)
			_, err = db.ExecContext(t.Context(), `UPDATE review_jobs SET finished_at = ? WHERE id = ?`, time.Now().Add(-3*time.Minute).Format(time.RFC3339Nano), claimed.ID)
			require.NoError(t, err)
			if checkboxChange {
				snapshot.Artifacts[0].Content = "- [x] Task\n"
				succeed(snapshot)
			}
			w.deps.pending = server.goalPending
			require.NoError(t, w.pollCheckout(t.Context(), checkout))
			jobs, err := db.ListJobs("", "", 0, 0, storage.WithJobType(storage.JobTypeGoalReview))
			require.NoError(t, err)
			assert.Len(t, jobs, 2)
		})
	}
}

func TestGoalWatchReportsExhaustedRetries(t *testing.T) {
	now := time.Now().Add(-time.Hour)
	w := newGoalWatcher(goalWatchDeps{latest: func(string, string) (*storage.ReviewJob, error) {
		return &storage.ReviewJob{Status: storage.JobStatusFailed, FinishedAt: &now}, nil
	}})
	w.retries["checkout"] = goalRetry{ref: "snapshot", attempt: 3}
	var root string
	var reported error
	w.deps.report = func(r string, err error) { root, reported = r, err }
	_, err := w.retryAttempt("checkout", "")
	require.NoError(t, err)
	assert.Equal(t, "checkout", root)
	require.Error(t, reported)
	assert.Contains(t, reported.Error(), "3")
}

func TestGoalWatchSuccessMatchesSnapshotAndCheckout(t *testing.T) {
	server, db, _ := newTestServer(t)
	repo := testutil.NewGitRepo(t)
	registered, err := db.GetOrCreateRepo(repo.Path())
	require.NoError(t, err)
	snapshot := goalreview.Snapshot{Source: "superpowers", Stage: "spec", Artifacts: []goalreview.Artifact{{Kind: "spec", Path: "spec.md", Content: "# Feature\n"}}}
	job, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: registered.ID, Agent: "pi", GitRef: snapshot.ID(), ReviewType: "goal", JobType: storage.JobTypeGoalReview, Prompt: goalreview.BuildPrompt(snapshot), PromptPrebuilt: true})
	require.NoError(t, err)
	claimed, err := db.ClaimJob("worker")
	require.NoError(t, err)
	require.Equal(t, job.ID, claimed.ID)
	require.NoError(t, testutil.CompleteReviewFixture(db, claimed.ID, "pi", claimed.Prompt, "No issues found."))
	for _, tc := range []struct {
		root, ref string
		want      bool
	}{
		{repo.Path(), snapshot.ID(), true},
		{repo.Path(), "other-snapshot", false},
		{filepath.Join(t.TempDir(), "other"), snapshot.ID(), false},
	} {
		got, err := server.goalSucceeded(tc.root, tc.ref)
		require.NoError(t, err)
		assert.Equal(t, tc.want, got)
	}
}
