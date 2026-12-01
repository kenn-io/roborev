package daemon

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/mcpserver"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testenv"
)

func openUpgradeFixture(t *testing.T) *storage.DB {
	t.Helper()
	path := filepath.Join(t.TempDir(), "reviews.db")
	testenv.CreateV071Database(t, path)
	db, err := storage.OpenUpgradeSource(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func openConvertedFixture(t *testing.T) *storage.DB {
	t.Helper()
	path := filepath.Join(t.TempDir(), "reviews.db")
	testenv.CreateV071Database(t, path)
	db, err := storage.Open(path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func TestUpgradeServerServesReads(t *testing.T) {
	testenv.SetDataDir(t)
	logPath := JobLogPath(7)
	require.NoError(t, os.MkdirAll(filepath.Dir(logPath), 0o700))
	require.NoError(t, os.WriteFile(logPath, []byte("log line\n"), 0o600))
	db := openUpgradeFixture(t)
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()
	ep := DaemonEndpoint{Network: "tcp", Address: listener.Addr().String()}
	server, err := StartUpgradeServer(listener, ep, &config.Config{AuthKey: "test-key"}, db)
	require.NoError(t, err)
	defer server.Drain(t.Context())
	client := &http.Client{}
	request := func(method, path string, auth bool) *http.Response {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), method, "http://"+ep.Address+path, nil)
		require.NoError(t, err)
		if auth {
			req.Header.Set("Authorization", "Bearer test-key")
		}
		resp, err := client.Do(req)
		require.NoError(t, err)
		t.Cleanup(func() { _ = resp.Body.Close() })
		return resp
	}
	assert.Equal(t, http.StatusUnauthorized, request(http.MethodGet, "/api/jobs", false).StatusCode)
	for _, path := range []string{"/api/ping", "/api/status", "/api/jobs", "/api/review?job_id=7", "/api/ui/review-projection?job_id=7", "/api/comments?job_id=7", "/api/repos", "/api/branches", "/api/job/output?job_id=7", "/api/job/log?job_id=7&raw=true"} {
		t.Run(path, func(t *testing.T) { assert.Equal(t, http.StatusOK, request(http.MethodGet, path, true).StatusCode) })
	}
	response := request(http.MethodPost, "/api/enqueue", true)
	assert.Equal(t, http.StatusServiceUnavailable, response.StatusCode)
	assert.Equal(t, "5", response.Header.Get("Retry-After"))
	assert.Equal(t, http.StatusServiceUnavailable, request(http.MethodGet, "/api/jobs?search=abc", true).StatusCode)
	assert.Equal(t, http.StatusOK, request(http.MethodPost, "/api/shutdown", true).StatusCode)
	assert.Equal(t, http.StatusOK, request(http.MethodPost, "/api/shutdown/interrupt", true).StatusCode)
	stopped := false
	select {
	case <-server.ShutdownRequested():
		stopped = true
	default:
	}
	assert.True(t, stopped)
}

func TestUpgradeServerKeepsPingUntilNormalServe(t *testing.T) {
	testenv.SetDataDir(t)
	db := openUpgradeFixture(t)
	normalDB := openConvertedFixture(t)
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()
	ep := DaemonEndpoint{Network: "tcp", Address: listener.Addr().String()}
	cfg := config.DefaultConfig()
	upgrade, err := StartUpgradeServer(listener, ep, cfg, db)
	require.NoError(t, err)
	entered, release := make(chan struct{}), make(chan struct{})
	server := NewServer(normalDB, cfg, "")
	var releaseOnce sync.Once
	releaseHandoff := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(func() { releaseHandoff(); _ = server.Stop() })
	server.UsePreparedListener(listener, ep, false, func() error {
		close(entered)
		<-release
		return upgrade.Drain(t.Context())
	})
	done := make(chan error, 1)
	go func() { done <- server.Start(t.Context()) }()
	reached := false
	select {
	case <-entered:
		reached = true
	case err := <-done:
		require.NoError(t, err)
	}
	require.True(t, reached, "server exited before handoff")
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+ep.Address+"/api/status", nil)
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	var status storage.DaemonStatus
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&status))
	assert.True(t, status.DatabaseUpgrading)
	require.NoError(t, resp.Body.Close())
	releaseHandoff()
	require.Eventually(t, func() bool {
		select {
		case <-server.readyCh:
			return true
		default:
			return false
		}
	}, 10*time.Second, 10*time.Millisecond)
	require.NoError(t, server.Stop())
	assert.NoError(t, <-done)
}

