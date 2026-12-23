package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

func TestRefineAllBranchesRestoresBranchAfterWaitOutage(t *testing.T) {
	repo := newPlanTestRepo(t, map[string]string{"source.go": "package source\n"})
	repo.Run("branch", "-M", "main")
	repo.Run("checkout", "-b", "first")
	first := repo.CommitFile("first.go", "package source\n", "First change")
	repo.Run("checkout", "main")
	repo.Run("checkout", "-b", "second")
	second := repo.CommitFile("second.go", "package source\n", "Second change")
	repo.Run("checkout", "main")
	chdir(t, repo.Dir)
	verdict := "F"
	firstTime := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	secondTime := firstTime.Add(time.Minute)
	jobs := []storage.ReviewJob{
		{ID: 1, GitRef: first, Branch: "first", Status: storage.JobStatusDone, JobType: storage.JobTypeReview, Verdict: &verdict, FinishedAt: &firstTime},
		{ID: 2, GitRef: second, Branch: "second", Status: storage.JobStatusDone, JobType: storage.JobTypeReview, Verdict: &verdict, FinishedAt: &secondTime},
	}
	pending := storage.ReviewJob{ID: 7, GitRef: first, Status: storage.JobStatusRunning, JobType: storage.JobTypeReview}
	_ = newMockDaemonBuilder(t).
		WithHandler("/api/jobs", func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("id") != "" {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			if r.URL.Query().Get("git_ref") == first {
				writeJobs(w, []storage.ReviewJob{pending})
				return
			}
			writeJobs(w, jobs)
		}).
		WithHandler("/api/review", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNotFound) }).Build()
	old := daemon.WaitOutageLimit
	daemon.WaitOutageLimit = time.Nanosecond
	t.Cleanup(func() { daemon.WaitOutageLimit = old })
	name := "refine-all-branches-outage-test"
	agent.Register(&agent.FakeAgent{NameStr: name})
	t.Cleanup(func() { agent.Unregister(name) })
	cmd := &cobra.Command{}
	cmd.SetContext(t.Context())
	var err error
	output := captureOutput(t, func() error {
		err = runRefineAllBranches(cmd, refineOptions{allBranches: true, quiet: true, agentName: name, maxIterations: 2, unsafeFlagChanged: true})
		return nil
	})
	var unreachable *daemon.DaemonUnreachableError
	require.ErrorAs(t, err, &unreachable)
	assert.EqualValues(t, 7, unreachable.JobID)
	assert.Contains(t, output, `Refining branch "first"`)
	assert.NotContains(t, output, `Refining branch "second"`)
	assert.Equal(t, "main", repo.Run("branch", "--show-current"))
}

func TestRefineAllBranchesPreservesCallerChangesDuringPlanning(t *testing.T) {
	for _, branchChange := range []bool{false, true} {
		t.Run(map[bool]string{false: "file edits", true: "branch switch"}[branchChange], func(t *testing.T) {
			originalUnsafe := agent.AllowUnsafeAgents()
			t.Cleanup(func() { agent.SetAllowUnsafeAgents(originalUnsafe) })
			repo := newPlanTestRepo(t, map[string]string{"source.go": "package source\n"})
			repo.Run("branch", "-M", "main")
			repo.Run("checkout", "-b", "feature")
			head := repo.CommitFile("next.go", "package source\n", "Add next source")
			repo.Run("branch", "caller")
			repo.Run("checkout", "main")
			chdir(t, repo.Dir)
			verdict := "F"
			job := storage.ReviewJob{ID: 7, GitRef: head, Branch: "feature", Status: storage.JobStatusDone, JobType: storage.JobTypeReview, Verdict: &verdict}
			review := &storage.Review{
				ID: 7, JobID: 7, Job: &job,
				VerdictBool: testutil.ReviewFixtureVerdict("High: missing cancellation"),
				Output:      "High: missing cancellation",
			}
			_ = newMockDaemonBuilder(t).
				WithJobs([]storage.ReviewJob{job}).
				WithHandler("/api/review", func(w http.ResponseWriter, _ *http.Request) {
					writeJSON(w, review)
				}).
				WithHandler("/api/comments", func(w http.ResponseWriter, _ *http.Request) {
					writeJSON(w, map[string]any{"responses": []storage.Response{}})
				}).Build()

			calls := 0
			name := "refine-all-branches-state-test"
			agent.Register(&agent.FakeAgent{NameStr: name, ReviewFn: func(_ context.Context, path, _, _ string, _ io.Writer) (string, error) {
				calls++
				assert.NotEqual(t, repo.Dir, path)
				if branchChange {
					repo.Run("checkout", "caller")
				} else {
					require.NoError(t, os.WriteFile(filepath.Join(repo.Dir, "source.go"), []byte("package source\n// caller edit\n"), 0o600))
					require.NoError(t, os.WriteFile(filepath.Join(repo.Dir, "notes.txt"), []byte("Caller notes\n"), 0o600))
				}
				return "", fmt.Errorf("planning provider unavailable")
			}})
			t.Cleanup(func() { agent.Unregister(name) })
			cmd := &cobra.Command{}
			cmd.SetContext(t.Context())
			err := runRefineAllBranches(cmd, refineOptions{
				plan: true, allBranches: true, quiet: true, agentName: name,
				maxIterations: 2, unsafeFlagChanged: true, allowUnsafeAgents: false,
			})
			var stateErr *planningStateError
			require.ErrorAs(t, err, &stateErr)
			assert := assert.New(t)
			assert.Equal(1, calls)
			assert.Equal(head, repo.HeadSHA())
			if branchChange {
				assert.Equal("caller", repo.Run("branch", "--show-current"))
			} else {
				assert.Equal("feature", repo.Run("branch", "--show-current"))
				source, sourceErr := os.ReadFile(filepath.Join(repo.Dir, "source.go"))
				require.NoError(t, sourceErr)
				assert.Equal("package source\n// caller edit\n", string(source))
				notes, notesErr := os.ReadFile(filepath.Join(repo.Dir, "notes.txt"))
				require.NoError(t, notesErr)
				assert.Equal("Caller notes\n", string(notes))
			}
		})
	}
}

