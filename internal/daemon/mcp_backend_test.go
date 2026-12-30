package daemon

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gitrepo "go.kenn.io/kit/git/repo"

	"go.kenn.io/roborev/internal/agenthook"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon/events"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/mcpserver"
	"go.kenn.io/roborev/internal/searchindex"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/listing"
	"go.kenn.io/roborev/internal/storage/pgsync"
	"go.kenn.io/roborev/internal/testutil"
)

func newMCPTestServer(t *testing.T, enabled bool) (*Server, *storage.DB) {
	t.Helper()
	db := testutil.OpenTestDB(t)
	cfg := config.DefaultConfig()
	cfg.MCP.Enabled = enabled
	server := newServerWithLogs(db, cfg, "", events.NewMemoryErrorLog(), events.NewMemoryActivityLog())
	t.Cleanup(func() { _ = server.Close() })
	return server, db
}

func seedCompletedReview(t *testing.T, db *storage.DB, repoPath string) *storage.ReviewJob {
	t.Helper()
	repo, err := db.GetOrCreateRepo(repoPath)
	require.NoError(t, err)
	commit, err := db.GetOrCreateCommit(repo.ID, "mcp-sha-1", "Author", "Subject", time.Now())
	require.NoError(t, err)
	job, err := db.EnqueueJob(storage.EnqueueOpts{
		RepoID: repo.ID, CommitID: commit.ID, GitRef: commit.SHA, Branch: "main", Agent: "test",
	})
	require.NoError(t, err)
	_, err = db.ClaimJob("mcp-worker")
	require.NoError(t, err)
	require.NoError(t, testutil.CompleteReviewFixture(db, job.ID, "test", "prompt text", "No issues found."))
	_, err = db.AddCommentToJob(job.ID, "dev", "thanks")
	require.NoError(t, err)
	_, err = db.AddComment(commit.ID, "dev", "legacy thanks")
	require.NoError(t, err)
	return job
}

func TestMCPEndpointIsOffByDefault(t *testing.T) {
	server, _ := newMCPTestServer(t, false)
	w := serveHuma(t, server, http.MethodPost, mcpserver.HTTPPath, nil)
	assert.Equal(t, http.StatusNotFound, w.Code)
}

func TestMCPPendingReviewUsesCanonicalJob(t *testing.T) {
	server, db := newMCPTestServer(t, true)
	repo, err := db.GetOrCreateRepo(t.TempDir())
	require.NoError(t, err)
	commit, err := db.GetOrCreateCommit(repo.ID, "abc123abc123abc123abc123abc123abc123abcd", "Author", "Subject", time.Now())
	require.NoError(t, err)
	job, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: repo.ID, CommitID: commit.ID, GitRef: commit.SHA, Agent: "test"})
	require.NoError(t, err)
	other, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: repo.ID, CommitID: commit.ID, GitRef: commit.SHA, Agent: "test"})
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), "UPDATE review_jobs SET job_type = '' WHERE id = ?", other.ID)
	require.NoError(t, err)

	api := httptest.NewServer(server.httpServer.Handler)
	t.Cleanup(api.Close)
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil)
	session, err := client.Connect(t.Context(), &mcp.StreamableClientTransport{Endpoint: api.URL + mcpserver.HTTPPath, DisableStandaloneSSE: true}, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = session.Close() })
	call := func(args map[string]any) map[string]any {
		t.Helper()
		result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "roborev_get_review", Arguments: args})
		require.NoError(t, err)
		require.False(t, result.IsError, "%v", result.Content)
		var out map[string]any
		require.NoError(t, json.Unmarshal([]byte(result.Content[0].(*mcp.TextContent).Text), &out))
		return out
	}
	for _, args := range []map[string]any{{"sha": commit.SHA}, {"job_id": job.ID}} {
		out := call(args)
		assert.Equal(t, "pending", out["review_state"])
		assert.EqualValues(t, job.ID, out["job_id"])
	}
}

