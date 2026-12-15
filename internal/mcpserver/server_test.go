package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
	"uuid"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
)

type fakeBackend struct {
	Backend
	statusFn       func(context.Context) (*storage.DaemonStatus, error)
	listReposFn    func(context.Context, ReposQuery) ([]storage.RepoWithCount, error)
	listBranchesFn func(context.Context, string) ([]storage.BranchWithCount, error)
	listJobsFn     func(context.Context, JobsQuery) (JobsPage, error)
	getReviewFn    func(context.Context, ReviewRef) (*storage.Review, error)
	listCommentsFn func(context.Context, CommentRef) ([]storage.Response, error)
	getJobOutputFn func(context.Context, int64) (JobOutput, error)
	searchFn       func(context.Context, SearchQuery) (storage.SearchResponse, error)
}

func (f *fakeBackend) Status(ctx context.Context) (*storage.DaemonStatus, error) {
	if f.statusFn == nil {
		return &storage.DaemonStatus{}, nil
	}
	return f.statusFn(ctx)
}

func (f *fakeBackend) ListRepos(ctx context.Context, q ReposQuery) ([]storage.RepoWithCount, error) {
	if f.listReposFn == nil {
		return nil, nil
	}
	return f.listReposFn(ctx, q)
}

func (f *fakeBackend) ListBranches(ctx context.Context, repoPath string) ([]storage.BranchWithCount, error) {
	if f.listBranchesFn == nil {
		return nil, nil
	}
	return f.listBranchesFn(ctx, repoPath)
}

func (f *fakeBackend) ListJobs(ctx context.Context, q JobsQuery) (JobsPage, error) {
	if f.listJobsFn == nil {
		return JobsPage{}, nil
	}
	return f.listJobsFn(ctx, q)
}

func (f *fakeBackend) GetReview(ctx context.Context, ref ReviewRef) (*storage.Review, error) {
	if f.getReviewFn == nil {
		return nil, NewError(ErrorCodeNotFound, "review not found")
	}
	return f.getReviewFn(ctx, ref)
}

func (f *fakeBackend) ListComments(ctx context.Context, ref CommentRef) ([]storage.Response, error) {
	if f.listCommentsFn == nil {
		return nil, nil
	}
	return f.listCommentsFn(ctx, ref)
}

func (f *fakeBackend) GetJobOutput(ctx context.Context, jobID int64) (JobOutput, error) {
	if f.getJobOutputFn == nil {
		return JobOutput{}, nil
	}
	return f.getJobOutputFn(ctx, jobID)
}

func (f *fakeBackend) Search(ctx context.Context, query SearchQuery) (storage.SearchResponse, error) {
	if f.searchFn == nil {
		return storage.SearchResponse{}, nil
	}
	return f.searchFn(ctx, query)
}

// connectSession runs the server over an in-memory transport and returns a
// connected client session.
func connectSession(t *testing.T, backend Backend) *mcp.ClientSession {
	t.Helper()
	return connectServer(t, New(backend, "test", nil))
}

func connectServer(t *testing.T, server *Server) *mcp.ClientSession {
	t.Helper()
	clientTransport, serverTransport := mcp.NewInMemoryTransports()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- server.Run(ctx, serverTransport) }()

	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0"}, nil)
	session, err := client.Connect(ctx, clientTransport, nil)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = session.Close()
		cancel()
		<-done
	})
	return session
}

func TestActivityDoesNotDelayTools(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		calls := 0
		release := make(chan struct{})
		server := New(&fakeBackend{}, "test", func(context.Context) {
			calls++
			<-release
		})
		session := connectServer(t, server)
		_, err := session.ListTools(t.Context(), nil)
		require.NoError(t, err)
		synctest.Wait()
		assert.Zero(t, calls)
		result := callTool(t, session, "roborev_status", nil)
		require.False(t, result.IsError)
		synctest.Wait()
		assert.Equal(t, 1, calls)
		close(release)
	})
}

func callTool(t *testing.T, session *mcp.ClientSession, name string, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: args})
	require.NoError(t, err)
	return result
}

func decodeText(t *testing.T, result *mcp.CallToolResult, out any) {
	t.Helper()
	require.NotEmpty(t, result.Content)
	text, ok := result.Content[0].(*mcp.TextContent)
	require.True(t, ok, "expected text content, got %T", result.Content[0])
	require.NoError(t, json.Unmarshal([]byte(text.Text), out))
}

// toolCatalogBudget is a coarse guard against runaway growth of the tool
// list, not a tight limit. Harnesses such as Claude Code and Codex now defer
// MCP tool schemas and load each one only when a tool is used, so the full
// catalog is no longer sent with every request. Clients that still load it
// up front pay for all of it, so some limit stays.
const toolCatalogBudget = 30_000

