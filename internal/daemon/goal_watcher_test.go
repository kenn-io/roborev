package daemon

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/goalreview"
	"go.kenn.io/roborev/internal/kata"
	"go.kenn.io/roborev/internal/kata/katatest"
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
		inspect: func(context.Context, goalCheckout, *goalWatchKataTimeouts) (goalWatchInput, error) {
			return goalWatchInput{enabled: enabled, watch: []string{"goal", "kata_graph"}, snapshot: snapshot}, captureErr
		},
		completed: func(string, []string) (string, error) { return "", nil },
		pending: func(string, []string) ([]string, error) {
			if pending {
				return []string{pendingHash}, nil
			}
			return nil, nil
		},
		enqueue: func(_ context.Context, _ goalCheckout, admittedSnapshot goalreview.Snapshot) (string, error) {
			if enqueueErr != nil {
				return "", enqueueErr
			}
			admitted++
			pending = true
			pendingHash = admittedSnapshot.WatchID([]string{"goal", "kata_graph"})
			return pendingHash, nil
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
		inspect: func(context.Context, goalCheckout, *goalWatchKataTimeouts) (goalWatchInput, error) {
			return goalWatchInput{enabled: true, watch: []string{"goal"}, snapshot: snapshot}, nil
		},
		completed: func(string, []string) (string, error) { return "", nil },
		pending: func(string, []string) ([]string, error) {
			if pending {
				return []string{pendingHash}, nil
			}
			return nil, nil
		},
		enqueue: func(_ context.Context, _ goalCheckout, enqueuedSnapshot goalreview.Snapshot) (string, error) {
			enqueued++
			return enqueuedSnapshot.WatchID([]string{"goal"}), nil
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
		inspect: func(context.Context, goalCheckout, *goalWatchKataTimeouts) (goalWatchInput, error) {
			return goalWatchInput{enabled: true, watch: []string{"goal"}, snapshot: snapshot}, nil
		},
		pending:   server.goalPending,
		completed: server.goalCompleted,
		enqueue: func(_ context.Context, _ goalCheckout, snapshot goalreview.Snapshot) (string, error) {
			_, err := db.EnqueueJob(storage.EnqueueOpts{
				RepoID: registered.ID, Agent: "pi", GitRef: snapshot.ID(), ReviewType: "goal",
				JobType: storage.JobTypeGoalReview, Prompt: goalreview.BuildPrompt(snapshot), PromptPrebuilt: true,
			})
			return snapshot.WatchID([]string{"goal"}), err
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
				inspect: func(context.Context, goalCheckout, *goalWatchKataTimeouts) (goalWatchInput, error) {
					input := goalWatchInput{enabled: true, watch: []string{"goal"}, snapshot: goalreview.Snapshot{Source: "superpowers"}}
					if stage == "inspect" {
						return input, failure
					}
					return input, nil
				},
				completed: func(string, []string) (string, error) { return "", nil },
				pending: func(string, []string) ([]string, error) {
					if stage == "pending" {
						return nil, failure
					}
					return nil, nil
				},
				enqueue: func(context.Context, goalCheckout, goalreview.Snapshot) (string, error) {
					if stage == "enqueue" {
						return "", failure
					}
					return "", nil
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
	watcher.deps.enqueue = func(ctx context.Context, checkout goalCheckout, snapshot goalreview.Snapshot) (string, error) {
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
	assert.Equal(t, []string{snapshot.WatchID([]string{"goal"})}, pending)
}

func TestGoalWatchReviewsSlowCheckout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var visited, queued []string
		watcher := newGoalWatcher(goalWatchDeps{
			checkouts: func(context.Context) ([]goalCheckout, error) {
				return []goalCheckout{{root: "slow"}, {root: "healthy"}}, nil
			},
			inspect: func(ctx context.Context, checkout goalCheckout, _ *goalWatchKataTimeouts) (goalWatchInput, error) {
				visited = append(visited, checkout.root)
				if checkout.root == "slow" {
					select {
					case <-time.After(16 * time.Minute):
					case <-ctx.Done():
						return goalWatchInput{}, ctx.Err()
					}
				}
				return goalWatchInput{enabled: true, watch: []string{"goal"}, snapshot: goalreview.Snapshot{Source: "superpowers"}}, nil
			},
			completed: func(string, []string) (string, error) { return "", nil },
			pending:   func(string, []string) ([]string, error) { return nil, nil },
			enqueue: func(_ context.Context, checkout goalCheckout, _ goalreview.Snapshot) (string, error) {
				queued = append(queued, checkout.root)
				return "admitted", nil
			},
			report: func(string, error) {},
		})
		watcher.poll(t.Context())
		assert.Equal(t, []string{"slow", "healthy"}, queued)
		watcher.poll(t.Context())
		assert.Equal(t, []string{"slow", "healthy", "slow", "healthy"}, visited)
	})
}

func TestGoalWatchTimeoutDoesNotGrow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var delays []time.Duration
		var passStart time.Time
		watcher := newGoalWatcher(goalWatchDeps{
			checkouts: func(context.Context) ([]goalCheckout, error) {
				return []goalCheckout{{root: "stuck"}, {root: "healthy"}}, nil
			},
			inspect: func(ctx context.Context, checkout goalCheckout, _ *goalWatchKataTimeouts) (goalWatchInput, error) {
				if checkout.root == "stuck" {
					err := goalWatchStep(ctx, "kata", func(ctx context.Context) error {
						<-ctx.Done()
						return ctx.Err()
					})
					return goalWatchInput{}, err
				}
				delays = append(delays, time.Since(passStart))
				return goalWatchInput{enabled: true, watch: []string{"goal"}, snapshot: goalreview.Snapshot{Source: "superpowers"}}, nil
			},
			completed: func(string, []string) (string, error) { return "", nil },
			pending:   func(string, []string) ([]string, error) { return nil, nil },
			enqueue:   func(context.Context, goalCheckout, goalreview.Snapshot) (string, error) { return "admitted", nil },
			report:    func(string, error) {},
		})
		for range 2 {
			passStart = time.Now()
			watcher.poll(t.Context())
		}
		assert.Equal(t, []time.Duration{5 * time.Minute, 5 * time.Minute}, delays)
	})
}