func TestMCPEndpointServesInProcessBackend(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	server, db := newMCPTestServer(t, true)
	var activityCalls atomic.Int32
	server.agentActivityNow = func() time.Time {
		activityCalls.Add(1)
		return time.Now()
	}
	telemetryClient := &fakeTelemetryClient{enabled: true}
	server.SetTelemetry(telemetryClient)
	server.browserRuntime = &daemonapi.BrowserRuntimeInfo{Origin: "https://reviews.example", WebBasePath: "/team"}
	repoPath := filepath.ToSlash(t.TempDir())
	job := seedCompletedReview(t, db, repoPath)

	httpSrv := httptest.NewServer(server.httpServer.Handler)
	t.Cleanup(httpSrv.Close)

	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil)
	session, err := client.Connect(t.Context(), &mcp.StreamableClientTransport{
		Endpoint:             httpSrv.URL + mcpserver.HTTPPath,
		HTTPClient:           httpSrv.Client(),
		DisableStandaloneSSE: true,
	}, nil)
	require.NoError(err)
	t.Cleanup(func() { _ = session.Close() })

	call := func(name string, args map[string]any) map[string]any {
		result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: args})
		require.NoError(err)
		require.False(result.IsError, "%s returned error: %v", name, result.Content)
		text, ok := result.Content[0].(*mcp.TextContent)
		require.True(ok)
		var out map[string]any
		require.NoError(json.Unmarshal([]byte(text.Text), &out))
		return out
	}

	status := call("roborev_status", nil)
	assert.EqualValues(1, status["completed_jobs"])

	repos := call("roborev_list_repos", nil)["repos"].([]any)
	require.Len(repos, 1)
	assert.Equal(repoPath, repos[0].(map[string]any)["root_path"])

	branches := call("roborev_list_branches", map[string]any{"repo_path": repoPath})["branches"].([]any)
	require.Len(branches, 1)
	assert.Equal("main", branches[0].(map[string]any)["name"])

	jobsOut := call("roborev_list_jobs", map[string]any{"repo_path": repoPath, "status": "done"})
	jobs := jobsOut["jobs"].([]any)
	require.Len(jobs, 1)
	row := jobs[0].(map[string]any)
	assert.Equal("https://reviews.example/team/reviews/1", row["web_url"])
	assert.EqualValues(job.ID, row["id"])
	assert.Equal("pass", row["verdict"])
	assert.Equal(false, row["closed"])

	review := call("roborev_get_review", map[string]any{"job_id": job.ID})
	assert.Equal("https://reviews.example/team/reviews/1", review["web_url"])
	assert.Contains(review["output"], "No issues found")
	assert.Equal("pass", review["verdict"])
	assert.NotContains(review, "prompt")

	comments := call("roborev_list_comments", map[string]any{"job_id": job.ID})["comments"].([]any)
	require.Len(comments, 2, "job-linked and legacy commit-linked comments are merged")
	assert.Equal("thanks", comments[0].(map[string]any)["response"])
	assert.Equal("legacy thanks", comments[1].(map[string]any)["response"])

	output := call("roborev_get_job_output", map[string]any{"job_id": job.ID})
	assert.Equal("done", output["status"])
	assert.Equal(false, output["has_more"])

	missing, err := session.CallTool(t.Context(), &mcp.CallToolParams{
		Name: "roborev_get_review", Arguments: map[string]any{"job_id": 9999},
	})
	require.NoError(err)
	require.True(missing.IsError)
	var failure struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	require.NoError(json.Unmarshal([]byte(missing.Content[0].(*mcp.TextContent).Text), &failure))
	assert.Equal(mcpserver.ErrorCodeNotFound, failure.Error.Code)
	// Wall-clock wait: MCP activity reaches the recorder through TCP and SQLite work.
	require.Eventually(func() bool { return activityCalls.Load() >= 1 }, time.Second, time.Millisecond)
}

