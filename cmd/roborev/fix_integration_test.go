//go:build integration

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/cmd/roborev/clitest"
	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon"
	"go.kenn.io/roborev/internal/githook"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

func TestEnqueueIfNeeded(t *testing.T) {
	const sha = "abc123def456"
	for _, tc := range []struct {
		name string
		hook bool
	}{
		{name: "no hook"},
		{name: "installed hook without a job", hook: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := testutil.NewGitRepo(t)
			if tc.hook {
				repo.WriteNamedHook("post-commit", githook.GeneratePostCommit())
			}
			var shaChecks, enqueues atomic.Int32
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/jobs":
					if r.URL.Query().Get("git_ref") == sha {
						shaChecks.Add(1)
					}
					clitest.WriteJobs(w, []storage.ReviewJob{})
				case "/api/enqueue":
					enqueues.Add(1)
					var req daemon.EnqueueRequest
					assert.NoError(t, json.NewDecoder(r.Body).Decode(&req))
					assert.Equal(t, storage.JobSourcePostCommit, req.Source)
					assert.Equal(t, sha, req.GitRef)
					w.WriteHeader(http.StatusCreated)
				default:
					http.NotFound(w, r)
				}
			}))
			defer ts.Close()
			clitest.PatchServerAddr(t, ts.URL)

			require.NoError(t, enqueueIfNeeded(t.Context(), ts.URL, repo.Path(), sha))
			assert.EqualValues(t, 1, shaChecks.Load())
			assert.EqualValues(t, 1, enqueues.Load())
		})
	}
}

// withFreshTestAgent registers a brand-new *agent.TestAgent under the
// name "test", returning the instance so the test can read its
// recorded calls. Restores the default test agent in cleanup.
func withFreshTestAgent(t *testing.T) *agent.TestAgent {
	t.Helper()
	a := agent.NewTestAgent()
	agent.Register(a)
	t.Cleanup(func() {
		agent.Unregister("test")
		agent.Register(agent.NewTestAgent())
	})
	return a
}

func TestRunFixBatch_CountCapGroupsIntoTwoTwoOne(t *testing.T) {
	tester := withFreshTestAgent(t)

	repo := clitest.CreateTestRepo(t, map[string]string{"f.txt": "x"})

	jobs := []storage.ReviewJob{
		{ID: 1, Status: storage.JobStatusDone, RepoPath: repo.Dir, GitRef: "abc123", Agent: "test"},
		{ID: 2, Status: storage.JobStatusDone, RepoPath: repo.Dir, GitRef: "abc123", Agent: "test"},
		{ID: 3, Status: storage.JobStatusDone, RepoPath: repo.Dir, GitRef: "abc123", Agent: "test"},
		{ID: 4, Status: storage.JobStatusDone, RepoPath: repo.Dir, GitRef: "abc123", Agent: "test"},
		{ID: 5, Status: storage.JobStatusDone, RepoPath: repo.Dir, GitRef: "abc123", Agent: "test"},
	}
	_ = clitest.NewMockDaemonBuilder(t).
		WithJobs(jobs).
		WithReview(1, "F1: missing error handling").
		WithReview(2, "F2: unused variable").
		WithReview(3, "F3: deadlock").
		WithReview(4, "F4: race").
		WithReview(5, "F5: leak").
		Build()

	_, err := clitest.RunWithOutput(t, repo.Dir, func(cmd *cobra.Command) error {
		opts := fixOptions{agentName: "test", quiet: true}
		base, err := resolveFixAgent(repo.Dir, opts)
		if err != nil {
			return err
		}
		tracker := &fixSessionTracker{
			base: base,
			out:  cmd.OutOrStdout(),
		}
		return runFixBatch(cmd, []int64{1, 2, 3, 4, 5}, "", false, false, false, 2, opts, tracker)
	})
	require.NoError(t, err)

	calls := tester.Calls()
	require.Len(t, calls, 3, "5 jobs / batch-size 2 = 3 invocations")
	assert.Contains(t, calls[0].Prompt, "F1")
	assert.Contains(t, calls[0].Prompt, "F2")
	assert.Contains(t, calls[1].Prompt, "F3")
	assert.Contains(t, calls[1].Prompt, "F4")
	assert.Contains(t, calls[2].Prompt, "F5")
	assert.NotContains(t, calls[2].Prompt, "F4")
}

