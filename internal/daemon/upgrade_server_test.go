package daemon

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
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
	"go.kenn.io/roborev/internal/testutil"
)

func TestUpgradeServerServesReadsAndHandsOffListener(t *testing.T) {
	path := filepath.Join(t.TempDir(), "reviews.db")
	raw, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	_, err = raw.ExecContext(t.Context(), `
CREATE TABLE repos (id INTEGER PRIMARY KEY, root_path TEXT, name TEXT);
CREATE TABLE commits (id INTEGER PRIMARY KEY, subject TEXT);
CREATE TABLE review_jobs (id INTEGER PRIMARY KEY, repo_id INTEGER, commit_id INTEGER, git_ref TEXT, branch TEXT, session_id TEXT, agent TEXT, model TEXT, provider TEXT, reasoning TEXT, status TEXT, enqueued_at TEXT, started_at TEXT, finished_at TEXT, worker_id TEXT, error TEXT, prompt TEXT, retry_count INTEGER, job_type TEXT, review_type TEXT, output_prefix TEXT);
CREATE TABLE reviews (id INTEGER PRIMARY KEY, job_id INTEGER, agent TEXT, prompt TEXT, output TEXT, created_at TEXT, closed INTEGER);
INSERT INTO repos VALUES (1, '/example/project', 'project'), (2, '/other/project', 'project');
INSERT INTO review_jobs (id, repo_id, git_ref, agent, reasoning, status, enqueued_at, prompt, retry_count, job_type) VALUES (7, 1, 'abc', 'test', 'thorough', 'done', '2025-01-01T00:00:00Z', 'prompt', 0, 'review');
INSERT INTO reviews VALUES (8, 7, 'test', 'prompt', 'No issues found.', '2025-01-01T00:00:00Z', 1);
INSERT INTO review_jobs (id, repo_id, git_ref, agent, reasoning, status, enqueued_at, prompt, retry_count, job_type) VALUES (9, 2, 'def', 'test', 'thorough', 'done', '2025-01-01T00:00:00Z', 'prompt', 0, 'review');
`)
	require.NoError(t, err)
	require.NoError(t, raw.Close())
	db, err := storage.OpenUpgradeSource(t.Context(), path)
	require.NoError(t, err)
	defer db.Close()
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()
	ep := DaemonEndpoint{Network: "tcp", Address: listener.Addr().String()}
	server, err := StartUpgradeServer(listener, ep, &config.Config{AuthKey: "test-key"}, db)
	require.NoError(t, err)
	client := &http.Client{}
	unauthorized, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+ep.Address+"/api/jobs", nil)
	require.NoError(t, err)
	response, err := client.Do(unauthorized)
	require.NoError(t, err)
	assert.Equal(t, http.StatusUnauthorized, response.StatusCode)
	require.NoError(t, response.Body.Close())
	get := func(path string) *http.Response {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+ep.Address+path, nil)
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer test-key")
		resp, err := client.Do(req)
		require.NoError(t, err)
		return resp
	}
	response = get("/api/repos")
	require.Equal(t, http.StatusOK, response.StatusCode)
	var repos ListReposOutput
	require.NoError(t, json.NewDecoder(response.Body).Decode(&repos.Body))
	require.NoError(t, response.Body.Close())
	assert.Len(t, repos.Body.Repos, 2)
	response = get("/api/branches?repo=/example/project&repo=/other/project")
	require.Equal(t, http.StatusOK, response.StatusCode)
	var branches ListBranchesOutput
	require.NoError(t, json.NewDecoder(response.Body).Decode(&branches.Body))
	require.NoError(t, response.Body.Close())
	require.Len(t, branches.Body.Branches, 1)
	assert.Equal(t, "(none)", branches.Body.Branches[0].Name)
	assert.Equal(t, 2, branches.Body.Branches[0].Count)
	response = get("/api/jobs?repo=/example/project&repo=/other/project&omit_stats=true")
	require.Equal(t, http.StatusOK, response.StatusCode)
	var multiple struct {
		Jobs []storage.ReviewJob `json:"jobs"`
	}
	require.NoError(t, json.NewDecoder(response.Body).Decode(&multiple))
	require.NoError(t, response.Body.Close())
	assert.Len(t, multiple.Jobs, 2)
	response = get("/api/jobs?repo=/example/project&exclude_job_type=fix&hide_classify_jobs=true")
	require.Equal(t, http.StatusOK, response.StatusCode)
	var result struct {
		Jobs []storage.ReviewJob `json:"jobs"`
	}
	require.NoError(t, json.NewDecoder(response.Body).Decode(&result))
	require.NoError(t, response.Body.Close())
	require.Len(t, result.Jobs, 1)
	assert.EqualValues(t, 7, result.Jobs[0].ID)
	response = get("/api/review?job_id=7")
	require.Equal(t, http.StatusOK, response.StatusCode)
	body, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	require.NoError(t, response.Body.Close())
	assert.Contains(t, string(body), "No issues found.")
	write, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://"+ep.Address+"/api/enqueue", strings.NewReader(`{}`))
	require.NoError(t, err)
	write.Header.Set("Authorization", "Bearer test-key")
	response, err = client.Do(write)
	require.NoError(t, err)
	assert.Equal(t, http.StatusServiceUnavailable, response.StatusCode)
	assert.Equal(t, "5", response.Header.Get("Retry-After"))
	require.NoError(t, response.Body.Close())
	response = get("/api/status")
	assert.Equal(t, http.StatusOK, response.StatusCode)
	require.NoError(t, response.Body.Close())
	response = get("/api/jobs?search=abc")
	assert.Equal(t, http.StatusServiceUnavailable, response.StatusCode)
	require.NoError(t, response.Body.Close())
	raw, err = sql.Open("sqlite", path)
	require.NoError(t, err)
	_, err = raw.ExecContext(t.Context(), `WITH RECURSIVE ids(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM ids WHERE n < 10000)
 INSERT INTO review_jobs (id, repo_id, git_ref, agent, reasoning, status, enqueued_at, prompt, retry_count, job_type)
 SELECT n+100, 1, 'abc', 'test', 'thorough', 'done', '2025-01-01T00:00:00Z', '', 0, 'review' FROM ids`)
	require.NoError(t, err)
	require.NoError(t, raw.Close())
	response = get("/api/jobs?limit=10001&omit_stats=true")
	if response.StatusCode != http.StatusOK {
		body, readErr := io.ReadAll(response.Body)
		require.NoError(t, readErr)
		require.Equal(t, http.StatusOK, response.StatusCode, string(body))
	}
	var capped struct {
		Jobs    []storage.ReviewJob `json:"jobs"`
		HasMore bool                `json:"has_more"`
	}
	require.NoError(t, json.NewDecoder(response.Body).Decode(&capped))
	require.NoError(t, response.Body.Close())
	assert.Len(t, capped.Jobs, 10000)
	assert.True(t, capped.HasMore)
	response = get("/api/jobs?limit=-1&offset=10000&omit_stats=true")
	require.Equal(t, http.StatusOK, response.StatusCode)
	var unlimited struct {
		Jobs []storage.ReviewJob `json:"jobs"`
	}
	require.NoError(t, json.NewDecoder(response.Body).Decode(&unlimited))
	require.NoError(t, response.Body.Close())
	assert.Len(t, unlimited.Jobs, 10002)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://"+ep.Address+"/api/shutdown", nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer test-key")
	response, err = client.Do(req)
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, response.StatusCode)
	require.NoError(t, response.Body.Close())
	req, err = http.NewRequestWithContext(t.Context(), http.MethodPost, "http://"+ep.Address+"/api/shutdown/interrupt", nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer test-key")
	response, err = client.Do(req)
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, response.StatusCode)
	require.NoError(t, response.Body.Close())
	stopped := false
	select {
	case <-server.ShutdownRequested():
		stopped = true
	default:
	}
	assert.True(t, stopped)
	require.NoError(t, server.Drain(t.Context()))
	handoff := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })}
	finished := make(chan error, 1)
	go func() { finished <- handoff.Serve(listener) }()
	response = get("/")
	assert.Equal(t, http.StatusNoContent, response.StatusCode)
	require.NoError(t, response.Body.Close())
	require.NoError(t, handoff.Shutdown(t.Context()))
	assert.ErrorIs(t, <-finished, http.ErrServerClosed)
}

