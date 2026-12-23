package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gitrepo "go.kenn.io/kit/git/repo"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon"
	"go.kenn.io/roborev/internal/githook"
)

func executePostCommitCmd(
	args ...string,
) (string, string, error) {
	var stdout, stderr bytes.Buffer
	cmd := postCommitCmd()
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return stdout.String(), stderr.String(), err
}

// runPostCommit runs the post-commit command, which must succeed.
func runPostCommit(t *testing.T, args ...string) {
	t.Helper()
	_, _, err := executePostCommitCmd(args...)
	require.NoError(t, err)
}

// flushPush reports ref as pushed at sha, the way git feeds a pre-push hook.
func flushPush(t *testing.T, repoDir, ref, sha string) {
	t.Helper()
	flushPushedPostCommitBatches(t.Context(), repoDir, strings.NewReader(
		ref+" "+sha+" "+ref+" "+strings.Repeat("0", 40)+"\n",
	))
}

// patchHookLog points the hook log at a temporary file and returns its path.
// Its directory does not exist yet, as on a fresh install without a data
// directory: the hook must create it.
func patchHookLog(t *testing.T) string {
	t.Helper()
	old := hookLogPath
	hookLogPath = filepath.Join(t.TempDir(), "subdir", "post-commit.log")
	t.Cleanup(func() { hookLogPath = old })
	return hookLogPath
}

// loadBatchState reads the batch state file, which must exist.
func loadBatchState(t *testing.T, repoDir string) postCommitBatchState {
	t.Helper()
	statePath, err := postCommitBatchStatePath(repoDir)
	require.NoError(t, err)
	state, exists, err := loadPostCommitBatchState(statePath)
	require.NoError(t, err)
	require.True(t, exists)
	return state
}

func executeEnqueueAliasCmd(
	args ...string,
) (string, string, error) {
	var stdout, stderr bytes.Buffer
	cmd := enqueueCmd()
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return stdout.String(), stderr.String(), err
}

func TestPostCommitApplyPatch(t *testing.T) {
	repo, mux := setupTestEnvironment(t)
	var count atomic.Int32
	mux.HandleFunc("/api/enqueue", func(w http.ResponseWriter, r *http.Request) {
		count.Add(1)
		respondJSON(w, http.StatusCreated, map[string]any{"id": 1})
	})
	base := repo.CommitFile("base", "base", "base")
	repo.CommitFile("a", "a", "first")
	repo.CommitFile("b", "b", "second")
	patch := filepath.Join(t.TempDir(), "series.patch")
	repo.Run("format-patch", "-2", "--output="+patch)
	repo.Run("reset", "--hard", base)
	wrapper := writeRoborev(t, t.TempDir(), "roborev", "")
	hooks := filepath.Join(repo.Dir, ".git", "hooks")
	repo.Run("config", "core.hooksPath", hooks)
	require.NoError(t, githook.InstallAllWithOptions(hooks, githook.InstallOptions{BinaryPath: wrapper}))
	repo.Run("am", patch)
	assert.Equal(t, int32(2), count.Load())
}

func TestPostCommitSubmitsHEAD(t *testing.T) {
	repo, mux := setupTestEnvironment(t)
	reqCh := mockEnqueue(t, mux)

	repo.CommitFile("file.txt", "content", "initial commit")

	_, stderr, err := executePostCommitCmd("--repo", repo.Dir)
	require.NoError(t, err)

	req := <-reqCh
	assert.Equal(t, "HEAD", req.GitRef)
	assert.Empty(t, stderr, "a queued commit prints nothing to git's output")

	repo.CommitFile("file.txt", "updated", "second commit")
	runPostCommit(t, "--repo", repo.Dir)
	assert.Equal(t, "HEAD", (<-reqCh).GitRef)
	repo.CommitFile("file.txt", "updated again", "third commit")
	runPostCommit(t, "--repo", repo.Dir)
	assert.Equal(t, "HEAD", (<-reqCh).GitRef)
}

func TestPostCommitLogsSkippedEnqueue(t *testing.T) {
	repo, mux := setupTestEnvironment(t)
	mux.HandleFunc("/api/enqueue", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"skipped":true,"reason":"reviews are paused for this repository"}`))
	})
	logFile := patchHookLog(t)
	repo.CommitFile("base.txt", "base", "base")
	repo.CommitFile("file.txt", "content", "initial")
	runPostCommit(t, "--repo", repo.Dir)
	data, err := os.ReadFile(logFile)
	require.NoError(t, err)
	assert.Contains(t, string(data), `"outcome":"skip"`)
	assert.Contains(t, string(data), "reviews are paused")
	path, err := postCommitBatchStatePath(repo.Dir)
	require.NoError(t, err)
	assert.NoFileExists(t, path)
}

func TestPostCommitWarnsWhenDaemonRejectsCommit(t *testing.T) {
	repo, mux := setupTestEnvironment(t)
	mux.HandleFunc("/api/enqueue", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":"no review agent available: agent not found\nmore detail"}`))
	})
	repo.CommitFile("file.txt", "content", "initial commit")

	_, stderr, err := executePostCommitCmd("--repo", repo.Dir)
	require.NoError(t, err, "a hook failure must not fail the commit")

	assert.Equal(t,
		"roborev: commit not queued for review: no review agent available: agent not found\n"+
			"roborev: run 'roborev doctor' to diagnose\n",
		stderr)
}

func TestPostCommitFailedImmediateEnqueueRetriesWithNextCommit(t *testing.T) {
	repo, mux := setupTestEnvironment(t)
	requests := make(chan daemon.EnqueueRequest, 3)
	var calls atomic.Int32
	mux.HandleFunc("/api/enqueue", func(w http.ResponseWriter, r *http.Request) {
		var req daemon.EnqueueRequest
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		requests <- req
		if calls.Add(1) == 1 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":"daemon busy"}`))
			return
		}
		w.WriteHeader(http.StatusCreated)
	})

	base := repo.CommitFile("base.txt", "base", "base")
	repo.CommitFile("one.txt", "one", "one")
	_, stderr, err := executePostCommitCmd("--repo", repo.Dir)
	require.NoError(t, err, "a hook failure must not fail the commit")
	assert.Equal(t, "HEAD", (<-requests).GitRef)
	assert.Equal(t,
		"roborev: commit not queued for review: daemon busy\n"+
			"roborev: the next commit or push will retry it\n"+
			"roborev: run 'roborev doctor' to diagnose\n",
		stderr)

	head := repo.CommitFile("two.txt", "two", "two")
	_, stderr, err = executePostCommitCmd("--repo", repo.Dir)
	require.NoError(t, err)
	assert.Empty(t, stderr)
	assert.Equal(t, base+".."+head, (<-requests).GitRef,
		"the retry reviews the missed commit together with the new one")

	repo.CommitFile("three.txt", "three", "three")
	runPostCommit(t, "--repo", repo.Dir)
	assert.Equal(t, "HEAD", (<-requests).GitRef, "a successful retry clears the pending range")
}