func toolCatalogJSONSize(t *testing.T, value any) int {
	t.Helper()
	var data strings.Builder
	encoder := json.NewEncoder(&data)
	encoder.SetEscapeHTML(false) // Match the SDK's JSON-RPC encoding.
	require.NoError(t, encoder.Encode(value))
	return data.Len() - 1 // Exclude Encoder.Encode's trailing newline.
}

func checkToolCatalogBudget(t *testing.T, result *mcp.ListToolsResult) error {
	t.Helper()
	require.Empty(t, result.NextCursor, "budget must cover the complete catalog")
	size := toolCatalogJSONSize(t, result)
	if size <= toolCatalogBudget {
		return nil
	}
	var breakdown strings.Builder
	for _, tool := range result.Tools {
		fmt.Fprintf(&breakdown, "\n%s: %d bytes", tool.Name, toolCatalogJSONSize(t, tool))
	}
	return fmt.Errorf("tool catalog: %d bytes exceeds budget of %d bytes%s", size, toolCatalogBudget, breakdown.String())
}

func TestRegisteredToolsAndGuidance(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	session := connectSession(t, &fakeBackend{})

	tools, err := session.ListTools(t.Context(), nil)
	require.NoError(err)
	require.NoError(checkToolCatalogBudget(t, tools))
	var names []string
	for _, tool := range tools.Tools {
		assert.Regexp(`^[a-zA-Z0-9_-]{1,64}$`, "mcp_"+serverImplementation("test").Name+"_"+tool.Name)
		names = append(names, tool.Name)
	}
	slices.Sort(names)
	assert.Equal([]string{
		"roborev_add_comment",
		"roborev_close_review",
		"roborev_complete_fix",
		"roborev_get_job_output",
		"roborev_get_review",
		"roborev_list_branches",
		"roborev_list_comments",
		"roborev_list_jobs",
		"roborev_list_repos",
		"roborev_search_reviews",
		"roborev_skills",
		"roborev_snooze",
		"roborev_status",
	}, names)
	var searchTool *mcp.Tool
	for _, tool := range tools.Tools {
		if tool.Name == "roborev_search_reviews" {
			searchTool = tool
			break
		}
	}
	require.NotNil(searchTool)
	assert.Contains(searchTool.Description, "auto")
	assert.Contains(searchTool.Description, "lexical")
	assert.Contains(searchTool.Description, "semantic")

	inputSchema, ok := searchTool.InputSchema.(map[string]any)
	require.True(ok, "input schema type: %T", searchTool.InputSchema)
	inputProperties, ok := inputSchema["properties"].(map[string]any)
	require.True(ok)
	assert.ElementsMatch([]string{"query", "mode", "repo", "branch", "since", "verdict", "state", "limit"},
		mapKeys(inputProperties))
	required, ok := inputSchema["required"].([]any)
	require.True(ok, "required schema type: %T", inputSchema["required"])
	assert.Contains(required, "query")
	querySchema, ok := inputProperties["query"].(map[string]any)
	require.True(ok)
	assert.InDelta(float64(1), querySchema["minLength"], 0)
	assert.InDelta(float64(2000), querySchema["maxLength"], 0)
	modeSchema, ok := inputProperties["mode"].(map[string]any)
	require.True(ok)
	assert.ElementsMatch([]any{"auto", "lexical", "hybrid", "semantic"}, modeSchema["enum"])
	assert.Equal("auto", modeSchema["default"])
	stateSchema, ok := inputProperties["state"].(map[string]any)
	require.True(ok)
	assert.ElementsMatch([]any{"all", "open", "closed"}, stateSchema["enum"])
	assert.Equal("all", stateSchema["default"])
	verdictSchema, ok := inputProperties["verdict"].(map[string]any)
	require.True(ok)
	assert.ElementsMatch([]any{"pass", "fail"}, verdictSchema["enum"])
	limitSchema, ok := inputProperties["limit"].(map[string]any)
	require.True(ok)
	assert.InDelta(float64(1), limitSchema["minimum"], 0)
	assert.InDelta(float64(100), limitSchema["maximum"], 0)
	assert.InDelta(float64(20), limitSchema["default"], 0)
	outputSchema, ok := searchTool.OutputSchema.(map[string]any)
	require.True(ok, "output schema type: %T", searchTool.OutputSchema)
	outputRequired, ok := outputSchema["required"].([]any)
	require.True(ok, "output required type: %T", outputSchema["required"])
	assert.ElementsMatch([]any{"query", "mode", "degraded", "bounded", "partial", "coverage", "hits"},
		outputRequired)
	outputProperties, ok := outputSchema["properties"].(map[string]any)
	require.True(ok)
	assert.Contains(outputProperties, "coverage")
	assert.Contains(outputProperties, "hits")

	resources, err := session.ListResources(t.Context(), nil)
	require.NoError(err)
	require.Len(resources.Resources, 1)
	assert.Equal(guidanceResourceURI, resources.Resources[0].URI)
	read, err := session.ReadResource(t.Context(), &mcp.ReadResourceParams{URI: guidanceResourceURI})
	require.NoError(err)
	require.Len(read.Contents, 1)
	assert.Contains(read.Contents[0].Text, "roborev_get_review")
	assert.Contains(read.Contents[0].Text, "roborev_search_reviews")
	assert.Contains(read.Contents[0].Text, "returned `job_id`")
	assert.Contains(read.Contents[0].Text, "only when needed")
	assert.Contains(read.Contents[0].Text, "`partial` means")
	assert.Contains(read.Contents[0].Text, "`bounded` means")
	assert.Contains(read.Contents[0].Text, "`degraded` means")

	_, err = session.ReadResource(t.Context(), &mcp.ReadResourceParams{URI: "roborev://mcp/missing"})
	assert.Error(err)
}