// TestMCPEndpointGivesPanelMemberItsOwnSynthesisParent reads members of two
// panel runs through the daemon's /mcp endpoint. Each must name its own run's
// parent, not the newest synthesis job in the parent-only listing.
func TestMCPEndpointGivesPanelMemberItsOwnSynthesisParent(t *testing.T) {
	server, db := newMCPTestServer(t, true)
	repo, err := db.GetOrCreateRepo(t.TempDir())
	require.NoError(t, err)
	for _, name := range []string{"older", "newer"} {
		runUUID := uuid.New()
		voter := storage.EnqueueOpts{
			RepoID: repo.ID, GitRef: "base..head-" + name, Agent: "test", JobType: storage.JobTypeRange,
			PanelRunUUID: &runUUID, PanelRole: storage.PanelRoleMember, PanelMemberName: "alpha",
		}
		trial := voter
		trial.PanelMemberName, trial.PanelMemberIndex, trial.NonVoting = "trial", 1, true
		members, _, err := db.EnqueuePanelRun([]storage.EnqueueOpts{voter, trial}, storage.EnqueueOpts{
			RepoID: repo.ID, GitRef: voter.GitRef, Agent: "test", JobType: storage.JobTypeSynthesis,
			PanelRunUUID: &runUUID, PanelRole: storage.PanelRoleSynthesis, PanelName: name,
		})
		require.NoError(t, err)
		require.Len(t, members, 2)
		for _, member := range members {
			claimed, err := db.ClaimJob("mcp-worker")
			require.NoError(t, err)
			require.Equal(t, member.ID, claimed.ID)
			require.NoError(t, testutil.CompleteReviewFixture(db, member.ID, "test", "prompt", "- High - Finding"))
		}
	}

	httpSrv := httptest.NewServer(server.httpServer.Handler)
	t.Cleanup(httpSrv.Close)
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil)
	session, err := client.Connect(t.Context(), &mcp.StreamableClientTransport{
		Endpoint: httpSrv.URL + mcpserver.HTTPPath, HTTPClient: httpSrv.Client(), DisableStandaloneSSE: true,
	}, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = session.Close() })

	type job struct {
		ID        int64     `json:"id"`
		Run       uuid.UUID `json:"panel_run_uuid"`
		Role      string    `json:"panel_role"`
		Name      string    `json:"panel_member_name"`
		NonVoting *bool     `json:"non_voting"`
	}
	list := func(args map[string]any) []job {
		t.Helper()
		result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "roborev_list_jobs", Arguments: args})
		require.NoError(t, err)
		require.False(t, result.IsError, "%v", result.Content)
		var out struct {
			Jobs []job `json:"jobs"`
		}
		require.NoError(t, json.Unmarshal([]byte(result.Content[0].(*mcp.TextContent).Text), &out))
		return out.Jobs
	}
	type reviewer struct {
		JobID     int64  `json:"job_id"`
		Name      string `json:"name"`
		Status    string `json:"status"`
		Verdict   string `json:"verdict"`
		NonVoting *bool  `json:"non_voting"`
	}
	type review struct {
		State          string     `json:"review_state"`
		Job            job        `json:"job"`
		SynthesisJobID int64      `json:"synthesis_job_id"`
		Members        []reviewer `json:"panel_members"`
	}
	get := func(id int64) review {
		t.Helper()
		result, err := session.CallTool(t.Context(), &mcp.CallToolParams{
			Name: "roborev_get_review", Arguments: map[string]any{"job_id": id},
		})
		require.NoError(t, err)
		require.False(t, result.IsError, "%v", result.Content)
		var out review
		require.NoError(t, json.Unmarshal([]byte(result.Content[0].(*mcp.TextContent).Text), &out))
		return out
	}
	parents := list(map[string]any{})
	require.Len(t, parents, 2)
	assert.Len(t, list(map[string]any{"include_panel_members": true}), 6)
	for _, parent := range parents {
		require.Equal(t, storage.PanelRoleSynthesis, parent.Role)
		jobs := list(map[string]any{"panel_run": parent.Run})
		require.Len(t, jobs, 3)
		ids := map[string]int64{}
		for _, member := range jobs {
			ids[member.Name] = member.ID
		}
		reviewers := []reviewer{
			{JobID: ids["alpha"], Name: "alpha", Status: "done", Verdict: "fail", NonVoting: new(false)},
			{JobID: ids["trial"], Name: "trial", Status: "done", Verdict: "fail", NonVoting: new(true)},
		}
		synthesis := get(parent.ID)
		assert.Equal(t, "pending", synthesis.State, "members are readable before synthesis finishes")
		assert.Equal(t, reviewers, synthesis.Members)
		assert.Zero(t, synthesis.SynthesisJobID)
		var names []string
		for _, member := range jobs {
			require.Equal(t, parent.Run, member.Run)
			if member.ID == parent.ID {
				continue
			}
			names = append(names, member.Name)
			assert.Equal(t, new(member.Name == "trial"), member.NonVoting)
			out := get(member.ID)
			assert.Equal(t, reviewers, out.Members)
			assert.Equal(t, storage.PanelRoleMember, member.Role)
			assert.Equal(t, member, out.Job)
			assert.Equal(t, parent.ID, out.SynthesisJobID)
		}
		assert.ElementsMatch(t, []string{"alpha", "trial"}, names)
	}
}

func TestMCPBackendListJobsMatchesHTTPDefaults(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	server, db := newMCPTestServer(t, true)
	seedCompletedReview(t, db, t.TempDir())

	page, err := server.mcpBackend().ListJobs(t.Context(), mcpserver.JobsQuery{})
	require.NoError(err)
	require.Len(page.Jobs, 1)
	assert.Empty(page.Jobs[0].Prompt, "list rows omit prompts")
	assert.False(page.HasMore)

	page, err = server.mcpBackend().ListJobs(t.Context(), mcpserver.JobsQuery{Limit: 1, Branch: "other"})
	require.NoError(err)
	assert.Empty(page.Jobs)
}

