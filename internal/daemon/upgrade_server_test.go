package daemon

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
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
	request := func(t *testing.T, method, path string, auth bool) *http.Response {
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
	assert.Equal(t, http.StatusUnauthorized, request(t, http.MethodGet, "/api/jobs", false).StatusCode)
	for _, path := range []string{"/api/ping", "/api/jobs", "/api/review?job_id=7", "/api/ui/review-projection?job_id=7", "/api/comments?job_id=7", "/api/repos", "/api/branches", "/api/job/output?job_id=7", "/api/job/log?job_id=7&raw=true"} {
		t.Run(path, func(t *testing.T) { assert.Equal(t, http.StatusOK, request(t, http.MethodGet, path, true).StatusCode) })
	}
	statusResponse := request(t, http.MethodGet, "/api/status", true)
	require.Equal(t, http.StatusOK, statusResponse.StatusCode)
	var status storage.DaemonStatus
	require.NoError(t, json.NewDecoder(statusResponse.Body).Decode(&status))
	assert.True(t, status.DatabaseUpgrading)
	assert.True(t, status.QueuePaused)
	assert.Equal(t, 2, status.CompletedJobs)
	response := request(t, http.MethodPost, "/api/enqueue", true)
	assert.Equal(t, http.StatusServiceUnavailable, response.StatusCode)
	assert.Equal(t, "5", response.Header.Get("Retry-After"))
	queueSearch := request(t, http.MethodGet, "/api/jobs?search=abc", true)
	require.Equal(t, http.StatusOK, queueSearch.StatusCode)
	var queueResults struct {
		Jobs []storage.ReviewJob `json:"jobs"`
	}
	require.NoError(t, json.NewDecoder(queueSearch.Body).Decode(&queueResults))
	require.Len(t, queueResults.Jobs, 1)
	assert.EqualValues(t, 7, queueResults.Jobs[0].ID)
	assert.Equal(t, http.StatusOK, request(t, http.MethodGet, "/api/search?q=issues&mode=lexical&state=all&limit=20", true).StatusCode)
	assert.Equal(t, http.StatusBadRequest, request(t, http.MethodGet, "/api/search?q=issues&limit=101", true).StatusCode)
}

func TestUpgradeServerServesArchivedReview(t *testing.T) {
	path := filepath.Join(t.TempDir(), "reviews.db")
	testenv.CreateV071Database(t, path)
	db, err := storage.Open(path)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `DELETE FROM legacy_reviews WHERE job_id = 7`)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `INSERT INTO legacy_reviews (id, job_id, agent, output, created_at, closed, verdict_bool, uuid, migration_error)
		SELECT id, job_id, agent, 'Archived review text', created_at, 1, 0, uuid, 'pending' FROM reviews WHERE job_id = 7`)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `DELETE FROM reviews WHERE job_id = 7`)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `DELETE FROM sync_state WHERE key = ?`, storage.SyncStateHistoricalReviewsMigrated)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	source, err := storage.OpenUpgradeSource(t.Context(), path)
	require.NoError(t, err)
	defer source.Close()
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()
	ep := DaemonEndpoint{Network: "tcp", Address: listener.Addr().String()}
	server, err := StartUpgradeServer(listener, ep, &config.Config{}, source)
	require.NoError(t, err)
	defer server.Drain(t.Context())
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ep.BaseURL()+"/api/review?job_id=7", nil)
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var review storage.Review
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&review))
	assert.Contains(t, review.Output, "Archived review text")
	assert.True(t, review.Closed)
	require.NotNil(t, review.VerdictBool)
	assert.Equal(t, 0, *review.VerdictBool)
}

func TestUpgradeServerShutdown(t *testing.T) {
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()
	ep := DaemonEndpoint{Network: "tcp", Address: listener.Addr().String()}
	server, err := StartUpgradeServer(listener, ep, &config.Config{}, openUpgradeFixture(t))
	require.NoError(t, err)
	defer server.Drain(t.Context())
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, ep.BaseURL()+"/api/shutdown", nil)
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	stopped := false
	select {
	case <-server.ShutdownRequested():
		stopped = true
	default:
	}
	assert.True(t, stopped)
}

