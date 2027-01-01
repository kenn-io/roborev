// Package clitest holds the fixtures that command tests share: a mock daemon, Git
// repositories, output capture, and stubs for daemon discovery and startup.
package clitest

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/cmd/roborev/lifecycle"
	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
	"go.kenn.io/roborev/internal/version"
)

// MockDaemon encapsulates a mock daemon server and its state.
type MockDaemon struct {
	Server *httptest.Server
	State  *MockDaemonState
	hooks  MockDaemonHooks
	t      *testing.T
}

// NewMockDaemon creates a new mock daemon.
func NewMockDaemon(t *testing.T, hooks MockDaemonHooks) *MockDaemon {
	t.Helper()
	state := NewMockDaemonState()

	mux := http.NewServeMux()

	// An empty method accepts any method.
	routes := []struct {
		path, method string
		hook         mockHook
		fallback     http.HandlerFunc
	}{
		{"/api/jobs", http.MethodGet, hooks.OnGetJobs, state.handleJobs},
		{"/api/enqueue", http.MethodPost, hooks.OnEnqueue, state.handleEnqueue},
		{"/api/review", http.MethodGet, hooks.OnReview, state.handleReview},
		{"/api/comments", http.MethodGet, hooks.OnComments, state.handleComments},
		{"/api/status", http.MethodGet, hooks.OnStatus, state.handleStatus},
		{"/api/ping", http.MethodGet, hooks.OnPing, state.HandlePing},
		{"/api/comment", "", hooks.OnComment, state.handleComment},
		{"/api/review/close", "", hooks.OnReviewClose, state.handleReviewClose},
		{"/", "", func(w http.ResponseWriter, r *http.Request, state *MockDaemonState) bool {
			if h, ok := hooks.Routes[r.URL.Path]; ok {
				h(w, r)
				return true
			}
			return hooks.OnUnhandled != nil && hooks.OnUnhandled(w, r, state)
		}, http.NotFound},
	}
	for _, rt := range routes {
		mux.HandleFunc(rt.path, func(w http.ResponseWriter, r *http.Request) {
			if rt.method != "" && r.Method != rt.method {
				mockMethodNotAllowed(w)
				return
			}
			if rt.hook != nil && rt.hook(w, r, state) {
				return
			}
			rt.fallback(w, r)
		})
	}

	ts := httptest.NewServer(mux)

	// Setup environment
	tmpDir := t.TempDir()
	t.Setenv("ROBOREV_DATA_DIR", tmpDir)

	require.NoError(t, os.MkdirAll(tmpDir, 0o755), "failed to create data dir")
	mockAddr := ts.URL[7:] // strip "http://"
	require.NoError(t,
		daemonapi.WriteRuntime(daemonapi.DaemonEndpoint{Network: "tcp", Address: mockAddr}, nil, version.Version, nil),
		"failed to write daemon runtime")

	origServerAddr, origParsedServerEndpoint := lifecycle.ServerAddr, lifecycle.ParsedServerEndpoint
	origGetAnyRunningDaemon := lifecycle.GetAnyRunningDaemon
	// An endpoint parsed from an earlier test's --server flag would take
	// precedence over this address, so drop it with the address it parsed.
	lifecycle.ServerAddr, lifecycle.ParsedServerEndpoint = ts.URL, nil

	t.Cleanup(func() {
		ts.Close()
		lifecycle.ServerAddr, lifecycle.ParsedServerEndpoint = origServerAddr, origParsedServerEndpoint
		lifecycle.GetAnyRunningDaemon = origGetAnyRunningDaemon
	})

	m := &MockDaemon{
		Server: ts,
		State:  state,
		hooks:  hooks,
		t:      t,
	}

	return m
}

// Close shuts down the mock daemon's HTTP server immediately.
// Full cleanup of the environment and variables is also handled automatically by t.Cleanup.
func (m *MockDaemon) Close() {
	if m.Server != nil {
		m.Server.Close()
	}
}

// FunctionalMockAgent is a configurable mock agent that accepts behavior as a function.
type FunctionalMockAgent struct {
	NameVal    string
	ReviewFunc func(ctx context.Context, repoPath, commitSHA, prompt string, output io.Writer) (string, error)
}

func (f *FunctionalMockAgent) Name() string { return f.NameVal }

func (f *FunctionalMockAgent) Review(ctx context.Context, repoPath, commitSHA, prompt string, output io.Writer) (string, error) {
	if f.ReviewFunc == nil {
		panic("functionalMockAgent.Review called with nil reviewFunc — set reviewFunc before use")
	}
	return f.ReviewFunc(ctx, repoPath, commitSHA, prompt, output)
}

func (f *FunctionalMockAgent) WithReasoning(level agent.ReasoningLevel) agent.Agent { return f }

func (f *FunctionalMockAgent) WithAgentic(agentic bool) agent.Agent { return f }

func (f *FunctionalMockAgent) WithModel(model string) agent.Agent { return f }

func (f *FunctionalMockAgent) CommandLine() string { return "" }

// mockHook overrides one mock daemon endpoint. It returns true if it handled
// the request; false falls through to the mock state's default handler.
type mockHook = func(w http.ResponseWriter, r *http.Request, state *MockDaemonState) bool