func TestUpgradeServerServesPingOverTLS(t *testing.T) {
	pki := newTestPKI(t)
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()
	ep := DaemonEndpoint{Network: "tcp", Address: listener.Addr().String()}
	server, err := StartUpgradeServer(listener, ep, &config.Config{DaemonTLS: pki}, openUpgradeFixture(t))
	require.NoError(t, err)
	defer server.Drain(t.Context())
	client := ep.authClient(time.Second, pki, func() (string, error) { return "", nil })
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ep.BaseURL()+"/api/ping", nil)
	require.NoError(t, err)
	resp, err := client.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	var ping PingInfo
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&ping))
	assert.True(t, ping.OK)
	assert.Empty(t, ping.MCPURL)
}

func TestUpgradeServerMCPReadsAndRefusesWrites(t *testing.T) {
	db := openUpgradeFixture(t)
	job := &storage.ReviewJob{ID: 7}
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()
	ep := DaemonEndpoint{Network: "tcp", Address: listener.Addr().String()}
	cfg := config.DefaultConfig()
	cfg.Web.Enabled = false
	cfg.MCP.Enabled = true
	server, err := StartUpgradeServer(listener, ep, cfg, db)
	require.NoError(t, err)
	defer server.Drain(t.Context())
	bridge := httptest.NewServer(mcpserver.New(mcpserver.NewHTTPBackend("http://"+ep.Address, http.DefaultClient), "test", nil).HTTPHandler())
	defer bridge.Close()
	for _, endpoint := range []string{"http://" + ep.Address + mcpserver.HTTPPath, bridge.URL + mcpserver.HTTPPath} {
		client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil)
		session, err := client.Connect(t.Context(), &mcp.StreamableClientTransport{Endpoint: endpoint, DisableStandaloneSSE: true}, nil)
		require.NoError(t, err)
		defer session.Close()
		for _, tc := range []struct {
			name        string
			args        map[string]any
			unavailable bool
		}{
			{"roborev_status", nil, false},
			{"roborev_list_jobs", nil, false},
			{"roborev_get_review", map[string]any{"job_id": job.ID}, false},
			{"roborev_list_comments", map[string]any{"job_id": job.ID}, false},
			{"roborev_get_job_output", map[string]any{"job_id": job.ID}, false},
			{"roborev_close_review", map[string]any{"job_id": job.ID}, true},
			{"roborev_search_reviews", map[string]any{"query": "test"}, true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: tc.name, Arguments: tc.args})
				require.NoError(t, err)
				assert.Equal(t, tc.unavailable, result.IsError)
				if tc.name == "roborev_status" {
					var status struct {
						DatabaseUpgrading bool `json:"database_upgrading"`
						QueuePaused       bool `json:"queue_paused"`
						CompletedJobs     int  `json:"completed_jobs"`
					}
					require.NoError(t, json.Unmarshal([]byte(result.Content[0].(*mcp.TextContent).Text), &status))
					assert.True(t, status.DatabaseUpgrading)
					assert.True(t, status.QueuePaused)
					assert.Equal(t, 2, status.CompletedJobs)
				}
				if tc.unavailable {
					assert.Contains(t, result.Content[0].(*mcp.TextContent).Text, "unavailable")
				}
			})
		}
	}
}

