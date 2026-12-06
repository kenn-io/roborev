package daemon

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
)

func TestAuthShutdownDoesNotRemoveDeniedRuntimeWithoutPID(t *testing.T) {
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusUnauthorized) }))
	defer server.Close()
	ep, err := ParseEndpoint(server.Listener.Addr().String())
	require.NoError(t, err)
	path := filepath.Join(config.DataDir(), "legacy-runtime.json")
	require.NoError(t, os.WriteFile(path, []byte(`{"pid":0}`), 0o600))
	info := &RuntimeInfo{Network: ep.Network, Address: ep.Address, SourcePath: path}
	require.ErrorIs(t, KillDaemon(info), ErrDaemonAccessDenied)
	assert.FileExists(t, path)
}

func TestAuthShutdownReportsDeniedRequest(t *testing.T) {
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	server := httptest.NewServer(newAuthTestServer(t, "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef").httpServer.Handler)
	defer server.Close()
	ep := authEndpoint(t, server.URL)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	err := requestDaemonShutdown(ctx, ep, func() bool { return false }, false)
	require.ErrorIs(t, err, ErrDaemonAccessDenied)
}

func TestKillDaemonWithAuthSendsStartupCredential(t *testing.T) {
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	const key = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	requests := make(chan string, 4)
	selected := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- r.URL.Path + " " + r.Header.Get("Authorization")
		if r.Header.Get("Authorization") != "Bearer "+key {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.URL.Path == "/api/ping" {
			_, _ = fmt.Fprintf(w, `{"ok":true,"service":"roborev","pid":%d}`, os.Getpid())
			return
		}
		w.WriteHeader(http.StatusForbidden)
	}))
	defer selected.Close()
	mockIdentifyProcess(t, func(int) processIdentity { return processUnknown })
	info := &RuntimeInfo{PID: os.Getpid(), Network: "tcp", Address: selected.Listener.Addr().String()}
	require.ErrorIs(t, KillDaemon(info), ErrDaemonAccessDenied)
	assert.Equal(t, "/api/ping ", <-requests)
	assert.Equal(t, "/api/shutdown ", <-requests)
	err := KillDaemonWithAuth(info, config.ClientAuth{Key: key})
	require.ErrorContains(t, err, "403")
	assert.Equal(t, "/api/ping Bearer "+key, <-requests)
	assert.Equal(t, "/api/shutdown Bearer "+key, <-requests)
}
