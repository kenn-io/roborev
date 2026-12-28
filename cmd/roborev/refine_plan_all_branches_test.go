package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"
	"uuid"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/cmd/roborev/clitest"
	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon"
	"go.kenn.io/roborev/internal/git"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

func TestRefineAllBranchesRestoresBranchAfterWaitOutage(t *testing.T) {
	repo := clitest.NewPlanTestRepo(t, map[string]string{"source.go": "package source\n"})
	repo.Run("branch", "-M", "main")
	repo.Run("checkout", "-b", "first")
	first := repo.CommitFile("first.go", "package source\n", "First change")
	repo.Run("checkout", "main")
	repo.Run("checkout", "-b", "second")
	second := repo.CommitFile("second.go", "package source\n", "Second change")
	repo.Run("checkout", "main")
	clitest.Chdir(t, repo.Dir)
	verdict := "F"
	firstTime := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	secondTime := firstTime.Add(time.Minute)
	jobs := []storage.ReviewJob{
		{ID: 1, GitRef: first, Branch: "first", Status: storage.JobStatusDone, JobType: storage.JobTypeReview, Verdict: &verdict, FinishedAt: &firstTime},
		{ID: 2, GitRef: second, Branch: "second", Status: storage.JobStatusDone, JobType: storage.JobTypeReview, Verdict: &verdict, FinishedAt: &secondTime},
	}
	pending := storage.ReviewJob{ID: 7, GitRef: first, Status: storage.JobStatusRunning, JobType: storage.JobTypeReview}
	_ = clitest.NewMockDaemonBuilder(t).
		WithHandler("/api/jobs", func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("id") != "" {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			if r.URL.Query().Get("git_ref") == first {
				clitest.WriteJobs(w, []storage.ReviewJob{pending})
				return
			}
			clitest.WriteJobs(w, jobs)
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
	output := clitest.CaptureOutput(t, func() error {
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

func TestRefineAllBranchesSkipsDefaultBranchReviews(t *testing.T) {
	originalUnsafe := agent.AllowUnsafeAgents()
	t.Cleanup(func() { agent.SetAllowUnsafeAgents(originalUnsafe) })
	repo := clitest.NewPlanTestRepo(t, map[string]string{"source.go": "package source\n"})
	repo.Run("branch", "-M", "main")
	base := repo.HeadSHA()
	repo.Run("checkout", "-b", "feature")
	head := repo.CommitFile("next.go", "package source\n", "Feature")
	repo.Run("checkout", "main")
	clitest.Chdir(t, repo.Dir)
	clitest.NewMockDaemonBuilder(t).WithJobs([]storage.ReviewJob{
		{ID: 1, GitRef: base, Branch: "main", Status: storage.JobStatusDone, JobType: storage.JobTypeSynthesis, Source: storage.JobSourceCIBranch, Verdict: new("F")},
		{ID: 2, GitRef: head, Branch: "feature", Status: storage.JobStatusDone, JobType: storage.JobTypeReview, Verdict: new("F")},
	}).WithReview(1, "Missing validation").WithReview(2, "Missing bounds check").Build()
	name := "refine-all-branches-default-test"
	agent.Register(&agent.FakeAgent{NameStr: name})
	t.Cleanup(func() { agent.Unregister(name) })
	cmd := &cobra.Command{}
	cmd.SetContext(t.Context())
	var err error
	// Stop at discovery without allowing a fix iteration.
	output := clitest.CaptureOutput(t, func() error {
		err = runRefineAllBranches(cmd, refineOptions{allBranches: true, agentName: name, maxIterations: 0, unsafeFlagChanged: true})
		return nil
	})
	require.ErrorContains(t, err, "refine failed on 1 branch(es): feature")
	assert.Contains(t, output, "Found 1 branch(es) with failed reviews: feature")
	assert.Contains(t, output, "check out main, then run `roborev refine --since <commit>^`")

	listCmd, listed := clitest.NewTestCmd(t)
	listCmd.SetContext(t.Context())
	require.NoError(t, runRefineList(listCmd, refineOptions{allBranches: true}))
	assert.Contains(t, listed.String(), "Job #1\n")
	assert.Contains(t, listed.String(), "for default-branch reviews, check out that branch first: roborev refine --since <commit>^")
}

func TestRefineAllBranchesPreservesCallerChangesDuringPlanning(t *testing.T) {
	for _, branchChange := range []bool{false, true} {
		t.Run(map[bool]string{false: "file edits", true: "branch switch"}[branchChange], func(t *testing.T) {
			originalUnsafe := agent.AllowUnsafeAgents()
			t.Cleanup(func() { agent.SetAllowUnsafeAgents(originalUnsafe) })
			repo := clitest.NewPlanTestRepo(t, map[string]string{"source.go": "package source\n"})
			repo.Run("branch", "-M", "main")
			repo.Run("checkout", "-b", "feature")
			head := repo.CommitFile("next.go", "package source\n", "Add next source")
			repo.Run("branch", "caller")
			repo.Run("checkout", "main")
			clitest.Chdir(t, repo.Dir)
			verdict := "F"
			job := storage.ReviewJob{ID: 7, GitRef: head, Branch: "feature", Status: storage.JobStatusDone, JobType: storage.JobTypeReview, Verdict: &verdict}
			review := &storage.Review{
				ID: 7, JobID: 7, Job: &job,
				VerdictBool: testutil.ReviewFixtureVerdict("High: missing cancellation"),
				Output:      "High: missing cancellation",
			}
			_ = clitest.NewMockDaemonBuilder(t).
				WithJobs([]storage.ReviewJob{job}).
				WithHandler("/api/review", func(w http.ResponseWriter, _ *http.Request) {
					clitest.WriteJSON(w, review)
				}).
				WithHandler("/api/comments", func(w http.ResponseWriter, _ *http.Request) {
					clitest.WriteJSON(w, map[string]any{"responses": []storage.Response{}})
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

func completeRefineReview(t *testing.T, db *storage.DB, opts storage.EnqueueOpts, output string) int64 {
	t.Helper()
	opts.Agent = "test"
	job, err := db.EnqueueJob(opts)
	require.NoError(t, err)
	_, err = db.ClaimJob("worker")
	require.NoError(t, err)
	require.NoError(t, testutil.CompleteReviewFixture(db, job.ID, "worker", "", output))
	return job.ID
}

func TestRefineSkipsDefaultReviewOutsideLocalMain(t *testing.T) {
	repo := clitest.NewPlanTestRepo(t, map[string]string{"source.go": "package source\n"})
	repo.Run("branch", "-M", "main")
	base := repo.HeadSHA()
	repo.CheckoutNewBranch("feature")
	head := repo.CommitFile("next.go", "package source\n", "Feature")
	require.Nil(t, findMainReviewSince(t, repo, base, head))
}

func TestRefineSkipsMainReviewOnFeatureWithSharedCommit(t *testing.T) {
	repo := clitest.NewPlanTestRepo(t, map[string]string{"source.go": "package source\n"})
	repo.Run("branch", "-M", "main")
	base := repo.HeadSHA()
	head := repo.CommitFile("next.go", "package source\n", "Shared")
	repo.CheckoutNewBranch("feature")
	clitest.Chdir(t, repo.Dir)
	assert.Nil(t, findMainReviewSince(t, repo, base, head))
	cmd, out := clitest.NewTestCmd(t)
	cmd.SetContext(t.Context())
	require.NoError(t, runRefinePlanOnly(cmd, refineOptions{planOnly: true, since: base, agentName: "test"}))
	assert.Contains(t, out.String(), "No failed reviews to plan.")
}

func findMainReviewSince(t *testing.T, repo *clitest.GitRepo, base, head string) *storage.Review {
	t.Helper()
	db := testutil.OpenTestDB(t)
	owner, err := db.GetOrCreateRepo(repo.Dir, "", "")
	require.NoError(t, err)
	completeRefineReview(t, db, storage.EnqueueOpts{
		RepoID: owner.ID, GitRef: base + ".." + head, Branch: "main",
		JobType: storage.JobTypeReview, Source: storage.JobSourceCIBranch,
	}, "High: missing cancellation check")
	server := daemon.NewServer(db, config.DefaultConfig(), "")
	t.Cleanup(func() { _ = server.Close() })
	clitest.DaemonFromHandler(t, server.Handler())
	client, err := daemon.NewHTTPClientFromRuntime(t.Context())
	require.NoError(t, err)
	commits, err := git.GetCommitsSince(repo.Dir, base)
	require.NoError(t, err)
	review, err := findFailedReviewForBranch(t.Context(), client, repo.Dir, commits, nil)
	require.NoError(t, err)
	return review
}

func TestRefineDiscoversReviewsAcrossClones(t *testing.T) {
	repo := clitest.NewPlanTestRepo(t, map[string]string{"source.go": "package source\n"})
	repo.Run("branch", "-M", "main")
	base := repo.HeadSHA()
	repo.CheckoutNewBranch("feature")
	head := repo.CommitFile("next.go", "package source\n", "Feature")
	repo.AddRemote("origin", "https://example.com/team/project.git")
	clitest.Chdir(t, repo.Dir)
	db := testutil.OpenTestDB(t)
	other, err := db.GetOrCreateRepo(t.TempDir(), "git@example.com:team/project", "remote")
	require.NoError(t, err)
	fork, err := db.GetOrCreateRepo(t.TempDir(), "https://example.com/fork/project.git", "remote")
	require.NoError(t, err)
	opts := storage.EnqueueOpts{RepoID: fork.ID, GitRef: head, Branch: "feature", JobType: storage.JobTypeReview}
	completeRefineReview(t, db, opts, "High: fork finding")
	opts.RepoID = other.ID
	want := completeRefineReview(t, db, opts, "High: missing cancellation check")
	opts.GitRef, opts.ReviewType, opts.Source = base, "design", storage.JobSourceAutoDesign
	pass := completeRefineReview(t, db, opts, "No issues found.")
	opts.GitRef = head
	completeRefineReview(t, db, opts, "High: automatic finding")
	opts.Source = storage.JobSourceAutoDesignDuplicate
	completeRefineReview(t, db, opts, "High: duplicate finding")
	completeRefineReview(t, db, storage.EnqueueOpts{RepoID: other.ID, GitRef: head, Branch: "feature", JobType: storage.JobTypeReview, ReviewType: "security"}, "No issues found.")
	server := daemon.NewServer(db, config.DefaultConfig(), "")
	t.Cleanup(func() { _ = server.Close() })
	clitest.DaemonFromHandler(t, server.Handler())
	client, err := daemon.NewHTTPClientFromRuntime(t.Context())
	require.NoError(t, err)
	review, err := findFailedReviewForBranch(t.Context(), client, repo.Dir, []string{base, head}, nil)
	require.NoError(t, err)
	require.NotNil(t, review)
	require.Equal(t, want, review.JobID)
	passing, err := client.GetReviewByJobID(t.Context(), pass)
	require.NoError(t, err)
	assert.False(t, passing.Closed)
	opts.Source = ""
	manual := completeRefineReview(t, db, opts, "High: requested design finding")
	// The other clone has a private commit, a branch missing locally,
	// and a main branch that already contains the feature.
	for _, ref := range []struct{ sha, branch string }{{"0123456789012345678901234567890123456789", "feature"}, {head, "missing"}, {head, "main"}} {
		completeRefineReview(t, db, storage.EnqueueOpts{RepoID: other.ID, GitRef: ref.sha, Branch: ref.branch, JobType: storage.JobTypeReview}, "High: missing cancellation check")
	}
	for _, args := range [][]string{{"--list"}, {"--list", "--all-branches"}} {
		out := runForStdout(t, refineCmd(), args...)
		assert.Contains(t, out, fmt.Sprintf("Job #%d\n", want))
		assert.Contains(t, out, fmt.Sprintf("Job #%d\n", manual))
		assert.Contains(t, out, "Found 2 failed review")
	}
	const name = "refine-shared-test"
	agent.Register(&agent.FakeAgent{NameStr: name, ReviewFn: func(_ context.Context, _, sha, _ string, _ io.Writer) (string, error) {
		assert.Equal(t, head, sha)
		return "Check cancellation before starting work", nil
	}})
	t.Cleanup(func() { agent.Unregister(name) })
	for _, opts := range []refineOptions{{since: base}, {allBranches: true}} {
		opts.planOnly, opts.agentName, opts.quiet = true, name, true
		cmd, out := clitest.NewTestCmd(t)
		cmd.SetContext(t.Context())
		require.NoError(t, runRefinePlanOnly(cmd, opts))
		assert.Contains(t, out.String(), "Check cancellation before starting work")
	}
	// Stop at discovery without allowing a fix iteration.
	cmd, _ := clitest.NewTestCmd(t)
	cmd.SetContext(t.Context())
	previous := agent.AllowUnsafeAgents()
	t.Cleanup(func() { agent.SetAllowUnsafeAgents(previous) })
	output := clitest.CaptureOutput(t, func() error {
		err = runRefineAllBranches(cmd, refineOptions{allBranches: true, agentName: name, maxIterations: 0, unsafeFlagChanged: true})
		return nil
	})
	assert.Contains(t, output, "Found 1 branch(es) with failed reviews: feature")
	require.ErrorContains(t, err, "refine failed on 1 branch(es): feature")

	branchless := completeRefineReview(t, db, storage.EnqueueOpts{RepoID: other.ID, GitRef: head, JobType: storage.JobTypeReview}, "High: missing cancellation check")
	preview, listed := clitest.NewTestCmd(t)
	preview.SetContext(t.Context())
	require.NoError(t, runRefineList(preview, refineOptions{branch: "feature"}))
	assert.Contains(t, listed.String(), fmt.Sprintf("Job #%d\n", branchless))
	repo.Run("checkout", "main")
	for _, all := range []bool{false, true} {
		cmd, out := clitest.NewTestCmd(t)
		cmd.SetContext(t.Context())
		require.NoError(t, runRefineList(cmd, refineOptions{allBranches: all}))
		if all {
			assert.Contains(t, out.String(), fmt.Sprintf("Job #%d\n", branchless))
		} else {
			assert.NotContains(t, out.String(), fmt.Sprintf("Job #%d\n", branchless))
		}
	}
}

func TestRefineListBranchlessDirtyReviews(t *testing.T) {
	repo := clitest.NewPlanTestRepo(t, map[string]string{"source.go": "package source\n"})
	clitest.Chdir(t, repo.Dir)
	verdict := "F"
	dirty := storage.ReviewJob{ID: 1, RepoPath: repo.Dir, GitRef: "dirty", JobType: storage.JobTypeDirty, Status: storage.JobStatusDone, Verdict: &verdict}
	panel := dirty
	panel.ID, panel.JobType = 2, storage.JobTypeSynthesis
	clitest.NewMockDaemonBuilder(t).WithJobs([]storage.ReviewJob{dirty, panel}).WithReview(dirty.ID, "ordinary").WithReview(panel.ID, "combined").Build()

	cmd, out := clitest.NewTestCmd(t)
	cmd.SetContext(t.Context())
	require.NoError(t, runRefineList(cmd, refineOptions{branch: "main"}))
	assert.Contains(t, out.String(), "Job #1\n")
	assert.Contains(t, out.String(), "Job #2\n")
}

func TestRefineKeepsOnlyLocalBranchlessCompactReviews(t *testing.T) {
	repo := clitest.NewPlanTestRepo(t, map[string]string{"source.go": "package source\n"})
	verdict := "F"
	local := storage.ReviewJob{ID: 1, RepoPath: repo.Dir, JobType: storage.JobTypeCompact, Status: storage.JobStatusDone, Verdict: &verdict}
	other := local
	other.ID, other.RepoPath = 2, t.TempDir()
	clitest.NewMockDaemonBuilder(t).WithJobs([]storage.ReviewJob{local, other}).Build()

	jobs, err := queryRefineBranchFailures(t.Context(), repo.Dir, "main", io.Discard)
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	assert.Equal(t, local.ID, jobs[0].ID)
}

func TestRefineReusesOpenRangeFailureAcrossClones(t *testing.T) {
	repo := clitest.NewPlanTestRepo(t, map[string]string{"source.go": "package source\n"})
	base := repo.HeadSHA()
	repo.CheckoutNewBranch("feature")
	head := repo.CommitFile("next.go", "package source\n", "Feature")
	repo.AddRemote("origin", "https://example.com/team/project.git")
	clitest.Chdir(t, repo.Dir)
	db := testutil.OpenTestDB(t)
	other, err := db.GetOrCreateRepo(t.TempDir(), "git@example.com:team/project", "remote")
	require.NoError(t, err)
	server := daemon.NewServer(db, config.DefaultConfig(), "")
	t.Cleanup(func() { _ = server.Close() })
	handler := server.Handler()
	clitest.DaemonFromHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
			jobID := completeRefineReview(t, db, storage.EnqueueOpts{RepoID: other.ID, GitRef: base + ".." + head, Branch: "feature", JobType: storage.JobTypeRange}, tc.output)
			if tc.closed {
				require.NoError(t, db.MarkReviewClosedByJobID(jobID, true))
			}
			fixes := 0
			err := runRefineHistoryTest(t, repo, base, 2, &agent.FakeAgent{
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

func TestRefineIgnoresCIReviews(t *testing.T) {
	repo := clitest.NewPlanTestRepo(t, map[string]string{"source.go": "package source\n"})
	base := repo.HeadSHA()
	head := repo.CommitFile("next.go", "package source\n", "Feature")
	db := testutil.OpenTestDB(t)
	owner, err := db.GetOrCreateRepo(repo.Dir, "", "")
	require.NoError(t, err)
	server := daemon.NewServer(db, config.DefaultConfig(), "")
	t.Cleanup(func() { _ = server.Close() })
	clitest.DaemonFromHandler(t, server.Handler())
	client, err := daemon.NewHTTPClientFromRuntime(t.Context())
	require.NoError(t, err)
	enqueue := func(ref, source string) int64 {
		t.Helper()
		job, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: owner.ID, GitRef: ref, JobType: storage.JobTypeReview, Agent: "test", Source: source})
		require.NoError(t, err)
		return job.ID
	}
	ref := base + ".." + head
	opts := storage.EnqueueOpts{RepoID: owner.ID, GitRef: ref, JobType: storage.JobTypeReview, Source: storage.JobSourceCI}
	completeRefineReview(t, db, opts, "No issues found.")
	review, _, err := resolvePendingReviewRef(t.Context(), client, repo.Dir, ref)
	require.NoError(t, err)
	assert.Nil(t, review)
	opts.Source = ""
	localRange := completeRefineReview(t, db, opts, "High: missing cancellation check")
	_, err = db.EnqueueJob(storage.EnqueueOpts{RepoID: owner.ID, GitRef: ref, JobType: storage.JobTypeSynthesis, PanelRole: storage.PanelRoleSynthesis, Agent: "test", Source: storage.JobSourceCI})
	require.NoError(t, err)
	pending, err := client.FindPendingJobForRef(t.Context(), repo.Dir, ref)
	require.NoError(t, err)
	assert.Nil(t, pending)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	review, _, err = resolvePendingReviewRef(ctx, client, repo.Dir, ref)
	require.NoError(t, err)
	require.NotNil(t, review)
	assert.Equal(t, localRange, review.JobID)

	local := enqueue(head, "")
	enqueue(head, storage.JobSourceCIBranch)
	job, err := findPendingJobForBranch(t.Context(), client, repo.Dir, []string{head})
	require.NoError(t, err)
	require.NotNil(t, job)
	assert.Equal(t, local, job.ID)
}

func TestRefineBranchReviewWithNewerCI(t *testing.T) {
	for _, tc := range []struct {
		name  string
		local bool
	}{
		{"local failure", true}, {"CI only", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := clitest.NewPlanTestRepo(t, map[string]string{"source.go": "package source\n"})
			base := repo.HeadSHA()
			ref := base + ".." + repo.CommitFile("next.go", "package source\n", "Feature")
			db := testutil.OpenTestDB(t)
			owner, err := db.GetOrCreateRepo(repo.Dir, "", "")
			require.NoError(t, err)
			opts := storage.EnqueueOpts{RepoID: owner.ID, GitRef: ref, JobType: storage.JobTypeRange}
			if tc.local {
				completeRefineReview(t, db, opts, "High: missing cancellation check")
			}
			opts.Source = storage.JobSourceCI
			completeRefineReview(t, db, opts, "High: CI-only finding")
			server := daemon.NewServer(db, config.DefaultConfig(), "")
			t.Cleanup(func() { _ = server.Close() })
			handler := server.Handler()
			var enqueued []string
			clitest.DaemonFromHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/enqueue" {
					var body struct {
						GitRef string `json:"git_ref"`
					}
					assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
					enqueued = append(enqueued, body.GitRef)
					http.Error(w, "stop after enqueue", http.StatusBadRequest)
					return
				}
				handler.ServeHTTP(w, r)
			}))
			var prompts []string
			err = runRefineHistoryTest(t, repo, base, 1, &agent.FakeAgent{
				NameStr: "refine-branch-test",
				ReviewFn: func(_ context.Context, _, _, prompt string, _ io.Writer) (string, error) {
					prompts = append(prompts, prompt)
					return "No changes needed", nil
				},
			})
			if tc.local {
				require.Len(t, prompts, 1, "%v", err)
				assert.Contains(t, prompts[0], "missing cancellation check")
				assert.NotContains(t, prompts[0], "CI-only finding")
				assert.Empty(t, enqueued)
			} else {
				require.ErrorContains(t, err, "failed to enqueue branch review")
				assert.Equal(t, []string{ref}, enqueued)
				assert.Empty(t, prompts)
			}
		})
	}
}

func TestRefineListDetachedHistory(t *testing.T) {
	repo := clitest.NewPlanTestRepo(t, map[string]string{"f.txt": "x"})
	repo.Run("branch", "-M", "main")
	base := repo.HeadSHA()
	repo.CheckoutNewBranch("topic")
	head := repo.CommitFile("b", "b", "topic")
	other := repo.CommitFile("b", "c", "later")
	repo.Run("branch", "dirty", head)
	repo.Run("tag", "-a", "v1.0", "-m", "release", head)
	tagged := base + ".." + repo.Run("rev-parse", "v1.0")
	repo.Run("checkout", "--detach", head)
	clitest.Chdir(t, repo.Dir)
	clitest.NewMockDaemonBuilder(t).WithHandler("/api/jobs", func(w http.ResponseWriter, r *http.Request) {
		clitest.WriteJobs(w, []storage.ReviewJob{
			{ID: 7, GitRef: tagged, Status: storage.JobStatusDone, JobType: storage.JobTypeRange, Verdict: new("F")},
			{ID: 6, GitRef: "dirty", Status: storage.JobStatusDone, JobType: storage.JobTypeSynthesis, Verdict: new("F")},
			{ID: 5, GitRef: "dirty", Status: storage.JobStatusDone, JobType: storage.JobTypeDirty, Verdict: new("F")},
			{ID: 4, GitRef: other, Status: storage.JobStatusDone, JobType: storage.JobTypeCompact, Verdict: new("F")},
			{ID: 3, Branch: "topic", GitRef: other, Status: storage.JobStatusDone, JobType: storage.JobTypeReview, Verdict: new("F")},
			{ID: 1, Branch: "main", GitRef: base, Status: storage.JobStatusDone, JobType: storage.JobTypeReview, Verdict: new("F")},
			{ID: 2, Branch: "topic", GitRef: head, Status: storage.JobStatusDone, JobType: storage.JobTypeReview, Verdict: new("F")},
			{ID: 8, Branch: "main", GitRef: base, Status: storage.JobStatusDone, JobType: storage.JobTypeSynthesis, Source: storage.JobSourceCIBranch, Verdict: new("F")},
		})
	}).WithHandler("/api/review", func(w http.ResponseWriter, r *http.Request) { clitest.WriteJSON(w, findingsReview) }).Build()
	cmd, out := clitest.NewTestCmd(t)
	cmd.SetContext(t.Context())
	require.NoError(t, runRefineList(cmd, refineOptions{}))
	assert.Contains(t, out.String(), "Job #2")
	assert.Contains(t, out.String(), "Job #1")
	assert.Contains(t, out.String(), "Job #7")
	assert.NotContains(t, out.String(), "Job #4")
	assert.NotContains(t, out.String(), "Job #5")
	assert.NotContains(t, out.String(), "Job #6")
	assert.NotContains(t, out.String(), "Job #3")
	assert.NotContains(t, out.String(), "Job #8")
}

func TestRefineNamedCommitWithoutDaemonStatus(t *testing.T) {
	repo := clitest.NewPlanTestRepo(t, map[string]string{"source.go": "package source\n"})
	job := storage.ReviewJob{
		ID: 1, RepoPath: repo.Dir, SourceMachineID: new(uuid.New()), JobType: storage.JobTypeReview,
		Branch: "main", GitRef: repo.HeadSHA(), Status: storage.JobStatusDone, Verdict: new("F"),
	}
	clitest.NewMockDaemon(t, clitest.MockRefineHooks{
		OnGetJobs: func(w http.ResponseWriter, _ *http.Request, _ *clitest.MockRefineState) bool {
			clitest.WriteJobs(w, []storage.ReviewJob{job})
			return true
		},
		OnStatus: func(w http.ResponseWriter, _ *http.Request, _ *clitest.MockRefineState) bool {
			w.WriteHeader(http.StatusServiceUnavailable)
			return true
		},
	})

	for _, tc := range []struct{ recorded, requested string }{
		{"main", "main"},
		{"main", ""},
		{"", "main"},
	} {
		job.Branch = tc.recorded
		jobs, err := queryRefineBranchFailures(t.Context(), repo.Dir, tc.requested, io.Discard)
		require.NoError(t, err)
		require.Len(t, jobs, 1)
		assert.Equal(t, job.ID, jobs[0].ID)
	}
}