func TestUpgradeBrowserSessionSurvivesHandoff(t *testing.T) {
	db := openUpgradeFixture(t)
	job := &storage.ReviewJob{ID: 7}
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()
	ep := DaemonEndpoint{Network: "tcp", Address: listener.Addr().String()}
	cfg := config.DefaultConfig()
	cfg.AuthKey = testBrowserAuthToken
	cfg.Web.Listen = "127.0.0.1:0"
	cfg.Web.AuthToken = testBrowserAuthToken
	origin := "http://127.0.0.1:9100"
	upgrade, err := StartUpgradeServer(listener, ep, cfg, db, origin)
	require.NoError(t, err)
	t.Cleanup(func() { _ = upgrade.Drain(t.Context()) })
	endpoint, sessions := upgrade.BrowserHandoff()
	require.NotNil(t, sessions)
	base := "http://" + endpoint.DialAddress
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, base+"/api/ui/session/login", strings.NewReader(`{"token":"`+testBrowserAuthToken+`"}`))
	require.NoError(t, err)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Origin", origin)
	request.Header.Set("Sec-Fetch-Site", "same-origin")
	request.Header.Set("Sec-Fetch-Mode", "cors")
	request.Header.Set("Sec-Fetch-Dest", "empty")
	response, err := http.DefaultClient.Do(request)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, response.StatusCode)
	var credentials WebSessionCredentials
	require.NoError(t, json.NewDecoder(response.Body).Decode(&credentials))
	require.NoError(t, response.Body.Close())
	require.Len(t, response.Cookies(), 1)
	cookie := response.Cookies()[0]
	get := func(path string) int {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, base+path, nil)
		require.NoError(t, err)
		req.AddCookie(cookie)
		req.Header.Set(WebSessionHeader, credentials.Session)
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		return resp.StatusCode
	}
	assert.Equal(t, http.StatusOK, get("/api/jobs"))
	assert.Equal(t, http.StatusOK, get(fmt.Sprintf("/api/ui/review-projection?job_id=%d", job.ID)))
	assert.Equal(t, http.StatusOK, get(fmt.Sprintf("/api/comments?job_id=%d", job.ID)))
	require.NoError(t, upgrade.CloseSource(t.Context()))
	assert.Equal(t, http.StatusServiceUnavailable, get("/api/jobs"))
	require.NoError(t, upgrade.Drain(t.Context()))
	normal := NewServer(openConvertedFixture(t), cfg, "", WithWebDevelopmentOrigin(origin))
	normal.UsePreparedBrowser(endpoint, sessions)
	_, err = normal.startBrowserServer(t.Context(), cfg.Web)
	require.NoError(t, err)
	defer normal.browserServer.Close()
	assert.Equal(t, http.StatusOK, get("/api/status"))
}

func TestUpgradeServerDrainsPausedLog(t *testing.T) {
	testenv.SetDataDir(t)
	logPath := JobLogPath(42)
	require.NoError(t, os.MkdirAll(filepath.Dir(logPath), 0o700))
	require.NoError(t, os.WriteFile(logPath, bytes.Repeat([]byte("log line\n"), 2_000_000), 0o600))
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()
	ep := DaemonEndpoint{Network: "tcp", Address: listener.Addr().String()}
	server, err := StartUpgradeServer(listener, ep, &config.Config{}, openUpgradeFixture(t))
	require.NoError(t, err)
	conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", ep.Address)
	require.NoError(t, err)
	defer conn.Close()
	_, err = fmt.Fprintf(conn, "GET /api/job/log?job_id=42&raw=true HTTP/1.1\r\nHost: %s\r\n\r\n", ep.Address)
	require.NoError(t, err)
	var first [1]byte
	_, err = conn.Read(first[:])
	require.NoError(t, err)
	started := time.Now()
	done := make(chan error, 1)
	go func() { done <- server.CloseSource(t.Context()) }()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+ep.Address+"/api/ping", nil)
	require.NoError(t, err)
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Do(req)
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	require.NoError(t, resp.Body.Close())
	require.NoError(t, <-done)
	assert.Less(t, time.Since(started), 2*time.Second)
	req, err = http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+ep.Address+"/api/jobs", nil)
	require.NoError(t, err)
	resp, err = client.Do(req)
	require.NoError(t, err)
	assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
	assert.Equal(t, "5", resp.Header.Get("Retry-After"))
	require.NoError(t, resp.Body.Close())
	require.NoError(t, server.Drain(t.Context()))
}