func TestGoalWatchCaptureTimeout(t *testing.T) {
	assert.Equal(t, 5*time.Minute, goalWatchCaptureTimeout(&config.RepoConfig{JobTimeoutMinutes: 1}, nil))
	assert.Equal(t, 30*time.Minute, goalWatchCaptureTimeout(&config.RepoConfig{JobTimeoutMinutes: 30}, nil))
}

func TestGoalWatchKataTimeoutScope(t *testing.T) {
	timeouts := &goalWatchKataTimeouts{roots: map[string]bool{}, projects: map[string]bool{}}
	first := &katatest.FakeClient{BindingResult: kata.Binding{Project: "shared"}, ListErr: context.DeadlineExceeded}
	client := &goalWatchKata{Client: first, timedOut: timeouts, root: "first", configRoot: "repo"}
	_, err := client.Binding(t.Context())
	require.NoError(t, err)
	_, err = client.List(t.Context(), kata.ListOpts{})
	require.ErrorIs(t, err, context.DeadlineExceeded)

	for _, tc := range []struct {
		name, root, project string
		blocked             bool
	}{
		{"same repository", "repo", "other", true},
		{"same project", "other", "shared", true},
		{"independent", "other", "other", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &katatest.FakeClient{BindingResult: kata.Binding{Project: tc.project}}
			client := &goalWatchKata{Client: fake, timedOut: timeouts, root: tc.root, configRoot: tc.root}
			_, err := client.Binding(t.Context())
			require.NoError(t, err)
			_, err = client.List(t.Context(), kata.ListOpts{})
			if tc.blocked {
				require.ErrorContains(t, err, "earlier command timed out")
				assert.Empty(t, fake.ListOpts)
			} else {
				require.NoError(t, err)
				assert.Len(t, fake.ListOpts, 1)
			}
		})
	}
}

