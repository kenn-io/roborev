//go:build integration && !windows

package daemon

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/procutil"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

func TestAgentInstalledAfterStartupReviewsNextCommit(t *testing.T) {
	db, repoDir := testutil.OpenTestDBWithDir(t)
	testutil.InitTestGitRepo(t, repoDir)
	_, err := db.GetOrCreateRepo(repoDir)
	require.NoError(t, err)

	// Another agent is already installed, but not the configured one.
	home, tools := t.TempDir(), t.TempDir()
	git, err := exec.LookPath("git")
	require.NoError(t, err)
	require.NoError(t, os.Symlink(git, filepath.Join(tools, "git")))
	require.NoError(t, os.WriteFile(filepath.Join(tools, "claude"), []byte("#!/bin/sh\nexit 1\n"), 0o755))
	t.Setenv("HOME", home)
	// The daemon's startup PATH, limited to folders in the temp home so that
	// agents installed on this machine stay out of reach.
	dirs := slices.DeleteFunc(procutil.UserToolDirs(home, func(string) string { return "" }), func(dir string) bool {
		return !strings.HasPrefix(dir, home)
	})
	path, _ := procutil.AppendPathDirs(tools, dirs)
	t.Setenv("PATH", path)

	cfg := config.DefaultConfig()
	cfg.DefaultAgent = "codex"
	server := newServerWithLogs(db, cfg, "", newTestErrorLog(), newTestActivityLog())
	t.Cleanup(func() { _ = server.Close() })

	agentsAvailable := func() bool {
		t.Helper()
		// A status request starts a check; the next one reports its result.
		var status storage.DaemonStatus
		for range 2 {
			w := httptest.NewRecorder()
			server.httpServer.Handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/status", nil))
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			testutil.DecodeJSON(t, w, &status)
			server.agentHealth.wait()
		}
		return status.ReviewAgentsAvailable
	}
	enqueue := func() *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		server.httpServer.Handler.ServeHTTP(w, testutil.MakeJSONRequest(t, http.MethodPost, "/api/enqueue", EnqueueRequest{RepoPath: repoDir, GitRef: "HEAD"}))
		return w
	}
	require.False(t, agentsAvailable())
	refused := enqueue()
	require.NotEqual(t, http.StatusCreated, refused.Code, refused.Body.String())

	bin := filepath.Join(home, ".local", "bin")
	require.NoError(t, os.MkdirAll(bin, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(bin, "codex"), []byte(`#!/bin/sh
case "$*" in
  *--help*) echo "--sandbox" ;;
  *)
    while read -r _; do :; done
    printf '%s\n' '{"type":"item.completed","item":{"type":"agent_message","text":"{\"schema_version\":4,\"summary\":\"No issues found.\",\"verdict\":\"pass\",\"findings\":[]}"}}'
    ;;
esac
`), 0o755))
	require.True(t, agentsAvailable())

	subID, events := server.broadcaster.Subscribe("")
	defer server.broadcaster.Unsubscribe(subID)
	queued := enqueue()
	require.Equal(t, http.StatusCreated, queued.Code, queued.Body.String())
	var job storage.ReviewJob
	testutil.DecodeJSON(t, queued, &job)
	server.workerPool.Start()

	event := waitForTerminalEvent(t, events, job.ID)
	require.Equal(t, "review.completed", event.Type, "job failed: %s", event.Error)
	review, err := db.GetReviewByJobID(job.ID)
	require.NoError(t, err)
	assert.Equal(t, "codex", review.Agent)
	assert.Contains(t, review.Output, "No issues found.")
}