func TestPingAdvertisesMCPURLOnlyForEnabledTCPListeners(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	tcp := daemonapi.DaemonEndpoint{Network: "tcp", Address: "127.0.0.1:7373"}
	unix := daemonapi.DaemonEndpoint{Network: "unix", Address: "/tmp/roborev.sock"}
	assert.Equal("http://127.0.0.1:7373/mcp", mcpURLForEndpoint(true, tcp, false))
	assert.Equal("https://127.0.0.1:7373/mcp", mcpURLForEndpoint(true, tcp, true))
	assert.Empty(mcpURLForEndpoint(false, tcp, false))
	assert.Empty(mcpURLForEndpoint(true, unix, false))
	assert.Empty(mcpURLForEndpoint(true, daemonapi.DaemonEndpoint{}, false))

	server, _ := newMCPTestServer(t, true)
	server.endpointMu.Lock()
	server.endpoint = tcp
	server.endpointMu.Unlock()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/ping", nil)
	w := httptest.NewRecorder()
	server.httpServer.Handler.ServeHTTP(w, req)
	require.Equal(http.StatusOK, w.Code)
	var ping daemonapi.PingInfo
	require.NoError(json.Unmarshal(w.Body.Bytes(), &ping))
	assert.Equal("http://127.0.0.1:7373/mcp", ping.MCPURL)

	disabled, _ := newMCPTestServer(t, false)
	disabled.endpointMu.Lock()
	disabled.endpoint = tcp
	disabled.endpointMu.Unlock()
	w = httptest.NewRecorder()
	disabled.httpServer.Handler.ServeHTTP(w, req)
	require.Equal(http.StatusOK, w.Code)
	assert.NotContains(w.Body.String(), "mcp_url")
}

func TestProbeDaemonPingKeepsMCPURL(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	server, _ := newMCPTestServer(t, true)
	httpSrv := httptest.NewServer(server.httpServer.Handler)
	t.Cleanup(httpSrv.Close)
	ep, err := daemonapi.ParseEndpoint(strings.TrimPrefix(httpSrv.URL, "http://"))
	require.NoError(err)
	server.endpointMu.Lock()
	server.endpoint = ep
	server.endpointMu.Unlock()

	ping, err := daemonapi.ProbeDaemonPing(ep, 2*time.Second)
	require.NoError(err)
	assert.Equal(daemonapi.DaemonServiceName, ping.Service)
	assert.Equal(os.Getpid(), ping.PID)
	assert.Equal(httpSrv.URL+mcpserver.HTTPPath, ping.MCPURL)

	_, err = daemonapi.ProbeDaemonPing(daemonapi.DaemonEndpoint{Network: "tcp", Address: "10.0.0.1:7373"}, time.Second)
	assert.Error(err, "non-loopback addresses are refused")
}

func TestMCPBackendCommentsByCommitID(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	server, db := newMCPTestServer(t, true)
	job := seedCompletedReview(t, db, t.TempDir())
	full, err := db.GetJobByID(job.ID)
	require.NoError(err)
	require.NotNil(full.CommitID)

	comments, err := server.mcpBackend().ListComments(t.Context(), mcpserver.CommentRef{CommitID: *full.CommitID})
	require.NoError(err)
	require.Len(comments, 1, "only the legacy commit-linked comment from the seed")
	assert.Equal("legacy thanks", comments[0].Response)
}

func TestMCPBackendSearchPreservesParametersAndHint(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	server, db := newMCPTestServer(t, true)
	repo, err := db.GetOrCreateRepo("/src/example", "github.com/example/repo")
	require.NoError(err)
	now := time.Date(2026, 9, 15, 12, 0, 0, 0, time.UTC)
	server.searchNow = func() time.Time { return now }
	searcher := &recordingReviewSearcher{result: searchindex.SearchResult{
		Query: "needle", Mode: searchindex.ModeHybrid,
		Coverage: searchindex.SearchCoverage{MirrorComplete: true, VectorState: searchindex.VectorActive},
		Hits:     []searchindex.SearchHit{{JobID: 11, ReviewID: 12, RepoName: "repo", RepoPath: "/src/example"}},
	}}
	server.search = searcher

	got, err := server.mcpBackend().Search(t.Context(), mcpserver.SearchQuery{
		Query: "needle", Mode: "hybrid", Repo: repo.Identity, Branch: "Feature/Search",
		Since: "24h", Verdict: "fail", State: "open", Limit: 7,
	})
	require.NoError(err)
	params := searcher.lastParams(t)
	assert.Equal("needle", params.Query)
	assert.Equal(searchindex.ModeHybrid, params.Mode)
	assert.Equal([]int64{repo.ID}, params.RepoIDs)
	assert.Equal("Feature/Search", params.Branch)
	require.NotNil(params.Since)
	assert.Equal(now.Add(-24*time.Hour), *params.Since)
	assert.Equal("fail", params.Verdict)
	assert.Equal(searchindex.StateOpen, params.State)
	assert.Equal(7, params.Limit)
	assert.Equal([]storage.SearchHit{{
		JobID: 11, ReviewID: 12, RepoName: "repo", RepoPath: "/src/example",
	}}, got.Hits)

	searcher.result = searchindex.SearchResult{
		Query: "nil pointer", Mode: searchindex.ModeLexical,
		Coverage: searchindex.SearchCoverage{MirrorComplete: true},
	}
	got, err = server.mcpBackend().Search(t.Context(), mcpserver.SearchQuery{Query: "nil pointer", Limit: 20})
	require.NoError(err)
	assert.Equal([]storage.SearchHint{{
		Code: "every_word_required", Message: "no review contains every word; search again with fewer words",
	}}, got.Hints)
}

