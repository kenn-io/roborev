package hooks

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

	"go.kenn.io/roborev/cmd/roborev/cli"
	"go.kenn.io/roborev/cmd/roborev/clitest"
	"go.kenn.io/roborev/cmd/roborev/lifecycle"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/postcommit"
	"go.kenn.io/roborev/pkg/client/generated"
)

func TestPostCommitQuietPeriodSchedulesAndFlushes(t *testing.T) {
	repo, mux := clitest.SetupTestEnvironment(t)
	requests := make(chan daemonapi.EnqueueRequest, 10)
	schedules := make(chan struct{ RepoPath, Branch, Head string }, 10)
	mux.HandleFunc("/api/enqueue", func(w http.ResponseWriter, r *http.Request) {
		var req daemonapi.EnqueueRequest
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
	clitest.WriteRoborevConfig(t, repo, `post_commit_quiet_period = "5m"`)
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
	runPostCommit(t, "--repo", repo.Dir)
	require.Len(t, schedules, 1)
	assert.Equal(t, second, (<-schedules).Head)
	// A timer for the first commit must not flush the newer batch.
	runPostCommit(t, "--repo", repo.Dir, "--flush", "--flush-branch", schedule.Branch, "--quiet-head", first)
	assert.Empty(t, requests)
	// The current timer flushes the entire accumulated range exactly once.
	runPostCommit(t, "--repo", repo.Dir, "--flush", "--flush-branch", schedule.Branch, "--quiet-head", second)
	require.Len(t, requests, 1)
	assert.Equal(t, base+".."+second, (<-requests).GitRef)
	runPostCommit(t, "--repo", repo.Dir, "--flush", "--flush-branch", schedule.Branch, "--quiet-head", second)
	assert.Empty(t, requests)
}

func TestPostCommitQuietPeriodCountAndPushFlush(t *testing.T) {
	for _, trigger := range []string{"count", "push"} {
		t.Run(trigger, func(t *testing.T) {
			repo, mux := clitest.SetupTestEnvironment(t)
			requests := make(chan daemonapi.EnqueueRequest, 10)
			mux.HandleFunc("/api/enqueue", func(w http.ResponseWriter, r *http.Request) {
				var req daemonapi.EnqueueRequest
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
			clitest.WriteRoborevConfig(t, repo, settings)
			repo.CommitFile("base.txt", "base", "base")
			base := repo.Run("rev-parse", "HEAD")
			repo.CommitFile("one.txt", "one", "one")
			runPostCommit(t, "--repo", repo.Dir)
			assert.Empty(t, requests)
			if trigger == "count" {
				repo.CommitFile("two.txt", "two", "two")
				runPostCommit(t, "--repo", repo.Dir)
			} else {
				branch := repo.Run("branch", "--show-current")
				head := repo.Run("rev-parse", "HEAD")
				flushPushedBranch(t.Context(), repo.Dir, branch, head)
			}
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
			clitest.IsolateDaemonSelection(t)
			repo, mux := clitest.SetupTestEnvironment(t)
			requests := clitest.MockEnqueue(t, mux)
			reads := 0
			if deferred {
				lifecycle.ServerAddr, lifecycle.ParsedServerEndpoint = "", nil
				t.Setenv("ROBOREV_SKIP_VERSION_CHECK", "")
				oldOut, oldStatus := cli.LifecycleOut, lifecycle.FetchStatusForEnsure
				t.Cleanup(func() { cli.LifecycleOut, lifecycle.FetchStatusForEnsure = oldOut, oldStatus })
				cli.LifecycleOut = io.Discard
				lifecycle.ProbeDaemonForEnsure = func(daemonapi.DaemonEndpoint, time.Duration) (*daemonapi.PingInfo, error) {
					return &daemonapi.PingInfo{OK: true, Service: "roborev", Version: "v-old"}, nil
				}
				lifecycle.FetchStatusForEnsure = func(context.Context, daemonapi.DaemonEndpoint) (*generated.DaemonStatus, error) {
					reads++
					return &generated.DaemonStatus{RunningJobs: 1}, nil
				}
			} else {
				mux.HandleFunc("/api/post-commit/schedule", func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(http.StatusServiceUnavailable)
				})
			}
			clitest.WriteRoborevConfig(t, repo, `post_commit_quiet_period = "5m"`)
			base := repo.CommitFile("base.txt", "base", "base")
			head := repo.CommitFile("one.txt", "one", "one")
			_, stderr, err := executePostCommitCmd("--repo", repo.Dir)
			require.NoError(t, err)
			assert.Empty(t, stderr)
			require.Len(t, requests, 1)
			assert.Equal(t, base+".."+head, (<-requests).GitRef)
			if deferred {
				assert.Equal(t, 1, reads)
				log, err := os.ReadFile(postcommit.LogPath())
				require.NoError(t, err)
				assert.NotContains(t, string(log), `"outcome":"fail"`)
			}
		})
	}
}

func TestPostCommitQuietFlushReportsUnqueuedRange(t *testing.T) {
	repo, mux := clitest.SetupTestEnvironment(t)
	requests := make(chan daemonapi.EnqueueRequest, 10)
	var fail atomic.Bool
	fail.Store(true)
	mux.HandleFunc("/api/enqueue", func(w http.ResponseWriter, r *http.Request) {
		var req daemonapi.EnqueueRequest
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
	clitest.WriteRoborevConfig(t, repo, `post_commit_quiet_period = "5m"`)
	base := repo.CommitFile("base.txt", "base", "base")
	head := repo.CommitFile("one.txt", "one", "one")
	runPostCommit(t, "--repo", repo.Dir)
	branch := repo.Run("branch", "--show-current")

	// The daemon runs the quiet flush and reads its exit status: an error
	// tells it to retry, since the range stays pending.
	_, _, err := executePostCommitCmd("--repo", repo.Dir, "--flush", "--flush-branch", branch, "--quiet-head", head)
	require.Error(t, err)
	assert.Equal(t, base+".."+head, (<-requests).GitRef)

	fail.Store(false)
	runPostCommit(t, "--repo", repo.Dir, "--flush", "--flush-branch", branch, "--quiet-head", head)
	assert.Equal(t, base+".."+head, (<-requests).GitRef, "the retry flushes the same pending range")
}

func TestPostCommitQuietFlushReportsBusyBatchLock(t *testing.T) {
	repo, mux := clitest.SetupTestEnvironment(t)
	mux.HandleFunc("/api/post-commit/schedule", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	clitest.WriteRoborevConfig(t, repo, `post_commit_quiet_period = "5m"`)
	repo.CommitFile("base.txt", "base", "base")
	head := repo.CommitFile("one.txt", "one", "one")
	runPostCommit(t, "--repo", repo.Dir)
	branch := repo.Run("branch", "--show-current")

	unlock, err := postcommit.AcquireLock(t.Context(), repo.Dir)
	require.NoError(t, err)
	defer func() { _ = unlock() }()
	oldTimeout := postcommit.LockTimeout
	postcommit.LockTimeout = 50 * time.Millisecond
	t.Cleanup(func() { postcommit.LockTimeout = oldTimeout })

	// Another hook holds the batch lock, so this flush queues nothing. The
	// daemon must see a failure and retry instead of dropping its timer.
	_, _, err = executePostCommitCmd("--repo", repo.Dir, "--flush", "--flush-branch", branch, "--quiet-head", head)
	require.Error(t, err)
}

func TestPostCommitQuietFlushFollowsRenamedBranchAndLogsSkippedHead(t *testing.T) {
	repo, mux := clitest.SetupTestEnvironment(t)
	requests := make(chan daemonapi.EnqueueRequest, 10)
	mux.HandleFunc("/api/enqueue", func(w http.ResponseWriter, r *http.Request) {
		var req daemonapi.EnqueueRequest
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		requests <- req
		w.WriteHeader(http.StatusCreated)
	})
	mux.HandleFunc("/api/post-commit/schedule", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	clitest.WriteRoborevConfig(t, repo, `post_commit_quiet_period = "5m"`)
	base := repo.CommitFile("base.txt", "base", "base")
	repo.Run("checkout", "-b", "old-name")
	head := repo.CommitFile("one.txt", "one", "one")
	runPostCommit(t, "--repo", repo.Dir)

	// Rename the branch before the quiet period expires.
	repo.Run("branch", "-m", "old-name", "new-name")

	// When the original timer fires for old-name at head, it must follow
	// new-name and flush base..head.
	runPostCommit(t, "--repo", repo.Dir, "--flush", "--flush-branch", "old-name", "--quiet-head", head)
	require.Len(t, requests, 1)
	req := <-requests
	assert.Equal(t, base+".."+head, req.GitRef)
	assert.Equal(t, "new-name", req.Branch)

	// When a stale quiet-head fires after a newer commit, it must log a skip.
	repo.CommitFile("two.txt", "two", "two")
	runPostCommit(t, "--repo", repo.Dir)
	runPostCommit(t, "--repo", repo.Dir, "--flush", "--flush-branch", "new-name", "--quiet-head", head)
	assert.Empty(t, requests)
	logBytes, err := os.ReadFile(postcommit.LogPath())
	require.NoError(t, err)
	assert.Contains(t, string(logBytes), "quiet flush skipped")
}