func TestRunFix_ResumeChainsSessionAcrossSingleJobCalls(t *testing.T) {
	tester := withFreshTestAgent(t)

	repo := clitest.CreateTestRepo(t, map[string]string{"f.txt": "x"})

	jobs := []storage.ReviewJob{
		{ID: 11, Status: storage.JobStatusDone, RepoPath: repo.Dir, GitRef: "abc123", Agent: "test"},
		{ID: 12, Status: storage.JobStatusDone, RepoPath: repo.Dir, GitRef: "abc123", Agent: "test"},
		{ID: 13, Status: storage.JobStatusDone, RepoPath: repo.Dir, GitRef: "abc123", Agent: "test"},
	}
	_ = clitest.NewMockDaemonBuilder(t).
		WithJobs(jobs).
		WithReview(11, "Issue 1").
		WithReview(12, "Issue 2").
		WithReview(13, "Issue 3").
		Build()

	_, err := clitest.RunWithOutput(t, repo.Dir, func(cmd *cobra.Command) error {
		opts := fixOptions{agentName: "test", quiet: true, resume: true}
		base, err := resolveFixAgent(repo.Dir, opts)
		if err != nil {
			return err
		}
		tracker := &fixSessionTracker{
			enabled: true,
			base:    base,
			quiet:   true,
			out:     cmd.OutOrStdout(),
		}
		return runFix(cmd, []int64{11, 12, 13}, opts, tracker)
	})
	require.NoError(t, err)

	calls := tester.Calls()
	require.Len(t, calls, 3)
	assert.Empty(t, calls[0].SessionID, "first call is fresh")
	assert.Equal(t, "test-session-1", calls[1].SessionID, "second call resumes session 1")
	assert.Equal(t, "test-session-1", calls[2].SessionID,
		"third call resumes session 1 — chain preserved because the test agent echoes incoming IDs")
}

func TestFixCmdResumeExistingSession(t *testing.T) {
	for _, mode := range []string{"single", "batch"} {
		t.Run(mode, func(t *testing.T) {
			tester := withFreshTestAgent(t)
			repo := clitest.CreateTestRepo(t, map[string]string{"f.txt": "x"})
			jobs := []storage.ReviewJob{
				{ID: 11, Status: storage.JobStatusDone, RepoPath: repo.Dir, GitRef: "abc123", Agent: "test"},
				{ID: 12, Status: storage.JobStatusDone, RepoPath: repo.Dir, GitRef: "abc123", Agent: "test"},
			}
			clitest.NewMockDaemonBuilder(t).WithJobs(jobs).
				WithReview(11, "Issue 1").
				WithReview(12, "Issue 2").
				Build()

			const sessionID = "test-session-from-earlier-run"
			args := []string{"--agent", "test", "--resume-session", sessionID, "11", "12"}
			if mode == "batch" {
				args = append(args, "--batch-size", "1")
			}
			out, err := clitest.RunWithOutput(t, repo.Dir, func(parent *cobra.Command) error {
				cmd := fixCmd()
				cmd.SetOut(parent.OutOrStdout())
				cmd.SetArgs(args)
				return cmd.ExecuteContext(parent.Context())
			})
			require.NoError(t, err)

			calls := tester.Calls()
			require.Len(t, calls, 2)
			assert := assert.New(t)
			assert.Equal(sessionID, calls[0].SessionID)
			assert.Equal(sessionID, calls[1].SessionID)
			assert.Equal(2, strings.Count(out, "Resuming session test-session"))
			t.Logf("First and second fix calls received session ID %q and %q", calls[0].SessionID, calls[1].SessionID)
		})
	}
}

