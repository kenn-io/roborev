package daemon

import (
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemonapi"
)

func TestAuthEndpointClientAndProbe(t *testing.T) {
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	s := newAuthTestServer(t, "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef")
	httpServer := httptest.NewServer(s.httpServer.Handler)
	defer httpServer.Close()
	ep := testEndpoint(t, httpServer.URL)
	writeAuthKeyConfig(t, "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef")
	require.NoError(t, daemonapi.WriteRuntime(ep, nil, "test-version", nil))
	client := ep.HTTPClient(time.Second)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ep.BaseURL()+"/api/ping", nil)
	require.NoError(t, err)
	resp, err := client.Do(req)
	require.NoError(t, err)
	resp.Body.Close()
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Empty(t, req.Header.Get("Authorization"), "caller request must not be mutated")
	ping, err := daemonapi.ProbeDaemon(ep, time.Second)
	require.NoError(t, err)
	assert.True(t, ping.OK)
	writeAuthKeyConfig(t, "fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210")
	resp, err = client.Do(req)
	require.NoError(t, err)
	resp.Body.Close()
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	_, err = daemonapi.ProbeDaemon(ep, time.Second)
	require.Error(t, err)
	require.ErrorIs(t, err, daemonapi.ErrDaemonAccessDenied)
	require.ErrorContains(t, err, "auth_key_file")
	_, err = daemonapi.GetAnyRunningDaemonContext(t.Context())
	assert.ErrorIs(t, err, daemonapi.ErrDaemonAccessDenied)
}

func TestAuthClientIgnoresUnrelatedConfigErrors(t *testing.T) {
	for _, setting := range []string{
		"[web]\nenabled = true\nlisten = \"not-an-address\"",
		"[web]\nenabled = true\nlisten = \"0.0.0.0:7373\"",
		"max_workers = \"not-a-number\"",
	} {
		t.Run(setting, func(t *testing.T) {
			t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
			require.NoError(t, os.WriteFile(config.GlobalConfigPath(), []byte("auth_key = \"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef\"\n"+setting), 0o600))
			_, err := config.LoadGlobalFrom(config.GlobalConfigPath())
			require.Error(t, err, "fixture must fail full config validation")
			s := newAuthTestServer(t, "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef")
			server := httptest.NewServer(s.httpServer.Handler)
			defer server.Close()
			getRequest, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+"/api/status", nil)
			require.NoError(t, err)
			resp, err := testEndpoint(t, server.URL).HTTPClient(time.Second).Do(getRequest)
			require.NoError(t, err)
			resp.Body.Close()
			assert.Equal(t, http.StatusOK, resp.StatusCode)
		})
	}
}

func TestAuthReadinessUsesCapturedCustomConfigKey(t *testing.T) {
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	writeAuthKeyConfig(t, "fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210")
	s := newAuthTestServer(t, "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef")
	server := httptest.NewServer(s.httpServer.Handler)
	defer server.Close()
	ep := testEndpoint(t, server.URL)
	ready, exited, err := waitForServerReady(t.Context(), ep, time.Second, make(chan error), config.ClientAuth{Key: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"})
	require.NoError(t, err)
	assert.True(t, ready)
	assert.False(t, exited)
}

func TestAuthDeniedRuntimeIsPreserved(t *testing.T) {
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	s := newAuthTestServer(t, "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef")
	server := httptest.NewServer(s.httpServer.Handler)
	defer server.Close()
	ep := testEndpoint(t, server.URL)
	require.NoError(t, daemonapi.WriteRuntime(ep, nil, "test-version", nil))
	// Ping answers callers without a key, so discovery finds the daemon and
	// the first request that needs the key reports the denial.
	info, err := daemonapi.GetAnyRunningDaemonContext(t.Context())
	require.NoError(t, err)
	getRequest, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+"/api/status", nil)
	require.NoError(t, err)
	resp, err := info.Endpoint().HTTPClient(time.Second).Do(getRequest)
	require.NoError(t, err)
	resp.Body.Close()
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	daemonapi.CleanupZombieDaemons(ep)
	_, err = os.Stat(daemonapi.RuntimePathForPID(os.Getpid()))
	assert.NoError(t, err)
}