func TestPostCommitFailedImmediateEnqueueKeepsCommitWhenBranchAdvances(t *testing.T) {
	repo, mux := setupTestEnvironment(t)
	requests := make(chan daemon.EnqueueRequest, 2)
	var calls atomic.Int32
	var later string
	mux.HandleFunc("/api/enqueue", func(w http.ResponseWriter, r *http.Request) {
		var req daemon.EnqueueRequest
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		requests <- req
		if calls.Add(1) == 1 {
			// Another process commits on the branch while this hook waits.
			later = repo.CommitFile("later.txt", "later", "later")
			http.Error(w, "temporary failure", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusCreated)
	})

	base := repo.CommitFile("base.txt", "base", "base")
	repo.CommitFile("one.txt", "one", "one")
	runPostCommit(t, "--repo", repo.Dir)
	<-requests

	runPostCommit(t, "--repo", repo.Dir)
	assert.Equal(t, base+".."+later, (<-requests).GitRef,
		"the retry still covers the commit whose enqueue failed")
}

func TestPostCommitRepeatedFailuresKeepLatestCommitFlushable(t *testing.T) {
	repo, mux := setupTestEnvironment(t)
	requests := make(chan daemon.EnqueueRequest, 3)
	var calls atomic.Int32
	mux.HandleFunc("/api/enqueue", func(w http.ResponseWriter, r *http.Request) {
		var req daemon.EnqueueRequest
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		requests <- req
		if calls.Add(1) <= 2 {
			http.Error(w, "temporary failure", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusCreated)
	})

	base := repo.CommitFile("base.txt", "base", "base")
	repo.Run("checkout", "-b", "work")
	repo.CommitFile("one.txt", "one", "one")
	runPostCommit(t, "--repo", repo.Dir)
	<-requests
	head := repo.CommitFile("two.txt", "two", "two")
	runPostCommit(t, "--repo", repo.Dir)
	assert.Equal(t, base+".."+head, (<-requests).GitRef)
	repo.Run("branch", "-m", "work", "renamed")

	// Both enqueues failed. A tag pushed at the newer commit must flush the
	// pending range through that commit, not only through the first one.
	repo.Run("tag", "v1", head)
	flushPush(t, repo.Dir, "refs/tags/v1", head)
	require.Len(t, requests, 1)
	assert.Equal(t, base+".."+head, (<-requests).GitRef)
}

func TestPostCommitFailedBranchReviewFlushesOnPush(t *testing.T) {
	repo, mux := setupTestEnvironment(t)
	requests := make(chan daemon.EnqueueRequest, 2)
	var calls atomic.Int32
	mux.HandleFunc("/api/enqueue", func(w http.ResponseWriter, r *http.Request) {
		var req daemon.EnqueueRequest
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		requests <- req
		if calls.Add(1) == 1 {
			http.Error(w, "temporary failure", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusCreated)
	})

	repo.Run("symbolic-ref", "HEAD", "refs/heads/main")
	mainSHA := repo.CommitFile("file.txt", "content", "initial")
	repo.Run("checkout", "-b", "feature")
	writeRoborevConfig(t, repo, `post_commit_review = "branch"`)
	head := repo.CommitFile("feature.txt", "feature", "feature commit")
	_, stderr, err := executePostCommitCmd("--repo", repo.Dir)
	require.NoError(t, err)
	assert.Equal(t, mainSHA+"..HEAD", (<-requests).GitRef)
	assert.Contains(t, stderr, "the next commit or push will retry it")

	flushPush(t, repo.Dir, "refs/heads/feature", head)
	require.Len(t, requests, 1, "the push retries the failed branch review")
	assert.Equal(t, mainSHA+".."+head, (<-requests).GitRef, "the retry keeps the full-branch scope")
}

func TestPostCommitFailedImmediateEnqueueFlushesOnPush(t *testing.T) {
	repo, mux := setupTestEnvironment(t)
	requests := make(chan daemon.EnqueueRequest, 2)
	var calls atomic.Int32
	mux.HandleFunc("/api/enqueue", func(w http.ResponseWriter, r *http.Request) {
		var req daemon.EnqueueRequest
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		requests <- req
		if calls.Add(1) == 1 {
			http.Error(w, "temporary failure", http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusCreated)
	})

	base := repo.CommitFile("base.txt", "base", "base")
	head := repo.CommitFile("one.txt", "one", "one")
	runPostCommit(t, "--repo", repo.Dir)
	<-requests

	branch := repo.Run("branch", "--show-current")
	flushPush(t, repo.Dir, "refs/heads/"+branch, head)
	require.Len(t, requests, 1, "the push flushes the commit the hook missed")
	assert.Equal(t, base+".."+head, (<-requests).GitRef)
}

func TestPostCommitBranchReview(t *testing.T) {
	repo, mux := setupTestEnvironment(t)
	reqCh := mockEnqueue(t, mux)

	repo.Run("symbolic-ref", "HEAD", "refs/heads/main")
	repo.CommitFile("file.txt", "content", "initial")
	mainSHA := repo.Run("rev-parse", "HEAD")
	repo.Run("checkout", "-b", "feature")
	repo.CommitFile("feature.txt", "feature", "feature commit")
	writeRoborevConfig(t, repo, `post_commit_review = "branch"`)

	runPostCommit(t, "--repo", repo.Dir)

	req := <-reqCh
	want := mainSHA + "..HEAD"
	assert.Equal(t, want, req.GitRef)
}

func TestPostCommitFallsBackOnBaseBranch(t *testing.T) {
	repo, mux := setupTestEnvironment(t)
	reqCh := mockEnqueue(t, mux)

	repo.Run("symbolic-ref", "HEAD", "refs/heads/main")
	repo.CommitFile("file.txt", "content", "initial")
	writeRoborevConfig(t, repo, `post_commit_review = "branch"`)

	runPostCommit(t, "--repo", repo.Dir)

	req := <-reqCh
	assert.Equal(t, "HEAD", req.GitRef)
}

func TestPostCommitBatchSkipsUntilThreshold(t *testing.T) {
	repo, mux := setupTestEnvironment(t)
	requests := make(chan daemon.EnqueueRequest, 10)
	mux.HandleFunc("/api/enqueue", func(w http.ResponseWriter, r *http.Request) {
		var req daemon.EnqueueRequest
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		requests <- req
		w.WriteHeader(http.StatusCreated)
	})

	repo.CommitFile("base.txt", "base", "base")
	writeRoborevConfig(t, repo, `post_commit_batch_size = 5`)
	for i := 1; i <= 4; i++ {
		repo.CommitFile(
			fmt.Sprintf("change-%d.txt", i), "change", "change",
		)
		runPostCommit(t, "--repo", repo.Dir)
	}
	assert.Empty(t, requests, "below-threshold commits must not enqueue")

	head := repo.CommitFile("change-5.txt", "change", "change")
	runPostCommit(t, "--repo", repo.Dir)
	req := <-requests
	base := repo.Run("rev-parse", head+"~5")
	assert.Equal(t, base+".."+head, req.GitRef)
	assert.Empty(t, requests, "batch must enqueue exactly once")
}

func TestPostCommitBatchEnqueuesPlannedBranchDespiteConcurrentSwitch(
	t *testing.T,
) {
	repo, mux := setupTestEnvironment(t)
	reqCh := mockEnqueueCapture(t, mux)
	writeRoborevConfig(t, repo, `post_commit_batch_size = 2`)
	base := repo.CommitFile("base.txt", "base", "base")
	repo.CheckoutNewBranch("feature")
	repo.CommitFile("one.txt", "one", "one")
	runPostCommit(t, "--repo", repo.Dir)
	head := repo.CommitFile("two.txt", "two", "two")

	oldHook := testHookAfterBatchPlan
	t.Cleanup(func() { testHookAfterBatchPlan = oldHook })
	testHookAfterBatchPlan = func() {
		testHookAfterBatchPlan = oldHook
		repo.CheckoutNewBranch("other")
		repo.CommitFile("three.txt", "three", "three")
	}
	runPostCommit(t, "--repo", repo.Dir)

	require.Len(t, reqCh, 1)
	req := <-reqCh
	assert.Equal(t, "feature", req.Branch)
	assert.Equal(t, base+".."+head, req.GitRef)
}

func TestPostCommitBatchBranchKeepsRange(t *testing.T) {
	// On a feature branch the batch keeps the branch range; on main the
	// branch mode falls back to the accumulated range.
	for _, onFeature := range []bool{true, false} {
		t.Run(fmt.Sprintf("feature=%v", onFeature), func(t *testing.T) {
			repo, mux := setupTestEnvironment(t)
			reqCh := mockEnqueueCapture(t, mux)
			repo.Run("symbolic-ref", "HEAD", "refs/heads/main")
			base := repo.CommitFile("base.txt", "base", "base")
			if onFeature {
				repo.Run("checkout", "-b", "feature")
			}
			writeRoborevConfig(t, repo, `
post_commit_batch_size = 2
post_commit_review = "branch"
`)

			repo.CommitFile("one.txt", "one", "one")
			runPostCommit(t, "--repo", repo.Dir)
			head := repo.CommitFile("two.txt", "two", "two")
			runPostCommit(t, "--repo", repo.Dir)

			req := <-reqCh
			assert.Equal(t, base+".."+head, req.GitRef)
		})
	}
}

func TestPostCommitBatchPausedUntilNextCommit(t *testing.T) {
	repo, mux := setupTestEnvironment(t)
	requests := make(chan daemon.EnqueueRequest, 4)
	mux.HandleFunc("/api/enqueue", func(w http.ResponseWriter, r *http.Request) {
		var req daemon.EnqueueRequest
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		requests <- req
		if len(requests) == 1 {
			_ = json.NewEncoder(w).Encode(daemon.EnqueueSkippedResponse{Skipped: true, Reason: daemon.ReviewsPausedReason})
			return
		}
		w.WriteHeader(http.StatusCreated)
	})
	base := repo.CommitFile("base.txt", "base", "base")
	writeRoborevConfig(t, repo, `post_commit_batch_size = 3`)
	for _, name := range []string{"a", "b", "c"} {
		repo.CommitFile(name, name, name)
		runPostCommit(t, "--repo", repo.Dir)
	}
	require.Len(t, requests, 1)
	head := repo.CommitFile("d", "d", "d")
	runPostCommit(t, "--repo", repo.Dir)
	require.Len(t, requests, 2)
	<-requests
	assert.Equal(t, base+".."+head, (<-requests).GitRef)
}

func TestPostCommitBatchDisabledPauseDoesNotKeepReviewedBatch(t *testing.T) {
	assertPauseDropsReviewedBatch(t)
}

func TestPostCommitBatchDisabledPauseDoesNotAdoptReviewedBatchAfterRename(t *testing.T) {
	assertPauseDropsReviewedBatch(t, "branch", "-m", "renamed")
}

// assertPauseDropsReviewedBatch reviews a batch, runs gitArgs if given, turns
// batching off, commits while paused, and expects the next review after
// resuming to cover only its own commit.
func assertPauseDropsReviewedBatch(t *testing.T, gitArgs ...string) {
	t.Helper()
	repo, mux := setupTestEnvironment(t)
	requests := make(chan daemon.EnqueueRequest, 3)
	var paused atomic.Bool
	mux.HandleFunc("/api/enqueue", func(w http.ResponseWriter, r *http.Request) {
		var req daemon.EnqueueRequest
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		requests <- req
		if paused.Load() {
			_ = json.NewEncoder(w).Encode(daemon.EnqueueSkippedResponse{Skipped: true, Reason: daemon.ReviewsPausedReason})
			return
		}
		w.WriteHeader(http.StatusCreated)
	})
	repo.CommitFile("base", "base", "base")
	writeRoborevConfig(t, repo, `post_commit_batch_size = 2`)
	for _, name := range []string{"a", "b"} {
		repo.CommitFile(name, name, name)
		runPostCommit(t, "--repo", repo.Dir)
	}
	require.Len(t, requests, 1)
	<-requests

	if len(gitArgs) > 0 {
		repo.Run(gitArgs...)
	}
	writeRoborevConfig(t, repo, `post_commit_batch_size = 1`)
	paused.Store(true)
	repo.CommitFile("c", "c", "c")
	runPostCommit(t, "--repo", repo.Dir)
	require.Len(t, requests, 1)
	<-requests

	paused.Store(false)
	repo.CommitFile("d", "d", "d")
	runPostCommit(t, "--repo", repo.Dir)
	require.Len(t, requests, 1)
	assert.Equal(t, "HEAD", (<-requests).GitRef)
}

func TestPostCommitBatchFailedEnqueueRetriesRange(t *testing.T) {
	repo, mux := setupTestEnvironment(t)
	requests := make(chan daemon.EnqueueRequest, 2)
	var calls atomic.Int32
	mux.HandleFunc("/api/enqueue", func(w http.ResponseWriter, r *http.Request) {
		var req daemon.EnqueueRequest
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		requests <- req
		if calls.Add(1) == 1 {
			http.Error(w, "temporary failure", http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusCreated)
	})

	base := repo.CommitFile("base.txt", "base", "base")
	repo.Run("checkout", "-b", "feature")
	writeRoborevConfig(t, repo, `post_commit_batch_size = 2`)
	repo.CommitFile("one.txt", "one", "one")
	runPostCommit(t, "--repo", repo.Dir)
	repo.CommitFile("two.txt", "two", "two")
	runPostCommit(t, "--repo", repo.Dir)
	failed := <-requests

	head := repo.CommitFile("three.txt", "three", "three")
	runPostCommit(t, "--repo", repo.Dir)
	retried := <-requests

	assert.Equal(t, base+".."+repo.Run("rev-parse", head+"^1"), failed.GitRef)
	assert.Equal(t, base+".."+head, retried.GitRef)
}

func TestPostCommitBatchSerializesConcurrentHooks(t *testing.T) {
	repo, mux := setupTestEnvironment(t)
	writeRoborevConfig(t, repo, `post_commit_batch_size = 2`)
	var requests atomic.Int32
	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	mux.HandleFunc("/api/enqueue", func(w http.ResponseWriter, _ *http.Request) {
		if requests.Add(1) == 1 {
			close(firstStarted)
			<-releaseFirst
		}
		w.WriteHeader(http.StatusCreated)
	})

	repo.CommitFile("base.txt", "base", "base")
	repo.CommitFile("one.txt", "one", "one")
	runPostCommit(t, "--repo", repo.Dir)
	repo.CommitFile("two.txt", "two", "two")

	errCh := make(chan error, 2)
	go func() {
		_, _, err := executePostCommitCmd("--repo", repo.Dir)
		errCh <- err
	}()
	<-firstStarted
	go func() {
		_, _, err := executePostCommitCmd("--repo", repo.Dir)
		errCh <- err
	}()

	// Wall-clock wait: postcommit file lock contention and loopback enqueue.
	serialized := assert.Never(t, func() bool {
		return requests.Load() > 1
	}, 200*time.Millisecond, 10*time.Millisecond)
	close(releaseFirst)
	require.NoError(t, <-errCh)
	require.NoError(t, <-errCh)
	assert.True(t, serialized)
	assert.Equal(t, int32(1), requests.Load())
}

func TestPostCommitLockTimeoutFailsOpenToImmediateReview(t *testing.T) {
	repo, mux := setupTestEnvironment(t)
	reqCh := mockEnqueueCapture(t, mux)
	repo.CommitFile("file.txt", "content", "initial")
	unlock, err := acquirePostCommitBatchLock(t.Context(), repo.Dir)
	require.NoError(t, err)
	defer func() { _ = unlock() }()
	old := postCommitBatchLockTimeout
	postCommitBatchLockTimeout = 50 * time.Millisecond
	t.Cleanup(func() { postCommitBatchLockTimeout = old })

	// In immediate mode nothing retries a skipped commit, so a lock timeout
	// must fail open to a single-commit review instead of dropping it. No
	// batch state is read or written without the lock.
	runPostCommit(t, "--repo", repo.Dir)

	require.Len(t, reqCh, 1)
	req := <-reqCh
	assert.Equal(t, "HEAD", req.GitRef)
	statePath, err := postCommitBatchStatePath(repo.Dir)
	require.NoError(t, err)
	_, err = os.Stat(statePath)
	assert.ErrorIs(t, err, os.ErrNotExist,
		"the lockless fallback must not touch batch state")
}

func TestPostCommitLockTimeoutFailedEnqueueRetriesWithNextCommit(t *testing.T) {
	repo, mux := setupTestEnvironment(t)
	unlock, err := acquirePostCommitBatchLock(t.Context(), repo.Dir)
	require.NoError(t, err)
	var once sync.Once
	release := func() { once.Do(func() { _ = unlock() }) }
	t.Cleanup(release)
	requests := make(chan daemon.EnqueueRequest, 2)
	var calls atomic.Int32
	mux.HandleFunc("/api/enqueue", func(w http.ResponseWriter, r *http.Request) {
		var req daemon.EnqueueRequest
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		requests <- req
		if calls.Add(1) == 1 {
			// The other worktree's hook finishes while this request fails.
			release()
			http.Error(w, "temporary failure", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusCreated)
	})
	old := postCommitBatchLockTimeout
	postCommitBatchLockTimeout = 50 * time.Millisecond
	t.Cleanup(func() { postCommitBatchLockTimeout = old })

	base := repo.CommitFile("base.txt", "base", "base")
	repo.CommitFile("one.txt", "one", "one")
	// The hook could not take the lock, so it falls back to an immediate
	// review, and that review fails. The daemon drops abandoned enqueues, so
	// the hook must still keep the commit pending once the lock is free.
	_, stderr, err := executePostCommitCmd("--repo", repo.Dir)
	require.NoError(t, err)
	assert.Equal(t, "HEAD", (<-requests).GitRef)
	assert.Contains(t, stderr, "the next commit or push will retry it")

	head := repo.CommitFile("two.txt", "two", "two")
	runPostCommit(t, "--repo", repo.Dir)
	assert.Equal(t, base+".."+head, (<-requests).GitRef)
}

func TestRememberFailedPostCommitMergesIntoPendingRange(t *testing.T) {
	type pushRef struct{ ref, sha string }
	cases := []struct {
		name string
		// seed returns the pending entry another hook recorded first, the
		// failed commit to record, and the push that must flush it.
		seed func(repo *TestGitRepo) (existing postCommitBatchEntry, failed string, push pushRef, wantRange string)
	}{
		{
			name: "earlier failed commit joins a range that starts after it",
			seed: func(repo *TestGitRepo) (postCommitBatchEntry, string, pushRef, string) {
				base := repo.CommitFile("base.txt", "base", "base")
				first := repo.CommitFile("one.txt", "one", "one")
				second := repo.CommitFile("two.txt", "two", "two")
				return postCommitBatchEntry{Checkpoint: first, Tip: second}, first,
					pushRef{"refs/heads/work", second}, base + ".." + second
			},
		},
		{
			name: "later failed commit extends a range that ends before it",
			seed: func(repo *TestGitRepo) (postCommitBatchEntry, string, pushRef, string) {
				base := repo.CommitFile("base.txt", "base", "base")
				first := repo.CommitFile("one.txt", "one", "one")
				second := repo.CommitFile("two.txt", "two", "two")
				repo.Run("branch", "-m", "work", "renamed")
				repo.Run("tag", "v1", second)
				return postCommitBatchEntry{Checkpoint: base, Tip: first}, second,
					pushRef{"refs/tags/v1", second}, base + ".." + second
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo, mux := setupTestEnvironment(t)
			reqCh := mockEnqueueCapture(t, mux)
			repo.Run("checkout", "-b", "work")
			existing, failed, push, wantRange := tc.seed(repo)
			statePath, err := postCommitBatchStatePath(repo.Dir)
			require.NoError(t, err)
			state := newPostCommitBatchState()
			state.Branches["work"] = existing
			require.NoError(t, savePostCommitBatchState(statePath, state))

			recorded, err := rememberFailedPostCommit(t.Context(), repo.Dir, "work", failed)
			require.NoError(t, err)
			assert.True(t, recorded)

			flushPush(t, repo.Dir, push.ref, push.sha)
			require.Len(t, reqCh, 1)
			assert.Equal(t, wantRange, (<-reqCh).GitRef, "the flush covers the failed commit")
		})
	}
}

func TestPostCommitBatchFlushesPendingCommits(t *testing.T) {
	repo, mux := setupTestEnvironment(t)
	reqCh := mockEnqueue(t, mux)
	writeRoborevConfig(t, repo, `post_commit_batch_size = 5`)
	base := repo.CommitFile("base.txt", "base", "base")
	repo.CommitFile("one.txt", "one", "one")
	runPostCommit(t, "--repo", repo.Dir)
	head := repo.CommitFile("two.txt", "two", "two")
	runPostCommit(t, "--repo", repo.Dir)

	runPostCommit(t, "--repo", repo.Dir, "--flush")

	req := <-reqCh
	assert.Equal(t, base+".."+head, req.GitRef)
}

func TestPostCommitBatchFlushPushUsesTargetBranchWorktree(t *testing.T) {
	repo, mux := setupTestEnvironment(t)
	reqCh := mockEnqueueCapture(t, mux)
	base := repo.CommitFile(
		".roborev.toml", "post_commit_batch_size = 5\n", "config",
	)
	worktreeDir := t.TempDir()
	resolvedWorktree, err := filepath.EvalSymlinks(worktreeDir)
	require.NoError(t, err)
	repo.Run("worktree", "add", resolvedWorktree, "-b", "feature")
	worktree := &TestGitRepo{Dir: resolvedWorktree, t: t}
	head := worktree.CommitFile("feature.txt", "feature", "feature")
	runPostCommit(t, "--repo", worktree.Dir)

	flushPush(t, repo.Dir, "refs/heads/feature", head)

	require.Len(t, reqCh, 1)
	req := <-reqCh
	assert.Equal(t, resolvedWorktree, req.RepoPath)
	assert.Equal(t, base+".."+head, req.GitRef)
}

func TestPostCommitBatchFlushPushFlushesBranchWithoutWorktree(t *testing.T) {
	repo, mux := setupTestEnvironment(t)
	reqCh := mockEnqueueCapture(t, mux)
	base := repo.CommitFile(
		".roborev.toml", "post_commit_batch_size = 5\n", "config",
	)
	mainBranch := repo.Run("branch", "--show-current")
	repo.Run("checkout", "-b", "feature")
	head := repo.CommitFile("feature.txt", "feature", "feature")
	runPostCommit(t, "--repo", repo.Dir)
	repo.Run("checkout", mainBranch)

	// Pushing a branch no worktree has checked out must still flush its
	// pending range (from the pushing worktree), or its commits leave the
	// machine unreviewed with no later event to catch them.
	flushPush(t, repo.Dir, "refs/heads/feature", head)

	require.Len(t, reqCh, 1)
	req := <-reqCh
	assert.Equal(t, "feature", req.Branch)
	assert.Equal(t, base+".."+head, req.GitRef)
	assert.Equal(t, repo.Dir, req.RepoPath)
	state := loadBatchState(t, repo.Dir)
	assert.Equal(t, head, state.Branches["feature"].Checkpoint)
}

func TestPostCommitBatchFlushBranchIgnoresRebaseInProgress(t *testing.T) {
	repo, mux := setupTestEnvironment(t)
	reqCh := mockEnqueueCapture(t, mux)
	writeRoborevConfig(t, repo, `post_commit_batch_size = 5`)
	base := repo.CommitFile("base.txt", "base", "base")
	repo.Run("checkout", "-b", "feature")
	head := repo.CommitFile("feature.txt", "feature", "feature")
	runPostCommit(t, "--repo", repo.Dir)

	// A rebase in the worktree handling the flush must not drop it: the
	// flush carries an explicit branch and pushed SHA, and skipping it would
	// let pending commits be pushed unreviewed.
	gitDir := repo.Run("rev-parse", "--absolute-git-dir")
	require.NoError(t, os.MkdirAll(filepath.Join(gitDir, "rebase-merge"), 0o755))

	runPostCommit(t, "--repo", repo.Dir, "--flush", "--flush-branch", "feature", "--flush-head", head)

	require.Len(t, reqCh, 1)
	req := <-reqCh
	assert.Equal(t, "feature", req.Branch)
	assert.Equal(t, base+".."+head, req.GitRef)
}

func TestPostCommitBatchFlushPushCorruptStateFailsOpen(t *testing.T) {
	repo, mux := setupTestEnvironment(t)
	reqCh := mockEnqueueCapture(t, mux)
	writeRoborevConfig(t, repo, `post_commit_batch_size = 5`)
	repo.CommitFile("base.txt", "base", "base")
	repo.Run("checkout", "-b", "feature")
	head := repo.CommitFile("feature.txt", "feature", "feature")
	statePath, err := postCommitBatchStatePath(repo.Dir)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Dir(statePath), 0o700))
	require.NoError(t, os.WriteFile(statePath, []byte("not json\n"), 0o600))

	flushPush(t, repo.Dir, "refs/heads/feature", head)

	require.Len(t, reqCh, 1)
	req := <-reqCh
	assert.Equal(t, "feature", req.Branch)
	assert.Equal(t, head, req.GitRef)
	state, exists, err := loadPostCommitBatchState(statePath)
	require.NoError(t, err)
	require.True(t, exists)
	assert.Equal(t, head, state.Branches["feature"].Checkpoint)
}

func TestPostCommitBatchFlushPushRecoversOffChainCheckpoint(t *testing.T) {
	repo, mux := setupTestEnvironment(t)
	reqCh := mockEnqueueCapture(t, mux)
	writeRoborevConfig(t, repo, `post_commit_batch_size = 5`)
	base := repo.CommitFile("base.txt", "base", "base")
	repo.Run("checkout", "-b", "feature")
	repo.CommitFile("one.txt", "one", "one")
	head := repo.CommitFile("two.txt", "two", "two")
	repo.Run("checkout", "-b", "side", base)
	side := repo.CommitFile("side.txt", "side", "side")
	repo.Run("checkout", "feature")
	statePath, err := postCommitBatchStatePath(repo.Dir)
	require.NoError(t, err)
	require.NoError(t, savePostCommitBatchState(statePath, postCommitBatchState{
		Version: postCommitBatchStateVersion,
		Branches: map[string]postCommitBatchEntry{
			"feature": {Checkpoint: side},
		},
	}))

	flushPush(t, repo.Dir, "refs/heads/feature", head)

	require.Len(t, reqCh, 1)
	req := <-reqCh
	assert.Equal(t, "feature", req.Branch)
	assert.Equal(t, base+".."+head, req.GitRef)
	state, exists, err := loadPostCommitBatchState(statePath)
	require.NoError(t, err)
	require.True(t, exists)
	assert.Equal(t, head, state.Branches["feature"].Checkpoint)
}

func TestPostCommitBatchFlushPushUsesExactPushedSHA(t *testing.T) {
	repo, mux := setupTestEnvironment(t)
	reqCh := mockEnqueueCapture(t, mux)
	writeRoborevConfig(t, repo, `post_commit_batch_size = 5`)
	base := repo.CommitFile("base.txt", "base", "base")
	repo.Run("checkout", "-b", "feature")
	pushedHead := repo.CommitFile("pushed.txt", "pushed", "pushed")
	later := repo.CommitFile("later.txt", "later", "later")
	statePath, err := postCommitBatchStatePath(repo.Dir)
	require.NoError(t, err)
	// The recorded tip is ahead of the pushed SHA; planning at the older
	// boundary must not treat the range as having left the branch.
	require.NoError(t, savePostCommitBatchState(statePath, postCommitBatchState{
		Version: postCommitBatchStateVersion,
		Branches: map[string]postCommitBatchEntry{
			"feature": {Checkpoint: base, Tip: later},
		},
	}))

	flushPush(t, repo.Dir, "refs/heads/feature", pushedHead)

	require.Len(t, reqCh, 1)
	req := <-reqCh
	assert.Equal(t, "feature", req.Branch)
	assert.Equal(t, base+".."+pushedHead, req.GitRef)
	state, exists, err := loadPostCommitBatchState(statePath)
	require.NoError(t, err)
	require.True(t, exists)
	assert.Equal(t, pushedHead, state.Branches["feature"].Checkpoint)
}

func TestPostCommitBatchFlushPushTagCarriesRenamedBranchRange(t *testing.T) {
	repo, mux := setupTestEnvironment(t)
	reqCh := mockEnqueueCapture(t, mux)
	writeRoborevConfig(t, repo, `post_commit_batch_size = 5`)
	base := repo.CommitFile("base.txt", "base", "base")
	repo.Run("checkout", "-b", "work")
	repo.CommitFile("one.txt", "one", "one")
	runPostCommit(t, "--repo", repo.Dir)
	head := repo.CommitFile("two.txt", "two", "two")
	runPostCommit(t, "--repo", repo.Dir)
	repo.Run("branch", "-m", "work", "renamed")

	// Pushing a tag at the old tip carries the renamed branch's pending
	// commits even though no refs/heads ref is updated; the orphaned entry's
	// recorded range must still flush them before they leave the machine.
	repo.Run("tag", "v1", head)
	flushPush(t, repo.Dir, "refs/tags/v1", head)

	require.Len(t, reqCh, 1)
	req := <-reqCh
	assert.Equal(t, "work", req.Branch)
	assert.Equal(t, base+".."+head, req.GitRef)
}

func TestPostCommitBatchPartialFlushKeepsRemainderFlushable(t *testing.T) {
	repo, mux := setupTestEnvironment(t)
	requests := make(chan daemon.EnqueueRequest, 3)
	mux.HandleFunc("/api/enqueue", func(w http.ResponseWriter, r *http.Request) {
		var req daemon.EnqueueRequest
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		requests <- req
		w.WriteHeader(http.StatusCreated)
	})
	base := repo.CommitFile(
		".roborev.toml", "post_commit_batch_size = 5\n", "config",
	)
	repo.Run("checkout", "-b", "parent")
	pOne := repo.CommitFile("p1.txt", "p1", "p1")
	runPostCommit(t, "--repo", repo.Dir)
	pTwo := repo.CommitFile("p2.txt", "p2", "p2")
	runPostCommit(t, "--repo", repo.Dir)
	repo.Run("checkout", "-b", "child", pOne)
	childHead := repo.CommitFile("c1.txt", "c1", "c1")
	runPostCommit(t, "--repo", repo.Dir)
	repo.Run("branch", "-m", "parent", "moved")

	// The child push flushes the orphaned range only through the fork point;
	// the flush must keep the recorded tip so the remainder stays pending.
	flushPush(t, repo.Dir, "refs/heads/child", childHead)
	require.Len(t, requests, 2)
	got := map[string]string{}
	for range 2 {
		req := <-requests
		got[req.Branch] = req.GitRef
	}
	require.Equal(t, map[string]string{
		"child":  pOne + ".." + childHead,
		"parent": base + ".." + pOne,
	}, got)

	// A tag push at the original tip carries the unreviewed remainder.
	repo.Run("tag", "v1", pTwo)
	flushPush(t, repo.Dir, "refs/tags/v1", pTwo)

	require.Len(t, requests, 1)
	req := <-requests
	assert.Equal(t, "parent", req.Branch)
	assert.Equal(t, pOne+".."+pTwo, req.GitRef)
}

func TestPostCommitBatchFlushPushSideBranchDoesNotCorruptParent(t *testing.T) {
	repo, mux := setupTestEnvironment(t)
	requests := make(chan daemon.EnqueueRequest, 3)
	mux.HandleFunc("/api/enqueue", func(w http.ResponseWriter, r *http.Request) {
		var req daemon.EnqueueRequest
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		requests <- req
		w.WriteHeader(http.StatusCreated)
	})
	base := repo.CommitFile(
		".roborev.toml", "post_commit_batch_size = 5\n", "config",
	)
	repo.Run("checkout", "-b", "side")
	sideHead := repo.CommitFile("s1.txt", "s1", "s1")
	runPostCommit(t, "--repo", repo.Dir)
	repo.Run("checkout", "-b", "parent", base)
	repo.Run("merge", "--no-ff", "-m", "merge side", "side")
	mergeHead := repo.Run("rev-parse", "HEAD")
	runPostCommit(t, "--repo", repo.Dir)

	// The merge base of the parent tip and the pushed side head is side
	// history, reachable from the parent only through the merge's second
	// parent. Flushing the parent there would advance its checkpoint off its
	// first-parent chain, stranding the merge commit once the branch is
	// renamed.
	flushPush(t, repo.Dir, "refs/heads/side", sideHead)
	require.Len(t, requests, 1)
	req := <-requests
	require.Equal(t, "side", req.Branch)
	require.Equal(t, base+".."+sideHead, req.GitRef)
	state := loadBatchState(t, repo.Dir)
	require.Equal(t, base, state.Branches["parent"].Checkpoint,
		"a side-branch push must not move the parent's checkpoint")

	repo.Run("branch", "-m", "parent", "moved")
	flushPush(t, repo.Dir, "refs/heads/moved", mergeHead)

	require.Len(t, requests, 1)
	req = <-requests
	assert.Equal(t, "moved", req.Branch)
	assert.Equal(t, base+".."+mergeHead, req.GitRef,
		"the renamed branch must still flush the merge commit")
}

func TestPostCommitBatchFlushPushBranchAndTagOfDeletedBranch(t *testing.T) {
	repo, mux := setupTestEnvironment(t)
	reqCh := mockEnqueueCapture(t, mux)
	writeRoborevConfig(t, repo, `post_commit_batch_size = 5`)
	base := repo.CommitFile("base.txt", "base", "base")
	repo.Run("checkout", "-b", "work")
	repo.CommitFile("one.txt", "one", "one")
	runPostCommit(t, "--repo", repo.Dir)
	tip := repo.CommitFile("two.txt", "two", "two")
	runPostCommit(t, "--repo", repo.Dir)
	repo.Run("tag", "v1", tip)
	repo.Run("checkout", "-b", "other", base)
	other := repo.CommitFile("other.txt", "other", "other")
	repo.Run("branch", "-D", "work")

	zero := strings.Repeat("0", 40)
	flushPushedPostCommitBatches(t.Context(), repo.Dir, strings.NewReader(
		"refs/heads/other "+other+" refs/heads/other "+zero+"\n"+
			"refs/tags/v1 "+tip+" refs/tags/v1 "+zero+"\n",
	))

	require.Len(t, reqCh, 1)
	req := <-reqCh
	assert.Equal(t, "work", req.Branch)
	assert.Equal(t, base+".."+tip, req.GitRef)
}

func TestPostCommitBatchFlushPushTagAfterUnrelatedCommit(t *testing.T) {
	repo, mux := setupTestEnvironment(t)
	reqCh := mockEnqueueCapture(t, mux)
	writeRoborevConfig(t, repo, `post_commit_batch_size = 5`)
	base := repo.CommitFile("base.txt", "base", "base")
	repo.Run("checkout", "-b", "work")
	tip := repo.CommitFile("one.txt", "one", "one")
	runPostCommit(t, "--repo", repo.Dir)
	repo.Run("tag", "v1", tip)
	repo.Run("checkout", "-b", "other", base)
	repo.Run("branch", "-D", "work")
	repo.CommitFile("other.txt", "other", "other")
	runPostCommit(t, "--repo", repo.Dir)

	flushPush(t, repo.Dir, "refs/tags/v1", tip)

	require.Len(t, reqCh, 1)
	assert.Equal(t, base+".."+tip, (<-reqCh).GitRef)
}

func TestPostCommitBatchFlushPushAfterRenameAndAmend(t *testing.T) {
	repo, mux := setupTestEnvironment(t)
	reqCh := make(chan daemon.EnqueueRequest, 2)
	mux.HandleFunc("/api/enqueue", func(w http.ResponseWriter, r *http.Request) {
		var req daemon.EnqueueRequest
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		reqCh <- req
		w.WriteHeader(http.StatusCreated)
	})
	writeRoborevConfig(t, repo, `post_commit_batch_size = 5`)
	base := repo.CommitFile("base.txt", "base", "base")
	repo.Run("checkout", "-b", "topic")
	first := repo.CommitFile("one.txt", "one", "one")
	runPostCommit(t, "--repo", repo.Dir)
	repo.CommitFile("two.txt", "two", "two")
	runPostCommit(t, "--repo", repo.Dir)
	repo.Run("branch", "-m", "renamed")
	repo.Run("commit", "--amend", "-m", "amended")
	runPostCommit(t, "--repo", repo.Dir)

	flushPush(t, repo.Dir, "refs/heads/renamed", repo.Run("rev-parse", "HEAD"))

	require.Len(t, reqCh, 2)
	refs := []string{(<-reqCh).GitRef, (<-reqCh).GitRef}
	assert.Contains(t, refs, base+".."+first)
}

// A branch is force-moved while its recorded range is still pending. Pushing a
// tag at the old tip carries those commits; the flush must consult the recorded
// range, not just the live ref, or they leave the machine unreviewed.
func TestPostCommitBatchFlushPushTagCarriesAbandonedRange(t *testing.T) {
	for _, tc := range []struct {
		name     string
		checkout []string
	}{
		{"diverged history", []string{"checkout", "-b", "other", "HEAD~2"}},
		// Unlike related divergence, first-parent distance to the live tip
		// errors on an unrelated root instead of answering off-chain.
		{"unrelated root", []string{"checkout", "--orphan", "fresh"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, mux := setupTestEnvironment(t)
			reqCh := mockEnqueueCapture(t, mux)
			writeRoborevConfig(t, repo, `post_commit_batch_size = 5`)
			base := repo.CommitFile("base.txt", "base", "base")
			repo.Run("checkout", "-b", "work")
			repo.CommitFile("one.txt", "one", "one")
			runPostCommit(t, "--repo", repo.Dir)
			oldTip := repo.CommitFile("two.txt", "two", "two")
			runPostCommit(t, "--repo", repo.Dir)

			repo.Run(tc.checkout...)
			moved := repo.CommitFile("moved.txt", "moved", "moved")
			repo.Run("branch", "-f", "work", moved)
			repo.Run("tag", "v1", oldTip)
			flushPush(t, repo.Dir, "refs/tags/v1", oldTip)

			require.Len(t, reqCh, 1)
			req := <-reqCh
			assert.Equal(t, "work", req.Branch)
			assert.Equal(t, base+".."+oldTip, req.GitRef)
		})
	}
}

func TestPostCommitBatchFlushPushKeepsBranchReviewRange(t *testing.T) {
	repo, mux := setupTestEnvironment(t)
	reqCh := mockEnqueueCapture(t, mux)
	repo.Run("symbolic-ref", "HEAD", "refs/heads/main")
	base := repo.CommitFile("base.txt", "base", "base")
	repo.Run("checkout", "-b", "feature")
	writeRoborevConfig(t, repo, `
post_commit_batch_size = 2
post_commit_review = "branch"
`)

	repo.CommitFile("one.txt", "one", "one")
	runPostCommit(t, "--repo", repo.Dir)
	repo.CommitFile("two.txt", "two", "two")
	runPostCommit(t, "--repo", repo.Dir)
	<-reqCh

	head := repo.CommitFile("three.txt", "three", "three")
	runPostCommit(t, "--repo", repo.Dir)
	flushPush(t, repo.Dir, "refs/heads/feature", head)

	require.Len(t, reqCh, 1)
	req := <-reqCh
	assert.Equal(t, base+".."+head, req.GitRef)
}

// A push can name a source that is not a branch ref. HEAD resolves to the
// current branch; any other source is matched as an ancestor of it.
func TestPostCommitBatchFlushPushNonBranchSource(t *testing.T) {
	for _, source := range []string{"HEAD", "HEAD~0"} {
		t.Run(source, func(t *testing.T) {
			repo, mux := setupTestEnvironment(t)
			reqCh := mockEnqueueCapture(t, mux)
			writeRoborevConfig(t, repo, `post_commit_batch_size = 5`)
			base := repo.CommitFile("base.txt", "base", "base")
			repo.Run("checkout", "-b", "feature")
			head := repo.CommitFile("one.txt", "one", "one")
			runPostCommit(t, "--repo", repo.Dir)

			flushPushedPostCommitBatches(t.Context(), repo.Dir, strings.NewReader(
				source+" "+head+" refs/heads/published "+strings.Repeat("0", 40)+"\n",
			))

			require.Len(t, reqCh, 1)
			req := <-reqCh
			assert.Equal(t, "feature", req.Branch)
			assert.Equal(t, base+".."+head, req.GitRef)
		})
	}
}

func TestPostCommitBatchFlushPushMigratesRenamedBranch(t *testing.T) {
	for _, tc := range []struct {
		name    string
		renames []string
	}{
		{"one rename", []string{"new"}},
		{"consecutive renames", []string{"middle", "new"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, mux := setupTestEnvironment(t)
			reqCh := mockEnqueueCapture(t, mux)
			writeRoborevConfig(t, repo, `post_commit_batch_size = 5`)
			base := repo.CommitFile("base.txt", "base", "base")
			repo.Run("checkout", "-b", "old")
			head := repo.CommitFile("one.txt", "one", "one")
			runPostCommit(t, "--repo", repo.Dir)
			for _, name := range tc.renames {
				repo.Run("branch", "-m", name)
			}

			flushPush(t, repo.Dir, "refs/heads/new", head)

			require.Len(t, reqCh, 1)
			req := <-reqCh
			assert.Equal(t, "new", req.Branch)
			assert.Equal(t, base+".."+head, req.GitRef)
			state := loadBatchState(t, repo.Dir)
			assert.NotContains(t, state.Branches, "old")
			assert.Equal(t, head, state.Branches["new"].Checkpoint)
		})
	}
}

func TestPostCommitBatchFlushPushFlushesAncestorBranchRanges(t *testing.T) {
	repo, mux := setupTestEnvironment(t)
	requests := make(chan daemon.EnqueueRequest, 2)
	mux.HandleFunc("/api/enqueue", func(w http.ResponseWriter, r *http.Request) {
		var req daemon.EnqueueRequest
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		requests <- req
		w.WriteHeader(http.StatusCreated)
	})
	base := repo.CommitFile(
		".roborev.toml", "post_commit_batch_size = 5\n", "config",
	)
	repo.Run("checkout", "-b", "parent")
	parentTip := repo.CommitFile("parent.txt", "parent", "parent")
	runPostCommit(t, "--repo", repo.Dir)
	repo.Run("checkout", "-b", "child")
	childHead := repo.CommitFile("child.txt", "child", "child")
	runPostCommit(t, "--repo", repo.Dir)
	parentWorktree := t.TempDir()
	repo.Run("worktree", "add", parentWorktree, "parent")

	flushPush(t, repo.Dir, "refs/heads/child", childHead)

	require.Len(t, requests, 2)
	got := map[string]string{}
	for range 2 {
		req := <-requests
		got[req.Branch] = req.GitRef
	}
	assert.Equal(t, map[string]string{
		"child":  parentTip + ".." + childHead,
		"parent": base + ".." + parentTip,
	}, got)
}

func TestPostCommitBatchFlushPushFlushesPartiallyCarriedParentRange(
	t *testing.T,
) {
	repo, mux := setupTestEnvironment(t)
	requests := make(chan daemon.EnqueueRequest, 2)
	mux.HandleFunc("/api/enqueue", func(w http.ResponseWriter, r *http.Request) {
		var req daemon.EnqueueRequest
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		requests <- req
		w.WriteHeader(http.StatusCreated)
	})
	base := repo.CommitFile(
		".roborev.toml", "post_commit_batch_size = 5\n", "config",
	)
	repo.Run("checkout", "-b", "parent")
	pOne := repo.CommitFile("p1.txt", "p1", "p1")
	runPostCommit(t, "--repo", repo.Dir)
	repo.CommitFile("p2.txt", "p2", "p2")
	runPostCommit(t, "--repo", repo.Dir)

	// The child branches partway into the parent's pending range: pushing
	// it carries p1 upstream while p2 stays local and pending.
	repo.Run("checkout", "-b", "child", pOne)
	childHead := repo.CommitFile("child.txt", "child", "child")
	runPostCommit(t, "--repo", repo.Dir)
	parentWorktree := t.TempDir()
	repo.Run("worktree", "add", parentWorktree, "parent")
	flushPush(t, repo.Dir, "refs/heads/child", childHead)

	require.Len(t, requests, 2)
	got := map[string]string{}
	for range 2 {
		req := <-requests
		got[req.Branch] = req.GitRef
	}
	assert.Equal(t, map[string]string{
		"child":  pOne + ".." + childHead,
		"parent": base + ".." + pOne,
	}, got)
	state := loadBatchState(t, repo.Dir)
	assert.Equal(t, pOne, state.Branches["parent"].Checkpoint)
}

func TestPostCommitBatchDisableDrainsRenamedBranchRange(t *testing.T) {
	repo, mux := setupTestEnvironment(t)
	reqCh := mockEnqueue(t, mux)
	writeRoborevConfig(t, repo, `post_commit_batch_size = 5`)
	base := repo.CommitFile("base.txt", "base", "base")
	repo.Run("checkout", "-b", "old")
	repo.CommitFile("one.txt", "one", "one")
	runPostCommit(t, "--repo", repo.Dir)
	repo.Run("branch", "-m", "old", "new")
	head := repo.CommitFile("two.txt", "two", "two")

	writeRoborevConfig(t, repo, `post_commit_batch_size = 1`)
	runPostCommit(t, "--repo", repo.Dir)

	req := <-reqCh
	assert.Equal(t, base+".."+head, req.GitRef,
		"disabling batching after a rename must drain the pre-rename range")
	state := loadBatchState(t, repo.Dir)
	assert.NotContains(t, state.Branches, "old")
	assert.NotContains(t, state.Branches, "new")
}

func TestPostCommitBatchDisableDrainsPendingRange(t *testing.T) {
	repo, mux := setupTestEnvironment(t)
	reqCh := mockEnqueue(t, mux)
	writeRoborevConfig(t, repo, `post_commit_batch_size = 5`)
	base := repo.CommitFile("base.txt", "base", "base")
	repo.CommitFile("one.txt", "one", "one")
	runPostCommit(t, "--repo", repo.Dir)
	head := repo.CommitFile("two.txt", "two", "two")

	writeRoborevConfig(t, repo, `post_commit_batch_size = 1`)
	runPostCommit(t, "--repo", repo.Dir)

	req := <-reqCh
	assert.Equal(t, base+".."+head, req.GitRef)

	repo.CommitFile("three.txt", "three", "three")
	runPostCommit(t, "--repo", repo.Dir)
	assert.Equal(t, "HEAD", (<-reqCh).GitRef)
}

func TestPostCommitConfigErrorRetriesWithNextCommit(t *testing.T) {
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	repo, mux := setupTestEnvironment(t)
	requests := mockEnqueueCapture(t, mux)
	base := repo.CommitFile("base", "base", "base")
	first := repo.CommitFile("a", "a", "a")
	path := config.GlobalConfigPath()
	require.NoError(t, os.WriteFile(path, []byte("post_commit_batch_size = "), 0600))
	_, stderr, err := executePostCommitCmd("--repo", repo.Dir)
	require.NoError(t, err)
	assert.Contains(t, stderr, "the next commit or push will retry it")
	assert.Empty(t, requests)

	_, _, err = executePostCommitCmd("--repo", repo.Dir, "--flush", "--flush-branch", repo.Run("branch", "--show-current"), "--quiet-head", first)
	require.ErrorContains(t, err, "quiet flush not queued")
	assert.Empty(t, requests)

	require.NoError(t, os.Remove(path))
	head := repo.CommitFile("b", "b", "b")
	runPostCommit(t, "--repo", repo.Dir)
	require.Len(t, requests, 1)
	assert.Equal(t, base+".."+head, (<-requests).GitRef)
}

func TestPostCommitBatchConfigErrorPreservesPendingState(t *testing.T) {
	repo, mux := setupTestEnvironment(t)
	requests := make(chan daemon.EnqueueRequest, 1)
	mux.HandleFunc("/api/enqueue", func(w http.ResponseWriter, r *http.Request) {
		var req daemon.EnqueueRequest
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		requests <- req
		w.WriteHeader(http.StatusCreated)
	})
	writeRoborevConfig(t, repo, `post_commit_batch_size = 5`)
	repo.CommitFile("base.txt", "base", "base")
	repo.CommitFile("one.txt", "one", "one")
	runPostCommit(t, "--repo", repo.Dir)
	path, err := postCommitBatchStatePath(repo.Dir)
	require.NoError(t, err)
	before, _, err := loadPostCommitBatchState(path)
	require.NoError(t, err)

	writeRoborevConfig(t, repo, `post_commit_batch_size = `)
	runPostCommit(t, "--repo", repo.Dir)

	_, _, err = executePostCommitCmd("--repo", repo.Dir, "--flush", "--flush-branch", repo.Run("branch", "--show-current"), "--flush-head", repo.Run("rev-parse", "HEAD"))
	require.NoError(t, err)

	after, _, err := loadPostCommitBatchState(path)
	require.NoError(t, err)
	assert.Equal(t, before, after)
	assert.Empty(t, requests)
}

func TestPostCommitBatchLogsPendingCount(t *testing.T) {
	repo, _ := setupTestEnvironment(t)
	repo.CommitFile("base.txt", "base", "base")
	writeRoborevConfig(t, repo, `post_commit_batch_size = 5`)
	logFile := patchHookLog(t)
	repo.CommitFile("one.txt", "one", "one")

	runPostCommit(t, "--repo", repo.Dir)
	data, err := os.ReadFile(logFile)
	require.NoError(t, err)
	assert.Contains(t, string(data), `"outcome":"skip"`)
	assert.Contains(t, string(data), "commits=1 threshold=5")
}

func TestPostCommitSilentExitNotARepo(t *testing.T) {
	dir := t.TempDir()
	stdout, stderr, err := executePostCommitCmd("--repo", dir)
	require.NoError(t, err)
	assert.Empty(t, stdout)
	assert.Empty(t, stderr)
}

func TestPostCommitAcceptsQuietFlag(t *testing.T) {
	repo, mux := setupTestEnvironment(t)
	mockEnqueue(t, mux)

	repo.CommitFile("file.txt", "content", "initial")

	runPostCommit(t, "--repo", repo.Dir, "--quiet")
}

func TestEnqueueAliasWorksIdentically(t *testing.T) {
	repo, mux := setupTestEnvironment(t)
	reqCh := mockEnqueue(t, mux)

	repo.CommitFile("file.txt", "content", "initial")

	_, _, err := executeEnqueueAliasCmd("--repo", repo.Dir)
	require.NoError(t, err)

	req := <-reqCh
	assert.Equal(t, "HEAD", req.GitRef)
}

func TestPostCommitLogsSuccess(t *testing.T) {
	repo, mux := setupTestEnvironment(t)
	mockEnqueue(t, mux)

	logFile := patchHookLog(t)

	repo.CommitFile("file.txt", "content", "initial commit")

	hookLog(repo.Dir, "skip", "rebase in progress")
	runPostCommit(t, "--repo", repo.Dir)

	data, err := os.ReadFile(logFile)
	require.NoError(t, err)
	assert.Contains(t, string(data), `"outcome":"ok"`)
	assert.Contains(t, string(data), `"repo"`)
	env := &doctorEnv{now: time.Now(), repoPath: repo.Dir, postCommitLog: logFile}
	after := findDoctorCheck(t, checkDoctorEnqueueFailures(env), "jobs.enqueue_failures")
	assert.Equal(t, doctorOK, after.Status)
}

func TestPostCommitLogsSkipNotARepo(t *testing.T) {
	logFile := patchHookLog(t)

	dir := t.TempDir()
	runPostCommit(t, "--repo", dir)

	data, err := os.ReadFile(logFile)
	require.NoError(t, err)
	assert.Contains(t, string(data), `"outcome":"skip"`)
	assert.Contains(t, string(data), "not a git repo")
}

func TestPostCommitLogsDaemonFailure(t *testing.T) {
	logFile := patchHookLog(t)

	repo := newTestGitRepo(t)
	repo.CommitFile("file.txt", "content", "initial")

	// Point serverAddr at nothing so ensureDaemon fails.
	patchServerAddr(t, "http://127.0.0.1:1")

	runPostCommit(t, "--repo", repo.Dir)

	data, err := os.ReadFile(logFile)
	require.NoError(t, err)
	assert.Contains(t, string(data), `"outcome":"fail"`)
	assert.Contains(t, string(data), "daemon")
}

// stallingRoundTripper blocks until the request context is
// cancelled, then returns an error. This simulates a daemon
// that accepts connections but never responds, without needing
// a real httptest server or a long sleep.
type stallingRoundTripper struct {
	hit       chan struct{}
	cancelled chan time.Duration
}

func (s *stallingRoundTripper) RoundTrip(
	req *http.Request,
) (*http.Response, error) {
	start := time.Now()
	select {
	case s.hit <- struct{}{}:
	default:
	}
	select {
	case <-req.Context().Done():
		select {
		case s.cancelled <- time.Since(start):
		default:
		}
	case <-time.After(5 * time.Second):
		return nil, fmt.Errorf("stallingRoundTripper: context was never cancelled")
	}
	return nil, fmt.Errorf("request cancelled: %w", req.Context().Err())
}

func TestPostCommitTimesOutOnSlowDaemon(t *testing.T) {
	repo, mux := setupTestEnvironment(t)
	// Register a handler so ensureDaemon succeeds, but the
	// actual POST will go through the stalling RoundTripper.
	realHandlerCalled := false
	mux.HandleFunc("/api/enqueue", func(
		w http.ResponseWriter, r *http.Request,
	) {
		realHandlerCalled = true
	})

	repo.CommitFile("file.txt", "content", "initial")

	rt := &stallingRoundTripper{
		hit:       make(chan struct{}, 1),
		cancelled: make(chan time.Duration, 1),
	}
	orig := hookHTTPClient
	hookHTTPClient = func(daemon.DaemonEndpoint, time.Duration) *http.Client {
		return &http.Client{
			Timeout:   50 * time.Millisecond, //nolint:kennlint // deadlinetest: the transport blocks until the request deadline; the hook must return without failing the commit
			Transport: rt,
		}
	}
	t.Cleanup(func() { hookHTTPClient = orig })

	_, _, err := executePostCommitCmd("--repo", repo.Dir)

	require.NoError(t, err)

	select {
	case <-rt.hit:
		// RoundTrip was called — timeout path was exercised
	default:
		require.FailNow(t, "RoundTrip was never called; timeout not exercised")
	}
	assert.False(t, realHandlerCalled, "real handler should not be reached")

	select {
	case elapsed := <-rt.cancelled:
		assert.LessOrEqual(t, elapsed, time.Second,
			"request took %v; should return promptly via timeout",
			elapsed)
	default:
		require.FailNow(t, "request context was not cancelled by timeout")
	}
}

func TestEnqueueAliasIsHidden(t *testing.T) {
	cmd := enqueueCmd()
	assert.True(t, cmd.Hidden)
	assert.Contains(t, cmd.Use, "enqueue")
}

// repoUnderTest holds a repo for post-commit hook tests.
type repoUnderTest struct {
	// repo is the directory post-commit runs from (may be a worktree).
	repo *TestGitRepo
}

// setupPlainRepo returns a repoUnderTest backed by a plain (non-worktree) repo.
func setupPlainRepo(t *testing.T) repoUnderTest {
	t.Helper()
	repo := newTestGitRepo(t)
	repo.CommitFile("file.txt", "content", "initial commit")
	return repoUnderTest{repo: repo}
}

// setupWorktreeRepo returns a repoUnderTest backed by a linked worktree.
func setupWorktreeRepo(t *testing.T) repoUnderTest {
	t.Helper()
	mainRepo := newTestGitRepo(t)
	mainRepo.CommitFile("file.txt", "content", "initial commit")

	wtDir := t.TempDir()
	resolved, err := filepath.EvalSymlinks(wtDir)
	require.NoError(t, err)
	mainRepo.Run("worktree", "add", resolved, "-b", "worktree-branch")

	return repoUnderTest{repo: &TestGitRepo{Dir: resolved, t: t}}
}

// mockEnqueueCapture registers a handler on mux that captures full enqueue
// requests. The returned channel receives at most one request.
func mockEnqueueCapture(t *testing.T, mux *http.ServeMux) <-chan daemon.EnqueueRequest {
	t.Helper()
	ch := make(chan daemon.EnqueueRequest, 1)
	mux.HandleFunc("/api/enqueue", func(w http.ResponseWriter, r *http.Request) {
		var req daemon.EnqueueRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		select {
		case ch <- req:
		default:
			assert.Fail(t, "mockEnqueueCapture: unexpected extra request")
			http.Error(w, "duplicate request", http.StatusConflict)
			return
		}
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(map[string]any{"id": 1})
	})
	return ch
}

// TestPostCommitSendsLocalRepoPath checks that the RepoPath in the enqueue
// request is the local (worktree) path in both plain repos and linked
// worktrees. The daemon canonicalizes to the main repo root itself.
func TestPostCommitSendsLocalRepoPath(t *testing.T) {
	tests := []struct {
		name  string
		setup func(t *testing.T) repoUnderTest
	}{
		{"plain repo", setupPlainRepo},
		{"worktree", setupWorktreeRepo},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := tt.setup(t)
			mux := http.NewServeMux()
			daemonFromHandler(t, mux)
			reqCh := mockEnqueueCapture(t, mux)

			r.repo.CommitFile("change.txt", "content", "a commit")

			runPostCommit(t, "--repo", r.repo.Dir)

			req := <-reqCh
			assert.Equal(t, r.repo.Dir, req.RepoPath)
		})
	}
}

// TestPostCommitSkipsEnqueueDuringRebase exercises the real Go code path
// (postCommitCmd → git.IsRebaseInProgress) by simulating a rebase state
// with a synthetic rebase-merge directory. This is the unit-level
// complement to TestPostCommitDoesNotLaunchRoborevDuringRebase which tests the
// end-to-end shell hook flow.
func TestPostCommitSkipsEnqueueDuringRebase(t *testing.T) {
	tests := []struct {
		name     string
		setup    func(t *testing.T) repoUnderTest
		sentinel string // directory to create inside git dir
	}{
		{"plain repo/rebase-merge", setupPlainRepo, "rebase-merge"},
		{"plain repo/rebase-apply", setupPlainRepo, "rebase-apply"},
		{"worktree/rebase-merge", setupWorktreeRepo, "rebase-merge"},
		{"worktree/rebase-apply", setupWorktreeRepo, "rebase-apply"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := tt.setup(t)
			mux := http.NewServeMux()
			daemonFromHandler(t, mux)

			mux.HandleFunc("/api/enqueue", func(
				w http.ResponseWriter, r *http.Request,
			) {
				t.Error("enqueue should not be called during rebase")
				http.Error(w, "unexpected", http.StatusConflict)
			})

			// In a linked worktree .git is a file, so ask git for the directory.
			gitDir := r.repo.Run("rev-parse", "--absolute-git-dir")
			require.NoError(t, os.MkdirAll(filepath.Join(gitDir, tt.sentinel), 0o755))
			logFile := patchHookLog(t)

			runPostCommit(t, "--repo", r.repo.Dir)

			data, err := os.ReadFile(logFile)
			require.NoError(t, err)
			assert.Contains(t, string(data), `"outcome":"skip"`)
			assert.Contains(t, string(data), "rebase in progress")
		})
	}
}

// Record every launch so the fake cannot hide a missing hook guard.
func mockRoborevBinary(t *testing.T, marker string) string {
	t.Helper()
	binDir := t.TempDir()
	script := fmt.Sprintf("#!/bin/sh\necho launched >> %q\n", marker)
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "roborev"), []byte(script), 0o755))
	return binDir
}

