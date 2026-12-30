package fix

// NOTE: Tests in this package mutate package-level variables (ServerAddr,
// PollStartInterval, PollMaxInterval) and environment variables (ROBOREV_DATA_DIR).
// Do not use t.Parallel() in this package as it will cause race conditions.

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
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/cmd/roborev/clitest"
	"go.kenn.io/roborev/cmd/roborev/lifecycle"
	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

// setupFastPolling also shortens the waits that only fix and refine have.
func setupFastPolling(t *testing.T) {
	t.Helper()
	clitest.SetupFastPolling(t)

	origPostCommitWait := postCommitWaitDelay
	origEnqueueProbe := enqueueIfNeededProbeDelay
	postCommitWaitDelay = 1 * time.Millisecond
	enqueueIfNeededProbeDelay = 1 * time.Millisecond
	t.Cleanup(func() {
		postCommitWaitDelay = origPostCommitWait
		enqueueIfNeededProbeDelay = origEnqueueProbe
	})
}

func setupRefineRepo(t *testing.T) (string, string) {
	t.Helper()

	testutil.UseIsolatedGlobalGitConfig(t, t.TempDir())
	repo := clitest.NewGitRepo(t)
	repo.CommitFile("file.txt", "base", "base commit")

	repo.Run("checkout", "-b", "feature")
	headSHA := repo.CommitFile("feature.txt", "change", "feature commit")

	return repo.Dir, headSHA
}

func newFastRunContext(t *testing.T, repoDir string) runContext {
	t.Helper()

	return runContext{
		WorkingDir:      repoDir,
		PollInterval:    1 * time.Millisecond,
		PostCommitDelay: 1 * time.Millisecond,
	}
}

func TestRunRefineSurfacesResponseErrors(t *testing.T) {
	repoDir, _ := setupRefineRepo(t)

	md := clitest.NewMockDaemon(t, clitest.MockRefineHooks{
		OnReview: func(w http.ResponseWriter, r *http.Request, state *clitest.MockRefineState) bool {
			json.NewEncoder(w).Encode(storage.Review{
				ID: 1, JobID: 1, Output: "**Bug found**: fail", VerdictBool: new(0), Closed: false,
			})
			return true
		},
		OnComments: func(w http.ResponseWriter, r *http.Request, state *clitest.MockRefineState) bool {
			w.WriteHeader(http.StatusInternalServerError)
			return true
		},
	})
	defer md.Close()

	ctx := newFastRunContext(t, repoDir)

	err := runRefine(t.Context(), ctx, refineOptions{agentName: "test", maxIterations: 1, quiet: true})
	require.ErrorContains(t, err, "fetch previous comments")
}

// Job IDs from one daemon name unrelated reviews on another, so an explicit
// --server must also decide where refine reads each review.
func TestRunRefineReadsReviewsFromSelectedServer(t *testing.T) {
	repoDir, headSHA := setupRefineRepo(t)

	selected := clitest.NewMockDaemon(t, clitest.MockRefineHooks{
		OnComments: func(w http.ResponseWriter, _ *http.Request, _ *clitest.MockRefineState) bool {
			// Stop refine once it has picked the selected daemon's review.
			w.WriteHeader(http.StatusInternalServerError)
			return true
		},
	})
	selected.State.Reviews[headSHA] = &storage.Review{
		ID: 1, JobID: 1, Output: "**Bug found**: fail", VerdictBool: new(0),
	}

	// The second mock daemon owns the runtime record, like a local daemon.
	var localRequests []string
	record := func(_ http.ResponseWriter, r *http.Request, _ *clitest.MockRefineState) bool {
		localRequests = append(localRequests, r.Method+" "+r.URL.Path)
		return false
	}
	local := clitest.NewMockDaemon(t, clitest.MockRefineHooks{
		OnGetJobs: record, OnReview: record, OnReviewClose: record, OnComments: record,
	})
	local.State.Reviews["unrelated"] = &storage.Review{
		ID: 1, JobID: 1, Output: "No issues found.", VerdictBool: new(1),
	}
	clitest.PatchServerAddr(t, selected.Server.URL)

	err := runRefine(t.Context(), newFastRunContext(t, repoDir), refineOptions{agentName: "test", maxIterations: 1, quiet: true})
	local.Close()
	assert.Empty(t, localRequests)
	require.ErrorContains(t, err, "fetch previous comments")
}

