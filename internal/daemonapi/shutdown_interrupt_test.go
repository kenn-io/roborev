package daemonapi

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRequestInterruptShutdownRejectsOlderDaemon(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/shutdown/interrupt", r.URL.Path)
		http.NotFound(w, r)
	}))
	defer server.Close()
	ep, err := ParseEndpoint(server.Listener.Addr().String())
	require.NoError(t, err)
	err = RequestDaemonShutdown(t.Context(), ep, func() bool { return false }, true)
	require.ErrorIs(t, err, ErrInterruptUnsupported)
}

func TestRequestDaemonShutdownReportsDaemonError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"detail":"list running jobs: synthetic"}`, http.StatusConflict)
	}))
	defer server.Close()
	ep, err := ParseEndpoint(server.Listener.Addr().String())
	require.NoError(t, err)
	err = RequestDaemonShutdown(t.Context(), ep, func() bool { return false }, true)
	require.ErrorContains(t, err, "list running jobs: synthetic")
}