func TestUpgradeServerSearchGroupsLegacyJobs(t *testing.T) {
	path := filepath.Join(t.TempDir(), "reviews.db")
	testenv.CreateV071Database(t, path)
	old, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	_, err = old.ExecContext(t.Context(), `INSERT INTO reviews (id, job_id, agent, prompt, output) VALUES (10, 9, 'test', 'Review it', 'No issues found.');
INSERT INTO review_jobs (id, repo_id, git_ref, agent, status, panel_run_uuid, panel_role) VALUES (11, 1, 'a', 'test', 'done', '00000000-0000-4000-8000-000000000001', 'member'), (12, 1, 'a', 'test', 'done', '00000000-0000-4000-8000-000000000001', 'synthesis');
INSERT INTO reviews (id, job_id, agent, prompt, output) VALUES (11, 11, 'test', 'Review it', 'No issues found.'), (12, 12, 'test', 'Review it', 'No issues found.')`)
	require.NoError(t, err)
	require.NoError(t, old.Close())
	db, err := storage.OpenUpgradeSource(t.Context(), path)
	require.NoError(t, err)
	defer db.Close()
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	ep := DaemonEndpoint{Network: "tcp", Address: listener.Addr().String()}
	server, err := StartUpgradeServer(listener, ep, &config.Config{}, db)
	require.NoError(t, err)
	defer server.Drain(t.Context())
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+ep.Address+"/api/search?q=issues&mode=lexical&state=all&limit=20", nil)
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var results storage.SearchResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&results))
	require.Len(t, results.Hits, 3)
	ids := []int64{results.Hits[0].JobID, results.Hits[1].JobID, results.Hits[2].JobID}
	assert.Contains(t, ids, int64(7))
	assert.Contains(t, ids, int64(9))
}

func TestUpgradeServerStreamsSavedRunningJob(t *testing.T) {
	testenv.SetDataDir(t)
	require.NoError(t, os.MkdirAll(JobLogDir(), 0o700))
	require.NoError(t, os.WriteFile(JobLogPath(7), []byte("saved output\n"), 0o600))
	path := filepath.Join(t.TempDir(), "reviews.db")
	testenv.CreateV071Database(t, path)
	old, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	_, err = old.ExecContext(t.Context(), `UPDATE review_jobs SET status = 'running', started_at = '2025-01-01T00:00:00Z' WHERE id = 7;
		DELETE FROM reviews WHERE job_id = 7`)
	require.NoError(t, err)
	require.NoError(t, old.Close())
	db, err := storage.OpenUpgradeSource(t.Context(), path)
	require.NoError(t, err)
	defer db.Close()
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	ep := DaemonEndpoint{Network: "tcp", Address: listener.Addr().String()}
	server, err := StartUpgradeServer(listener, ep, &config.Config{}, db)
	require.NoError(t, err)
	defer server.Drain(t.Context())
	snapshotReq, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+ep.Address+"/api/job/output?job_id=7", nil)
	require.NoError(t, err)
	snapshot, err := http.DefaultClient.Do(snapshotReq)
	require.NoError(t, err)
	defer snapshot.Body.Close()
	var output JobOutputResponse
	require.NoError(t, json.NewDecoder(snapshot.Body).Decode(&output))
	require.Len(t, output.Lines, 1)
	assert.Equal(t, "saved output", output.Lines[0].Text)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+ep.Address+"/api/job/output?job_id=7&stream=1", nil)
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var event map[string]any
	decoder := json.NewDecoder(resp.Body)
	require.NoError(t, decoder.Decode(&event))
	assert.Equal(t, "line", event["type"])
	assert.Equal(t, "saved output", event["text"])
	require.NoError(t, decoder.Decode(&event))
	assert.Equal(t, "complete", event["type"])
	assert.Equal(t, "running", event["status"])
	stale := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	require.NoError(t, os.Chtimes(JobLogPath(7), stale, stale))
	snapshot, err = http.DefaultClient.Do(snapshotReq)
	require.NoError(t, err)
	defer snapshot.Body.Close()
	require.NoError(t, json.NewDecoder(snapshot.Body).Decode(&output))
	assert.Empty(t, output.Lines)
	resp, err = http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	event = nil
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&event))
	assert.Equal(t, "complete", event["type"])
}