func mapKeys(values map[string]any) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	return keys
}

func TestMCPSearchAppliesDefaultsAndPreservesResponse(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	var got SearchQuery
	backend := &fakeBackend{searchFn: func(_ context.Context, query SearchQuery) (storage.SearchResponse, error) {
		got = query
		return storage.SearchResponse{
			Query: query.Query, Mode: "lexical", Hits: nil,
			Coverage: storage.SearchCoverage{MirrorComplete: true},
			Hints: []storage.SearchHint{{
				Code: "every_word_required", Message: "no review contains every word; search again with fewer words",
			}},
		}, nil
	}}
	session := connectSession(t, backend)

	result := callTool(t, session, "roborev_search_reviews", map[string]any{"query": "  nil pointer  "})
	require.False(result.IsError)
	assert.Equal(SearchQuery{Query: "nil pointer", Mode: "auto", State: "all", Limit: 20}, got)
	var out storage.SearchResponse
	decodeText(t, result, &out)
	require.NotNil(result.StructuredContent)
	structuredJSON, err := json.Marshal(result.StructuredContent)
	require.NoError(err)
	var structuredOut storage.SearchResponse
	require.NoError(json.Unmarshal(structuredJSON, &structuredOut))
	assert.Equal(out, structuredOut)
	assert.Equal("nil pointer", out.Query)
	assert.Equal("lexical", out.Mode)
	assert.NotNil(out.Hits)
	assert.Empty(out.Hits)
	assert.Equal([]storage.SearchHint{{
		Code: "every_word_required", Message: "no review contains every word; search again with fewer words",
	}}, out.Hints)
}

func TestMCPSearchPreservesExactFilters(t *testing.T) {
	var got SearchQuery
	backend := &fakeBackend{searchFn: func(_ context.Context, query SearchQuery) (storage.SearchResponse, error) {
		got = query
		return storage.SearchResponse{Hits: []storage.SearchHit{}}, nil
	}}
	session := connectSession(t, backend)

	result := callTool(t, session, "roborev_search_reviews", map[string]any{
		"query": "needle", "mode": "hybrid", "repo": " repo/name ",
		"branch": " Feature/Search ", "since": "24h", "verdict": "fail",
		"state": "closed", "limit": 7,
	})
	require.False(t, result.IsError)
	assert.Equal(t, SearchQuery{
		Query: "needle", Mode: "hybrid", Repo: "repo/name", Branch: " Feature/Search ",
		Since: "24h", Verdict: "fail", State: "closed", Limit: 7,
	}, got)
}

func TestMCPSearchValidatesBeforeBackend(t *testing.T) {
	tests := []struct {
		name    string
		args    map[string]any
		message string
	}{
		{name: "blank query", args: map[string]any{"query": " \t"}, message: "query is required"},
		{name: "query rune limit", args: map[string]any{"query": strings.Repeat("界", 2001)}, message: "query must be at most 2000 UTF-8 runes"},
		{name: "mode", args: map[string]any{"query": "needle", "mode": "dense"}, message: "mode must be auto, lexical, hybrid, or semantic"},
		{name: "state", args: map[string]any{"query": "needle", "state": "active"}, message: "state must be all, open, or closed"},
		{name: "verdict", args: map[string]any{"query": "needle", "verdict": "maybe"}, message: "verdict must be pass or fail"},
		{name: "since", args: map[string]any{"query": "needle", "since": "yesterday"}, message: "since must be a positive Go duration or RFC3339 timestamp"},
		{name: "negative since", args: map[string]any{"query": "needle", "since": "-1h"}, message: "since must be a positive Go duration or RFC3339 timestamp"},
		{name: "zero limit", args: map[string]any{"query": "needle", "limit": 0}, message: "limit must be between 1 and 100"},
		{name: "negative limit", args: map[string]any{"query": "needle", "limit": -1}, message: "limit must be between 1 and 100"},
		{name: "large limit", args: map[string]any{"query": "needle", "limit": 101}, message: "limit must be between 1 and 100"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			backend := &fakeBackend{searchFn: func(_ context.Context, _ SearchQuery) (storage.SearchResponse, error) {
				calls++
				return storage.SearchResponse{}, nil
			}}
			result := callTool(t, connectSession(t, backend), "roborev_search_reviews", tc.args)
			require.True(t, result.IsError)
			var failure toolErrorOutput
			decodeText(t, result, &failure)
			assert.Equal(t, ErrorCodeInvalidArgument, failure.Error.Code)
			assert.Contains(t, failure.Error.Message, tc.message)
			assert.Zero(t, calls)
		})
	}
}