func TestFixCmdResumeExistingSessionStopsWhenFirstCallFails(t *testing.T) {
	for _, mode := range []string{"single", "batch"} {
		t.Run(mode, func(t *testing.T) {
			tester := withFreshTestAgent(t)
			tester.Fail = true
			repo := clitest.CreateTestRepo(t, map[string]string{"f.txt": "x"})
			jobs := []storage.ReviewJob{
				{ID: 11, Status: storage.JobStatusDone, RepoPath: repo.Dir, GitRef: "abc123", Agent: "test"},
				{ID: 12, Status: storage.JobStatusDone, RepoPath: repo.Dir, GitRef: "abc123", Agent: "test"},
			}
			clitest.NewMockDaemonBuilder(t).WithJobs(jobs).
				WithReview(11, "Issue 1").
				WithReview(12, "Issue 2").
				Build()

			args := []string{"--agent", "test", "--resume-session", "test-session-from-earlier-run", "11", "12"}
			if mode == "batch" {
				// Batch mode otherwise warns and continues past a failed batch.
				args = append(args, "--batch-size", "1")
			}
			_, err := clitest.RunWithOutput(t, repo.Dir, func(parent *cobra.Command) error {
				cmd := fixCmd()
				cmd.SetOut(parent.OutOrStdout())
				cmd.SetArgs(args)
				return cmd.ExecuteContext(parent.Context())
			})
			require.ErrorIs(t, err, errStartFixSession)

			calls := tester.Calls()
			require.Len(t, calls, 1, "no fresh session starts after the supplied session fails")
			assert.Equal(t, "test-session-from-earlier-run", calls[0].SessionID)
		})
	}
}

func TestRunFix_BatchSizeAndResumeCombined(t *testing.T) {
	tester := withFreshTestAgent(t)

	repo := clitest.CreateTestRepo(t, map[string]string{"f.txt": "x"})

	jobs := make([]storage.ReviewJob, 6)
	builder := clitest.NewMockDaemonBuilder(t)
	for i := range 6 {
		jobs[i] = storage.ReviewJob{ID: int64(20 + i), Status: storage.JobStatusDone, RepoPath: repo.Dir, GitRef: "abc123", Agent: "test"}
		builder = builder.WithReview(int64(20+i), fmt.Sprintf("issue %d", i))
	}
	_ = builder.WithJobs(jobs).Build()

	_, err := clitest.RunWithOutput(t, repo.Dir, func(cmd *cobra.Command) error {
		opts := fixOptions{agentName: "test", quiet: true, resume: true}
		base, err := resolveFixAgent(repo.Dir, opts)
		if err != nil {
			return err
		}
		tracker := &fixSessionTracker{
			enabled: true,
			base:    base,
			quiet:   true,
			out:     cmd.OutOrStdout(),
		}
		return runFixBatch(cmd, []int64{20, 21, 22, 23, 24, 25}, "", false, false, false, 3, opts, tracker)
	})
	require.NoError(t, err)

	calls := tester.Calls()
	require.Len(t, calls, 2, "6 jobs / batch-size 3 = 2 invocations")
	assert.Empty(t, calls[0].SessionID)
	assert.Equal(t, "test-session-1", calls[1].SessionID)
}

// resumeDirAgent records the directories its resume check is asked about.
type resumeDirAgent struct {
	*agent.TestAgent
	dirs *[]string
}

func (a resumeDirAgent) CheckSessionResume(sessionID, dir string) error {
	*a.dirs = append(*a.dirs, dir)
	return nil
}

// A batch fix runs its agent in the current checkout, so the resume check must
// ask about that checkout, not the main repository the jobs were reviewed in.
func TestRunFixBatch_ChecksResumeInCurrentWorktree(t *testing.T) {
	withFreshTestAgent(t)

	repo := clitest.CreateTestRepo(t, map[string]string{"f.txt": "x"})
	worktree := filepath.Join(t.TempDir(), "linked")
	repo.Run("worktree", "add", "--detach", worktree)

	jobs := []storage.ReviewJob{
		{ID: 41, Status: storage.JobStatusDone, RepoPath: repo.Dir, GitRef: "abc123", Agent: "test"},
		{ID: 42, Status: storage.JobStatusDone, RepoPath: repo.Dir, GitRef: "abc123", Agent: "test"},
	}
	_ = clitest.NewMockDaemonBuilder(t).
		WithJobs(jobs).
		WithReview(41, "issue 1").
		WithReview(42, "issue 2").
		Build()

	var dirs []string
	_, err := clitest.RunWithOutput(t, worktree, func(cmd *cobra.Command) error {
		tracker := &fixSessionTracker{
			enabled: true,
			base:    resumeDirAgent{TestAgent: agent.NewTestAgent(), dirs: &dirs},
			quiet:   true,
			out:     cmd.OutOrStdout(),
		}
		return runFixBatch(cmd, []int64{41, 42}, "", false, false, false, 1, fixOptions{agentName: "test", quiet: true, resume: true}, tracker)
	})
	require.NoError(t, err)

	require.Len(t, dirs, 1, "only the second batch has a session to check")
	want, err := filepath.EvalSymlinks(worktree)
	require.NoError(t, err)
	got, err := filepath.EvalSymlinks(dirs[0])
	require.NoError(t, err)
	assert.Equal(t, want, got)
}

