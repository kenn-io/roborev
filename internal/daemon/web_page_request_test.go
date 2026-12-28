package daemon

import (
	"bytes"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/secretref"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon/daemontest"
	"go.kenn.io/roborev/internal/daemon/events"
	"go.kenn.io/roborev/internal/testutil"
)

type apiRequest struct {
	method, path, host, body string
	header                   map[string]string
}

func sendAPIRequest(t *testing.T, client *http.Client, baseURL string, in apiRequest) (int, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), in.method, baseURL+in.path, strings.NewReader(in.body))
	require.NoError(t, err)
	req.Host = in.host
	for name, value := range in.header {
		req.Header.Set(name, value)
	}
	resp, err := client.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, string(body)
}

func pauseRequest(header map[string]string) apiRequest {
	return apiRequest{method: http.MethodPost, path: "/api/queue/pause", header: header}
}

func TestOpenDaemonRefusesWebPageRequests(t *testing.T) {
	s, db, _ := newTestServer(t)
	daemon := httptest.NewServer(s.Handler())
	t.Cleanup(daemon.Close)

	for name, in := range map[string]apiRequest{
		"post from another site":       pauseRequest(map[string]string{"Origin": "https://site.example"}),
		"post from an opaque origin":   pauseRequest(map[string]string{"Origin": "null"}),
		"post from another local port": pauseRequest(map[string]string{"Origin": "http://127.0.0.1:1"}),
		"cross-site fetch metadata":    pauseRequest(map[string]string{"Sec-Fetch-Site": "cross-site"}),
		"post to another host name": {
			method: http.MethodPost, path: "/api/queue/pause", host: "site.example:7373",
			header: map[string]string{"Origin": "http://site.example:7373"},
		},
		"read through another host name":    {method: http.MethodGet, path: "/api/repos", host: "site.example:7373"},
		"profile through another host name": {method: http.MethodGet, path: "/debug/pprof/cmdline", host: "site.example"},
	} {
		t.Run(name, func(t *testing.T) {
			status, body := sendAPIRequest(t, daemon.Client(), daemon.URL, in)
			assert.Equal(t, http.StatusForbidden, status, body)
		})
	}
	paused, err := db.IsQueuePaused()
	require.NoError(t, err)
	assert.False(t, paused, "a refused request must not change the queue")
}

func TestOpenDaemonAcceptsLocalCallers(t *testing.T) {
	s, _, _ := newTestServer(t)
	daemon := httptest.NewServer(s.Handler())
	t.Cleanup(daemon.Close)

	for name, in := range map[string]apiRequest{
		"no origin or content type": pauseRequest(nil),
		"localhost name":            {method: http.MethodPost, path: "/api/queue/pause", host: "localhost:7373"},
		"ipv6 loopback":             {method: http.MethodPost, path: "/api/queue/pause", host: "[::1]:7373"},
		"forwarded local port":      {method: http.MethodPost, path: "/api/queue/pause", host: "127.0.0.1:9000"},
		"liveness by another name":  {method: http.MethodGet, path: "/api/health", host: "monitor.example"},
	} {
		t.Run(name, func(t *testing.T) {
			status, body := sendAPIRequest(t, daemon.Client(), daemon.URL, in)
			assert.Equal(t, http.StatusOK, status, body)
		})
	}
}

// An application that proxies its own page's requests to the daemon forwards
// the browser's Origin, which names the application and not the daemon.
func TestOpenDaemonAcceptsProxiedSameOriginRequest(t *testing.T) {
	s, db, _ := newTestServer(t)
	daemon := httptest.NewServer(s.Handler())
	t.Cleanup(daemon.Close)
	target, err := url.Parse(daemon.URL)
	require.NoError(t, err)
	app := httptest.NewServer(&httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) { r.SetURL(target) }})
	t.Cleanup(app.Close)

	in := pauseRequest(map[string]string{"Origin": "https://app.example", "Sec-Fetch-Site": "same-origin"})
	in.host = "app.example"
	status, body := sendAPIRequest(t, app.Client(), app.URL, in)
	assert.Equal(t, http.StatusOK, status, body)
	paused, err := db.IsQueuePaused()
	require.NoError(t, err)
	assert.True(t, paused)
}

func TestKeyedDaemonAcceptsAnyHostWithKey(t *testing.T) {
	key := strings.Repeat("a", 64)
	daemon := httptest.NewServer(newAuthTestServer(t, key).Handler())
	t.Cleanup(daemon.Close)

	in := apiRequest{
		method: http.MethodPost, path: "/api/queue/pause", host: "reviews.example",
		header: map[string]string{"Origin": "https://reviews.example:8443", "Authorization": "Bearer " + key},
	}
	status, body := sendAPIRequest(t, daemon.Client(), daemon.URL, in)
	assert.Equal(t, http.StatusOK, status, body)
}

func TestReloadReportsAuthKeyNeedsRestart(t *testing.T) {
	first, second := strings.Repeat("a", 64), strings.Repeat("b", 64)
	for _, tc := range []struct {
		name, before, after string
		want                string
	}{
		{"key added", "", first, "still accepts requests without a key"},
		{"key replaced", first, second, "still requires the key it started with"},
		{"key removed", first, "", "still requires the key it started with"},
		{"same key from a file", first, "file", ""},
		{"no key", "", "", ""},
		{"unreadable key file", "", "missing file", "still accepts requests without a key"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			keyFile := filepath.Join(dir, "auth.key")
			// The secret reader requires a private Windows ACL as well as POSIX permissions.
			require.NoError(t, secretref.WriteFile(keyFile, first))
			configFile := filepath.Join(dir, "config.toml")
			line := func(key string) string {
				switch key {
				case "":
					return ""
				case "missing file":
					return "auth_key_file = '" + keyFile + ".missing'\n"
				case "file":
					return "auth_key_file = '" + keyFile + "'\n"
				default:
					return "auth_key = '" + key + "'\n"
				}
			}
			daemontest.WriteTestFile(t, configFile, line(tc.before))
			cfg, err := config.LoadGlobalFrom(configFile)
			require.NoError(t, err)
			db, _ := testutil.OpenTestDBWithDir(t)
			s := newServerWithLogs(db, cfg, configFile, events.NewMemoryErrorLog(), events.NewMemoryActivityLog())
			t.Cleanup(func() { require.NoError(t, s.Close()) })

			var logged bytes.Buffer
			previous := log.Writer()
			log.SetOutput(&logged)
			t.Cleanup(func() { log.SetOutput(previous) })
			daemontest.WriteTestFile(t, configFile, line(tc.after)+"review_context_count = 4\n")
			require.NoError(t, s.configWatcher.ReloadConfig())

			require.Contains(t, logged.String(), "Config reloaded successfully")
			if tc.want == "" {
				assert.NotContains(t, logged.String(), "auth key")
				return
			}
			assert.Contains(t, logged.String(), tc.want)
			assert.NotContains(t, logged.String(), first)
			assert.NotContains(t, logged.String(), second)
		})
	}
}