func TestMCPSearchReturnsStablePrivateErrors(t *testing.T) {
	tests := []struct {
		name     string
		err      error
		wantCode string
		wantText string
	}{
		{
			name:     "explicit unavailable",
			err:      NewError(ErrorCodeUnavailable, "semantic search is unavailable"),
			wantCode: ErrorCodeUnavailable,
			wantText: "unavailable: semantic search is unavailable",
		},
		{
			name:     "unexpected backend",
			err:      errors.New("needle-secret https://daemon.invalid provider-secret"),
			wantCode: ErrorCodeInternal,
			wantText: "internal: review search failed",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			backend := &fakeBackend{searchFn: func(_ context.Context, _ SearchQuery) (storage.SearchResponse, error) {
				return storage.SearchResponse{}, tc.err
			}}
			result := callTool(t, connectSession(t, backend), "roborev_search_reviews", map[string]any{"query": "needle-secret", "mode": "semantic"})
			require.True(t, result.IsError)
			var failure toolErrorOutput
			decodeText(t, result, &failure)
			assert.Equal(t, tc.wantCode, failure.Error.Code)
			assert.Equal(t, tc.wantText, failure.Error.Message)
			encoded := result.Content[0].(*mcp.TextContent).Text
			assert.NotContains(t, encoded, "needle-secret")
			assert.NotContains(t, encoded, "daemon.invalid")
			assert.NotContains(t, encoded, "provider-secret")
		})
	}
}

func TestListJobsAppliesLimitsAndTrimsRows(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	closed := true
	verdict := "F"
	var got JobsQuery
	backend := &fakeBackend{listJobsFn: func(_ context.Context, q JobsQuery) (JobsPage, error) {
		got = q
		next := "cursor-2"
		return JobsPage{
			Jobs: []storage.ReviewJob{{
				ID:            7,
				RepoPath:      "/repo",
				GitRef:        "abc123",
				Branch:        "main",
				Agent:         "codex",
				JobType:       storage.JobTypeReview,
				Status:        storage.JobStatusDone,
				Prompt:        "must not leak",
				Verdict:       &verdict,
				Closed:        &closed,
				FindingCounts: &storage.FindingCounts{High: 1},
				EnqueuedAt:    time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
			}},
			HasMore:    true,
			NextCursor: next,
		}, nil
	}}
	session := connectSession(t, backend)

	result := callTool(t, session, "roborev_list_jobs", map[string]any{
		"repo_path": " /repo ", "branch": "main", "closed": false, "limit": 5000,
	})
	require.False(result.IsError)
	assert.Equal("/repo", got.RepoPath)
	assert.Equal("main", got.Branch)
	require.NotNil(got.Closed)
	assert.False(*got.Closed)
	assert.Equal(maxJobLimit, got.Limit)

	var out listJobsOutput
	decodeText(t, result, &out)
	require.Len(out.Jobs, 1)
	row := out.Jobs[0]
	assert.Equal(int64(7), row.ID)
	assert.Equal("fail", row.Verdict)
	assert.Equal("done", row.Status)
	require.NotNil(row.FindingCounts)
	assert.Equal(1, row.FindingCounts.High)
	assert.True(out.HasMore)
	assert.Equal("cursor-2", out.NextCursor)

	text := result.Content[0].(*mcp.TextContent).Text
	assert.NotContains(text, "must not leak")
	assert.NotContains(text, "prompt")

	callTool(t, session, "roborev_list_jobs", map[string]any{})
	assert.Equal(defaultJobLimit, got.Limit)
}

func TestListJobsReportsSkipReason(t *testing.T) {
	const reason = "all changed files are excluded by exclude_patterns"
	backend := &fakeBackend{listJobsFn: func(_ context.Context, _ JobsQuery) (JobsPage, error) {
		return JobsPage{Jobs: []storage.ReviewJob{{
			ID: 1, GitRef: "abc123", Agent: "test", JobType: storage.JobTypeReview,
			Status: storage.JobStatusSkipped, SkipReason: reason,
		}}}, nil
	}}

	result := callTool(t, connectSession(t, backend), "roborev_list_jobs", map[string]any{"status": "skipped"})
	require.False(t, result.IsError)
	var out listJobsOutput
	decodeText(t, result, &out)
	require.Len(t, out.Jobs, 1)
	assert.Equal(t, "skipped", out.Jobs[0].Status)
	assert.Equal(t, reason, out.Jobs[0].SkipReason)
	assert.Empty(t, out.Jobs[0].Verdict)
}

