package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/daemon"
	"go.kenn.io/roborev/pkg/client/generated"
)

func TestPostCommitQuietPeriodSchedulesAndFlushes(t *testing.T) {
	repo, mux := setupTestEnvironment(t)
	requests := make(chan daemon.EnqueueRequest, 10)
	schedules := make(chan struct{ RepoPath, Branch, Head string }, 10)
	mux.HandleFunc("/api/enqueue", func(w http.ResponseWriter, r *http.Request) {
		var req daemon.EnqueueRequest
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		requests <- req
		w.WriteHeader(http.StatusCreated)
	})
	mux.HandleFunc("/api/post-commit/schedule", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			RepoPath string `json:"repo_path"`
			Branch   string `json:"branch"`
			Head     string `json:"head"`
		}
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		schedules <- struct{ RepoPath, Branch, Head string }{req.RepoPath, req.Branch, req.Head}
		w.WriteHeader(http.StatusNoContent)
	})
	writeRoborevConfig(t, repo, `post_commit_quiet_period = "5m"`)
	repo.CommitFile("base.txt", "base", "base")
	base := repo.Run("rev-parse", "HEAD")
	repo.CommitFile("one.txt", "one", "one")
	first := repo.Run("rev-parse", "HEAD")
	_, stderr, err := executePostCommitCmd("--repo", repo.Dir)
	require.NoError(t, err)
	require.Empty(t, stderr)
	require.Len(t, schedules, 1)
	schedule := <-schedules
	assert.Equal(t, first, schedule.Head)
	assert.Equal(t, repo.Dir, schedule.RepoPath)
	assert.Empty(t, requests)

	repo.CommitFile("two.txt", "two", "two")
	second := repo.Run("rev-parse", "HEAD")
	_, _, err = executePostCommitCmd("--repo", repo.Dir)
	require.NoError(t, err)
	require.Len(t, schedules, 1)
	assert.Equal(t, second, (<-schedules).Head)
	// A timer for the first commit must not flush the newer batch.
	_, _, err = executePostCommitCmd("--repo", repo.Dir, "--flush", "--flush-branch", schedule.Branch, "--quiet-head", first)
	require.NoError(t, err)
	assert.Empty(t, requests)
	// The current timer flushes the entire accumulated range exactly once.
	_, _, err = executePostCommitCmd("--repo", repo.Dir, "--flush", "--flush-branch", schedule.Branch, "--quiet-head", second)
	require.NoError(t, err)
	require.Len(t, requests, 1)
	assert.Equal(t, base+".."+second, (<-requests).GitRef)
	_, _, err = executePostCommitCmd("--repo", repo.Dir, "--flush", "--flush-branch", schedule.Branch, "--quiet-head", second)
	require.NoError(t, err)
	assert.Empty(t, requests)
}

func TestPostCommitQuietTimerAfterPausedCommit(t *testing.T) {
	repo, mux := setupTestEnvironment(t)
	requests := mockEnqueueCapture(t, mux)
	paused := false
	mux.HandleFunc("/api/post-commit/paused", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]bool{"paused": paused})
	})
	var scheduled daemon.PostCommitScheduleRequest
	mux.HandleFunc("/api/post-commit/schedule", func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, json.NewDecoder(r.Body).Decode(&scheduled))
		w.WriteHeader(http.StatusNoContent)
	})
	writeRoborevConfig(t, repo, `post_commit_batch_size = 3
post_commit_quiet_period = "5m"`)
	repo.CommitFile("base", "base", "base")
	repo.CommitFile("one", "one", "one")
	_, _, err := executePostCommitCmd("--repo", repo.Dir)
	require.NoError(t, err)
	require.NotEmpty(t, scheduled.Head)
	paused = true
	repo.CommitFile("two", "two", "two")
	_, _, err = executePostCommitCmd("--repo", repo.Dir)
	require.NoError(t, err)
	paused = false
	_, _, err = executePostCommitCmd("--repo", repo.Dir, "--flush", "--flush-branch", scheduled.Branch, "--quiet-head", scheduled.Head)
	require.NoError(t, err)
	assert.Empty(t, requests)
}

func TestPostCommitQuietPeriodCountAndPushFlush(t *testing.T) {
	for _, trigger := range []string{"count", "push"} {
		t.Run(trigger, func(t *testing.T) {
			repo, mux := setupTestEnvironment(t)
			requests := make(chan daemon.EnqueueRequest, 10)
			mux.HandleFunc("/api/enqueue", func(w http.ResponseWriter, r *http.Request) {
				var req daemon.EnqueueRequest
				assert.NoError(t, json.NewDecoder(r.Body).Decode(&req))
				requests <- req
				w.WriteHeader(http.StatusCreated)
			})
			mux.HandleFunc("/api/post-commit/schedule", func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusNoContent)
			})
			settings := `post_commit_quiet_period = "5m"`
			if trigger == "count" {
				settings += "\npost_commit_batch_size = 2"
			}
			writeRoborevConfig(t, repo, settings)
			repo.CommitFile("base.txt", "base", "base")
			base := repo.Run("rev-parse", "HEAD")
			repo.CommitFile("one.txt", "one", "one")
			_, _, err := executePostCommitCmd("--repo", repo.Dir)
			require.NoError(t, err)
			assert.Empty(t, requests)
			if trigger == "count" {
				repo.CommitFile("two.txt", "two", "two")
				_, _, err = executePostCommitCmd("--repo", repo.Dir)
			} else {
				branch := repo.Run("branch", "--show-current")
				head := repo.Run("rev-parse", "HEAD")
				flushPushedBranch(t.Context(), repo.Dir, branch, head)
			}
			require.NoError(t, err)
			require.Len(t, requests, 1)
			assert.Equal(t, base+".."+repo.Run("rev-parse", "HEAD"), (<-requests).GitRef)
		})
	}
}