// failOnNthAgent wraps an Agent and returns an error on the failOn-th
// call (1-based). Other methods pass through.
type failOnNthAgent struct {
	inner  *agent.TestAgent
	failOn int
	calls  *int
}

func (a *failOnNthAgent) Name() string { return a.inner.Name() }
func (a *failOnNthAgent) Review(ctx context.Context, repoPath, commitSHA, prompt string, output io.Writer) (string, error) {
	*a.calls++
	if *a.calls == a.failOn {
		// Still record the call so we can assert SessionID was passed in.
		_, _ = a.inner.Review(ctx, repoPath, commitSHA, prompt, io.Discard)
		return "", fmt.Errorf("simulated failure on call %d", a.failOn)
	}
	return a.inner.Review(ctx, repoPath, commitSHA, prompt, output)
}

func (a *failOnNthAgent) WithReasoning(level agent.ReasoningLevel) agent.Agent {
	return &failOnNthAgent{inner: a.inner.WithReasoning(level).(*agent.TestAgent), failOn: a.failOn, calls: a.calls}
}

func (a *failOnNthAgent) WithAgentic(agentic bool) agent.Agent {
	return a
}

func (a *failOnNthAgent) WithModel(model string) agent.Agent {
	return a
}

func (a *failOnNthAgent) WithSessionID(id string) agent.Agent {
	return &failOnNthAgent{inner: a.inner.WithSessionID(id).(*agent.TestAgent), failOn: a.failOn, calls: a.calls}
}
func (a *failOnNthAgent) CommandLine() string { return a.inner.CommandLine() }

// namedAgent overrides Name() to keep the registry happy after
// substitution. It intentionally does NOT implement SessionAgent so
// wrapping a non-session inner agent doesn't accidentally advertise
// resume support to the tracker.
type namedAgent struct {
	name  string
	inner agent.Agent
}

func (a *namedAgent) Name() string { return a.name }
func (a *namedAgent) Review(ctx context.Context, repoPath, commitSHA, prompt string, output io.Writer) (string, error) {
	return a.inner.Review(ctx, repoPath, commitSHA, prompt, output)
}

func (a *namedAgent) WithReasoning(level agent.ReasoningLevel) agent.Agent {
	return &namedAgent{name: a.name, inner: a.inner.WithReasoning(level)}
}

func (a *namedAgent) WithAgentic(agentic bool) agent.Agent {
	return &namedAgent{name: a.name, inner: a.inner.WithAgentic(agentic)}
}

func (a *namedAgent) WithModel(model string) agent.Agent {
	return &namedAgent{name: a.name, inner: a.inner.WithModel(model)}
}
func (a *namedAgent) CommandLine() string { return a.inner.CommandLine() }

// namedSessionAgent extends namedAgent with WithSessionID for cases
// where the inner agent supports session resume (e.g. the cascade test).
type namedSessionAgent struct {
	namedAgent
}

func (a *namedSessionAgent) WithReasoning(level agent.ReasoningLevel) agent.Agent {
	return &namedSessionAgent{namedAgent: namedAgent{name: a.name, inner: a.inner.WithReasoning(level)}}
}

func (a *namedSessionAgent) WithAgentic(agentic bool) agent.Agent {
	return &namedSessionAgent{namedAgent: namedAgent{name: a.name, inner: a.inner.WithAgentic(agentic)}}
}

func (a *namedSessionAgent) WithModel(model string) agent.Agent {
	return &namedSessionAgent{namedAgent: namedAgent{name: a.name, inner: a.inner.WithModel(model)}}
}

func (a *namedSessionAgent) WithSessionID(id string) agent.Agent {
	if sa, ok := a.inner.(agent.SessionAgent); ok {
		return &namedSessionAgent{namedAgent: namedAgent{name: a.name, inner: sa.WithSessionID(id)}}
	}
	return a
}