func TestGetReviewPending(t *testing.T) {
	backend := &fakeBackend{
		listJobsFn: func(context.Context, JobsQuery) (JobsPage, error) {
			return JobsPage{Jobs: []storage.ReviewJob{{ID: 9, JobType: storage.JobTypeReview, Status: storage.JobStatusQueued, WebURL: "https://example.com/reviews/9"}}}, nil
		},
	}
	result := callTool(t, connectSession(t, backend), "roborev_get_review", map[string]any{"sha": "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef"})
	require.False(t, result.IsError)
	var out map[string]any
	decodeText(t, result, &out)
	assert.Equal(t, "pending", out["review_state"])
	assert.Equal(t, float64(9), out["job_id"])
	assert.Equal(t, "queued", out["job"].(map[string]any)["status"])
	assert.Equal(t, "https://example.com/reviews/9", out["web_url"])
	for _, key := range []string{"id", "created_at", "closed"} {
		assert.NotContains(t, out, key)
	}
}

func TestGetReviewUnavailableStates(t *testing.T) {
	tests := []struct {
		name      string
		args      map[string]any
		jobs      []storage.ReviewJob
		lookupErr error
		state     string
	}{
		{"running by ID", map[string]any{"job_id": 9}, []storage.ReviewJob{{ID: 9, JobType: storage.JobTypeReview, Status: storage.JobStatusRunning}}, nil, "pending"},
		{"no job by SHA", map[string]any{"sha": "deadbeef"}, nil, nil, "not_queued"},
		{"fix by SHA", map[string]any{"sha": "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef"}, []storage.ReviewJob{{JobType: storage.JobTypeFix, Status: storage.JobStatusQueued}}, nil, "not_queued"},
		{"no job by ID", map[string]any{"job_id": 9}, nil, nil, ""},
		{"fix by ID", map[string]any{"job_id": 9}, []storage.ReviewJob{{ID: 9, JobType: storage.JobTypeFix, Status: storage.JobStatusQueued}}, nil, ""},
		{"task by ID", map[string]any{"job_id": 9}, []storage.ReviewJob{{ID: 9, JobType: storage.JobTypeTask, Status: storage.JobStatusQueued}}, nil, ""},
		{"failed", map[string]any{"job_id": 9}, []storage.ReviewJob{{ID: 9, JobType: storage.JobTypeReview, Status: storage.JobStatusFailed, Error: "agent failed"}}, nil, "failed"},
		{"canceled", map[string]any{"job_id": 9}, []storage.ReviewJob{{ID: 9, JobType: storage.JobTypeReview, Status: storage.JobStatusCanceled}}, nil, "canceled"},
		{"skipped by SHA", map[string]any{"sha": "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef"}, []storage.ReviewJob{{ID: 9, JobType: storage.JobTypeReview, Status: storage.JobStatusSkipped, SkipReason: "no matching files"}}, nil, "skipped"},
		{"lookup denied", map[string]any{"sha": "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef"}, nil, NewError(ErrorCodeUnavailable, "denied"), ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			backend := &fakeBackend{listJobsFn: func(context.Context, JobsQuery) (JobsPage, error) {
				return JobsPage{Jobs: tt.jobs}, tt.lookupErr
			}}
			result := callTool(t, connectSession(t, backend), "roborev_get_review", tt.args)
			if tt.state == "" {
				require.True(t, result.IsError)
				var failure toolErrorOutput
				decodeText(t, result, &failure)
				if tt.lookupErr != nil {
					assert.Equal(t, ErrorCodeUnavailable, failure.Error.Code)
				} else {
					assert.Equal(t, ErrorCodeNotFound, failure.Error.Code)
				}
				return
			}
			require.False(t, result.IsError)
			var out map[string]any
			decodeText(t, result, &out)
			assert.Equal(t, tt.state, out["review_state"])
			assert.NotEmpty(t, out["note"])
			if tt.state == "not_queued" {
				assert.Equal(t, "No review job matches this exact reference. If it's an abbreviated commit ID, call again with the full SHA.", out["note"])
			}
			assert.NotContains(t, out["note"], "Agent Hook")
			assert.Equal(t, "", out["output"])
			for _, key := range []string{"id", "created_at", "closed", "web_url"} {
				assert.NotContains(t, out, key)
			}
			if tt.state == "pending" {
				assert.Equal(t, float64(9), out["job_id"])
				assert.Equal(t, "running", out["job"].(map[string]any)["status"])
			}
			if tt.state == "failed" || tt.state == "canceled" || tt.state == "skipped" {
				assert.Equal(t, float64(9), out["job_id"])
				job := out["job"].(map[string]any)
				assert.Equal(t, tt.state, job["status"])
				assert.Contains(t, out["note"], "no review")
				assert.Contains(t, out["note"], "job.error")
				assert.Contains(t, out["note"], "job.skip_reason")
				if tt.state == "failed" {
					assert.Equal(t, "agent failed", job["error"])
				}
				if tt.state == "skipped" {
					assert.Equal(t, "no matching files", job["skip_reason"])
				}
			}
		})
	}
}

