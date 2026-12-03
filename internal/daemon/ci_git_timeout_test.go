package daemon

import (
	"context"
	"io"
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

func silentGitRemote(t *testing.T) (string, <-chan struct{}, <-chan struct{}) {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	accepted, closed := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(closed)
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
		close(accepted)
		_, _ = io.Copy(io.Discard, conn)
	}()
	t.Cleanup(func() { _ = listener.Close(); <-closed })
	return "http://" + listener.Addr().String() + "/repo.git", accepted, closed
}

func requireGitClosed(t *testing.T, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(3 * time.Second):
		require.FailNow(t, "Git connection did not close")
	}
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
	h.Cfg.CI.Agents = []string{"test"}
	repo := testutil.InitTestGitRepo(t, h.RepoPath)
	repo.RunGit("remote", "add", "origin", server.URL)
	h.Poller.gitFetchFn = gitFetchCtx
	h.Poller.gitFetchPRHeadFn = gitFetchPRHead
	h.Poller.listOpenPRsFn = func(context.Context, string) ([]ghPR, error) {
		return []ghPR{{Number: 1, HeadRefOid: "1111111111111111111111111111111111111111", BaseRefName: "main"}, {Number: 2, HeadRefOid: "2222222222222222222222222222222222222222", BaseRefName: "main"}, {Number: 3, HeadRefOid: "3333333333333333333333333333333333333333", BaseRefName: "main"}}, nil
	}
	require.Error(t, h.Poller.pollRepo(t.Context(), "acme/api", h.Cfg))
	assert.Equal(t, int32(1), connections.Load())
}