// MockDaemonHooks allows overriding specific endpoints in the mock daemon.
type MockDaemonHooks struct {
	OnGetJobs, OnEnqueue, OnReview, OnComments, OnPing, OnStatus,
	OnComment, OnReviewClose, OnUnhandled mockHook
	// Routes serves paths that have no default handler, keyed by exact
	// path. OnUnhandled sees only requests that no route matches.
	Routes map[string]http.HandlerFunc
}

// MockDaemonState tracks the jobs, reviews and comments the mock daemon serves
type MockDaemonState struct {
	Mu            sync.Mutex
	Reviews       map[string]*storage.Review   // SHA -> review
	Jobs          map[int64]*storage.ReviewJob // JobID -> job
	responses     map[int64][]storage.Response // JobID -> responses
	closedIDs     []int64                      // job IDs that were closed
	NextJobID     int64
	enqueuedRefs  []string // git refs that were enqueued for review
	RespondCalled []struct {
		JobID     int64
		responder string
		response  string
	}
}

func NewMockDaemonState() *MockDaemonState {
	return &MockDaemonState{
		Reviews:   make(map[string]*storage.Review),
		Jobs:      make(map[int64]*storage.ReviewJob),
		responses: make(map[int64][]storage.Response),
		NextJobID: 1,
	}
}

// mockMethodNotAllowed writes a 405 JSON error matching daemon behavior.
func mockMethodNotAllowed(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusMethodNotAllowed)
	_ = json.NewEncoder(w).Encode(map[string]string{
		"error": "method not allowed",
	})
}

func (state *MockDaemonState) handleStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		mockMethodNotAllowed(w)
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"version": version.Version,
	})
}

func (state *MockDaemonState) HandlePing(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		mockMethodNotAllowed(w)
		return
	}
	_ = json.NewEncoder(w).Encode(daemonapi.PingInfo{
		OK:      true,
		Service: "roborev",
		Version: version.Version,
		PID:     os.Getpid(),
	})
}

func (state *MockDaemonState) handleReview(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		mockMethodNotAllowed(w)
		return
	}
	sha := r.URL.Query().Get("sha")
	jobIDStr := r.URL.Query().Get("job_id")

	state.Mu.Lock()
	var review *storage.Review
	if sha != "" {
		review = state.Reviews[sha]
	} else if jobIDStr != "" {
		var jobID int64
		_, _ = fmt.Sscanf(jobIDStr, "%d", &jobID)
		// Find review by job ID
		for _, rev := range state.Reviews {
			if rev.JobID == jobID {
				review = rev
				break
			}
		}
	}
	// Copy under lock before encoding
	var reviewCopy storage.Review
	if review != nil {
		reviewCopy = *review
	}
	state.Mu.Unlock()

	if review == nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	_ = json.NewEncoder(w).Encode(reviewCopy)
}

func (state *MockDaemonState) handleComments(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		mockMethodNotAllowed(w)
		return
	}
	jobIDStr := r.URL.Query().Get("job_id")
	var jobID int64
	_, _ = fmt.Sscanf(jobIDStr, "%d", &jobID)
	state.Mu.Lock()
	// Copy slice under lock before encoding
	origResponses := state.responses[jobID]
	responses := make([]storage.Response, len(origResponses))
	copy(responses, origResponses)
	state.Mu.Unlock()
	_ = json.NewEncoder(w).Encode(map[string]any{
		"responses": responses,
	})
}

func (state *MockDaemonState) handleComment(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		mockMethodNotAllowed(w)
		return
	}
	var req struct {
		JobID     int64  `json:"job_id"`
		Responder string `json:"responder"`
		Response  string `json:"response"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	state.Mu.Lock()
	state.RespondCalled = append(state.RespondCalled, struct {
		JobID     int64
		responder string
		response  string
	}{req.JobID, req.Responder, req.Response})

	// Add to responses
	resp := storage.Response{
		ID:        int64(len(state.responses[req.JobID]) + 1),
		Responder: req.Responder,
		Response:  req.Response,
	}
	state.responses[req.JobID] = append(state.responses[req.JobID], resp)
	state.Mu.Unlock()

	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(resp)
}

func (state *MockDaemonState) handleReviewClose(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		mockMethodNotAllowed(w)
		return
	}
	var req struct {
		JobID  int64 `json:"job_id"`
		Closed bool  `json:"closed"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	state.Mu.Lock()
	if req.Closed {
		state.closedIDs = append(state.closedIDs, req.JobID)
		// Update the review in state
		for _, rev := range state.Reviews {
			if rev.JobID == req.JobID {
				rev.Closed = true
				break
			}
		}
	}
	state.Mu.Unlock()
	w.WriteHeader(http.StatusOK)
}