func TestRefineDiscoversReviewsAcrossClones(t *testing.T) {
	repo := newPlanTestRepo(t, map[string]string{"source.go": "package source\n"})
	repo.Run("branch", "-M", "main")
	base := repo.HeadSHA()
	repo.CheckoutNewBranch("feature")
	head := repo.CommitFile("next.go", "package source\n", "Feature")
	repo.AddRemote("origin", "https://example.com/team/project.git")
	chdir(t, repo.Dir)
	db := testutil.OpenTestDB(t)
	other, err := db.GetOrCreateRepo(t.TempDir(), "git@example.com:team/project", "remote")
	require.NoError(t, err)
	fork, err := db.GetOrCreateRepo(t.TempDir(), "https://example.com/fork/project.git", "remote")
	require.NoError(t, err)
	fail := func(owner int64, ref, branch string) int64 {
		t.Helper()
		job, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: owner, GitRef: ref, Branch: branch, JobType: storage.JobTypeReview, Agent: "test"})
		require.NoError(t, err)
		_, err = db.ClaimJob("worker")
		require.NoError(t, err)
		require.NoError(t, testutil.CompleteReviewFixture(db, job.ID, "worker", "", "High: missing cancellation check"))
		return job.ID
	}
	fail(fork.ID, head, "feature")
	want := fail(other.ID, head, "feature")
	server := daemon.NewServer(db, config.DefaultConfig(), "")
	t.Cleanup(func() { _ = server.Close() })
	daemonFromHandler(t, server.Handler())
	client, err := daemon.NewHTTPClientFromRuntime(t.Context())
	require.NoError(t, err)
	review, err := findFailedReviewForBranch(t.Context(), client, repo.Dir, []string{head}, nil)
	require.NoError(t, err)
	require.NotNil(t, review)
	require.Equal(t, want, review.JobID)

	// The other clone has a private commit, a branch missing locally,
	// and a main branch that already contains the feature.
	fail(other.ID, "0123456789012345678901234567890123456789", "feature")
	fail(other.ID, head, "missing")
	fail(other.ID, head, "main")
	for _, all := range []bool{false, true} {
		cmd, out := newTestCmd(t)
		cmd.SetContext(t.Context())
		require.NoError(t, runRefineList(cmd, refineOptions{allBranches: all}))
		assert.Contains(t, out.String(), fmt.Sprintf("Job #%d\n", want))
		assert.Contains(t, out.String(), "Found 1 failed review")
	}

	const name = "refine-shared-test"
	agent.Register(&agent.FakeAgent{NameStr: name, ReviewFn: func(_ context.Context, _, sha, _ string, _ io.Writer) (string, error) {
		assert.Equal(t, head, sha)
		return "Check cancellation before starting work", nil
	}})
	t.Cleanup(func() { agent.Unregister(name) })
	for _, opts := range []refineOptions{{since: base}, {allBranches: true}} {
		opts.planOnly, opts.agentName, opts.quiet = true, name, true
		cmd, out := newTestCmd(t)
		cmd.SetContext(t.Context())
		require.NoError(t, runRefinePlanOnly(cmd, opts))
		assert.Contains(t, out.String(), "Check cancellation before starting work")
	}

	// Stop at discovery without allowing a fix iteration.
	cmd, _ := newTestCmd(t)
	cmd.SetContext(t.Context())
	previous := agent.AllowUnsafeAgents()
	t.Cleanup(func() { agent.SetAllowUnsafeAgents(previous) })
	output := captureOutput(t, func() error {
		err = runRefineAllBranches(cmd, refineOptions{allBranches: true, agentName: name, maxIterations: 0, unsafeFlagChanged: true})
		return nil
	})
	assert.Contains(t, output, "Found 1 branch(es) with failed reviews: feature")
	assert.ErrorContains(t, err, "refine failed on 1 branch(es): feature")
}

func TestRefineReusesOpenRangeFailureAcrossClones(t *testing.T) {
	repo := newPlanTestRepo(t, map[string]string{"source.go": "package source\n"})
	base := repo.HeadSHA()
	repo.CheckoutNewBranch("feature")
	head := repo.CommitFile("next.go", "package source\n", "Feature")
	repo.AddRemote("origin", "https://example.com/team/project.git")
	chdir(t, repo.Dir)
	db := testutil.OpenTestDB(t)
	other, err := db.GetOrCreateRepo(t.TempDir(), "git@example.com:team/project", "remote")
	require.NoError(t, err)
	server := daemon.NewServer(db, config.DefaultConfig(), "")
	t.Cleanup(func() { _ = server.Close() })
	handler := server.Handler()
	daemonFromHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/enqueue" {
			http.Error(w, "requested fresh review", http.StatusConflict)
			return
		}
		handler.ServeHTTP(w, r)
	}))

	for _, tc := range []struct {
		name, output string
		closed       bool
		wantFixes    int
	}{
		{"open failure", "High: missing cancellation check", false, 1},
		{"closed failure", "High: missing cancellation check", true, 0},
		{"pass", "No issues found.", false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			job, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: other.ID, GitRef: base + ".." + head, Branch: "feature", JobType: storage.JobTypeRange, Agent: "test"})
			require.NoError(t, err)
			_, err = db.ClaimJob("worker")
			require.NoError(t, err)
			require.NoError(t, testutil.CompleteReviewFixture(db, job.ID, "worker", "", tc.output))
			if tc.closed {
				require.NoError(t, db.MarkReviewClosedByJobID(job.ID, true))
			}
			fixes := 0
			err = runRefineHistoryTest(t, repo, base, 2, &agent.FakeAgent{
				NameStr: "refine-range-test",
				ReviewFn: func(_ context.Context, _, _, prompt string, _ io.Writer) (string, error) {
					fixes++
					assert.Contains(t, prompt, "missing cancellation check")
					return "No changes", nil
				},
			})
			// A no-op fix skips this review on the next iteration.
			require.ErrorContains(t, err, "requested fresh review")
			assert.Equal(t, tc.wantFixes, fixes)
		})
	}
}