func TestMCPBackendSearchClassifiesRepoResolutionErrors(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	server, db := newMCPTestServer(t, true)
	server.search = &recordingReviewSearcher{}

	call := func(repo string) (*mcpserver.Error, error) {
		t.Helper()
		_, err := server.mcpBackend().Search(t.Context(), mcpserver.SearchQuery{
			Query: "needle", Repo: repo, Limit: 20,
		})
		require.Error(err)
		backendErr, ok := errors.AsType[*mcpserver.Error](err)
		require.True(ok, "expected *mcpserver.Error, got %T", err)
		return backendErr, err
	}

	// Unknown repositories keep the stable invalid-argument message.
	backendErr, _ := call("missing")
	assert.Equal(mcpserver.ErrorCodeInvalidArgument, backendErr.Code)
	assert.Equal("repository not found", backendErr.Message)

	// Repository lookup failures keep the generic private message and never
	// surface database details to the client.
	require.NoError(db.Close())
	backendErr, err := call("/src/example")
	assert.Equal(mcpserver.ErrorCodeInvalidArgument, backendErr.Code)
	assert.Equal("search request is invalid", backendErr.Message)
	assert.NotContains(err.Error(), "sql: database is closed")
}

func TestMCPBackendSearchReturnsStablePrivateErrors(t *testing.T) {
	for _, tc := range []struct {
		name     string
		err      error
		wantCode string
		wantText string
	}{
		{
			name: "embeddings unconfigured",
			err: &searchindex.ModeError{
				Status: http.StatusBadRequest, Reason: searchindex.ReasonEmbeddingsUnconfigured,
			},
			wantCode: mcpserver.ErrorCodeInvalidArgument,
			wantText: "embeddings are not configured",
		},
		{
			name: "mode unavailable",
			err: &searchindex.ModeError{
				Status: http.StatusServiceUnavailable, Reason: searchindex.ReasonSemanticUnavailable,
				Err: errors.New("provider-secret"),
			},
			wantCode: mcpserver.ErrorCodeUnavailable,
			wantText: "semantic search is unavailable",
		},
		{
			name:     "runtime",
			err:      errors.New("query needle-secret failed at https://provider.invalid"),
			wantCode: mcpserver.ErrorCodeInternal,
			wantText: "review search failed",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server, _ := newMCPTestServer(t, true)
			server.search = &recordingReviewSearcher{err: tc.err}
			_, err := server.mcpBackend().Search(t.Context(), mcpserver.SearchQuery{
				Query: "needle-secret", Mode: "semantic", State: "all", Limit: 20,
			})
			backendErr, ok := errors.AsType[*mcpserver.Error](err)
			require.True(t, ok, "expected *mcpserver.Error, got %T", err)
			assert.Equal(t, tc.wantCode, backendErr.Code)
			assert.Equal(t, tc.wantText, backendErr.Message)
			assert.NotContains(t, err.Error(), "needle-secret")
			assert.NotContains(t, err.Error(), "provider.invalid")
			assert.NotContains(t, err.Error(), "provider-secret")
		})
	}
}

func TestMCPSearchCredentialErrorsThroughBothBackends(t *testing.T) {
	for _, backend := range []string{"http", "stdio-backend"} {
		for _, tc := range []struct {
			name, mode, reason, want string
		}{
			{"missing", "semantic", "no embedding API key (env EXAMPLE_KEY is unset or empty)", "unavailable: no embedding API key"},
			{"unauthorized", "semantic", "embedding authentication rejected (401)", "unavailable: embedding authentication rejected (401)"},
			{"forbidden", "hybrid", "embedding authentication rejected (403)", "unavailable: embedding authentication rejected (403)"},
			{"unknown", "hybrid", "https://provider.invalid provider-secret", "unavailable: review search is unavailable"},
		} {
			t.Run(backend+"/"+tc.name, func(t *testing.T) {
				server, _ := newMCPTestServer(t, true)
				server.search = &recordingReviewSearcher{err: &searchindex.ModeError{
					Status: http.StatusServiceUnavailable, Reason: tc.reason,
				}}
				api := httptest.NewServer(server.httpServer.Handler)
				t.Cleanup(api.Close)
				endpoint := api.URL + mcpserver.HTTPPath
				if backend == "stdio-backend" {
					bridge := mcpserver.New(mcpserver.NewHTTPBackend(api.URL, api.Client()), "test", nil)
					httpBridge := httptest.NewServer(bridge.HTTPHandler())
					t.Cleanup(httpBridge.Close)
					endpoint = httpBridge.URL + mcpserver.HTTPPath
				}
				client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil)
				session, err := client.Connect(t.Context(), &mcp.StreamableClientTransport{
					Endpoint: endpoint, DisableStandaloneSSE: true,
				}, nil)
				require.NoError(t, err)
				t.Cleanup(func() { _ = session.Close() })
				result, err := session.CallTool(t.Context(), &mcp.CallToolParams{
					Name: "roborev_search_reviews", Arguments: map[string]any{"query": "needle", "mode": tc.mode},
				})
				require.NoError(t, err)
				require.True(t, result.IsError)
				require.Len(t, result.Content, 1)
				content, ok := result.Content[0].(*mcp.TextContent)
				require.True(t, ok)
				var failure struct {
					Error mcpserver.Error `json:"error"`
				}
				require.NoError(t, json.Unmarshal([]byte(content.Text), &failure))
				assert.Equal(t, mcpserver.ErrorCodeUnavailable, failure.Error.Code)
				assert.Equal(t, tc.want, failure.Error.Message)
			})
		}
	}
}