func TestRunFix_ResumeCascadeBrokenOnError(t *testing.T) {
	tester := withFreshTestAgent(t)
	callIdx := 0

	// Replace the registered "test" agent with a wrapper that fails on call 2.
	failer := &failOnNthAgent{inner: tester, failOn: 2, calls: &callIdx}
	agent.Unregister("test")
	agent.Register(&namedSessionAgent{namedAgent: namedAgent{name: "test", inner: failer}})
	t.Cleanup(func() {
		agent.Unregister("test")
		agent.Register(agent.NewTestAgent())
	})

	repo := clitest.CreateTestRepo(t, map[string]string{"f.txt": "x"})

	jobs := make([]storage.ReviewJob, 6)
	builder := clitest.NewMockDaemonBuilder(t)
	for i := range 6 {
		jobs[i] = storage.ReviewJob{ID: int64(30 + i), Status: storage.JobStatusDone, RepoPath: repo.Dir, GitRef: "abc123", Agent: "test"}
		builder = builder.WithReview(int64(30+i), fmt.Sprintf("issue %d", i))
	}
	_ = builder.WithJobs(jobs).Build()

	_, err := clitest.RunWithOutput(t, repo.Dir, func(cmd *cobra.Command) error {
		opts := fixOptions{agentName: "test", quiet: true, resume: true}
		base, err := resolveFixAgent(repo.Dir, opts)
		if err != nil {
			return err
		}
		tracker := &fixSessionTracker{
			enabled: true,
			base:    base,
			quiet:   true,
			out:     cmd.OutOrStdout(),
		}
		// Report the failure after the third batch starts a fresh session.
		return runFixBatch(cmd, []int64{30, 31, 32, 33, 34, 35}, "", false, false, false, 2, opts, tracker)
	})
	require.ErrorContains(t, err, "error in batch 2")

	calls := tester.Calls()
	require.GreaterOrEqual(t, len(calls), 3,
		"3 invocations expected: success, fail (still records), success-fresh")
	assert.Empty(t, calls[0].SessionID, "first call fresh")
	assert.Equal(t, "test-session-1", calls[1].SessionID, "second call attempted resume before failing")
	assert.Empty(t, calls[2].SessionID, "third call starts fresh after Reset()")
}

type nonSessionStub struct{ calls int }

func (a *nonSessionStub) Name() string { return "test" }
func (a *nonSessionStub) Review(ctx context.Context, repoPath, commitSHA, prompt string, output io.Writer) (string, error) {
	a.calls++
	if output != nil {
		_, _ = output.Write([]byte("plain output"))
	}
	return "ok", nil
}
func (a *nonSessionStub) WithReasoning(level agent.ReasoningLevel) agent.Agent { return a }
func (a *nonSessionStub) WithAgentic(agentic bool) agent.Agent                 { return a }
func (a *nonSessionStub) WithModel(model string) agent.Agent                   { return a }
func (a *nonSessionStub) CommandLine() string                                  { return "test" }

func TestRunFix_ResumeWithNonSessionAgentWarnsOnce(t *testing.T) {
	stub := &nonSessionStub{}
	agent.Unregister("test")
	agent.Register(&namedAgent{name: "test", inner: stub})
	t.Cleanup(func() {
		agent.Unregister("test")
		agent.Register(agent.NewTestAgent())
	})

	repo := clitest.CreateTestRepo(t, map[string]string{"f.txt": "x"})

	_ = clitest.NewMockDaemonBuilder(t).
		WithJobs([]storage.ReviewJob{
			{ID: 50, Status: storage.JobStatusDone, RepoPath: repo.Dir, GitRef: "abc123", Agent: "test"},
			{ID: 51, Status: storage.JobStatusDone, RepoPath: repo.Dir, GitRef: "abc123", Agent: "test"},
		}).
		WithReview(50, "f").
		WithReview(51, "f").
		Build()

	out, err := clitest.RunWithOutput(t, repo.Dir, func(cmd *cobra.Command) error {
		opts := fixOptions{agentName: "test", resume: true}
		base, err := resolveFixAgent(repo.Dir, opts)
		if err != nil {
			return err
		}
		tracker := &fixSessionTracker{
			enabled: true,
			base:    base,
			out:     cmd.OutOrStdout(),
		}
		return runFix(cmd, []int64{50, 51}, opts, tracker)
	})
	require.NoError(t, err)

	assert.Equal(t, 2, stub.calls, "both jobs should reach the agent")
	count := strings.Count(out, "does not support session resume")
	assert.Equal(t, 1, count, "warning fires exactly once across multiple calls")
}