func TestGoalWatchKataCaptureDeadlineDoesNotSuppressRetry(t *testing.T) {
	timeouts := &goalWatchKataTimeouts{roots: map[string]bool{}, projects: map[string]bool{}}
	fake := &katatest.FakeClient{BindingResult: kata.Binding{Project: "project"}, ListErr: context.DeadlineExceeded}
	client := &goalWatchKata{Client: fake, timedOut: timeouts, root: "repo", configRoot: "repo"}
	_, err := client.Binding(t.Context())
	require.NoError(t, err)
	ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	_, err = client.List(ctx, kata.ListOpts{})
	require.ErrorIs(t, err, context.DeadlineExceeded)
	fake.ListErr = nil
	_, err = client.List(t.Context(), kata.ListOpts{})
	require.NoError(t, err)
	assert.Len(t, fake.ListOpts, 2)
}

func TestGoalWatchBoundsEachCheckout(t *testing.T) {
	oldTimeout := goalWatchTimeout
	goalWatchTimeout = 50 * time.Millisecond
	t.Cleanup(func() { goalWatchTimeout = oldTimeout })
	blocked := true
	canceled := false
	var queued []string
	var reports []string
	watcher := newGoalWatcher(goalWatchDeps{
		checkouts: func(context.Context) ([]goalCheckout, error) {
			return []goalCheckout{{root: "first"}, {root: "second"}}, nil
		},
		inspect: func(ctx context.Context, checkout goalCheckout, _ *goalWatchKataTimeouts) (goalWatchInput, error) {
			return goalWatchInput{enabled: true, watch: []string{"goal"}, snapshot: goalreview.Snapshot{Source: "superpowers"}}, nil
		},
		completed: func(string, []string) (string, error) { return "", nil },
		pending:   func(string, []string) ([]string, error) { return nil, nil },
		enqueue: func(ctx context.Context, checkout goalCheckout, _ goalreview.Snapshot) (string, error) {
			if blocked && checkout.root == "first" {
				select {
				case <-ctx.Done():
					canceled = true
					return "", ctx.Err()
				case <-time.After(time.Second):
					return "", errors.New("checkout was not canceled")
				}
			}
			queued = append(queued, checkout.root)
			return "admitted", nil
		},
		report: func(_ string, err error) { reports = append(reports, err.Error()) },
	})
	watcher.poll(t.Context())
	assert.True(t, canceled)
	require.Equal(t, []string{"second"}, queued)
	require.Len(t, reports, 1)
	assert.Contains(t, reports[0], "goal review for first: gave up after")
	blocked = false
	watcher.poll(t.Context())
	assert.Contains(t, queued, "first")
}

func TestGoalWatchParentDeadlineIsNotReportedAsStepTimeout(t *testing.T) {
	ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	err := goalWatchStep(ctx, "test", func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() })
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.NotContains(t, err.Error(), "gave up")
}

