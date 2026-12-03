package daemon

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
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
	previous := ciGitFetchTimeout
	ciGitFetchTimeout = time.Second
	t.Cleanup(func() { ciGitFetchTimeout = previous })
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("WWW-Authenticate", `Basic realm="test"`)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(server.Close)
	repo := testutil.NewTestRepo(t)
	repo.RunGit("remote", "add", "origin", server.URL)
	pidfile := filepath.Join(t.TempDir(), "pid")
	helper := filepath.Join(t.TempDir(), "helper")
	require.NoError(t, os.WriteFile(helper, []byte("#!/bin/sh\necho $$ > "+pidfile+"\nexec sleep 30\n"), 0o755))
	repo.RunGit("config", "credential.helper", helper)
	err := gitFetchCtx(t.Context(), repo.Root, nil)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	pid, err := os.ReadFile(pidfile)
	require.NoError(t, err)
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

func TestCIPollStalledFetchSkipsDefaultBranchRemote(t *testing.T) {
	previous := ciGitFetchTimeout
	ciGitFetchTimeout = 2 * time.Second
	t.Cleanup(func() { ciGitFetchTimeout = previous })
	var firstRequests, secondRequests atomic.Int32
	firstCanceled := make(chan struct{}, 1)
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		first := strings.HasPrefix(r.URL.Path, "/first/")
		if first {
			firstRequests.Add(1)
		} else if strings.HasPrefix(r.URL.Path, "/second/") {
			secondRequests.Add(1)
		}
		select {
		case <-r.Context().Done():
			if first {
				select {
				case firstCanceled <- struct{}{}:
				default:
				}
			}
		case <-release:
		case <-time.After(30 * time.Second):
		}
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
	_, err := h.DB.GetOrCreateRepo(otherPath, "https://github.com/acme/web.git")
	require.NoError(t, err)
	h.Poller.gitFetchFn = gitFetchCtx
	h.Cfg.CI.ReviewDefaultBranch = true
	h.Poller.listOpenPRsFn = func(context.Context, string) ([]ghPR, error) {
		return []ghPR{{Number: 1, HeadRefOid: "1111111111111111111111111111111111111111", BaseRefName: "main"}}, nil
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.Poller.poll(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		close(release)
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("poll did not stop during cleanup")
		}
	})
	// Git and the HTTP server are external to synctest's virtual clock.
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("poll did not finish after the stalled fetches")
	}
	select {
	case <-firstCanceled:
	case <-time.After(5 * time.Second):
		t.Fatal("first remote did not observe cancellation")
	}
	assert.Equal(t, int32(1), firstRequests.Load())
	assert.Equal(t, int32(1), secondRequests.Load())
}