func TestRunFix_QuietSuppressesResumeAndUnsupportedWarnings(t *testing.T) {
	stub := &nonSessionStub{}
	agent.Unregister("test")
	agent.Register(&namedAgent{name: "test", inner: stub})
	t.Cleanup(func() {
		agent.Unregister("test")
		agent.Register(agent.NewTestAgent())
	})

	repo := clitest.CreateTestRepo(t, map[string]string{"f.txt": "x"})

	_ = clitest.NewMockDaemonBuilder(t).
		WithJobs([]storage.ReviewJob{
			{ID: 60, Status: storage.JobStatusDone, RepoPath: repo.Dir, GitRef: "abc123", Agent: "test"},
			{ID: 61, Status: storage.JobStatusDone, RepoPath: repo.Dir, GitRef: "abc123", Agent: "test"},
		}).
		WithReview(60, "f").
		WithReview(61, "f").
		Build()

	out, err := clitest.RunWithOutput(t, repo.Dir, func(cmd *cobra.Command) error {
		opts := fixOptions{agentName: "test", quiet: true, resume: true}
		base, err := resolveFixAgent(repo.Dir, opts)
		if err != nil {
			return err
		}
		tracker := &fixSessionTracker{
			enabled: true,
			base:    base,
			quiet:   true,
			out:     cmd.OutOrStdout(),
		}
		return runFix(cmd, []int64{60, 61}, opts, tracker)
	})
	require.NoError(t, err)

	assert.Equal(t, 2, stub.calls, "both jobs should reach the agent")
	assert.NotContains(t, out, "does not support session resume")
	assert.NotContains(t, out, "Resuming session")
}

// unresumableTestAgent is the test agent with a resume check that always fails.
type unresumableTestAgent struct{ *agent.TestAgent }

func (a unresumableTestAgent) CheckSessionResume(id, dir string) error {
	return errors.New("recorded in another directory")
}

func TestRunFix_ResumeWarningPrintsInsideTheBatchItAffects(t *testing.T) {
	withFreshTestAgent(t)
	repo := clitest.CreateTestRepo(t, map[string]string{"f.txt": "x"})

	jobs := []storage.ReviewJob{
		{ID: 31, Status: storage.JobStatusDone, RepoPath: repo.Dir, GitRef: "abc123", Agent: "test"},
		{ID: 32, Status: storage.JobStatusDone, RepoPath: repo.Dir, GitRef: "abc123", Agent: "test"},
	}
	_ = clitest.NewMockDaemonBuilder(t).
		WithJobs(jobs).
		WithReview(31, "Issue 1").
		WithReview(32, "Issue 2").
		Build()

	out, err := clitest.RunWithOutput(t, repo.Dir, func(cmd *cobra.Command) error {
		opts := fixOptions{agentName: "test", resume: true}
		base, err := resolveFixAgent(repo.Dir, fixOptions{agentName: "test"})
		if err != nil {
			return err
		}
		tracker := &fixSessionTracker{
			enabled: true,
			base:    unresumableTestAgent{base.(*agent.TestAgent)},
			out:     cmd.OutOrStdout(),
		}
		return runFixBatch(cmd, []int64{31, 32}, "", false, false, false, 1, opts, tracker)
	})
	require.NoError(t, err)
	header2 := strings.Index(out, "=== Batch 2/2")
	warning := strings.Index(out, "cannot resume session")
	require.NotEqual(t, -1, header2, out)
	require.NotEqual(t, -1, warning, out)
	assert.Greater(t, warning, header2, "warning must follow the header of the batch it affects:\n%s", out)
	assert.Less(t, warning, strings.Index(out, "Job 32 findings"), out)
}

