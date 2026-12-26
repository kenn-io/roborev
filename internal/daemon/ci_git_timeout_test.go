package daemon

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/testutil"
)

func TestCIGitFetchStopsCredentialHelper(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("helper uses a shell script")
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("WWW-Authenticate", `Basic realm="test"`)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(server.Close)
	repo := testutil.NewTestRepo(t)
	repo.RunGit("remote", "add", "origin", server.URL)
	pidfile := filepath.Join(t.TempDir(), "pid")
	helper := filepath.Join(t.TempDir(), "helper")
	require.NoError(t, os.WriteFile(helper, []byte("#!/bin/sh\necho $$ > "+fmt.Sprintf("%q", pidfile)+"\nexec sleep 30\n"), 0o755))
	repo.RunGit("config", "credential.helper", helper)
	ctx, cancel := context.WithCancel(t.Context())
	errCh := make(chan error, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		errCh <- gitFetchCtx(ctx, repo.Root, nil)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})

	// The helper writes its PID before blocking. Wait for that signal so
	// cancellation tests process cleanup regardless of Git startup latency.
	// File writes by the shell process require wall-clock observation.
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	var pid []byte
waitForHelper:
	for {
		select {
		case err := <-errCh:
			require.NoError(t, err, "git fetch exited before the credential helper started")
			require.NotEmpty(t, pid, "git fetch succeeded without starting the credential helper")
		case <-ticker.C:
			var err error
			pid, err = os.ReadFile(pidfile)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			require.NoError(t, err)
			if strings.TrimSpace(string(pid)) != "" {
				break waitForHelper
			}
		}
	}
	cancel()
	err := <-errCh
	require.Error(t, err)
	require.NotErrorIs(t, err, context.DeadlineExceeded)
	// The helper is an external process, so its exit is observed in wall time.
	assert.Eventually(t, func() bool {
		return exec.CommandContext(t.Context(), "kill", "-0", strings.TrimSpace(string(pid))).Run() != nil
	}, 3*time.Second, 50*time.Millisecond)
}

func TestCIGitFetchStalledSkipsMetadataLock(t *testing.T) {
	repo := testutil.NewTestRepo(t)
	synctest.Test(t, func(t *testing.T) {
		unlock := lockGitMetadata(repo.Root)
		defer unlock()
		stalled := fmt.Errorf("git fetch exceeded %s: %w", ciGitFetchTimeout, context.DeadlineExceeded)
		want := stalled
		ctx := context.WithValue(t.Context(), ciFetchStalledKey{}, &stalled)
		err := gitFetchCtx(ctx, repo.Root, nil)
		require.ErrorIs(t, err, want)
	})
}

func TestCIGitFetchTimeoutIncludesMetadataLock(t *testing.T) {
	previous := ciGitFetchTimeout
	repo := testutil.NewTestRepo(t)
	synctest.Test(t, func(t *testing.T) {
		ciGitFetchTimeout = 50 * time.Millisecond
		defer func() { ciGitFetchTimeout = previous }()
		unlock := lockGitMetadata(repo.Root)
		defer unlock()
		err := gitFetchCtx(t.Context(), repo.Root, nil)
		require.ErrorIs(t, err, context.DeadlineExceeded)
	})
}

func TestCIGitFetchCancelsStalledRemote(t *testing.T) {
	started := make(chan struct{})
	canceled := make(chan struct{})
	release := make(chan struct{})
	var startOnce, cancelOnce sync.Once
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		startOnce.Do(func() { close(started) })
		select {
		case <-r.Context().Done():
			cancelOnce.Do(func() { close(canceled) })
		case <-release:
		}
	}))
	t.Cleanup(server.Close)

	repo := testutil.NewTestRepo(t)
	repo.RunGit("remote", "add", "origin", server.URL)

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	errCh := make(chan error, 1)
	go func() {
		defer close(done)
		errCh <- gitFetchCtx(ctx, repo.Root, nil)
	}()
	t.Cleanup(func() {
		cancel()
		close(release)
		<-done
	})

	// Wait until git-remote-http has reached the remote before canceling so
	// subprocess startup latency cannot race a fixed timeout.
	var reachedRemote bool
	var earlyErr error
	select {
	case <-started:
		reachedRemote = true
	case earlyErr = <-errCh:
	}
	require.True(t, reachedRemote, "git fetch exited before contacting remote: %v", earlyErr)
	cancel()

	err := <-errCh
	require.Error(t, err)
	require.NotErrorIs(t, err, context.DeadlineExceeded)
	<-canceled
}

func TestCIPollStalledFetchSkipsDefaultBranchRemote(t *testing.T) {
	var remoteRequests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		remoteRequests.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(server.Close)

	h, _ := newCIHealthHarness(t)
	h.stubProcessPRGit()
	h.Cfg.CI.Repos = []string{"acme/api", "acme/web"}
	repo := testutil.InitTestGitRepo(t, h.RepoPath)
	repo.RunGit("remote", "add", "origin", server.URL+"/first")
	otherPath := t.TempDir()
	other := testutil.InitTestGitRepo(t, otherPath)
	other.RunGit("remote", "add", "origin", server.URL+"/second")
	otherRepo, err := h.DB.GetOrCreateRepo(otherPath, "https://github.com/acme/web.git")
	require.NoError(t, err)

	var firstFetches, secondFetches atomic.Int32
	var firstTimedOut, secondTimedOut atomic.Bool
	h.Poller.gitFetchFn = func(ctx context.Context, repoPath string, _ []string) error {
		return ciFetchWithLock(ctx, repoPath, func(fetchCtx context.Context) error {
			switch repoPath {
			case h.RepoPath:
				firstFetches.Add(1)
				<-fetchCtx.Done()
				firstTimedOut.Store(errors.Is(fetchCtx.Err(), context.DeadlineExceeded))
				return fetchCtx.Err()
			case otherRepo.RootPath:
				secondFetches.Add(1)
				<-fetchCtx.Done()
				secondTimedOut.Store(errors.Is(fetchCtx.Err(), context.DeadlineExceeded))
				return fetchCtx.Err()
			default:
				return fmt.Errorf("unexpected repo path %q", repoPath)
			}
		})
	}
	h.Cfg.CI.ReviewDefaultBranch = true
	h.Poller.listOpenPRsFn = func(context.Context, string) ([]ghPR, error) {
		return []ghPR{{Number: 1, HeadRefOid: "1111111111111111111111111111111111111111", BaseRefName: "main"}}, nil
	}

	synctest.Test(t, func(t *testing.T) {
		h.Poller.poll(t.Context())
	})

	assert := assert.New(t)
	assert.Equal(int32(1), firstFetches.Load())
	assert.Equal(int32(1), secondFetches.Load())
	assert.True(firstTimedOut.Load(), "first stalled fetch did not observe deadline cancellation")
	assert.True(secondTimedOut.Load(), "second stalled fetch did not observe deadline cancellation")
	assert.Zero(remoteRequests.Load(), "stalled fetch must skip remoteDefaultBranch remote calls")
}