func TestUpgradeServerServesStatusUntilNormalServe(t *testing.T) {
	for _, network := range []string{"tcp", "unix"} {
		t.Run(network, func(t *testing.T) {
			if network == "unix" && runtime.GOOS == "windows" {
				t.Skip("Unix sockets are unavailable")
			}
			testenv.SetDataDir(t)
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
			cfg := config.DefaultConfig()
			upgrade, err := StartUpgradeServer(listener, ep, cfg, openUpgradeFixture(t))
			require.NoError(t, err)
			entered, release := make(chan struct{}), make(chan struct{})
			server := NewServer(openConvertedFixture(t), cfg, "")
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
			client := ep.transportClient(time.Second, config.DaemonTLSConfig{})
			ping := func() {
				req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ep.BaseURL()+"/api/ping", nil)
				require.NoError(t, err)
				resp, err := client.Do(req)
				require.NoError(t, err)
				assert.Equal(t, http.StatusOK, resp.StatusCode)
				require.NoError(t, resp.Body.Close())
			}
			ping()
			releaseHandoff()
			require.Eventually(t, func() bool {
				select {
				case <-server.readyCh:
					return true
				default:
					return false
				}
			}, 10*time.Second, 10*time.Millisecond)
			ping()
			require.NoError(t, server.Stop())
			assert.NoError(t, <-done)
		})
	}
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
}

func TestUpgradeServerMCPReadsAndRefusesWrites(t *testing.T) {
	db := openUpgradeFixture(t)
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
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil)
	session, err := client.Connect(t.Context(), &mcp.StreamableClientTransport{Endpoint: "http://" + ep.Address + mcpserver.HTTPPath, DisableStandaloneSSE: true}, nil)
	require.NoError(t, err)
	defer session.Close()
	for _, tc := range []struct {
		name        string
		args        map[string]any
		unavailable bool
	}{
		{"roborev_status", nil, false},
		{"roborev_list_jobs", nil, false},
		{"roborev_get_review", map[string]any{"job_id": 7}, false},
		{"roborev_list_comments", map[string]any{"job_id": 7}, false},
		{"roborev_get_job_output", map[string]any{"job_id": 7}, false},
		{"roborev_close_review", map[string]any{"job_id": 7}, true},
		{"roborev_search_reviews", map[string]any{"query": "issues", "mode": "lexical"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: tc.name, Arguments: tc.args})
			require.NoError(t, err)
			require.Equal(t, tc.unavailable, result.IsError)
			if tc.unavailable {
				assert.Contains(t, result.Content[0].(*mcp.TextContent).Text, "unavailable")
			} else if tc.name == "roborev_status" {
				data, err := json.Marshal(result.StructuredContent)
				require.NoError(t, err)
				var status storage.DaemonStatus
				require.NoError(t, json.Unmarshal(data, &status))
				assert.True(t, status.DatabaseUpgrading)
			}
		})
	}
}

func TestUpgradeBrowserSessionSurvivesHandoff(t *testing.T) {
	db := openUpgradeFixture(t)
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
	require.NoError(t, upgrade.CloseSource(t.Context()))
	require.NoError(t, upgrade.Drain(t.Context()))
	normal := NewServer(openConvertedFixture(t), cfg, "", WithWebDevelopmentOrigin(origin))
	normal.UsePreparedBrowser(endpoint, sessions)
	_, err = normal.startBrowserServer(t.Context(), cfg.Web)
	require.NoError(t, err)
	defer normal.browserServer.Close()
	assert.Equal(t, http.StatusOK, get("/api/status"))
}

func TestUpgradeServerCloseSourceInterruptsPausedLog(t *testing.T) {
	testenv.SetDataDir(t)
	logPath := JobLogPath(7)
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
	_, err = fmt.Fprintf(conn, "GET /api/job/log?job_id=7&raw=true HTTP/1.1\r\nHost: %s\r\n\r\n", ep.Address)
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
	require.NoError(t, resp.Body.Close())
	require.NoError(t, server.Drain(t.Context()))
}