func TestGoalWatchContinuesAfterHungCommand(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell scripts required")
	}
	git, err := exec.LookPath("git")
	require.NoError(t, err)
	for _, tc := range []struct{ name, command string }{{"git", "git"}, {"kata", "kata"}, {"remote", "git"}, {"remote-project", "git"}} {
		t.Run(tc.name, func(t *testing.T) {
			oldTimeout := goalWatchTimeout
			goalWatchTimeout = 200 * time.Millisecond
			t.Cleanup(func() { goalWatchTimeout = oldTimeout })
			server, db, _ := newTestServer(t)
			registerGoalReviewPi(t, server.configWatcher.Config())
			if tc.name == "remote-project" {
				server.configWatcher.Config().Projects = map[string]config.ProjectConfig{"example.com/project": {ReviewModel: "test"}}
			}
			first, second := testutil.NewGitRepo(t), testutil.NewGitRepo(t)
			if first.Path() > second.Path() {
				first, second = second, first
			}
			for _, repo := range []*testutil.TestRepo{first, second} {
				repo.CommitFile(".roborev.toml", "review_agent = \"pi\"\n[goal_review]\nenabled = true\nwatch = [\"goal\"]\n", "configure watcher")
				goalArtifacts(t, repo.Path())
				_, err := db.GetOrCreateRepo(repo.Path())
				require.NoError(t, err)
			}
			if tc.command == "kata" {
				require.NoError(t, os.WriteFile(filepath.Join(first.Path(), ".kata.toml"), []byte("[project]\nname = \"test\"\n"), 0o600))
			}
			bin := t.TempDir()
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("GOAL_HANG_ROOT", first.Path())
			script := "#!/bin/sh\n"
			if tc.name == "git" {
				script += "if [ \"$2\" != \"$GOAL_HANG_ROOT\" ] || [ \"$3\" != worktree ]; then exec \"" + git + "\" \"$@\"; fi\n"
			}
			if tc.name == "remote" || tc.name == "remote-project" {
				script += "if [ \"$1\" != remote ] || [ \"$(pwd -P)\" != \"$GOAL_HANG_ROOT\" ]; then exec \"" + git + "\" \"$@\"; fi\n"
			}
			if tc.command == "kata" {
				t.Setenv("GOAL_KATA_CALLS", filepath.Join(bin, "calls"))
				script += "echo call >> \"$GOAL_KATA_CALLS\"\nexec sleep 5\n"
			} else {
				script += "sleep 5 &\nwait\n"
			}
			require.NoError(t, os.WriteFile(filepath.Join(bin, tc.command), []byte(script), 0o700))

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan struct{})
			watcher := server.newGoalWatcher()
			go func() { watcher.poll(ctx); close(done) }()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				cancel()
				<-done
				require.FailNow(t, "watcher did not finish")
			}
			jobs, err := db.ListJobs("queued", "", 0, 0, storage.WithJobType(storage.JobTypeGoalReview))
			require.NoError(t, err)
			require.Len(t, jobs, 1)
			assert.Equal(t, second.Path(), jobs[0].RepoPath)
			require.Len(t, server.errorLog.Recent(), 1)
			assert.Contains(t, server.errorLog.Recent()[0].Message, first.Path())
			assert.Contains(t, server.errorLog.Recent()[0].Message, "200ms")
			if tc.name == "kata" {
				watcher.poll(ctx)
				jobs, err = db.ListJobs("queued", "", 0, 0, storage.WithJobType(storage.JobTypeGoalReview))
				require.NoError(t, err)
				require.Len(t, jobs, 1)
				assert.Equal(t, second.Path(), jobs[0].RepoPath)
				calls, err := os.ReadFile(filepath.Join(bin, "calls"))
				require.NoError(t, err)
				assert.Equal(t, "call\ncall\n", string(calls))
				require.Len(t, server.errorLog.Recent(), 1)
			}
			if tc.name == "remote" || tc.name == "remote-project" {
				registered, err := db.GetRepoByPath(first.Path())
				require.NoError(t, err)
				assert.Empty(t, registered.Identity)
			}
		})
	}
}

func TestGoalWatchListsCheckoutWhenGitChildKeepsPipeOpen(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell scripts required")
	}
	git, err := exec.LookPath("git")
	require.NoError(t, err)
	server, db, _ := newTestServer(t)
	repo := testutil.NewGitRepo(t)
	repo.CommitFile(".roborev.toml", "[goal_review]\nenabled = true\nwatch = [\"goal\"]\n", "configure watcher")
	_, err = db.GetOrCreateRepo(repo.Path())
	require.NoError(t, err)
	bin := t.TempDir()
	pidFile := filepath.Join(bin, "child.pid")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("GOAL_CHILD_PID", pidFile)
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "test.marker")
	t.Setenv("GIT_CONFIG_VALUE_0", "inherited")
	script := "#!/bin/sh\n[ \"$(\"" + git + "\" config --get test.marker)\" = inherited ] || exit 1\n\"" + git + "\" \"$@\" || exit $?\nsleep 10 &\necho $! > \"$GOAL_CHILD_PID\"\n"
	require.NoError(t, os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o700))
	t.Cleanup(func() {
		data, err := os.ReadFile(pidFile)
		if err == nil {
			pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
			if err == nil {
				process, err := os.FindProcess(pid)
				if err == nil {
					_ = process.Kill()
				}
			}
		}
	})
	checkouts, err := server.goalCheckouts(t.Context())
	require.NoError(t, err)
	require.Len(t, checkouts, 1)
	require.NoError(t, checkouts[0].err)
	assert.Equal(t, repo.Path(), checkouts[0].root)
}