func TestGetReviewFinishesDuringLookup(t *testing.T) {
	calls := 0
	created := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	backend := &fakeBackend{
		getReviewFn: func(context.Context, ReviewRef) (*storage.Review, error) {
			calls++
			if calls == 1 {
				return nil, NewError(ErrorCodeNotFound, "review not found")
			}
			return &storage.Review{ID: 3, JobID: 9, CreatedAt: created, Output: "done"}, nil
		},
		listJobsFn: func(context.Context, JobsQuery) (JobsPage, error) {
			return JobsPage{Jobs: []storage.ReviewJob{{ID: 9, JobType: storage.JobTypeReview, Status: storage.JobStatusDone}}}, nil
		},
	}
	result := callTool(t, connectSession(t, backend), "roborev_get_review", map[string]any{"job_id": 9})
	require.False(t, result.IsError)
	var out map[string]any
	decodeText(t, result, &out)
	assert.Equal(t, 2, calls)
	assert.Equal(t, float64(3), out["id"])
	assert.Equal(t, created.Format(time.RFC3339), out["created_at"])
	assert.Equal(t, false, out["closed"])
	assert.Equal(t, "done", out["output"])
	assert.Equal(t, "", out["agent"])
	assert.NotContains(t, out, "review_state")
}

func TestGetReviewKeepsEmptyFields(t *testing.T) {
	backend := &fakeBackend{getReviewFn: func(context.Context, ReviewRef) (*storage.Review, error) {
		return &storage.Review{ID: 3, JobID: 9}, nil
	}}
	result := callTool(t, connectSession(t, backend), "roborev_get_review", map[string]any{"job_id": 9})
	require.False(t, result.IsError)
	var out map[string]any
	decodeText(t, result, &out)
	assert.Equal(t, "", out["agent"])
	assert.Equal(t, "", out["output"])
}

func TestGetReviewDerivesVerdictAndRequiresRef(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	var got ReviewRef
	passed := 1
	backend := &fakeBackend{getReviewFn: func(_ context.Context, ref ReviewRef) (*storage.Review, error) {
		got = ref
		return &storage.Review{
			ID: 3, JobID: 9, Agent: "claude-code", Output: "LGTM",
			Prompt: "hidden prompt", VerdictBool: &passed,
		}, nil
	}}
	session := connectSession(t, backend)

	result := callTool(t, session, "roborev_get_review", map[string]any{"job_id": 9})
	require.False(result.IsError)
	assert.Equal(ReviewRef{JobID: 9}, got)
	var out reviewOutput
	decodeText(t, result, &out)
	assert.Equal(int64(9), out.JobID)
	assert.Equal("pass", out.Verdict)
	assert.Equal("LGTM", out.Output)
	assert.NotContains(result.Content[0].(*mcp.TextContent).Text, "hidden prompt")

	callTool(t, session, "roborev_get_review", map[string]any{"sha": " deadbeef "})
	assert.Equal(ReviewRef{SHA: "deadbeef"}, got)

	result = callTool(t, session, "roborev_get_review", map[string]any{})
	require.True(result.IsError)
	var failure toolErrorOutput
	decodeText(t, result, &failure)
	assert.Equal(ErrorCodeInvalidArgument, failure.Error.Code)
	result = callTool(t, session, "roborev_get_review", map[string]any{"sha": strings.Repeat("a", 64)})
	require.False(result.IsError)
}