func TestReviewBrowserURLsInAPIResponses(t *testing.T) {
	server, db := newMCPTestServer(t, false)
	job := seedCompletedReview(t, db, filepath.ToSlash(t.TempDir()))
	require.EqualValues(t, 1, job.ID)
	for _, tc := range []struct {
		name    string
		runtime *daemonapi.BrowserRuntimeInfo
		want    string
	}{
		{name: "disabled"},
		{name: "local", runtime: &daemonapi.BrowserRuntimeInfo{Origin: "http://127.0.0.1:7400"}, want: "http://127.0.0.1:7400/reviews/1"},
		{name: "mounted", runtime: &daemonapi.BrowserRuntimeInfo{Origin: "https://reviews.example", WebBasePath: "/team"}, want: "https://reviews.example/team/reviews/1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server.browserRuntime = tc.runtime
			for _, path := range []string{"/api/jobs", "/api/jobs?id=1", "/api/review?job_id=1"} {
				w := serveHuma(t, server, http.MethodGet, path, nil)
				require.Equal(t, http.StatusOK, w.Code)
				var out map[string]any
				require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
				if jobs, ok := out["jobs"].([]any); ok {
					require.Len(t, jobs, 1)
					out = jobs[0].(map[string]any)
				}
				if tc.want == "" {
					assert.NotContains(t, out, "web_url")
				} else {
					assert.Equal(t, tc.want, out["web_url"])
				}
			}
		})
	}
}

func TestMCPWriteToolsPersistThroughBothBackends(t *testing.T) {
	for _, transport := range []string{"http", "stdio-backend"} {
		t.Run(transport, func(t *testing.T) {
			assert := assert.New(t)
			t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
			id := uuid.MustParse("00000000-0000-4000-8000-000000000001")
			state, err := json.Marshal(agenthook.Snapshot{FixSessions: map[string]agenthook.FixSession{
				"worktree": {ID: id, Agent: "codex", SessionID: "session", ExpiresAt: time.Now().Add(time.Hour)},
			}})
			require.NoError(t, err)
			require.NoError(t, os.MkdirAll(filepath.Dir(agenthook.StatePath()), 0o700))
			require.NoError(t, os.WriteFile(agenthook.StatePath(), state, 0o600))
			server, db := newMCPTestServer(t, true)
			repo := filepath.ToSlash(testutil.NewTestRepo(t).Root)
			job := seedCompletedReview(t, db, repo)
			api := httptest.NewServer(server.httpServer.Handler)
			t.Cleanup(api.Close)
			endpoint := api.URL + mcpserver.HTTPPath
			if transport == "stdio-backend" {
				bridge := mcpserver.New(mcpserver.NewHTTPBackend(api.URL, api.Client()), "test", nil)
				httpBridge := httptest.NewServer(bridge.HTTPHandler())
				t.Cleanup(httpBridge.Close)
				endpoint = httpBridge.URL + mcpserver.HTTPPath
			}
			client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil)
			session, err := client.Connect(t.Context(), &mcp.StreamableClientTransport{Endpoint: endpoint, DisableStandaloneSSE: true}, nil)
			require.NoError(t, err)
			t.Cleanup(func() { _ = session.Close() })
			call := func(name string, args map[string]any) {
				result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: args})
				require.NoError(t, err)
				require.False(t, result.IsError, "%s: %v", name, result.Content[0].(*mcp.TextContent).Text)
			}
			call("roborev_add_comment", map[string]any{"job_id": job.ID, "commenter": "agent", "comment": "Verified the fix."})
			comments, err := db.GetCommentsForJob(job.ID)
			require.NoError(t, err)
			require.NotEmpty(t, comments)
			assert.Equal("Verified the fix.", comments[len(comments)-1].Response)
			call("roborev_close_review", map[string]any{"job_id": job.ID})
			review, err := db.GetReviewByJobID(job.ID)
			require.NoError(t, err)
			assert.True(review.Closed)
			until := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
			call("roborev_snooze", map[string]any{"repo_path": repo, "worktree_path": repo, "branch": "main", "enabled": true, "snoozed_until": until.Format(time.RFC3339)})
			snoozes, err := db.ListActiveAgentHookSnoozes(time.Now())
			require.NoError(t, err)
			require.Len(t, snoozes, 1)
			assert.Equal(until, snoozes[0].SnoozedUntil)
			call("roborev_snooze", map[string]any{"repo_path": repo, "worktree_path": repo, "branch": "main", "enabled": false})
			snoozes, err = db.ListActiveAgentHookSnoozes(time.Now())
			require.NoError(t, err)
			assert.Empty(snoozes)
			call("roborev_complete_fix", map[string]any{"fix_session_id": id.String()})
			persisted, err := os.ReadFile(agenthook.StatePath())
			require.NoError(t, err)
			var snapshot agenthook.Snapshot
			require.NoError(t, json.Unmarshal(persisted, &snapshot))
			assert.Empty(snapshot.FixSessions)
		})
	}
}