func TestRefineAllBranchesPreservesUserFilesDuringAgentRun(t *testing.T) {
	for _, tc := range []struct {
		name            string
		branchSwitch    bool
		hideUntracked   bool
		startRebase     bool
		wantErrContains string
	}{
		{name: "file edits and new file", wantErrContains: "working tree changed during refine"},
		{name: "new file with showUntrackedFiles=no", hideUntracked: true, wantErrContains: "working tree changed during refine"},
		{name: "branch switch", branchSwitch: true, wantErrContains: "HEAD changed during refine"},
		{name: "rebase started", startRebase: true, wantErrContains: "rebase started during refine"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			originalUnsafe := agent.AllowUnsafeAgents()
			t.Cleanup(func() { agent.SetAllowUnsafeAgents(originalUnsafe) })

			repo := newPlanTestRepo(t, map[string]string{"source.go": "package source\n"})
			repo.Run("branch", "-M", "main")
			if tc.hideUntracked {
				repo.Run("config", "status.showUntrackedFiles", "no")
			}
			repo.Run("checkout", "-b", "first")
			first := repo.CommitFile("first.go", "package source\n", "First change")
			repo.Run("branch", "caller")
			repo.Run("checkout", "main")
			repo.Run("checkout", "-b", "second")
			second := repo.CommitFile("second.go", "package source\n", "Second change")
			repo.Run("checkout", "main")
			chdir(t, repo.Dir)

			verdict := "F"
			firstTime := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
			secondTime := firstTime.Add(time.Minute)
			firstJob := storage.ReviewJob{ID: 1, GitRef: first, Branch: "first", Status: storage.JobStatusDone, JobType: storage.JobTypeReview, Verdict: &verdict, FinishedAt: &firstTime}
			secondJob := storage.ReviewJob{ID: 2, GitRef: second, Branch: "second", Status: storage.JobStatusDone, JobType: storage.JobTypeReview, Verdict: &verdict, FinishedAt: &secondTime}
			firstReview := &storage.Review{
				ID: 1, JobID: 1, Job: &firstJob,
				VerdictBool: testutil.ReviewFixtureVerdict("High: missing cancellation"),
				Output:      "High: missing cancellation",
			}

			_ = newMockDaemonBuilder(t).
				WithJobs([]storage.ReviewJob{firstJob, secondJob}).
				WithHandler("/api/review", func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Query().Get("sha") == first || r.URL.Query().Get("job_id") == "1" {
						writeJSON(w, firstReview)
						return
					}
					w.WriteHeader(http.StatusNotFound)
				}).
				WithHandler("/api/comments", func(w http.ResponseWriter, _ *http.Request) {
					writeJSON(w, map[string]any{"responses": []storage.Response{}})
				}).Build()

			calls := 0
			name := "refine-all-branches-user-files-agent-test"
			agent.Register(&agent.FakeAgent{NameStr: name, ReviewFn: func(_ context.Context, path, _, _ string, _ io.Writer) (string, error) {
				calls++
				assert.NotEqual(t, repo.Dir, path)
				// Make a real change in the worktree to prove the patch is not applied.
				require.NoError(t, os.WriteFile(filepath.Join(path, "first.go"), []byte("package source\n// fixed\n"), 0o600))
				switch {
				case tc.branchSwitch:
					repo.Run("checkout", "caller")
				case tc.startRebase:
					require.NoError(t, os.MkdirAll(filepath.Join(repo.Dir, ".git", "rebase-merge"), 0o755))
				case tc.hideUntracked:
					require.NoError(t, os.WriteFile(filepath.Join(repo.Dir, "notes.txt"), []byte("User notes\n"), 0o600))
				default:
					require.NoError(t, os.WriteFile(filepath.Join(repo.Dir, "source.go"), []byte("package source\n// user edit\n"), 0o600))
					require.NoError(t, os.WriteFile(filepath.Join(repo.Dir, "notes.txt"), []byte("User notes\n"), 0o600))
				}
				return "Fixed finding", nil
			}})
			t.Cleanup(func() { agent.Unregister(name) })

			cmd := &cobra.Command{}
			cmd.SetContext(t.Context())
			var err error
			output := captureOutput(t, func() error {
				err = runRefineAllBranches(cmd, refineOptions{
					allBranches: true, quiet: true, agentName: name,
					maxIterations: 2, unsafeFlagChanged: true, allowUnsafeAgents: false,
				})
				return nil
			})

			var stateErr *refineCheckoutStateError
			require.ErrorAs(t, err, &stateErr)
			require.ErrorContains(t, err, tc.wantErrContains)
			assert := assert.New(t)
			assert.Equal(1, calls)
			assert.NotContains(output, `Refining branch "second"`)
			assert.Equal(first, repo.HeadSHA())
			switch {
			case tc.branchSwitch:
				assert.Equal("caller", repo.Run("branch", "--show-current"))
			case tc.startRebase:
				assert.Equal("first", repo.Run("branch", "--show-current"))
			case tc.hideUntracked:
				assert.Equal("first", repo.Run("branch", "--show-current"))
				notes, readErr := os.ReadFile(filepath.Join(repo.Dir, "notes.txt"))
				require.NoError(t, readErr)
				assert.Equal("User notes\n", string(notes))
			default:
				assert.Equal("first", repo.Run("branch", "--show-current"))
				source, readErr := os.ReadFile(filepath.Join(repo.Dir, "source.go"))
				require.NoError(t, readErr)
				assert.Equal("package source\n// user edit\n", string(source))
				notes, readErr := os.ReadFile(filepath.Join(repo.Dir, "notes.txt"))
				require.NoError(t, readErr)
				assert.Equal("User notes\n", string(notes))
			}
		})
	}
}

