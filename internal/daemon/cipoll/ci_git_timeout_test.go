package cipoll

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
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/daemon/checkouts"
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
	// Check the helper before collecting the fetch result: a surviving helper keeps
	// Git's output pipe open, so the fetch would return only after the helper ends.
	// The helper is an external process, so its exit is observed in wall time.
	assert.Eventually(t, func() bool {
		return exec.CommandContext(t.Context(), "kill", "-0", strings.TrimSpace(string(pid))).Run() != nil
	}, 3*time.Second, 50*time.Millisecond)
	err := <-errCh
	require.Error(t, err)
	require.NotErrorIs(t, err, context.DeadlineExceeded)
}

func TestCIGitFetchStalledSkipsMetadataLock(t *testing.T) {
	repo := testutil.NewTestRepo(t)
	synctest.Test(t, func(t *testing.T) {
		unlock := checkouts.LockGitMetadata(repo.Root)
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
		unlock := checkouts.LockGitMetadata(repo.Root)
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