func TestGetReviewGivesPanelMemberItsSynthesisParent(t *testing.T) {
	run := uuid.MustParse("00000000-0000-4000-8000-000000000002")
	var queries []JobsQuery
	backend := &fakeBackend{
		getReviewFn: func(_ context.Context, ref ReviewRef) (*storage.Review, error) {
			job := &storage.ReviewJob{ID: ref.JobID, JobType: storage.JobTypeRange, PanelRunUUID: &run}
			switch ref.JobID {
			case 1:
				job.PanelRole = storage.PanelRoleMember
			case 2:
				job.JobType, job.PanelRole = storage.JobTypeSynthesis, storage.PanelRoleSynthesis
			}
			return &storage.Review{JobID: ref.JobID, Job: job}, nil
		},
		listJobsFn: func(_ context.Context, q JobsQuery) (JobsPage, error) {
			queries = append(queries, q)
			return JobsPage{Jobs: []storage.ReviewJob{
				{ID: 1, PanelRole: storage.PanelRoleMember, PanelRunUUID: &run},
				{ID: 2, PanelRole: storage.PanelRoleSynthesis, PanelRunUUID: &run},
			}}, nil
		},
	}
	session := connectSession(t, backend)

	result := callTool(t, session, "roborev_get_review", map[string]any{"job_id": 1})
	require.False(t, result.IsError)
	var out reviewOutput
	decodeText(t, result, &out)
	require.NotNil(t, out.Job)
	assert.Equal(t, storage.PanelRoleMember, out.Job.PanelRole)
	require.NotNil(t, out.SynthesisJobID)
	assert.Equal(t, int64(2), *out.SynthesisJobID)
	assert.Equal(t, []JobsQuery{{PanelRun: run}}, queries)

	result = callTool(t, session, "roborev_get_review", map[string]any{"job_id": 2})
	require.False(t, result.IsError)
	out = reviewOutput{}
	decodeText(t, result, &out)
	require.NotNil(t, out.Job)
	assert.Nil(t, out.SynthesisJobID, "a synthesis parent does not point elsewhere")
	assert.Len(t, queries, 1, "only member detail looks up its run")
}

func TestBackendErrorsCarryStableCodes(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	backend := &fakeBackend{listReposFn: func(context.Context, ReposQuery) ([]storage.RepoWithCount, error) {
		return nil, NewError(ErrorCodeUnavailable, "daemon is restarting")
	}}
	session := connectSession(t, backend)

	result := callTool(t, session, "roborev_list_repos", map[string]any{})
	require.True(result.IsError)
	var failure toolErrorOutput
	decodeText(t, result, &failure)
	assert.Equal(ErrorCodeUnavailable, failure.Error.Code)
	assert.Contains(failure.Error.Message, "daemon is restarting")
}

func TestListBranchesRequiresRepoPath(t *testing.T) {
	session := connectSession(t, &fakeBackend{})
	result := callTool(t, session, "roborev_list_branches", map[string]any{"repo_path": "  "})
	require.True(t, result.IsError)
	var failure toolErrorOutput
	decodeText(t, result, &failure)
	assert.Equal(t, ErrorCodeInvalidArgument, failure.Error.Code)
}

func TestGetJobOutputTailsLines(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	backend := &fakeBackend{getJobOutputFn: func(_ context.Context, jobID int64) (JobOutput, error) {
		lines := make([]OutputLine, 0, 5)
		for i := range 5 {
			lines = append(lines, OutputLine{Text: string(rune('a' + i)), Type: "text"})
		}
		return JobOutput{JobID: jobID, Status: "running", Lines: lines, HasMore: true}, nil
	}}
	session := connectSession(t, backend)

	result := callTool(t, session, "roborev_get_job_output", map[string]any{"job_id": 4, "tail": 2})
	require.False(result.IsError)
	var out jobOutputResult
	decodeText(t, result, &out)
	assert.Equal(int64(4), out.JobID)
	assert.True(out.Truncated)
	assert.True(out.HasMore)
	require.Len(out.Lines, 2)
	assert.Equal("d", out.Lines[0].Text)
	assert.Equal("e", out.Lines[1].Text)

	result = callTool(t, session, "roborev_get_job_output", map[string]any{"job_id": 0})
	assert.True(result.IsError)
}

func TestGetReviewDerivesFindingCountsFromStructuredOutput(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	failed := 0
	backend := &fakeBackend{getReviewFn: func(context.Context, ReviewRef) (*storage.Review, error) {
		return &storage.Review{
			ID: 1, JobID: 2, Agent: "codex", Output: "findings", VerdictBool: &failed,
			StructuredOutput: storage.StructuredOutput{
				"schema_version": 2, "summary": "review", "verdict": "fail",
				"findings": []any{
					map[string]any{"severity": "high", "problem": "p", "fix": "f", "location": nil},
					map[string]any{"severity": "low", "problem": "p", "fix": "f", "location": nil},
					map[string]any{"severity": "low", "problem": "p", "fix": "f", "location": nil},
				},
			},
		}, nil
	}}
	session := connectSession(t, backend)

	result := callTool(t, session, "roborev_get_review", map[string]any{"job_id": 2})
	require.False(result.IsError)
	var out reviewOutput
	decodeText(t, result, &out)
	assert.Equal("fail", out.Verdict)
	require.NotNil(out.FindingCounts)
	assert.Equal(1, out.FindingCounts.High)
	assert.Equal(2, out.FindingCounts.Low)
}