func TestRunRefineFailsOnInvalidGlobalConfigBeforeDaemonStartup(t *testing.T) {
	repoDir, _ := setupRefineRepo(t)

	dataDir := t.TempDir()
	t.Setenv("ROBOREV_DATA_DIR", dataDir)
	configPath := filepath.Join(dataDir, "config.toml")
	err := os.WriteFile(configPath, []byte("invalid toml [[["),
		0o644)
	require.NoError(t, err, "write invalid config: %v", err)

	origGetAnyRunningDaemon := lifecycle.GetAnyRunningDaemon
	lifecycle.GetAnyRunningDaemon = func() (*daemonapi.RuntimeInfo, error) {
		require.FailNow(t, "ensureDaemon should not run when global config is invalid")
		return nil, lifecycle.ErrDaemonNotRunning
	}
	t.Cleanup(func() {
		lifecycle.GetAnyRunningDaemon = origGetAnyRunningDaemon
	})

	ctx := newFastRunContext(t, repoDir)

	err = runRefine(t.Context(), ctx, refineOptions{agentName: "test", maxIterations: 1, quiet: true})
	require.Error(t, err, "expected config load error")
	assert.Contains(t, err.Error(), "load config:")
}

func TestRunRefineFailsOnInvalidRepoConfigBeforeDaemonStartup(t *testing.T) {
	repoDir, _ := setupRefineRepo(t)

	err := os.WriteFile(
		filepath.Join(repoDir, ".roborev.toml"),
		[]byte("refine_model = ["),
		0o644,
	)
	require.NoError(t, err, "write invalid repo config: %v", err)
	gitAdd := exec.CommandContext(t.Context(), "git", "add", ".roborev.toml")
	gitAdd.Dir = repoDir
	out, err := gitAdd.CombinedOutput()
	require.NoError(t, err, "git add failed: %s", out)
	gitCommit := exec.CommandContext(t.Context(), "git", "commit", "-m", "add invalid repo config")
	gitCommit.Dir = repoDir
	out, err = gitCommit.CombinedOutput()
	require.NoError(t, err, "git commit failed: %s", out)

	origGetAnyRunningDaemon := lifecycle.GetAnyRunningDaemon
	lifecycle.GetAnyRunningDaemon = func() (*daemonapi.RuntimeInfo, error) {
		require.FailNow(t, "ensureDaemon should not run when repo config is invalid")
		return nil, lifecycle.ErrDaemonNotRunning
	}
	t.Cleanup(func() {
		lifecycle.GetAnyRunningDaemon = origGetAnyRunningDaemon
	})

	ctx := newFastRunContext(t, repoDir)

	err = runRefine(t.Context(), ctx, refineOptions{
		agentName:     "test",
		reasoning:     "fast",
		maxIterations: 1,
		quiet:         true,
	})
	require.Error(t, err, "expected repo config error")
	assert.Contains(t, err.Error(), "resolve workflow config:")
}

func TestRunRefineQuietNonTTYTimerOutput(t *testing.T) {
	repoDir, headSHA := setupRefineRepo(t)

	md := clitest.NewMockDaemon(t, clitest.MockRefineHooks{})
	defer md.Close()

	md.State.Reviews[headSHA] = &storage.Review{
		ID: 1, JobID: 42, Output: "**Bug found**: fail", VerdictBool: new(0), Closed: false,
	}

	origIsTerminal := isTerminal
	isTerminal = func(fd uintptr) bool { return false }
	defer func() { isTerminal = origIsTerminal }()

	ctx := newFastRunContext(t, repoDir)

	output := clitest.CaptureStdout(t, func() {
		err := runRefine(t.Context(), ctx, refineOptions{agentName: "test", maxIterations: 1, quiet: true})
		require.Error(t, err, "expected error, got nil")
	})

	assert.NotContains(t, output, "\r")
	assert.Contains(t, output, "Addressing review (job 42)...")
}

func TestRunRefineStopsLiveTimerOnAgentError(t *testing.T) {
	repoDir, headSHA := setupRefineRepo(t)

	md := clitest.NewMockDaemon(t, clitest.MockRefineHooks{})
	defer md.Close()

	md.State.Reviews[headSHA] = &storage.Review{
		ID: 1, JobID: 7, Output: "**Bug found**: fail", VerdictBool: new(0), Closed: false,
	}

	origIsTerminal := isTerminal
	isTerminal = func(fd uintptr) bool { return true }
	defer func() { isTerminal = origIsTerminal }()

	agent.Register(&clitest.FunctionalMockAgent{NameVal: "test", ReviewFunc: func(ctx context.Context, repoPath, commitSHA, prompt string, output io.Writer) (string, error) {
		return "", fmt.Errorf("test agent failure")
	}})
	defer agent.Register(agent.NewTestAgent())

	ctx := newFastRunContext(t, repoDir)

	output := clitest.CaptureStdout(t, func() {
		err := runRefine(t.Context(), ctx, refineOptions{agentName: "test", maxIterations: 1, quiet: true})
		require.Error(t, err, "expected error, got nil")
	})

	idx := strings.LastIndex(output, "\rAddressing review (job 7)...")
	assert.NotEqual(t, -1, idx)
	assert.Contains(t, output[idx:], "\n")
}