func TestPostCommitQuietPeriodScheduleFailureEnqueuesRange(t *testing.T) {
	for _, deferred := range []bool{false, true} {
		name := "schedule unavailable"
		if deferred {
			name = "upgrade deferred"
		}
		t.Run(name, func(t *testing.T) {
			isolateDaemonSelection(t)
			repo, mux := setupTestEnvironment(t)
			requests := mockEnqueue(t, mux)
			reads := 0
			if deferred {
				serverAddr, parsedServerEndpoint = "", nil
				t.Setenv("ROBOREV_SKIP_VERSION_CHECK", "")
				oldOut, oldStatus := lifecycleOut, fetchStatusForEnsure
				t.Cleanup(func() { lifecycleOut, fetchStatusForEnsure = oldOut, oldStatus })
				lifecycleOut = io.Discard
				probeDaemonForEnsure = func(daemon.DaemonEndpoint, time.Duration) (*daemon.PingInfo, error) {
					return &daemon.PingInfo{OK: true, Service: "roborev", Version: "v-old"}, nil
				}
				fetchStatusForEnsure = func(context.Context, daemon.DaemonEndpoint) (*generated.DaemonStatus, error) {
					reads++
					return &generated.DaemonStatus{RunningJobs: 1}, nil
				}
			} else {
				mux.HandleFunc("/api/post-commit/schedule", func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(http.StatusServiceUnavailable)
				})
			}
			writeRoborevConfig(t, repo, `post_commit_quiet_period = "5m"`)
			base := repo.CommitFile("base.txt", "base", "base")
			head := repo.CommitFile("one.txt", "one", "one")
			_, stderr, err := executePostCommitCmd("--repo", repo.Dir)
			require.NoError(t, err)
			assert.Empty(t, stderr)
			require.Len(t, requests, 1)
			assert.Equal(t, base+".."+head, (<-requests).GitRef)
			if deferred {
				assert.Equal(t, 1, reads)
				log, err := os.ReadFile(postCommitLogPath())
				require.NoError(t, err)
				assert.NotContains(t, string(log), `"outcome":"fail"`)
			}
		})
	}
}

func TestPostCommitQuietFlushReportsUnqueuedRange(t *testing.T) {
	repo, mux := setupTestEnvironment(t)
	requests := make(chan daemon.EnqueueRequest, 10)
	var fail atomic.Bool
	fail.Store(true)
	mux.HandleFunc("/api/enqueue", func(w http.ResponseWriter, r *http.Request) {
		var req daemon.EnqueueRequest
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		requests <- req
		if fail.Load() {
			http.Error(w, "temporary failure", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusCreated)
	})
	mux.HandleFunc("/api/post-commit/schedule", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	writeRoborevConfig(t, repo, `post_commit_quiet_period = "5m"`)
	base := repo.CommitFile("base.txt", "base", "base")
	head := repo.CommitFile("one.txt", "one", "one")
	_, _, err := executePostCommitCmd("--repo", repo.Dir)
	require.NoError(t, err)
	branch := repo.Run("branch", "--show-current")

	// The daemon runs the quiet flush and reads its exit status: an error
	// tells it to retry, since the range stays pending.
	_, _, err = executePostCommitCmd("--repo", repo.Dir, "--flush", "--flush-branch", branch, "--quiet-head", head)
	require.Error(t, err)
	assert.Equal(t, base+".."+head, (<-requests).GitRef)

	fail.Store(false)
	_, _, err = executePostCommitCmd("--repo", repo.Dir, "--flush", "--flush-branch", branch, "--quiet-head", head)
	require.NoError(t, err)
	assert.Equal(t, base+".."+head, (<-requests).GitRef, "the retry flushes the same pending range")
}

func TestPostCommitQuietFlushReportsBusyBatchLock(t *testing.T) {
	repo, mux := setupTestEnvironment(t)
	mux.HandleFunc("/api/post-commit/schedule", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	writeRoborevConfig(t, repo, `post_commit_quiet_period = "5m"`)
	repo.CommitFile("base.txt", "base", "base")
	head := repo.CommitFile("one.txt", "one", "one")
	_, _, err := executePostCommitCmd("--repo", repo.Dir)
	require.NoError(t, err)
	branch := repo.Run("branch", "--show-current")

	unlock, err := acquirePostCommitBatchLock(t.Context(), repo.Dir)
	require.NoError(t, err)
	defer func() { _ = unlock() }()
	oldTimeout := postCommitBatchLockTimeout
	postCommitBatchLockTimeout = 50 * time.Millisecond
	t.Cleanup(func() { postCommitBatchLockTimeout = oldTimeout })

	// Another hook holds the batch lock, so this flush queues nothing. The
	// daemon must see a failure and retry instead of dropping its timer.
	_, _, err = executePostCommitCmd("--repo", repo.Dir, "--flush", "--flush-branch", branch, "--quiet-head", head)
	require.Error(t, err)
}
