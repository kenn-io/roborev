package daemon

import (
	"context"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/roborev/internal/config"
)

func TestUpgradeServerHandsOffListener(t *testing.T) {
	for _, network := range []string{"tcp", "unix"} {
		t.Run(network, func(t *testing.T) {
			if network == "unix" && runtime.GOOS == "windows" {
				t.Skip("Unix sockets are unavailable")
			}
			addr := "127.0.0.1:0"
			if network == "unix" {
				dir, err := os.MkdirTemp("", "rr-")
				require.NoError(t, err)
				t.Cleanup(func() { _ = os.Remove(dir) })
				addr = filepath.Join(dir, "s")
			}
			listener, err := (&net.ListenConfig{}).Listen(t.Context(), network, addr)
			require.NoError(t, err)
			defer listener.Close()
			ep := DaemonEndpoint{Network: network, Address: listener.Addr().String()}
			upgrade, err := StartUpgradeServer(listener, ep, &config.Config{}, openUpgradeFixture(t))
			require.NoError(t, err)
			transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, network, listener.Addr().String())
			}}
			defer transport.CloseIdleConnections()
			client := &http.Client{Transport: transport}
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://example/api/ping", nil)
			require.NoError(t, err)
			resp, err := client.Do(req)
			require.NoError(t, err)
			assert.Equal(t, http.StatusOK, resp.StatusCode)
			require.NoError(t, resp.Body.Close())
			require.NoError(t, upgrade.Drain(t.Context()))
			normal := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })}
			done := make(chan error, 1)
			go func() { done <- normal.Serve(listener) }()
			req, err = http.NewRequestWithContext(t.Context(), http.MethodGet, "http://example/", nil)
			require.NoError(t, err)
			resp, err = client.Do(req)
			require.NoError(t, err)
			assert.Equal(t, http.StatusNoContent, resp.StatusCode)
			require.NoError(t, resp.Body.Close())
			require.NoError(t, normal.Shutdown(t.Context()))
			assert.ErrorIs(t, <-done, http.ErrServerClosed)
		})
	}
}