// TestRefinePendingJobWaitDoesNotConsumeIteration verifies that waiting for a pending
// (in-progress) job does not consume a refinement iteration. The test runs with
// maxIterations=1 and a job that starts as Running then transitions to Done with a
// passing review - if iterations were consumed during the wait, the test would fail.
func TestRefinePendingJobWaitDoesNotConsumeIteration(t *testing.T) {
	repoDir, commitSHA := setupRefineRepo(t)

	// Track how many times the job has been polled
	var pollCount atomic.Int32

	handleGetJobs := func(w http.ResponseWriter, r *http.Request, s *clitest.MockRefineState) bool {
		q := r.URL.Query()
		if idStr := q.Get("id"); idStr != "" {
			var jobID int64
			fmt.Sscanf(idStr, "%d", &jobID)
			s.Mu.Lock()
			job, ok := s.Jobs[jobID]
			if !ok {
				s.Mu.Unlock()
				clitest.WriteJobs(w, nil)
				return true
			}
			// On first poll, job is still Running; on subsequent polls, transition to Done
			count := pollCount.Add(1)
			if count > 1 {
				job.Status = storage.JobStatusDone
			}
			jobCopy := *job
			s.Mu.Unlock()
			clitest.WriteJobs(w, []storage.ReviewJob{jobCopy})
			return true
		}
		if gitRef := q.Get("git_ref"); gitRef != "" {
			s.Mu.Lock()
			var job *storage.ReviewJob
			for _, j := range s.Jobs {
				if j.GitRef == gitRef {
					job = j
					break
				}
			}
			if job != nil {
				jobCopy := *job
				s.Mu.Unlock()
				clitest.WriteJobs(w, []storage.ReviewJob{jobCopy})
				return true
			}
			s.Mu.Unlock()
		}
		return false // fall through to base handler
	}

	handleEnqueue := func(w http.ResponseWriter, r *http.Request, s *clitest.MockRefineState) bool {
		// Handle branch review enqueue - create a passing branch review
		var req struct {
			GitRef string `json:"git_ref"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		s.Mu.Lock()
		branchJobID := s.NextJobID
		s.NextJobID++
		s.Jobs[branchJobID] = &storage.ReviewJob{
			ID:       branchJobID,
			GitRef:   req.GitRef,
			Agent:    "test",
			Status:   storage.JobStatusDone,
			RepoPath: repoDir,
		}
		s.Reviews[req.GitRef] = &storage.Review{
			VerdictBool: testutil.ReviewFixtureVerdict("No issues found. Branch looks good!"),
			ID:          branchJobID + 1000, JobID: branchJobID, Output: "No issues found. Branch looks good!",
		}
		jobCopy := *s.Jobs[branchJobID]
		s.Mu.Unlock()
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(jobCopy)
		return true
	}

	md := clitest.NewMockDaemon(t, clitest.MockRefineHooks{
		OnGetJobs: handleGetJobs,
		OnEnqueue: handleEnqueue,
	})
	defer md.Close()

	// Create a job that starts as Running
	md.State.Jobs[1] = &storage.ReviewJob{
		ID:       1,
		GitRef:   commitSHA,
		Agent:    "test",
		JobType:  storage.JobTypeReview,
		Status:   storage.JobStatusRunning, // Starts as pending
		RepoPath: repoDir,
	}
	// Passing review (will be returned once job is Done)
	md.State.Reviews[commitSHA] = &storage.Review{
		VerdictBool: testutil.ReviewFixtureVerdict("No issues found. LGTM!"),
		ID:          1, JobID: 1, Output: "No issues found. LGTM!", Closed: false,
	}
	md.State.NextJobID = 2

	ctx := newFastRunContext(t, repoDir)

	// Run refine with maxIterations=1. If waiting on the pending job consumed
	// an iteration, this would fail with "max iterations reached". Since the
	// pending job transitions to Done with a passing review (and no failed
	// reviews exist), refine should succeed.
	err := runRefine(t.Context(), ctx, refineOptions{agentName: "test", maxIterations: 1, quiet: true})

	// Should succeed - all reviews pass after waiting for the pending one
	require.NoError(t, err, "expected refine to succeed (pending wait should not consume iteration), got: %v")

	// Verify the job was actually polled multiple times (proving we waited)
	assert.GreaterOrEqual(t, pollCount.Load(), int32(2))
}