func TestRefineAllBranchesPreservesUserFilesDuringReviewWait(t *testing.T) {
	for _, tc := range []struct {
		name         string
		reReviewPass bool
		maxIter      int
		branchSwitch bool
		wantErrText  string
	}{
		{name: "max iterations reached", reReviewPass: false, maxIter: 1, wantErrText: "max iterations (1) reached"},
		{name: "review passed", reReviewPass: true, maxIter: 2, wantErrText: "working tree is not clean"},
		{name: "branch switched during wait", reReviewPass: true, maxIter: 2, branchSwitch: true, wantErrText: "checked-out branch changed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			originalUnsafe := agent.AllowUnsafeAgents()
			t.Cleanup(func() { agent.SetAllowUnsafeAgents(originalUnsafe) })
			origDelay := postCommitWaitDelay
			postCommitWaitDelay = time.Millisecond
			t.Cleanup(func() { postCommitWaitDelay = origDelay })

			repo := newPlanTestRepo(t, map[string]string{"source.go": "package source\n"})
			repo.Run("branch", "-M", "main")
			repo.Run("checkout", "-b", "first")
			first := repo.CommitFile("first.go", "package source\n", "First change")
			repo.Run("branch", "caller")
			repo.Run("checkout", "main")
			repo.Run("checkout", "-b", "second")
			second := repo.CommitFile("second.go", "package source\n", "Second change")
			repo.Run("checkout", "main")
			chdir(t, repo.Dir)

			verdictF := "F"
			verdictP := "P"
			firstTime := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
			secondTime := firstTime.Add(time.Minute)
			firstJob := storage.ReviewJob{ID: 1, GitRef: first, Branch: "first", Status: storage.JobStatusDone, JobType: storage.JobTypeReview, Verdict: &verdictF, FinishedAt: &firstTime}
			secondJob := storage.ReviewJob{ID: 2, GitRef: second, Branch: "second", Status: storage.JobStatusDone, JobType: storage.JobTypeReview, Verdict: &verdictF, FinishedAt: &secondTime}
			firstReview := &storage.Review{
				ID: 1, JobID: 1, Job: &firstJob,
				VerdictBool: testutil.ReviewFixtureVerdict("High: missing cancellation"),
				Output:      "High: missing cancellation",
			}

			var (
				mu         sync.Mutex
				mutated    bool
				mutateErr  error
				fixSHA     string
				closedJobs = map[int64]bool{}
			)
			mutateUserCheckout := func(ctx context.Context) {
				if mutated {
					return
				}
				mutated = true
				if tc.branchSwitch {
					if out, err := exec.CommandContext(ctx, "git", "-C", repo.Dir, "checkout", "caller").CombinedOutput(); err != nil {
						mutateErr = fmt.Errorf("git checkout caller: %w: %s", err, strings.TrimSpace(string(out)))
					}
					return
				}
				if err := os.WriteFile(filepath.Join(repo.Dir, "source.go"), []byte("package source\n// user edit during wait\n"), 0o600); err != nil {
					mutateErr = err
					return
				}
				if err := os.WriteFile(filepath.Join(repo.Dir, "notes.txt"), []byte("User notes during wait\n"), 0o600); err != nil {
					mutateErr = err
				}
			}

			reReviewVerdict := &verdictF
			reReviewOutput := "High: still missing cancellation"
			if tc.reReviewPass {
				reReviewVerdict = &verdictP
				reReviewOutput = "No issues found."
			}
			_ = newMockDaemonBuilder(t).
				WithHandler("/api/jobs", func(w http.ResponseWriter, r *http.Request) {
					mu.Lock()
					defer mu.Unlock()
					q := r.URL.Query()
					if q.Get("id") == "10" {
						mutateUserCheckout(r.Context())
						writeJobs(w, []storage.ReviewJob{{ID: 10, GitRef: fixSHA, Branch: "first", Status: storage.JobStatusDone, JobType: storage.JobTypeReview, Verdict: reReviewVerdict}})
						return
					}
					if q.Get("id") == "11" {
						writeJobs(w, []storage.ReviewJob{{ID: 11, GitRef: q.Get("git_ref"), Branch: "first", Status: storage.JobStatusDone, JobType: storage.JobTypeRange, Verdict: &verdictP}})
						return
					}
					if gitRef := q.Get("git_ref"); gitRef != "" {
						if gitRef != first && gitRef != second && !strings.Contains(gitRef, "..") {
							fixSHA = gitRef
							writeJobs(w, []storage.ReviewJob{{ID: 10, GitRef: fixSHA, Branch: "first", Status: storage.JobStatusDone, JobType: storage.JobTypeReview, Verdict: reReviewVerdict}})
							return
						}
						writeJobs(w, nil)
						return
					}
					writeJobs(w, []storage.ReviewJob{firstJob, secondJob})
				}).
				WithHandler("/api/review", func(w http.ResponseWriter, r *http.Request) {
					mu.Lock()
					defer mu.Unlock()
					q := r.URL.Query()
					if q.Get("job_id") == "10" || (fixSHA != "" && q.Get("sha") == fixSHA) {
						job := storage.ReviewJob{ID: 10, GitRef: fixSHA, Branch: "first", Status: storage.JobStatusDone, JobType: storage.JobTypeReview, Verdict: reReviewVerdict}
						writeJSON(w, &storage.Review{
							ID: 10, JobID: 10, Job: &job, Closed: closedJobs[10],
							VerdictBool: testutil.ReviewFixtureVerdict(reReviewOutput),
							Output:      reReviewOutput,
						})
						return
					}
					if q.Get("sha") == first || q.Get("job_id") == "1" {
						rev := *firstReview
						rev.Closed = closedJobs[1]
						writeJSON(w, &rev)
						return
					}
					if tc.reReviewPass && (q.Get("job_id") == "11" || strings.Contains(q.Get("sha"), "..")) {
						// Branch range review passes so runRefine returns nil.
						rangeJob := storage.ReviewJob{ID: 11, GitRef: q.Get("sha"), Branch: "first", Status: storage.JobStatusDone, JobType: storage.JobTypeRange, Verdict: &verdictP}
						writeJSON(w, &storage.Review{
							ID: 11, JobID: 11, Job: &rangeJob,
							VerdictBool: testutil.ReviewFixtureVerdict("No issues found."),
							Output:      "No issues found.",
						})
						return
					}
					w.WriteHeader(http.StatusNotFound)
				}).
				WithHandler("/api/comments", func(w http.ResponseWriter, _ *http.Request) {
					writeJSON(w, map[string]any{"responses": []storage.Response{}})
				}).
				WithHandler("/api/comment", func(w http.ResponseWriter, _ *http.Request) {
					writeJSON(w, map[string]any{"ok": true})
				}).
				WithHandler("/api/review/close", func(w http.ResponseWriter, r *http.Request) {
					var req struct {
						JobID int64 `json:"job_id"`
					}
					_ = json.NewDecoder(r.Body).Decode(&req)
					mu.Lock()
					closedJobs[req.JobID] = true
					mu.Unlock()
					writeJSON(w, map[string]any{"ok": true})
				}).
				WithHandler("/api/enqueue", func(w http.ResponseWriter, _ *http.Request) {
					writeJSON(w, map[string]any{"id": 11})
				}).Build()

			calls := 0
			name := "refine-all-branches-wait-user-files-test"
			agent.Register(&agent.FakeAgent{NameStr: name, ReviewFn: func(_ context.Context, path, _, _ string, _ io.Writer) (string, error) {
				calls++
				require.NoError(t, os.WriteFile(filepath.Join(path, "first.go"), []byte("package source\n// fixed once\n"), 0o600))
				return "Fixed finding", nil
			}})
			t.Cleanup(func() { agent.Unregister(name) })

			cmd := &cobra.Command{}
			cmd.SetContext(t.Context())
			var err error
			output := captureOutput(t, func() error {
				err = runRefineAllBranches(cmd, refineOptions{
					allBranches: true, quiet: true, agentName: name,
					maxIterations: tc.maxIter, unsafeFlagChanged: true, allowUnsafeAgents: false,
				})
				return nil
			})

			var stateErr *refineCheckoutStateError
			require.ErrorAs(t, err, &stateErr)
			require.ErrorContains(t, err, tc.wantErrText)
			mu.Lock()
			gotMutateErr := mutateErr
			mu.Unlock()
			require.NoError(t, gotMutateErr)
			assert := assert.New(t)
			assert.Equal(1, calls)
			assert.NotContains(output, `Refining branch "second"`)
			if tc.branchSwitch {
				assert.Equal("caller", repo.Run("branch", "--show-current"))
			} else {
				assert.Equal("first", repo.Run("branch", "--show-current"))
				source, readErr := os.ReadFile(filepath.Join(repo.Dir, "source.go"))
				require.NoError(t, readErr)
				assert.Equal("package source\n// user edit during wait\n", string(source))
				notes, readErr := os.ReadFile(filepath.Join(repo.Dir, "notes.txt"))
				require.NoError(t, readErr)
				assert.Equal("User notes during wait\n", string(notes))
			}
		})
	}
}

