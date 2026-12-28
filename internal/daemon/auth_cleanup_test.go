package daemon

import (
	"context"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/daemonapi"
)

func TestAuthShutdownReportsDeniedRequest(t *testing.T) {
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	server := httptest.NewServer(newAuthTestServer(t, "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef").httpServer.Handler)
	defer server.Close()
	ep := testEndpoint(t, server.URL)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	err := daemonapi.RequestDaemonShutdown(ctx, ep, func() bool { return false }, false)
	require.ErrorIs(t, err, daemonapi.ErrDaemonAccessDenied)
}
