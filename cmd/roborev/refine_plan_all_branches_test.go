package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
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
	security, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: other.ID, GitRef: head, Branch: "feature", JobType: storage.JobTypeReview, ReviewType: "security", Agent: "test"})
	require.NoError(t, err)
	_, err = db.ClaimJob("worker")
	require.NoError(t, err)
	require.NoError(t, testutil.CompleteReviewFixture(db, security.ID, "worker", "", "No issues found."))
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