func (state *MockDaemonState) handleEnqueue(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		mockMethodNotAllowed(w)
		return
	}
	var req struct {
		RepoPath string `json:"repo_path"`
		GitRef   string `json:"git_ref"`
		Agent    string `json:"agent"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	state.Mu.Lock()
	state.enqueuedRefs = append(state.enqueuedRefs, req.GitRef)

	job := &storage.ReviewJob{
		ID:     state.NextJobID,
		GitRef: req.GitRef,
		Agent:  req.Agent,
		Status: storage.JobStatusDone,
	}
	state.Jobs[job.ID] = job
	state.NextJobID++
	state.Mu.Unlock()

	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(job)
}

func (state *MockDaemonState) handleJobs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		mockMethodNotAllowed(w)
		return
	}
	state.Mu.Lock()
	var jobs []storage.ReviewJob
	if r.URL.Query().Get("closed") == "false" {
		jobs = OpenMockJobs(state.Reviews, func(ref string, id int64) storage.ReviewJob {
			return storage.ReviewJob{ID: id, GitRef: ref, Status: storage.JobStatusDone, JobType: storage.JobTypeReview}
		})
	} else {
		for _, job := range state.Jobs {
			jobs = append(jobs, *job)
		}
	}
	state.Mu.Unlock()
	WriteJobs(w, jobs)
}

// DaemonFromHandler wraps a legacy http.Handler in a MockDaemon. Status and
// ping keep the mock state's defaults.
func DaemonFromHandler(t *testing.T, handler http.Handler) *MockDaemon {
	t.Helper()
	serve := func(w http.ResponseWriter, r *http.Request, _ *MockDaemonState) bool {
		handler.ServeHTTP(w, r)
		return true
	}
	return NewMockDaemon(t, MockDaemonHooks{
		OnGetJobs: serve, OnEnqueue: serve, OnReview: serve, OnComments: serve,
		OnComment: serve, OnReviewClose: serve, OnUnhandled: serve,
	})
}

// RemoveAllDaemonFiles removes all daemon runtime files from the runtime
// directory. Tests use this to simulate daemon death: once the runtime
// files are gone, GetDaemonEndpoint falls back to the ServerAddr global,
// which can be pointed at a dead address.
func RemoveAllDaemonFiles(t *testing.T) {
	t.Helper()
	runtimeDir := daemonapi.RuntimeStore().Dir
	if runtimeDir == "" {
		return
	}
	entries, err := os.ReadDir(runtimeDir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "daemon.") && strings.HasSuffix(e.Name(), ".json") {
			os.Remove(filepath.Join(runtimeDir, e.Name()))
		}
	}
}

var chdirMutex sync.Mutex

// RunWithOutput runs a cobra command within a specific directory and returns its output.
func RunWithOutput(t *testing.T, dir string, fn func(cmd *cobra.Command) error) (string, error) {
	t.Helper()

	chdirMutex.Lock()
	defer chdirMutex.Unlock()

	oldWd, err := os.Getwd()
	require.NoError(t, err, "failed to get current directory")

	require.NoError(t, os.Chdir(dir), "failed to change directory to %s", dir)
	defer func() {
		require.NoError(t, os.Chdir(oldWd), "failed to restore directory to %s", oldWd)
	}()

	var output bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetContext(t.Context())
	cmd.SetOut(&output)
	err = fn(cmd)
	return output.String(), err
}

// WriteJSON encodes data as JSON to the response writer.
func WriteJSON(w http.ResponseWriter, data any) {
	_ = json.NewEncoder(w).Encode(data)
}

// WriteJobs writes the daemon's job list response.
func WriteJobs(w http.ResponseWriter, jobs []storage.ReviewJob) {
	testutil.WriteJobs(w, jobs)
}

func OpenMockJobs[K comparable](reviews map[K]*storage.Review, jobFor func(K, int64) storage.ReviewJob) []storage.ReviewJob {
	var open []storage.ReviewJob
	for key, review := range reviews {
		if job := jobFor(key, review.JobID); job.Status == storage.JobStatusDone && !review.Closed {
			open = append(open, job)
		}
	}
	slices.SortFunc(open, func(a, b storage.ReviewJob) int { return cmp.Compare(b.ID, a.ID) })
	return open
}

func EmptySearchResponse(query, mode string) map[string]any {
	return map[string]any{
		"query": query, "mode": mode, "degraded": false, "bounded": false, "partial": false,
		"coverage": map[string]any{
			"mirror_complete": true, "embeddings_configured": false,
			"vector_state": "disabled", "embedding_backlog": 0, "skipped": 0,
		},
		"hits": []any{},
	}
}

func WriteSearchResponse(t *testing.T, w http.ResponseWriter, response any) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	assert.NoError(t, json.NewEncoder(w).Encode(response))
}

// CaptureEnqueue registers a handler on mux that captures full enqueue
// requests. The returned channel receives at most one request.
func CaptureEnqueue(t *testing.T, mux *http.ServeMux) <-chan daemonapi.EnqueueRequest {
	t.Helper()
	ch := make(chan daemonapi.EnqueueRequest, 1)
	mux.HandleFunc("/api/enqueue", func(w http.ResponseWriter, r *http.Request) {
		var req daemonapi.EnqueueRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		select {
		case ch <- req:
		default:
			assert.Fail(t, "unexpected extra request")
			http.Error(w, "duplicate request", http.StatusConflict)
			return
		}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"id": 1})
	})
	return ch
}
