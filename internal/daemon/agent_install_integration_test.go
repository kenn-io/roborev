//go:build integration && !windows

package daemon

import (
	"context"
	"fmt"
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

func TestAgentInstalledAfterStartupAcceptsNextCommit(t *testing.T) {
	db, repoDir := testutil.OpenTestDBWithDir(t)
	testutil.InitTestGitRepo(t, repoDir)
	_, err := db.GetOrCreateRepo(repoDir)
	require.NoError(t, err)

	home, tools := t.TempDir(), t.TempDir()
	git, err := exec.LookPath("git")
	require.NoError(t, err)
	require.NoError(t, os.Symlink(git, filepath.Join(tools, "git")))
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
	require.Equal(t, http.StatusServiceUnavailable, refused.Code, refused.Body.String())

	bin := filepath.Join(home, ".local", "bin")
	require.NoError(t, os.MkdirAll(bin, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(bin, "codex"), []byte("#!/bin/sh\nexit 0\n"), 0o755))
	require.True(t, agentsAvailable())

	queued := enqueue()
	require.Equal(t, http.StatusCreated, queued.Code, queued.Body.String())
	var job storage.ReviewJob
	testutil.DecodeJSON(t, queued, &job)
	assert.Equal(t, "codex", job.Agent)
}

func TestAgentInLoginPATH(t *testing.T) {
	for _, conditional := range []bool{false, true} {
		t.Run(fmt.Sprintf("conditional=%t", conditional), func(t *testing.T) {
			git, err := exec.LookPath("git")
			require.NoError(t, err)
			tools, home := t.TempDir(), t.TempDir()
			require.NoError(t, os.Symlink(git, filepath.Join(tools, "git")))
			t.Setenv("HOME", home)
			t.Setenv("SHELL", "/bin/sh")
			t.Setenv("PATH", tools)
			profile := filepath.Join(home, ".profile")
			if conditional {
				require.NoError(t, os.WriteFile(profile, []byte("[ -d \"$HOME/tools/bin\" ] && export PATH=\"$HOME/tools/bin:$PATH\"\n"), 0600))
			}
			db, repoDir := testutil.OpenTestDBWithDir(t)
			testutil.InitTestGitRepo(t, repoDir)
			_, err = db.GetOrCreateRepo(repoDir)
			require.NoError(t, err)
			cfg := config.DefaultConfig()
			cfg.DefaultAgent = "codex"
			server := newServerWithLogs(db, cfg, "", newTestErrorLog(), newTestActivityLog())
			t.Cleanup(func() { _ = server.Close() })
			status := func() bool {
				t.Helper()
				var result storage.DaemonStatus
				for range 2 {
					w := httptest.NewRecorder()
					server.httpServer.Handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/status", nil))
					require.Equal(t, http.StatusOK, w.Code)
					testutil.DecodeJSON(t, w, &result)
					server.agentHealth.wait()
				}
				return result.ReviewAgentsAvailable
			}
			enqueue := func() *httptest.ResponseRecorder {
				w := httptest.NewRecorder()
				server.httpServer.Handler.ServeHTTP(w, testutil.MakeJSONRequest(t, http.MethodPost, "/api/enqueue", EnqueueRequest{RepoPath: repoDir, GitRef: "HEAD"}))
				return w
			}
			require.False(t, status())
			refused := enqueue()
			require.Equal(t, http.StatusServiceUnavailable, refused.Code, refused.Body.String())
			bin := filepath.Join(home, "tools", "bin")
			require.NoError(t, os.MkdirAll(bin, 0755))
			require.NoError(t, os.WriteFile(filepath.Join(bin, "codex"), []byte("#!/bin/sh\necho 'codex 1.0'\n"), 0755))
			if !conditional {
				require.NoError(t, os.WriteFile(profile, []byte("export PATH=\"$HOME/tools/bin:$PATH\"\n"), 0600))
			}
			require.False(t, status())
			refused = enqueue()
			require.Equal(t, http.StatusServiceUnavailable, refused.Code, refused.Body.String())
			request := httptest.NewRequest(http.MethodPost, "/api/ui/agents/recheck", nil)
			request = request.WithContext(context.WithValue(request.Context(), browserPrincipalContextKey{}, BrowserPrincipal{Local: true}))
			response := httptest.NewRecorder()
			server.httpServer.Handler.ServeHTTP(response, request)
			require.Equal(t, http.StatusOK, response.Code, response.Body.String())
			var result RecheckAgentsOutput
			testutil.DecodeJSON(t, response, &result.Body)
			require.True(t, result.Body.ReviewAgentsAvailable)
			require.True(t, result.Body.AutomaticReviewAgentsAvailable)
			require.True(t, status())
			queued := enqueue()
			require.Equal(t, http.StatusCreated, queued.Code, queued.Body.String())
			var job storage.ReviewJob
			testutil.DecodeJSON(t, queued, &job)
			assert.Equal(t, "codex", job.Agent)
		})
	}
}