func TestMCPSearchReportsAmbiguousRepoPathsThroughBothBackends(t *testing.T) {
	for _, transport := range []string{"http", "stdio-backend"} {
		t.Run(transport, func(t *testing.T) {
			assert := assert.New(t)
			server, db := newMCPTestServer(t, true)
			searcher := &recordingReviewSearcher{}
			server.search = searcher
			var paths []string
			for _, checkout := range []string{"first", "second"} {
				repo, err := db.GetOrCreateRepo(filepath.Join(t.TempDir(), checkout))
				require.NoError(t, err)
				_, err = db.RenameRepo(repo.RootPath, "widgets")
				require.NoError(t, err)
				paths = append(paths, repo.RootPath)
			}
			slices.Sort(paths)
			api := httptest.NewServer(server.httpServer.Handler)
			t.Cleanup(api.Close)
			endpoint := api.URL + mcpserver.HTTPPath
			if transport == "stdio-backend" {
				bridge := mcpserver.New(mcpserver.NewHTTPBackend(api.URL, api.Client()), "test", nil)
				httpBridge := httptest.NewServer(bridge.HTTPHandler())
				t.Cleanup(httpBridge.Close)
				endpoint = httpBridge.URL + mcpserver.HTTPPath
			}
			client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil)
			session, err := client.Connect(t.Context(), &mcp.StreamableClientTransport{Endpoint: endpoint, DisableStandaloneSSE: true}, nil)
			require.NoError(t, err)
			t.Cleanup(func() { _ = session.Close() })

			result, err := session.CallTool(t.Context(), &mcp.CallToolParams{
				Name: "roborev_search_reviews", Arguments: map[string]any{"query": "needle", "repo": "widgets"},
			})
			require.NoError(t, err)
			require.True(t, result.IsError)
			var failure struct {
				Error struct {
					Code    string `json:"code"`
					Message string `json:"message"`
				} `json:"error"`
			}
			require.NoError(t, json.Unmarshal([]byte(result.Content[0].(*mcp.TextContent).Text), &failure))
			assert.Equal(mcpserver.ErrorCodeInvalidArgument, failure.Error.Code)
			ambiguity := &storage.AmbiguousRepoNameError{Name: "widgets", Paths: paths}
			want := mcpserver.NewError(mcpserver.ErrorCodeInvalidArgument, ambiguity.Error())
			assert.Equal(want.Error(), failure.Error.Message)
			assert.Empty(searcher.params)
		})
	}
}