func TestRefineAbortsNextIterationWhenWorkingTreeBecomesDirtyDuringWait(t *testing.T) {
	originalUnsafe := agent.AllowUnsafeAgents()
	t.Cleanup(func() { agent.SetAllowUnsafeAgents(originalUnsafe) })

	repo := newPlanTestRepo(t, map[string]string{"source.go": "package source\n"})
	repo.Run("branch", "-M", "main")
	repo.Run("checkout", "-b", "feature")
	head := repo.CommitFile("feature.go", "package source\n", "Feature change")
	chdir(t, repo.Dir)

	verdictF := "F"
	initialJob := storage.ReviewJob{ID: 1, GitRef: head, Branch: "feature", Status: storage.JobStatusDone, JobType: storage.JobTypeReview, Verdict: &verdictF}
	initialReview := &storage.Review{
		ID: 1, JobID: 1, Job: &initialJob,
		VerdictBool: testutil.ReviewFixtureVerdict("High: missing check"),
		Output:      "High: missing check",
	}

	var (
		mu        sync.Mutex
		fixSHA    string
		mutated   bool
		mutateErr error
	)
	_ = newMockDaemonBuilder(t).
		WithHandler("/api/jobs", func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			q := r.URL.Query()
			if q.Get("id") == "10" {
				if !mutated {
					mutated = true
					if err := os.WriteFile(filepath.Join(repo.Dir, "source.go"), []byte("package source\n// user edit between iterations\n"), 0o600); err != nil {
						mutateErr = err
					} else if err := os.WriteFile(filepath.Join(repo.Dir, "notes.txt"), []byte("User notes between iterations\n"), 0o600); err != nil {
						mutateErr = err
					}
				}
				writeJobs(w, []storage.ReviewJob{{ID: 10, GitRef: fixSHA, Branch: "feature", Status: storage.JobStatusDone, JobType: storage.JobTypeReview, Verdict: &verdictF}})
				return
			}
			if gitRef := q.Get("git_ref"); gitRef != "" && gitRef != head {
				fixSHA = gitRef
				writeJobs(w, []storage.ReviewJob{{ID: 10, GitRef: fixSHA, Branch: "feature", Status: storage.JobStatusDone, JobType: storage.JobTypeReview, Verdict: &verdictF}})
				return
			}
			writeJobs(w, []storage.ReviewJob{initialJob})
		}).
		WithHandler("/api/review", func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			q := r.URL.Query()
			if q.Get("job_id") == "10" || (fixSHA != "" && q.Get("sha") == fixSHA) {
				job := storage.ReviewJob{ID: 10, GitRef: fixSHA, Branch: "feature", Status: storage.JobStatusDone, JobType: storage.JobTypeReview, Verdict: &verdictF}
				writeJSON(w, &storage.Review{
					ID: 10, JobID: 10, Job: &job,
					VerdictBool: testutil.ReviewFixtureVerdict("High: still failing"),
					Output:      "High: still failing",
				})
				return
			}
			if q.Get("sha") == head || q.Get("job_id") == "1" {
				writeJSON(w, initialReview)
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}).
		WithHandler("/api/comments", func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, map[string]any{"responses": []storage.Response{}})
		}).
		WithHandler("/api/comment", func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, map[string]any{"ok": true})
		}).
		WithHandler("/api/review/close", func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, map[string]any{"ok": true})
		}).Build()

	calls := 0
	name := "refine-dirty-between-iterations-test"
	agent.Register(&agent.FakeAgent{NameStr: name, ReviewFn: func(_ context.Context, path, _, _ string, _ io.Writer) (string, error) {
		calls++
		require.NoError(t, os.WriteFile(filepath.Join(path, "feature.go"), []byte(fmt.Sprintf("package source\n// fix %d\n", calls)), 0o600))
		return "Fixed finding", nil
	}})
	t.Cleanup(func() { agent.Unregister(name) })

	err := runRefine(t.Context(), RunContext{
		WorkingDir:      repo.Dir,
		PostCommitDelay: time.Millisecond,
	}, refineOptions{
		agentName: name, quiet: true, maxIterations: 3,
		unsafeFlagChanged: true, allowUnsafeAgents: false,
	})

	var stateErr *refineCheckoutStateError
	require.ErrorAs(t, err, &stateErr)
	require.ErrorContains(t, err, "working tree changed during refine")
	mu.Lock()
	wantFixSHA := fixSHA
	gotMutateErr := mutateErr
	mu.Unlock()
	require.NoError(t, gotMutateErr)
	assert := assert.New(t)
	assert.Equal(1, calls)
	assert.Equal(wantFixSHA, repo.HeadSHA())
	source, readErr := os.ReadFile(filepath.Join(repo.Dir, "source.go"))
	require.NoError(t, readErr)
	assert.Equal("package source\n// user edit between iterations\n", string(source))
	notes, readErr := os.ReadFile(filepath.Join(repo.Dir, "notes.txt"))
	require.NoError(t, readErr)
	assert.Equal("User notes between iterations\n", string(notes))
}

