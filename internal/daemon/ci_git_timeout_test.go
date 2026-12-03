package daemon

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/testutil"
)

func TestCIGitFetchRunsConfiguredMaintenance(t *testing.T) {
	origin := testutil.InitTestRepo(t)
	repo := testutil.NewTestRepo(t)
	repo.RunGit("remote", "add", "origin", "file://"+filepath.ToSlash(origin.Root))
	repo.RunGit("config", "fetch.unpackLimit", "1")
	repo.RunGit("config", "gc.autoPackLimit", "2")
	repo.RunGit("config", "gc.autoDetach", "false")
	for i := range 6 {
		require.NoError(t, os.WriteFile(filepath.Join(origin.Root, "change"), []byte(strings.Repeat("x", i+1)), 0o644))
		origin.RunGit("add", "change")
		origin.RunGit("commit", "-m", "change")
		require.NoError(t, gitFetchCtx(t.Context(), repo.Root, nil))
	}
	packs, err := filepath.Glob(filepath.Join(repo.GitDir, "objects", "pack", "*.pack"))
	require.NoError(t, err)
	assert.LessOrEqual(t, len(packs), 2)
}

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

func TestCIPollStalledFetchRunsOnce(t *testing.T) {
	previous := ciGitFetchTimeout
	ciGitFetchTimeout = time.Second
	t.Cleanup(func() { ciGitFetchTimeout = previous })
	var connections atomic.Int32
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			connections.Add(1)
		}
	}
	server.Start()
	t.Cleanup(server.Close)
	h := newCIPollerHarness(t, "https://github.com/acme/api.git")
	h.stubProcessPRGit()
	repo := testutil.InitTestGitRepo(t, h.RepoPath)
	repo.RunGit("remote", "add", "origin", server.URL)
	h.Poller.gitFetchFn = gitFetchCtx
	h.Poller.listOpenPRsFn = func(context.Context, string) ([]ghPR, error) {
		return []ghPR{{Number: 1, HeadRefOid: "1111111111111111111111111111111111111111", BaseRefName: "main"}, {Number: 2, HeadRefOid: "2222222222222222222222222222222222222222", BaseRefName: "main"}, {Number: 3, HeadRefOid: "3333333333333333333333333333333333333333", BaseRefName: "main"}}, nil
	}
	require.Error(t, h.Poller.pollRepo(t.Context(), "acme/api", h.Cfg))
	assert.Equal(t, int32(1), connections.Load())
}

func TestCIGitFetchStalledSkipsMetadataLock(t *testing.T) {
	repo := testutil.NewTestRepo(t)
	unlock := lockGitMetadata(repo.Root)
	timer := time.AfterFunc(500*time.Millisecond, unlock)
	defer timer.Stop()
	stalled := error(context.DeadlineExceeded)
	ctx := context.WithValue(t.Context(), ciFetchStalledKey{}, &stalled)
	err := gitFetchCtx(ctx, repo.Root, nil)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.True(t, timer.Stop())
	unlock()
}

func TestCIGitFetchTimeoutIncludesMetadataLock(t *testing.T) {
	previous := ciGitFetchTimeout
	ciGitFetchTimeout = 50 * time.Millisecond
	t.Cleanup(func() { ciGitFetchTimeout = previous })
	repo := testutil.NewTestRepo(t)
	unlock := lockGitMetadata(repo.Root)
	defer unlock()
	err := gitFetchCtx(t.Context(), repo.Root, nil)
	require.ErrorIs(t, err, context.DeadlineExceeded)
}

func TestCIPollStalledFetchSkipsDefaultBranchRemote(t *testing.T) {
	previous := ciGitFetchTimeout
	ciGitFetchTimeout = 100 * time.Millisecond
	t.Cleanup(func() { ciGitFetchTimeout = previous })
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		select {
		case <-r.Context().Done():
		case <-time.After(time.Second):
		}
	}))
	t.Cleanup(server.Close)
	h := newCIPollerHarness(t, "https://github.com/acme/api.git")
	h.stubProcessPRGit()
	repo := testutil.InitTestGitRepo(t, h.RepoPath)
	repo.RunGit("remote", "add", "origin", server.URL)
	h.Poller.gitFetchFn = gitFetchCtx
	h.Cfg.CI.ReviewDefaultBranch = true
	h.Poller.listOpenPRsFn = func(context.Context, string) ([]ghPR, error) {
		return []ghPR{{Number: 1, HeadRefOid: "1111111111111111111111111111111111111111", BaseRefName: "main"}}, nil
	}
	require.Error(t, h.Poller.pollRepo(t.Context(), "acme/api", h.Cfg))
	assert.Equal(t, int32(1), requests.Load())
}
