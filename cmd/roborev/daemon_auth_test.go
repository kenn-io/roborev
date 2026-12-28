package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/cmd/roborev/clitest"
	"go.kenn.io/roborev/cmd/roborev/lifecycle"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon"
)

func TestAuthDaemonRunRejectsBrokenConfig(t *testing.T) {
	for _, tc := range []struct{ name, contents string }{
		{"syntax", `auth_key = secret-never-print`},
		{"invalid key", `auth_key = "bad key"`},
		{"short key", `auth_key = "a"`},
		{"missing", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("ROBOREV_DATA_DIR", dir)
			path := filepath.Join(dir, "daemon.toml")
			if tc.name != "missing" {
				require.NoError(t, os.WriteFile(path, []byte(tc.contents), 0o600))
			}
			cmd := daemonRunCmd()
			cmd.SetArgs([]string{"--config", path, "--db", dir}) // Directory prevents starting if config is ignored.
			err := cmd.Execute()
			require.Error(t, err)
			assert.Contains(t, err.Error(), "config")
			assert.NotContains(t, err.Error(), "secret-never-print")
		})
	}
}

func TestAuthHookKeepsCapturedEndpoint(t *testing.T) {
	repo, mux := clitest.SetupTestEnvironment(t)
	repo.CommitFile("file.txt", "content", "initial")
	require.NoError(t, os.WriteFile(config.GlobalConfigPath(), []byte(`auth_key = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"`), 0o600))
	var received atomic.Bool
	mux.HandleFunc("/api/enqueue", func(w http.ResponseWriter, r *http.Request) {
		received.Store(true)
		assert.Equal(t, "Bearer 0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef", r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":23}`))
	})
	other := httptest.NewServer(http.NotFoundHandler())
	defer other.Close()
	original := hookHTTPClient
	hookHTTPClient = func(endpoint daemon.DaemonEndpoint, timeout time.Duration) *http.Client {
		oldAddr, oldParsed := lifecycle.ServerAddr, lifecycle.ParsedServerEndpoint
		lifecycle.ServerAddr, lifecycle.ParsedServerEndpoint = strings.TrimPrefix(other.URL, "http://"), nil
		defer func() { lifecycle.ServerAddr, lifecycle.ParsedServerEndpoint = oldAddr, oldParsed }()
		return original(endpoint, timeout)
	}
	t.Cleanup(func() { hookHTTPClient = original })
	runPostCommit(t, "--repo", repo.Dir)
	assert.True(t, received.Load())
}

func TestAuthStatusReportsConfigFailure(t *testing.T) {
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	require.NoError(t, os.WriteFile(config.GlobalConfigPath(), []byte(`auth_key = broken-secret`), 0o600))
	cmd := statusCmd()
	cmd.SilenceUsage = true
	cmd.SilenceErrors = true
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	require.ErrorIs(t, cmd.Execute(), daemon.ErrClientConfig)
}