func TestRefineAllBranchesCleanFailureContinuesAndRestoresOriginalBranch(t *testing.T) {
	originalUnsafe := agent.AllowUnsafeAgents()
	t.Cleanup(func() { agent.SetAllowUnsafeAgents(originalUnsafe) })

	repo := newPlanTestRepo(t, map[string]string{"source.go": "package source\n"})
	repo.Run("branch", "-M", "main")
	repo.Run("checkout", "-b", "first")
	first := repo.CommitFile("first.go", "package source\n", "First change")
	repo.Run("checkout", "main")
	repo.Run("checkout", "-b", "second")
	second := repo.CommitFile("second.go", "package source\n", "Second change")
	repo.Run("checkout", "main")
	chdir(t, repo.Dir)

	verdict := "F"
	firstTime := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	secondTime := firstTime.Add(time.Minute)
	firstJob := storage.ReviewJob{ID: 1, GitRef: first, Branch: "first", Status: storage.JobStatusDone, JobType: storage.JobTypeReview, Verdict: &verdict, FinishedAt: &firstTime}
	secondJob := storage.ReviewJob{ID: 2, GitRef: second, Branch: "second", Status: storage.JobStatusDone, JobType: storage.JobTypeReview, Verdict: &verdict, FinishedAt: &secondTime}
	reviews := map[string]*storage.Review{
		first:  {ID: 1, JobID: 1, Job: &firstJob, VerdictBool: testutil.ReviewFixtureVerdict("High: first"), Output: "High: first"},
		second: {ID: 2, JobID: 2, Job: &secondJob, VerdictBool: testutil.ReviewFixtureVerdict("High: second"), Output: "High: second"},
	}

	_ = newMockDaemonBuilder(t).
		WithJobs([]storage.ReviewJob{firstJob, secondJob}).
		WithHandler("/api/review", func(w http.ResponseWriter, r *http.Request) {
			if rev, ok := reviews[r.URL.Query().Get("sha")]; ok {
				writeJSON(w, rev)
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}).Build()

	name := "refine-all-branches-clean-failure-test"
	agent.Register(&agent.FakeAgent{NameStr: name})
	t.Cleanup(func() { agent.Unregister(name) })

	cmd := &cobra.Command{}
	cmd.SetContext(t.Context())
	var err error
	output := captureOutput(t, func() error {
		err = runRefineAllBranches(cmd, refineOptions{
			allBranches: true, quiet: true, agentName: name,
			maxIterations: 0, unsafeFlagChanged: true, allowUnsafeAgents: false,
		})
		return nil
	})

	require.ErrorContains(t, err, "refine failed on 2 branch(es): first, second")
	assert.Contains(t, output, `Refining branch "first"`)
	assert.Contains(t, output, `Refining branch "second"`)
	assert.Equal(t, "main", repo.Run("branch", "--show-current"))
}

func TestRefineAllBranchesPreservesDirtyTreeOnCommitFailure(t *testing.T) {
	originalUnsafe := agent.AllowUnsafeAgents()
	t.Cleanup(func() { agent.SetAllowUnsafeAgents(originalUnsafe) })

	repo := newPlanTestRepo(t, map[string]string{"source.go": "package source\n"})
	repo.Run("branch", "-M", "main")
	repo.Run("checkout", "-b", "first")
	first := repo.CommitFile("first.go", "package source\n", "First change")
	repo.Run("checkout", "main")
	repo.Run("checkout", "-b", "second")
	second := repo.CommitFile("second.go", "package source\n", "Second change")
	repo.Run("checkout", "main")
	chdir(t, repo.Dir)

	// Force a deterministic non-hook commit failure regardless of host env or
	// hostname by requiring explicit config identity and unsetting it.
	for _, envVar := range []string{"EMAIL", "GIT_AUTHOR_NAME", "GIT_AUTHOR_EMAIL", "GIT_COMMITTER_NAME", "GIT_COMMITTER_EMAIL"} {
		t.Setenv(envVar, "")
	}
	repo.Run("config", "user.useConfigOnly", "true")
	repo.Run("config", "--unset", "user.name")
	repo.Run("config", "--unset", "user.email")

	verdict := "F"
	firstTime := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	secondTime := firstTime.Add(time.Minute)
	firstJob := storage.ReviewJob{ID: 1, GitRef: first, Branch: "first", Status: storage.JobStatusDone, JobType: storage.JobTypeReview, Verdict: &verdict, FinishedAt: &firstTime}
	secondJob := storage.ReviewJob{ID: 2, GitRef: second, Branch: "second", Status: storage.JobStatusDone, JobType: storage.JobTypeReview, Verdict: &verdict, FinishedAt: &secondTime}
	firstReview := &storage.Review{
		ID: 1, JobID: 1, Job: &firstJob,
		VerdictBool: testutil.ReviewFixtureVerdict("High: missing check"),
		Output:      "High: missing check",
	}

	_ = newMockDaemonBuilder(t).
		WithJobs([]storage.ReviewJob{firstJob, secondJob}).
		WithHandler("/api/review", func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("sha") == first || r.URL.Query().Get("job_id") == "1" {
				writeJSON(w, firstReview)
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}).
		WithHandler("/api/comments", func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, map[string]any{"responses": []storage.Response{}})
		}).Build()

	calls := 0
	name := "refine-all-branches-commit-fail-test"
	agent.Register(&agent.FakeAgent{NameStr: name, ReviewFn: func(_ context.Context, path, _, _ string, _ io.Writer) (string, error) {
		calls++
		require.NoError(t, os.WriteFile(filepath.Join(path, "first.go"), []byte("package source\n// patched\n"), 0o600))
		return "Fixed finding", nil
	}})
	t.Cleanup(func() { agent.Unregister(name) })

	cmd := &cobra.Command{}
	cmd.SetContext(t.Context())
	var err error
	output := captureOutput(t, func() error {
		err = runRefineAllBranches(cmd, refineOptions{
			allBranches: true, quiet: true, agentName: name,
			maxIterations: 1, unsafeFlagChanged: true, allowUnsafeAgents: false,
		})
		return nil
	})

	var stateErr *refineCheckoutStateError
	require.ErrorAs(t, err, &stateErr)
	require.ErrorContains(t, err, "working tree is not clean")
	require.ErrorContains(t, err, "failed to commit changes")
	assert := assert.New(t)
	assert.Equal(1, calls)
	assert.NotContains(output, `Refining branch "second"`)
	assert.Equal("first", repo.Run("branch", "--show-current"))
	content, readErr := os.ReadFile(filepath.Join(repo.Dir, "first.go"))
	require.NoError(t, readErr)
	assert.Equal("package source\n// patched\n", string(content))
}