func TestGoalWatchDiscoversWorktreesDespiteInvalidRepo(t *testing.T) {
	server, db, _ := newTestServer(t)
	invalid := filepath.ToSlash(t.TempDir())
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
	subscriberID, events := server.broadcaster.Subscribe("")
	defer server.broadcaster.Unsubscribe(subscriberID)
	watcher := server.newGoalWatcher()
	watcher.poll(t.Context())
	watcher.poll(t.Context())
	require.Len(t, server.errorLog.Recent(), 1, "a persistent git discovery error should be reported once")
	assert.Contains(t, server.errorLog.Recent()[0].Message, "list goal review checkouts in "+invalid)
	require.NotEmpty(t, events)
	event := <-events
	assert.Equal(t, "goal_review.watch_error", event.Type)
	assert.Equal(t, invalid, event.Repo)
	assert.Contains(t, event.Error, "list goal review checkouts in "+invalid)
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
		inspect: func(context.Context, goalCheckout, *goalWatchKataTimeouts) (goalWatchInput, error) {
			return goalWatchInput{enabled: true, watch: []string{"goal"}, snapshot: snapshot}, nil
		},
		completed: func(string, []string) (string, error) { return "", nil },
		pending:   func(string, []string) ([]string, error) { return nil, nil },
		enqueue: func(_ context.Context, checkout goalCheckout, s goalreview.Snapshot) (string, error) {
			calls[checkout.root]++
			return s.WatchID([]string{"goal"}), nil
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
				inspect: func(context.Context, goalCheckout, *goalWatchKataTimeouts) (goalWatchInput, error) {
					return goalWatchInput{enabled: true, watch: watch, snapshot: snapshot}, nil
				},
				completed: func(string, []string) (string, error) { return "", nil },
				pending:   func(string, []string) ([]string, error) { return nil, nil },
				enqueue: func(_ context.Context, _ goalCheckout, s goalreview.Snapshot) (string, error) {
					calls++
					return s.WatchID(watch), nil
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

type timedGoalKata struct {
	kata.Client
	steps int
	delay time.Duration
}

func (c timedGoalKata) Binding(context.Context) (kata.Binding, error) {
	return kata.Binding{Project: "test"}, nil
}

func (c timedGoalKata) List(ctx context.Context, _ kata.ListOpts) ([]kata.Issue, error) {
	for range c.steps {
		select {
		case <-time.After(c.delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return []kata.Issue{{ShortID: "a", Status: "open"}}, nil
}

func TestGoalWatchCaptureLimits(t *testing.T) {
	root := t.TempDir()
	goalArtifacts(t, root)
	for _, tc := range []struct {
		name           string
		minutes, steps int
		delay, elapsed time.Duration
		queued         bool
	}{
		{"floor", 1, 1, 85 * time.Second, 85 * time.Second, true},
		{"large graph", 30, 8, 2 * time.Minute, 16 * time.Minute, true},
		{"ceiling", 10, 8, 2 * time.Minute, 10 * time.Minute, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				var queued bool
				var report error
				watcher := newGoalWatcher(goalWatchDeps{
					checkouts: func(context.Context) ([]goalCheckout, error) { return []goalCheckout{{root: root}}, nil },
					inspect: func(ctx context.Context, _ goalCheckout, _ *goalWatchKataTimeouts) (goalWatchInput, error) {
						snapshot, err := goalWatchCapture(ctx, root, goalreview.Selection{}, timedGoalKata{steps: tc.steps, delay: tc.delay}, goalWatchCaptureTimeout(&config.RepoConfig{JobTimeoutMinutes: tc.minutes}, nil))
						return goalWatchInput{enabled: true, watch: []string{"goal"}, snapshot: snapshot}, err
					},
					completed: func(string, []string) (string, error) { return "", nil },
					pending:   func(string, []string) ([]string, error) { return nil, nil },
					enqueue: func(context.Context, goalCheckout, goalreview.Snapshot) (string, error) {
						queued = true
						return "admitted", nil
					},
					report: func(_ string, err error) { report = err },
				})
				watcher.poll(t.Context())
				assert.Equal(t, tc.elapsed, time.Since(start))
				assert.Equal(t, tc.queued, queued)
				if tc.queued {
					require.NoError(t, report)
				} else {
					require.ErrorContains(t, report, "goal review for "+root+": gave up after 10m0s")
				}
			})
		})
	}
}

type sharedTimeoutGoalKata struct {
	kata.Client
	bound   bool
	project string
	hung    *bool
	calls   *int
	wait    bool
}

func (c sharedTimeoutGoalKata) Binding(context.Context) (kata.Binding, error) {
	if !c.bound {
		return kata.Binding{}, kata.ErrNoBinding
	}
	project := c.project
	if project == "" {
		project = "test"
	}
	return kata.Binding{Project: project}, nil
}

func (c sharedTimeoutGoalKata) List(ctx context.Context, _ kata.ListOpts) ([]kata.Issue, error) {
	*c.calls++
	if *c.hung {
		if c.wait {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return nil, context.DeadlineExceeded
	}
	return nil, nil
}

func TestGoalWatchSharedKataTimeoutRetriesNextPass(t *testing.T) {
	roots := []string{t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()}
	for _, root := range roots {
		goalArtifacts(t, root)
	}
	hung, calls := true, 0
	var queued []string
	reports := map[string]error{}
	watcher := newGoalWatcher(goalWatchDeps{
		checkouts: func(context.Context) ([]goalCheckout, error) {
			return []goalCheckout{{root: roots[0]}, {root: roots[1]}, {root: roots[2]}, {root: roots[3]}}, nil
		},
		inspect: func(ctx context.Context, checkout goalCheckout, timedOut *goalWatchKataTimeouts) (goalWatchInput, error) {
			client := sharedTimeoutGoalKata{bound: checkout.root != roots[2], hung: &hung, calls: &calls}
			if checkout.root == roots[3] {
				healthy := false
				client.project, client.hung = "independent", &healthy
			}
			snapshot, err := goalWatchCapture(ctx, checkout.root, goalreview.Selection{}, &goalWatchKata{Client: client, timedOut: timedOut, root: checkout.root}, goalWatchTimeout)
			return goalWatchInput{enabled: true, watch: []string{"goal"}, snapshot: snapshot}, err
		},
		completed: func(string, []string) (string, error) { return "", nil },
		pending:   func(string, []string) ([]string, error) { return nil, nil },
		enqueue: func(_ context.Context, checkout goalCheckout, snapshot goalreview.Snapshot) (string, error) {
			queued = append(queued, checkout.root)
			return snapshot.WatchID([]string{"goal"}), nil
		},
		report: func(root string, err error) { reports[root] = err },
	})
	watcher.poll(t.Context())
	assert.Equal(t, 2, calls)
	assert.Equal(t, []string{roots[2], roots[3]}, queued)
	require.ErrorContains(t, reports[roots[0]], "gave up after")
	require.ErrorContains(t, reports[roots[1]], roots[1]+": Kata unavailable")
	hung = false
	watcher.poll(t.Context())
	assert.Equal(t, 5, calls)
	assert.Equal(t, []string{roots[2], roots[3], roots[0], roots[1]}, queued)
}

func TestGoalWatchSharedKataCaptureDeadlineAndShutdown(t *testing.T) {
	root := t.TempDir()
	goalArtifacts(t, root)
	for _, tc := range []struct {
		name     string
		shutdown bool
	}{
		{name: "capture deadline"},
		{name: "shutdown", shutdown: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				hung, calls := true, 0
				timedOut := &goalWatchKataTimeouts{roots: map[string]bool{}, projects: map[string]bool{}}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if tc.shutdown {
					time.AfterFunc(time.Second, cancel)
				}
				client := sharedTimeoutGoalKata{bound: true, hung: &hung, calls: &calls, wait: true}
				_, err := goalWatchCapture(ctx, root, goalreview.Selection{}, &goalWatchKata{Client: client, timedOut: timedOut, root: root, configRoot: root}, goalWatchTimeout)
				if tc.shutdown {
					require.ErrorIs(t, err, context.Canceled)
					assert.Empty(t, timedOut.projects)
				} else {
					require.ErrorContains(t, err, "gave up after")
					assert.Empty(t, timedOut.projects)
					hung = false
					_, err = goalWatchCapture(ctx, root, goalreview.Selection{}, &goalWatchKata{Client: client, timedOut: timedOut, root: root, configRoot: root}, goalWatchTimeout)
					require.NoError(t, err)
					assert.Equal(t, 2, calls)
				}
			})
		})
	}
}