func TestListCommentsMergesJobAndLegacyCommitComments(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	commitID := int64(77)
	var refs []CommentRef
	backend := &fakeBackend{
		listJobsFn: func(_ context.Context, q JobsQuery) (JobsPage, error) {
			switch {
			case q.GitRef == "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb":
				return JobsPage{}, NewError(ErrorCodeInternal, "database unavailable")
			case q.ID == 9:
				return JobsPage{Jobs: []storage.ReviewJob{{
					ID: 9, JobType: storage.JobTypeReview, GitRef: "abc123abc123abc123abc123abc123abc123abcd", CommitID: &commitID,
				}}}, nil
			case q.GitRef == "abc123abc123abc123abc123abc123abc123abcd" && q.Cursor == "":
				// Fill the first page with newer fix jobs; resolution must
				// follow the cursor to find the canonical review.
				jobs := make([]storage.ReviewJob, defaultJobLimit)
				for i := range jobs {
					jobs[i] = storage.ReviewJob{ID: int64(100 - i), JobType: storage.JobTypeFix, GitRef: "abc123abc123abc123abc123abc123abc123abcd"}
				}
				return JobsPage{Jobs: jobs, HasMore: true, NextCursor: "next"}, nil
			case q.GitRef == "abc123abc123abc123abc123abc123abc123abcd" && q.Cursor == "next":
				// An empty-type legacy task and panel member must not shadow
				// the canonical review job.
				return JobsPage{Jobs: []storage.ReviewJob{
					{ID: 12, GitRef: "abc123abc123abc123abc123abc123abc123abcd"},
					{ID: 10, JobType: storage.JobTypeReview, PanelRole: storage.PanelRoleMember, GitRef: "abc123abc123abc123abc123abc123abc123abcd", CommitID: &commitID},
					{ID: 9, JobType: storage.JobTypeReview, GitRef: "abc123abc123abc123abc123abc123abc123abcd", CommitID: &commitID},
				}}, nil
			}
			return JobsPage{}, nil
		},
		listCommentsFn: func(_ context.Context, ref CommentRef) ([]storage.Response, error) {
			refs = append(refs, ref)
			switch {
			case ref.JobID == 9:
				return []storage.Response{
					{ID: 2, Responder: "dev", Response: "job-linked", CreatedAt: time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)},
				}, nil
			case ref.CommitID == 77:
				return []storage.Response{
					{ID: 1, Responder: "dev", Response: "legacy", CreatedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)},
					{ID: 2, Responder: "dev", Response: "job-linked", CreatedAt: time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)},
				}, nil
			case ref.SHA == "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa":
				return []storage.Response{{ID: 5, Responder: "dev", Response: "direct"}}, nil
			}
			return nil, nil
		},
	}
	session := connectSession(t, backend)

	result := callTool(t, session, "roborev_list_comments", map[string]any{"sha": "abc123abc123abc123abc123abc123abc123abcd"})
	require.False(result.IsError)
	var out listCommentsOutput
	decodeText(t, result, &out)
	require.Len(out.Comments, 2, "job-linked and legacy comments merged and deduplicated")
	assert.Equal("legacy", out.Comments[0].Response)
	assert.Equal("job-linked", out.Comments[1].Response)
	assert.Equal([]CommentRef{{JobID: 9}, {CommitID: 77}}, refs)

	// Job-ID lookups resolve the same linkage without needing the review row.
	refs = nil
	result = callTool(t, session, "roborev_list_comments", map[string]any{"job_id": 9})
	require.False(result.IsError)
	decodeText(t, result, &out)
	require.Len(out.Comments, 2)
	assert.Equal([]CommentRef{{JobID: 9}, {CommitID: 77}}, refs)

	// Without a matching job, the reference is looked up directly.
	result = callTool(t, session, "roborev_list_comments", map[string]any{"sha": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"})
	require.False(result.IsError)
	decodeText(t, result, &out)
	require.Len(out.Comments, 1)
	assert.Equal("direct", out.Comments[0].Response)

	// An unrelated backend failure is reported, not masked as a partial thread.
	result = callTool(t, session, "roborev_list_comments", map[string]any{"sha": "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"})
	require.True(result.IsError)
	var failure toolErrorOutput
	decodeText(t, result, &failure)
	assert.Equal(ErrorCodeInternal, failure.Error.Code)
}

func TestGetJobOutputReportsAvailableLines(t *testing.T) {
	backend := &fakeBackend{getJobOutputFn: func(_ context.Context, jobID int64) (JobOutput, error) {
		lines := make([]OutputLine, maxOutputLines+5)
		return JobOutput{JobID: jobID, Status: "done", Lines: lines}, nil
	}}
	session := connectSession(t, backend)
	result := callTool(t, session, "roborev_get_job_output", map[string]any{"job_id": 1})
	require.False(t, result.IsError)
	var out jobOutputResult
	decodeText(t, result, &out)
	assert.Equal(t, maxOutputLines+5, out.AvailableLines)
	assert.Len(t, out.Lines, maxOutputLines)
	assert.True(t, out.Truncated)
}