func TestUpgradeServerKeepsPingUntilNormalServe(t *testing.T) {
	testenv.SetDataDir(t)
	db, _ := testutil.OpenTestDBWithDir(t)
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()
	ep := DaemonEndpoint{Network: "tcp", Address: listener.Addr().String()}
	cfg := config.DefaultConfig()
	upgrade, err := StartUpgradeServer(listener, ep, cfg, db)
	require.NoError(t, err)
	entered, release := make(chan struct{}), make(chan struct{})
	server := NewServer(db, cfg, "")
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
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+ep.Address+"/api/ping", nil)
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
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
	server, err := StartUpgradeServer(listener, ep, &config.Config{DaemonTLS: pki}, nil)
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
	db := testutil.OpenTestDB(t)
	job := seedCompletedReview(t, db, t.TempDir())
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
					assert.Equal(t, 1, status.CompletedJobs)
				}
				if tc.unavailable {
					assert.Contains(t, result.Content[0].(*mcp.TextContent).Text, "unavailable")
				}
			})
		}
	}
}

func TestUpgradeBrowserSessionSurvivesHandoff(t *testing.T) {
	db := testutil.OpenTestDB(t)
	job := seedCompletedReview(t, db, t.TempDir())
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
	assert.Equal(t, http.StatusOK, get("/api/ping"))
	require.NoError(t, upgrade.Drain(t.Context()))
	normal := NewServer(db, cfg, "", WithWebDevelopmentOrigin(origin))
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
	server, err := StartUpgradeServer(listener, ep, &config.Config{}, nil)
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
