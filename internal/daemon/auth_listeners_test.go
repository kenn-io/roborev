//go:build !windows

package daemon

import (
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/testenv"
	"go.kenn.io/roborev/internal/testutil"
)

func TestAuthStartupAndBothListeners(t *testing.T) {
	testenv.SetDataDir(t)
	testutil.ShortRuntimeDir(t)
	// Readiness must use the custom startup key, not the ordinary client config.
	require.NoError(t, os.WriteFile(config.GlobalConfigPath(), []byte(`auth_key = broken-secret`), 0o600))
	db, _ := testutil.OpenTestDBWithDir(t)
	cfg := config.DefaultConfig()
	cfg.AuthKey = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	cfg.ServerAddr = "127.0.0.1:0"
	cfg.Web.Enabled = false
	server := NewServer(db, cfg, "")
	errCh, info := startServerAndWaitForRuntime(t, server)
	t.Cleanup(func() { stopTestServer(t, server, errCh) })
	endpoints := info.Endpoints()
	require.Len(t, endpoints, 2)
	tcp, unix := endpoints[0], endpoints[1]
	require.Equal(t, "tcp", tcp.Network)
	require.Equal(t, "unix", unix.Network)

	// Discovery prefers the socket, so the key stays off TCP while it works.
	writeAuthKeyConfig(t, "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef")
	discovered, err := daemonapi.GetAnyRunningDaemon()
	require.NoError(t, err)
	assert.Equal(t, unix, discovered.Endpoint())

	// Both published listeners accept the key and enforce it.
	for _, ep := range []daemonapi.DaemonEndpoint{unix, tcp} {
		writeAuthKeyConfig(t, "fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210")
		getRequest, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ep.BaseURL()+"/api/ping", nil)
		require.NoError(t, err)
		resp, err := ep.HTTPClient(time.Second).Do(getRequest)
		require.NoError(t, err)
		resp.Body.Close()
		assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
		writeAuthKeyConfig(t, "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef")
		ping, err := daemonapi.ProbeDaemon(ep, time.Second)
		require.NoError(t, err)
		assert.True(t, ping.OK)
	}

	// With the socket gone, discovery falls back to the published TCP endpoint.
	require.NoError(t, os.Remove(unix.Address))
	discovered, err = daemonapi.GetAnyRunningDaemon()
	require.NoError(t, err)
	assert.Equal(t, tcp, discovered.Endpoint())
}
