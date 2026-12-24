package hooks

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/cmd/roborev/clitest"
	"go.kenn.io/roborev/cmd/roborev/lifecycle"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemonapi"
)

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
	hookHTTPClient = func(endpoint daemonapi.DaemonEndpoint, timeout time.Duration) *http.Client {
		oldAddr, oldParsed := lifecycle.ServerAddr, lifecycle.ParsedServerEndpoint
		lifecycle.ServerAddr, lifecycle.ParsedServerEndpoint = strings.TrimPrefix(other.URL, "http://"), nil
		defer func() { lifecycle.ServerAddr, lifecycle.ParsedServerEndpoint = oldAddr, oldParsed }()
		return original(endpoint, timeout)
	}
	t.Cleanup(func() { hookHTTPClient = original })
	runPostCommit(t, "--repo", repo.Dir)
	assert.True(t, received.Load())
}