func installMockHook(t *testing.T, repoDir, mockBinDir string) {
	t.Helper()
	hooksDir, err := gitrepo.HooksPath(t.Context(), repoDir)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(hooksDir, 0o755))

	hook := githook.GeneratePostCommitWithBinary(filepath.Join(mockBinDir, "roborev"))
	require.NoError(t, os.WriteFile(filepath.Join(hooksDir, "post-commit"), []byte(hook), 0o755))
}

// The "hook before commits" variant installs the hook before the branch
// topology commits, so the hook fires for every setup commit as well. The
// "hook after commits" variant installs just before the rebase.
func TestPostCommitDoesNotLaunchRoborevDuringRebase(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test uses shell hooks and Unix PATH semantics")
	}
	tests := []struct {
		name            string
		setup           func(t *testing.T) repoUnderTest
		hookBeforeSetup bool
	}{
		{"plain repo/hook before commits", setupPlainRepo, true},
		{"plain repo/hook after commits", setupPlainRepo, false},
		{"worktree/hook before commits", setupWorktreeRepo, true},
		{"worktree/hook after commits", setupWorktreeRepo, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := tt.setup(t)

			marker := filepath.Join(r.repo.Dir, "hook-launches.log")
			mockBinDir := mockRoborevBinary(t, marker)

			// Build env with mock roborev first in PATH so the hook finds it.
			gitEnv := append(os.Environ(),
				"PATH="+mockBinDir+string(os.PathListSeparator)+os.Getenv("PATH"),
				"HOME="+r.repo.Dir,
				"GIT_CONFIG_NOSYSTEM=1",
				"GIT_AUTHOR_NAME=Test",
				"GIT_AUTHOR_EMAIL=test@test.com",
				"GIT_COMMITTER_NAME=Test",
				"GIT_COMMITTER_EMAIL=test@test.com",
			)

			if tt.hookBeforeSetup {
				installMockHook(t, r.repo.Dir, mockBinDir)
			}

			// Create a branch topology for a clean rebase:
			//   base: A -- B (base.txt, no conflict)
			//          \
			//   current: C -- D -- E (branch files)
			gitCmd := func(args ...string) {
				t.Helper()
				cmd := exec.CommandContext(t.Context(), "git", args...)
				cmd.Dir = r.repo.Dir
				cmd.Env = gitEnv
				out, err := cmd.CombinedOutput()
				require.NoError(t, err, "git %v failed: %s", args, out)
			}
			gitCmd("checkout", "-b", "rebase-base")
			gitCmd("commit", "--allow-empty", "-m", "base commit")
			gitCmd("checkout", "-")
			// Create 3 feature commits with actual file changes.
			for i := 1; i <= 3; i++ {
				f := filepath.Join(r.repo.Dir, fmt.Sprintf("branch%d.txt", i))
				require.NoError(t, os.WriteFile(f, fmt.Appendf(nil, "content %d", i), 0o644))
				gitCmd("add", f)
				gitCmd("commit", "-m", fmt.Sprintf("feature commit %d", i))
			}

			if !tt.hookBeforeSetup {
				installMockHook(t, r.repo.Dir, mockBinDir)
			}

			// Positive control: make a normal commit to prove the hook
			// fires outside of a rebase. Without this, a broken hook
			// install would silently pass (0 == 0).
			gitCmd("commit", "--allow-empty", "-m", "positive control commit")
			data, err := os.ReadFile(marker)
			require.NoError(t, err, "hook should have fired on normal commit")
			preRebaseCount := strings.Count(string(data), "launched")
			require.GreaterOrEqual(t, preRebaseCount, 1,
				"hook must fire at least once before rebase to prove it works")

			// Run a full clean rebase — all 3 feature commits replay.
			cmd := exec.CommandContext(t.Context(), "git", "rebase", "rebase-base")
			cmd.Dir = r.repo.Dir
			cmd.Env = gitEnv
			out, err := cmd.CombinedOutput()
			require.NoError(t, err, "rebase should succeed cleanly: %s", out)

			// After the rebase, the marker count should be unchanged.
			// If the hook started roborev during the rebase, there would be more.
			data, err = os.ReadFile(marker)
			require.NoError(t, err)
			postRebaseCount := strings.Count(string(data), "launched")
			assert.Equal(t, preRebaseCount, postRebaseCount,
				"hook should not have started roborev during rebase (got %d, want %d)",
				postRebaseCount, preRebaseCount)
		})
	}
}

func TestPostCommitLogsInvalidUTF8Branch(t *testing.T) {
	if runtime.GOOS == "darwin" {
		t.Skip("macOS rejects invalid UTF-8 in Git ref filenames")
	}
	if runtime.GOOS == "windows" {
		t.Skip("Windows converts command arguments to UTF-16")
	}
	repo, mux := setupTestEnvironment(t)
	var sent atomic.Bool
	mux.HandleFunc("/api/enqueue", func(http.ResponseWriter, *http.Request) {
		sent.Store(true)
	})
	logFile := patchHookLog(t)
	repo.CommitFile("file.txt", "content", "initial")
	repo.Run("checkout", "-b", "caf\xe9")
	runPostCommit(t, "--repo", repo.Dir)
	assert.False(t, sent.Load())
	data, err := os.ReadFile(logFile)
	require.NoError(t, err)
	assert.Contains(t, string(data), `"outcome":"fail"`)
	assert.Contains(t, string(data), "encode enqueue request")
}