func TestFixNoChangesDuringRun(t *testing.T) {
	patchFixDaemonRetryForTest(t, nil)
	for _, mode := range []string{"commit", "batch commit", "edit", "below threshold", "commit during backup", "pending edits", "queue rejected"} {
		t.Run(mode, func(t *testing.T) {
			repo := clitest.NewPlanTestRepo(t, map[string]string{"source.go": "package source\n"})
			var queued []string
			var comment daemon.AddCommentRequest
			var closes int
			failed := "F"
			clitest.NewMockDaemonBuilder(t).
				WithReview(99, "High: missing cancellation").
				WithHandler("/api/jobs", func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Query().Has("git_ref") {
						clitest.WriteJobs(w, nil)
						return
					}
					clitest.WriteJobs(w, []storage.ReviewJob{{ID: 99, Status: storage.JobStatusDone, Agent: "test", Verdict: &failed}})
				}).
				WithHandler("/api/enqueue", func(w http.ResponseWriter, r *http.Request) {
					var req daemon.EnqueueRequest
					assert.NoError(t, json.NewDecoder(r.Body).Decode(&req))
					queued = append(queued, req.GitRef)
					w.WriteHeader(http.StatusBadRequest)
				}).
				WithHandler("/api/comment", func(w http.ResponseWriter, r *http.Request) {
					assert.NoError(t, json.NewDecoder(r.Body).Decode(&comment))
					w.WriteHeader(http.StatusCreated)
				}).
				WithHandler("/api/review/close", func(w http.ResponseWriter, _ *http.Request) {
					closes++
					w.WriteHeader(http.StatusOK)
				}).
				Build()

			clitest.SetupConfigEnv(t, `fix_backup_agent = "test"
fix_guidelines = "Verify before editing"`, "")
			report := "Nothing to fix.\n" + config.NoChangesMarker
			opts := fixOptions{agentName: "test"}
			if mode == "below threshold" || mode == "queue rejected" {
				opts.minSeverity = "high"
				report = config.SeverityThresholdMarker
			}
			if mode == "commit during backup" || mode == "pending edits" || mode == "queue rejected" {
				opts.agentName = "fix-primary"
				agent.RegisterForTest(t, &agent.FakeAgent{NameStr: opts.agentName, ReviewFn: func(context.Context, string, string, string, io.Writer) (string, error) {
					switch mode {
					case "pending edits":
						repo.WriteFile("pending", "edit")
					case "queue rejected":
						repo.Run("commit", "--allow-empty", "-m", "Completed fix")
					}
					return "", errors.New("quota exceeded")
				}})
			}
			calls := 0
			registerTestBackup(t, &agent.FakeAgent{NameStr: "test", ReviewFn: func(_ context.Context, _, _, prompt string, _ io.Writer) (string, error) {
				calls++
				assert.Contains(t, prompt, config.NoChangesMarker)
				switch mode {
				case "edit":
					repo.WriteFile("source.go", "package source\n// unrelated\n")
				case "commit", "batch commit", "below threshold", "commit during backup":
					repo.Run("commit", "--allow-empty", "-m", "unrelated")
				}
				return report, nil
			}})
			cmd, out := clitest.NewTestCmd(t)
			cmd.SetErr(out)
			tracker := &fixSessionTracker{}
			var err error
			if mode == "batch commit" {
				roots := currentRepoRoots{worktreeRoot: repo.Dir, mainRepoRoot: repo.Dir}
				err = processFixBatch(t.Context(), cmd, roots, []int64{99}, 0, opts, tracker)
			} else {
				err = fixSingleJob(cmd, singleCheckoutRoots(repo.Dir), 99, opts, tracker)
			}
			require.NoError(t, err)
			assert := assert.New(t)
			assert.Equal(1, calls)
			if mode == "queue rejected" {
				assert.Equal([]string{repo.HeadSHA()}, queued)
				assert.Zero(closes)
				return
			}
			assert.Empty(queued)
			assert.Contains(comment.Comment, "No changes applied")
			assert.Contains(comment.Comment, report)
			assert.NotContains(comment.Comment, "Fix applied")
			if mode == "below threshold" {
				assert.Equal(1, closes)
			} else {
				assert.Zero(closes)
				assert.Contains(out.String(), "Job 99 left open")
			}
			switch mode {
			case "pending edits":
				assert.Contains(out.String(), "The working tree has uncommitted changes")
			case "commit", "batch commit", "below threshold", "commit during backup":
				message := "HEAD moved to " + repo.HeadSHA()[:7]
				assert.Contains(comment.Comment, message)
				assert.Contains(out.String(), message)
			}
		})
	}
}