func TestRefineContinuesWhenUserCommitsCleanlyBetweenIterations(t *testing.T) {
	originalUnsafe := agent.AllowUnsafeAgents()
	t.Cleanup(func() { agent.SetAllowUnsafeAgents(originalUnsafe) })

	repo := newPlanTestRepo(t, map[string]string{"source.go": "package source\n"})
	repo.Run("branch", "-M", "main")
	repo.Run("checkout", "-b", "feature")
	head := repo.CommitFile("feature.go", "package source\n", "Feature change")
	chdir(t, repo.Dir)

	verdictF := "F"
	verdictP := "P"
	initialJob := storage.ReviewJob{ID: 1, GitRef: head, Branch: "feature", Status: storage.JobStatusDone, JobType: storage.JobTypeReview, Verdict: &verdictF}
	initialReview := &storage.Review{
		ID: 1, JobID: 1, Job: &initialJob,
		VerdictBool: testutil.ReviewFixtureVerdict("High: missing check"),
		Output:      "High: missing check",
	}

	var (
		mu          sync.Mutex
		fixSHAs     []string
		userCommit  string
		userErr     error
		closedJobs  = map[int64]bool{}
		secondJobID int64
	)
	_ = newMockDaemonBuilder(t).
		WithHandler("/api/jobs", func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			q := r.URL.Query()
			switch q.Get("id") {
			case "10":
				if userCommit == "" {
					if err := os.WriteFile(filepath.Join(repo.Dir, "user.go"), []byte("package source\n// user commit\n"), 0o600); err != nil {
						userErr = err
					} else if out, err := exec.CommandContext(r.Context(), "git", "-C", repo.Dir, "add", "user.go").CombinedOutput(); err != nil {
						userErr = fmt.Errorf("git add: %w: %s", err, strings.TrimSpace(string(out)))
					} else if out, err := exec.CommandContext(r.Context(), "git", "-C", repo.Dir, "commit", "-m", "User commit").CombinedOutput(); err != nil {
						userErr = fmt.Errorf("git commit: %w: %s", err, strings.TrimSpace(string(out)))
					} else if out, err := exec.CommandContext(r.Context(), "git", "-C", repo.Dir, "rev-parse", "HEAD").CombinedOutput(); err != nil {
						userErr = fmt.Errorf("git rev-parse: %w: %s", err, strings.TrimSpace(string(out)))
					} else {
						userCommit = strings.TrimSpace(string(out))
					}
				}
				writeJobs(w, []storage.ReviewJob{{ID: 10, GitRef: fixSHAs[0], Branch: "feature", Status: storage.JobStatusDone, JobType: storage.JobTypeReview, Verdict: &verdictF}})
				return
			case "11":
				writeJobs(w, []storage.ReviewJob{{ID: 11, GitRef: fixSHAs[1], Branch: "feature", Status: storage.JobStatusDone, JobType: storage.JobTypeReview, Verdict: &verdictP}})
				return
			case "12":
				writeJobs(w, []storage.ReviewJob{{ID: 12, GitRef: q.Get("git_ref"), Branch: "feature", Status: storage.JobStatusDone, JobType: storage.JobTypeRange, Verdict: &verdictP}})
				return
			}
			if gitRef := q.Get("git_ref"); gitRef != "" && gitRef != head && gitRef != userCommit && !strings.Contains(gitRef, "..") {
				if len(fixSHAs) == 0 || fixSHAs[len(fixSHAs)-1] != gitRef {
					fixSHAs = append(fixSHAs, gitRef)
				}
				if len(fixSHAs) == 1 {
					writeJobs(w, []storage.ReviewJob{{ID: 10, GitRef: gitRef, Branch: "feature", Status: storage.JobStatusDone, JobType: storage.JobTypeReview, Verdict: &verdictF}})
					return
				}
				secondJobID = 11
				writeJobs(w, []storage.ReviewJob{{ID: secondJobID, GitRef: gitRef, Branch: "feature", Status: storage.JobStatusDone, JobType: storage.JobTypeReview, Verdict: &verdictP}})
				return
			}
			writeJobs(w, nil)
		}).
		WithHandler("/api/review", func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			q := r.URL.Query()
			switch {
			case q.Get("job_id") == "10" || (len(fixSHAs) > 0 && q.Get("sha") == fixSHAs[0]):
				job := storage.ReviewJob{ID: 10, GitRef: fixSHAs[0], Branch: "feature", Status: storage.JobStatusDone, JobType: storage.JobTypeReview, Verdict: &verdictF}
				writeJSON(w, &storage.Review{
					ID: 10, JobID: 10, Job: &job, Closed: closedJobs[10],
					VerdictBool: testutil.ReviewFixtureVerdict("High: still failing"),
					Output:      "High: still failing",
				})
				return
			case q.Get("job_id") == "11" || (len(fixSHAs) > 1 && q.Get("sha") == fixSHAs[1]):
				job := storage.ReviewJob{ID: 11, GitRef: fixSHAs[1], Branch: "feature", Status: storage.JobStatusDone, JobType: storage.JobTypeReview, Verdict: &verdictP}
				writeJSON(w, &storage.Review{
					ID: 11, JobID: 11, Job: &job, Closed: closedJobs[11],
					VerdictBool: testutil.ReviewFixtureVerdict("No issues found."),
					Output:      "No issues found.",
				})
				return
			case q.Get("job_id") == "12" || strings.Contains(q.Get("sha"), ".."):
				job := storage.ReviewJob{ID: 12, GitRef: q.Get("sha"), Branch: "feature", Status: storage.JobStatusDone, JobType: storage.JobTypeRange, Verdict: &verdictP}
				writeJSON(w, &storage.Review{
					ID: 12, JobID: 12, Job: &job,
					VerdictBool: testutil.ReviewFixtureVerdict("No issues found."),
					Output:      "No issues found.",
				})
				return
			case q.Get("sha") == head || q.Get("job_id") == "1":
				rev := *initialReview
				rev.Closed = closedJobs[1]
				writeJSON(w, &rev)
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}).
		WithHandler("/api/comments", func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, map[string]any{"responses": []storage.Response{}})
		}).
		WithHandler("/api/comment", func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, map[string]any{"ok": true})
		}).
		WithHandler("/api/review/close", func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				JobID int64 `json:"job_id"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			closedJobs[req.JobID] = true
			mu.Unlock()
			writeJSON(w, map[string]any{"ok": true})
		}).
		WithHandler("/api/enqueue", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusCreated)
			writeJSON(w, map[string]any{"id": 12})
		}).Build()

	calls := 0
	name := "refine-clean-commit-between-iterations-test"
	agent.Register(&agent.FakeAgent{NameStr: name, ReviewFn: func(_ context.Context, path, _, _ string, _ io.Writer) (string, error) {
		calls++
		require.NoError(t, os.WriteFile(filepath.Join(path, "feature.go"), []byte(fmt.Sprintf("package source\n// fix %d\n", calls)), 0o600))
		return "Fixed finding", nil
	}})
	t.Cleanup(func() { agent.Unregister(name) })

	err := runRefine(t.Context(), RunContext{
		WorkingDir:      repo.Dir,
		PostCommitDelay: time.Millisecond,
	}, refineOptions{
		agentName: name, quiet: true, maxIterations: 3,
		unsafeFlagChanged: true, allowUnsafeAgents: false,
	})
	require.NoError(t, err)
	mu.Lock()
	gotUserErr := userErr
	gotUserCommit := userCommit
	mu.Unlock()
	require.NoError(t, gotUserErr)
	assert.Equal(t, 2, calls)
	assert.Contains(t, repo.Run("rev-list", "HEAD"), gotUserCommit)
}

func TestRefineAllBranchesRestoresDetachedHEADOnCleanFailure(t *testing.T) {
	originalUnsafe := agent.AllowUnsafeAgents()
	t.Cleanup(func() { agent.SetAllowUnsafeAgents(originalUnsafe) })

	repo := newPlanTestRepo(t, map[string]string{"source.go": "package source\n"})
	repo.Run("branch", "-M", "main")
	mainSHA := repo.HeadSHA()
	repo.Run("checkout", "-b", "first")
	first := repo.CommitFile("first.go", "package source\n", "First change")
	repo.Run("checkout", "--detach", mainSHA)
	chdir(t, repo.Dir)

	verdict := "F"
	firstJob := storage.ReviewJob{ID: 1, GitRef: first, Branch: "first", Status: storage.JobStatusDone, JobType: storage.JobTypeReview, Verdict: &verdict}
	firstReview := &storage.Review{
		ID: 1, JobID: 1, Job: &firstJob,
		VerdictBool: testutil.ReviewFixtureVerdict("High: first"),
		Output:      "High: first",
	}

	_ = newMockDaemonBuilder(t).
		WithJobs([]storage.ReviewJob{firstJob}).
		WithHandler("/api/review", func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("sha") == first {
				writeJSON(w, firstReview)
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}).Build()

	name := "refine-all-branches-detached-head-test"
	agent.Register(&agent.FakeAgent{NameStr: name})
	t.Cleanup(func() { agent.Unregister(name) })

	cmd := &cobra.Command{}
	cmd.SetContext(t.Context())
	err := runRefineAllBranches(cmd, refineOptions{
		allBranches: true, quiet: true, agentName: name,
		maxIterations: 0, unsafeFlagChanged: true, allowUnsafeAgents: false,
	})
	require.ErrorContains(t, err, "refine failed on 1 branch(es): first")
	assert.Empty(t, repo.Run("branch", "--show-current"))
	assert.Equal(t, mainSHA, repo.HeadSHA())
}

func TestRefineAllBranchesContinuesWhenHookRepairCommitsCleanly(t *testing.T) {
	originalUnsafe := agent.AllowUnsafeAgents()
	t.Cleanup(func() { agent.SetAllowUnsafeAgents(originalUnsafe) })

	repo := newPlanTestRepo(t, map[string]string{"source.go": "package source\n"})
	repo.Run("branch", "-M", "main")
	repo.Run("checkout", "-b", "first")
	first := repo.CommitFile("first.go", "package source\n", "First change")
	repo.Run("checkout", "main")
	repo.Run("checkout", "-b", "second")
	second := repo.CommitFile("second.go", "package source\n", "Second change")
	repo.Run("checkout", "main")
	chdir(t, repo.Dir)

	// Install a pre-commit hook that always fails on first commit attempt.
	require.NoError(t, os.WriteFile(filepath.Join(repo.Dir, ".git", "hooks", "pre-commit"), []byte("#!/bin/sh\necho hook failed >&2\nexit 1\n"), 0o755))

	verdict := "F"
	firstTime := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	secondTime := firstTime.Add(time.Minute)
	firstJob := storage.ReviewJob{ID: 1, GitRef: first, Branch: "first", Status: storage.JobStatusDone, JobType: storage.JobTypeReview, Verdict: &verdict, FinishedAt: &firstTime}
	secondJob := storage.ReviewJob{ID: 2, GitRef: second, Branch: "second", Status: storage.JobStatusDone, JobType: storage.JobTypeReview, Verdict: &verdict, FinishedAt: &secondTime}
	reviews := map[string]*storage.Review{
		first:  {ID: 1, JobID: 1, Job: &firstJob, VerdictBool: testutil.ReviewFixtureVerdict("High: first"), Output: "High: first"},
		second: {ID: 2, JobID: 2, Job: &secondJob, VerdictBool: testutil.ReviewFixtureVerdict("High: second"), Output: "High: second"},
	}

	_ = newMockDaemonBuilder(t).
		WithJobs([]storage.ReviewJob{firstJob, secondJob}).
		WithHandler("/api/review", func(w http.ResponseWriter, r *http.Request) {
			if rev, ok := reviews[r.URL.Query().Get("sha")]; ok {
				writeJSON(w, rev)
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}).
		WithHandler("/api/comments", func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, map[string]any{"responses": []storage.Response{}})
		}).
		WithHandler("/api/comment", func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, map[string]any{"ok": true})
		}).Build()

	name := "refine-all-branches-hook-repair-commit-test"
	agent.Register(&agent.FakeAgent{NameStr: name, ReviewFn: func(_ context.Context, path, _, _ string, _ io.Writer) (string, error) {
		if path == repo.Dir {
			// Hook repair runs in repo.Dir and commits directly with --no-verify,
			// leaving a clean working tree on "first".
			repo.Run("commit", "--no-verify", "-m", "hook repair commit")
			return "Committed directly", nil
		}
		if repo.Run("branch", "--show-current") == "first" {
			require.NoError(t, os.WriteFile(filepath.Join(path, "first.go"), []byte("package source\n// fixed\n"), 0o600))
			return "Fixed first", nil
		}
		return "No changes", nil
	}})
	t.Cleanup(func() { agent.Unregister(name) })

	cmd := &cobra.Command{}
	cmd.SetContext(t.Context())
	var err error
	output := captureOutput(t, func() error {
		err = runRefineAllBranches(cmd, refineOptions{
			allBranches: true, quiet: true, agentName: name,
			maxIterations: 1, unsafeFlagChanged: true, allowUnsafeAgents: false,
		})
		return nil
	})

	require.ErrorContains(t, err, "refine failed on")
	assert.Contains(t, output, `Refining branch "first"`)
	assert.Contains(t, output, `Refining branch "second"`)
	assert.Equal(t, "main", repo.Run("branch", "--show-current"))
}

func TestRefineAllBranchesSkipsBranchWithDifferentSubmoduleCommit(t *testing.T) {
	originalUnsafe := agent.AllowUnsafeAgents()
	t.Cleanup(func() { agent.SetAllowUnsafeAgents(originalUnsafe) })

	parent, submoduleSource := newRepoWithSubmodule(t)
	parent.Run("branch", "-M", "main")
	nextSubSHA := submoduleSource.CommitFile("sub.txt", "next\n", "advance submodule")

	parent.Run("checkout", "-b", "first")
	parent.Run("update-index", "--cacheinfo", "160000", nextSubSHA, "vendor/sub")
	parent.Run("commit", "-m", "advance submodule pointer")
	first := parent.CommitFile("first.go", "package source\n", "First change")

	parent.Run("checkout", "main")
	parent.Run("checkout", "-b", "second")
	second := parent.CommitFile("second.go", "package source\n", "Second change")
	parent.Run("checkout", "main")
	chdir(t, parent.Dir)

	verdict := "F"
	firstTime := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	secondTime := firstTime.Add(time.Minute)
	firstJob := storage.ReviewJob{ID: 1, GitRef: first, Branch: "first", Status: storage.JobStatusDone, JobType: storage.JobTypeReview, Verdict: &verdict, FinishedAt: &firstTime}
	secondJob := storage.ReviewJob{ID: 2, GitRef: second, Branch: "second", Status: storage.JobStatusDone, JobType: storage.JobTypeReview, Verdict: &verdict, FinishedAt: &secondTime}
	reviews := map[string]*storage.Review{
		first:  {ID: 1, JobID: 1, Job: &firstJob, VerdictBool: testutil.ReviewFixtureVerdict("High: first"), Output: "High: first"},
		second: {ID: 2, JobID: 2, Job: &secondJob, VerdictBool: testutil.ReviewFixtureVerdict("High: second"), Output: "High: second"},
	}

	_ = newMockDaemonBuilder(t).
		WithJobs([]storage.ReviewJob{firstJob, secondJob}).
		WithHandler("/api/review", func(w http.ResponseWriter, r *http.Request) {
			if rev, ok := reviews[r.URL.Query().Get("sha")]; ok {
				writeJSON(w, rev)
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}).
		WithHandler("/api/comments", func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, map[string]any{"responses": []storage.Response{}})
		}).
		WithHandler("/api/comment", func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, map[string]any{"ok": true})
		}).Build()

	var refinedBranches []string
	name := "refine-all-branches-submodule-pointer-test"
	agent.Register(&agent.FakeAgent{NameStr: name, ReviewFn: func(_ context.Context, _, _, _ string, _ io.Writer) (string, error) {
		refinedBranches = append(refinedBranches, parent.Run("branch", "--show-current"))
		return "No changes", nil
	}})
	t.Cleanup(func() { agent.Unregister(name) })

	cmd := &cobra.Command{}
	cmd.SetContext(t.Context())
	var err error
	output := captureOutput(t, func() error {
		err = runRefineAllBranches(cmd, refineOptions{
			allBranches: true, quiet: true, agentName: name,
			maxIterations: 1, unsafeFlagChanged: true, allowUnsafeAgents: false,
		})
		return nil
	})

	require.ErrorContains(t, err, "refine failed on")
	assert := assert.New(t)
	assert.Contains(output, `Warning: skipping "first": branch has a different submodule commit (vendor/sub)`)
	assert.Contains(output, `Refining branch "second"`)
	assert.Equal([]string{"second"}, refinedBranches)
	assert.Equal("main", parent.Run("branch", "--show-current"))
}