func TestMCPJobRepoPaths(t *testing.T) {
	repo := testutil.NewTestRepoWithCommit(t)
	registeredRoot, err := gitrepo.MainRoot(t.Context(), repo.Root)
	require.NoError(t, err)
	sub := filepath.Join(repo.Root, "sub")
	require.NoError(t, os.Mkdir(sub, 0o755))
	// A stored checkout has Git's resolved path, even under a symlinked temp directory.
	nested := filepath.Join(registeredRoot, "nested")
	require.NoError(t, os.Mkdir(nested, 0o755))
	missing := []string{filepath.Join(repo.Root, "missing")}
	link := filepath.Join(registeredRoot, "link")
	outside := t.TempDir()
	if err := os.Symlink(outside, link); err == nil {
		parent, err := os.Stat(link + "/..")
		require.NoError(t, err)
		target, err := os.Stat(filepath.Dir(outside))
		require.NoError(t, err)
		if os.SameFile(parent, target) {
			missing = append(missing, link+"/..")
		}
	}
	conflicts := []string{nested}
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(nested, alias); err == nil {
		conflicts = append(conflicts, alias)
	}
	const synced = "github.com/org/synced"
	// The daemon runs inside a registered repository that relative paths must not reach.
	t.Chdir(repo.Root)
	for _, transport := range []string{"http", "stdio-backend"} {
		t.Run(transport, func(t *testing.T) {
			server, db := newMCPTestServer(t, true)
			job := seedCompletedReview(t, db, registeredRoot)
			_, err := db.GetOrCreateRepo(nested)
			require.NoError(t, err)
			syncedID, err := pgsync.GetOrCreateRepoByIdentity(db, synced, "")
			require.NoError(t, err)
			seed, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: syncedID, GitRef: "HEAD", Branch: "stored", Agent: "test"})
			require.NoError(t, err)
			want := map[string]int64{registeredRoot: job.ID, synced: seed.ID}
			api := httptest.NewServer(server.httpServer.Handler)
			t.Cleanup(api.Close)
			endpoint := api.URL + mcpserver.HTTPPath
			if transport == "stdio-backend" {
				bridge := mcpserver.New(mcpserver.NewHTTPBackend(api.URL, api.Client()), "test", nil)
				httpBridge := httptest.NewServer(bridge.HTTPHandler())
				t.Cleanup(httpBridge.Close)
				endpoint = httpBridge.URL + mcpserver.HTTPPath
			}
			client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil)
			session, err := client.Connect(t.Context(), &mcp.StreamableClientTransport{Endpoint: endpoint, DisableStandaloneSSE: true}, nil)
			require.NoError(t, err)
			t.Cleanup(func() { _ = session.Close() })

			list := func(tool, path string) *mcp.CallToolResult {
				t.Helper()
				result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: tool, Arguments: map[string]any{"repo_path": path}})
				require.NoError(t, err)
				return result
			}
			for _, tool := range []string{"roborev_list_jobs", "roborev_list_branches"} {
				for _, path := range conflicts {
					conflict := list(tool, path)
					require.True(t, conflict.IsError)
					message := conflict.Content[0].(*mcp.TextContent).Text
					assert.Contains(t, message, mcpserver.ErrorCodeInvalidArgument)
					assert.Contains(t, message, "inside registered repository")
				}
				for _, path := range missing {
					failure := list(tool, path)
					assert.True(t, failure.IsError, "%s %q", tool, path)
					assert.Contains(t, failure.Content[0].(*mcp.TextContent).Text, mcpserver.ErrorCodeNotFound)
				}
			}
			if transport == "http" {
				for _, tool := range []string{"roborev_list_jobs", "roborev_list_branches"} {
					for _, path := range []string{".", "sub"} {
						failure := list(tool, path)
						if !assert.True(t, failure.IsError, "%s %q", tool, path) {
							continue
						}
						assert.Contains(t, failure.Content[0].(*mcp.TextContent).Text, mcpserver.ErrorCodeInvalidArgument)
					}
				}
				padded := list("roborev_list_branches", " "+repo.Root+"\n")
				assert.False(t, padded.IsError, padded.Content)
				all, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "roborev_list_jobs"})
				require.NoError(t, err)
				require.False(t, all.IsError, all.Content)
				var every struct {
					Jobs []storage.ReviewJob `json:"jobs"`
				}
				require.NoError(t, json.Unmarshal([]byte(all.Content[0].(*mcp.TextContent).Text), &every))
				assert.Len(t, every.Jobs, 2)
			}
			for path, id := range want {
				if transport == "stdio-backend" && path != registeredRoot {
					continue
				}
				branches := list("roborev_list_branches", path)
				require.False(t, branches.IsError, "list branches for %q", path)
				branch := "main"
				if id != job.ID {
					branch = "stored"
				}
				var got struct {
					Branches []listing.BranchWithCount `json:"branches"`
				}
				require.NoError(t, json.Unmarshal([]byte(branches.Content[0].(*mcp.TextContent).Text), &got))
				assert.Equal(t, []listing.BranchWithCount{{Name: branch, Count: 1}}, got.Branches)
				result := list("roborev_list_jobs", path)
				require.False(t, result.IsError, result.Content)
				var out struct {
					Jobs []storage.ReviewJob `json:"jobs"`
				}
				require.NoError(t, json.Unmarshal([]byte(result.Content[0].(*mcp.TextContent).Text), &out))
				require.Len(t, out.Jobs, 1)
				assert.Equal(t, id, out.Jobs[0].ID)
			}
		})
	}
}

func TestMCPBackendsFindRepoWithoutReviewHistory(t *testing.T) {
	server, db := newMCPTestServer(t, true)
	repo, err := db.GetOrCreateRepo(t.TempDir())
	require.NoError(t, err)
	api := httptest.NewServer(server.httpServer.Handler)
	t.Cleanup(api.Close)
	_, err = db.ExecContext(t.Context(), "ALTER TABLE reviews RENAME TO unavailable_reviews")
	require.NoError(t, err)

	for _, backend := range []mcpserver.Backend{
		mcpBackend{server: server}, mcpserver.NewHTTPBackend(api.URL, api.Client()),
	} {
		found, err := backend.GetRepo(t.Context(), repo.RootPath)
		require.NoError(t, err)
		assert.Equal(t, repo.RootPath, found.RootPath)
	}
}
