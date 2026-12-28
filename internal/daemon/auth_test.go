package daemon

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon/events"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

func newAuthTestServer(t *testing.T, key string) *Server {
	t.Helper()
	db, _ := testutil.OpenTestDBWithDir(t)
	cfg := config.DefaultConfig()
	cfg.AuthKey = key
	s := newServerWithLogs(db, cfg, "", events.NewMemoryErrorLog(), events.NewMemoryActivityLog())
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	return s
}

func TestAuthProtectsAllRoutes(t *testing.T) {
	s := newAuthTestServer(t, "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef")
	mux := http.NewServeMux()
	api := s.registerHumaAPI(mux)
	paths := []string{"/api/shutdown", "/api/events", "/debug/pprof/", "/debug/pprof/cmdline", "/openapi.json", "/openapi.yaml", "/unknown"}
	for path := range api.OpenAPI().Paths {
		paths = append(paths, path)
	}
	for _, path := range paths {
		for _, method := range []string{http.MethodGet, http.MethodPost} {
			// Listed here, not read from livenessRoutes, so a route added to
			// that map by mistake still fails this test.
			if method == http.MethodGet && (path == "/api/ping" || path == "/api/health") {
				continue // TestAuthLivenessRoutesWithoutCredentials covers these.
			}
			t.Run(method+path, func(t *testing.T) {
				// A canceled context keeps streaming routes from holding the subtest open.
				ctx, cancel := context.WithCancel(t.Context())
				cancel()
				r := httptest.NewRequestWithContext(t.Context(), method, path, strings.NewReader(`{"anything":true}`)).WithContext(ctx)
				w := httptest.NewRecorder()
				s.httpServer.Handler.ServeHTTP(w, r)
				a := assert.New(t)
				a.Equal(http.StatusUnauthorized, w.Code)
				a.Equal("Bearer", w.Header().Get("WWW-Authenticate"))
				a.Equal("application/json", w.Header().Get("Content-Type"))
				a.NotContains(w.Body.String(), "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef")
			})
		}
	}
	shutdown := false
	select {
	case <-s.shutdownCh:
		shutdown = true
	default:
	}
	assert.False(t, shutdown, "unauthorized request initiated shutdown")
}

func TestAuthResolvedStartupKey(t *testing.T) {
	key := strings.Repeat("a", 64)
	t.Setenv("ROBOREV_AUTH_KEY", key)
	cfg := config.DefaultConfig()
	require.NoError(t, cfg.ResolveAuthKey())
	t.Setenv("ROBOREV_AUTH_KEY", strings.Repeat("b", 64))

	db, _ := testutil.OpenTestDBWithDir(t)
	s := newServerWithLogs(db, cfg, "", events.NewMemoryErrorLog(), events.NewMemoryActivityLog())
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	for _, tc := range []struct {
		header string
		want   int
	}{
		{"", http.StatusUnauthorized},
		{"Bearer " + key, http.StatusOK},
	} {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/status", nil)
		req.Header.Set("Authorization", tc.header)
		w := httptest.NewRecorder()
		s.httpServer.Handler.ServeHTTP(w, req)
		assert.Equal(t, tc.want, w.Code)
	}
}

func TestAuthBearerCredentials(t *testing.T) {
	s := newAuthTestServer(t, "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef")
	for _, tc := range []struct {
		name    string
		headers []string
		query   string
		want    int
	}{
		{"valid", []string{"Bearer 0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"}, "", 200},
		{"scheme case", []string{"bEaReR 0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"}, "", 200},
		{"missing", nil, "", 401},
		{"wrong key", []string{"Bearer fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"}, "", 401},
		{"key case", []string{"Bearer 0123456789ABCDEF0123456789ABCDEF0123456789ABCDEF0123456789ABCDEF"}, "", 401},
		{"basic", []string{"Basic 0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"}, "", 401},
		{"no scheme", []string{"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"}, "", 401},
		{"empty", []string{"Bearer "}, "", 401},
		{"extra", []string{"Bearer 0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef extra"}, "", 401},
		{"duplicate", []string{"Bearer 0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef", "Bearer 0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"}, "", 401},
		{"query", nil, "?auth_key=0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef", 401},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/status"+tc.query, nil)
			for _, h := range tc.headers {
				r.Header.Add("Authorization", h)
			}
			w := httptest.NewRecorder()
			s.httpServer.Handler.ServeHTTP(w, r)
			assert.Equal(t, tc.want, w.Code)
		})
	}
}

func TestAuthDisabledAndPinnedAcrossReload(t *testing.T) {
	s := newAuthTestServer(t, "")
	w := httptest.NewRecorder()
	s.httpServer.Handler.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/ping", nil))
	assert.Equal(t, http.StatusOK, w.Code)
	s = newAuthTestServer(t, "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef")
	s.configWatcher.CfgMu.Lock()
	s.configWatcher.Cfg = config.DefaultConfig()
	s.configWatcher.CfgMu.Unlock()
	w = httptest.NewRecorder()
	s.httpServer.Handler.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/status", nil))
	assert.Equal(t, http.StatusUnauthorized, w.Code)
}

func TestAuthLivenessRoutesWithoutCredentials(t *testing.T) {
	const key = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	s := newAuthTestServer(t, key)
	get := func(path string, headers ...string) *httptest.ResponseRecorder {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil)
		for _, h := range headers {
			r.Header.Add("Authorization", h)
		}
		w := httptest.NewRecorder()
		s.httpServer.Handler.ServeHTTP(w, r)
		return w
	}
	decodeHealth := func(w *httptest.ResponseRecorder) storage.HealthStatus {
		var health storage.HealthStatus
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &health))
		return health
	}

	w := get("/api/ping")
	require.Equal(t, http.StatusOK, w.Code, "a caller without credentials can confirm the daemon runs")
	var ping daemonapi.PingInfo
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &ping))
	assert.True(t, ping.OK)
	assert.Equal(t, os.Getpid(), ping.PID)

	s.errorLog.LogError("worker", "synthetic failure in /synthetic/repo", 0)
	w = get("/api/health")
	require.Equal(t, http.StatusOK, w.Code)
	open := decodeHealth(w)
	assert.NotEmpty(t, open.Version)
	assert.NotEmpty(t, open.Uptime)
	assert.Empty(t, open.Components, "component messages need credentials")
	assert.Empty(t, open.RecentErrors, "recent errors need credentials")

	full := decodeHealth(get("/api/health", "Bearer "+key))
	assert.NotEmpty(t, full.Components)
	require.NotEmpty(t, full.RecentErrors, "the key reveals the recent error")
	assert.Equal(t, "synthetic failure in /synthetic/repo", full.RecentErrors[0].Message)

	// A wrong key is still rejected, so roborev clients can report it.
	assert.Equal(t, http.StatusUnauthorized, get("/api/ping", "Bearer fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210").Code)
}
