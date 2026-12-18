package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/daemon"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
	"go.kenn.io/roborev/internal/version"
)

// GitTestRepo encapsulates a temporary git repository for tests.
type GitTestRepo struct {
	Dir string
	t   *testing.T
}

// NewGitTestRepo creates a new temporary git repository.
func NewGitTestRepo(t *testing.T) *GitTestRepo {
	t.Helper()
	repo := testutil.NewGitRepo(t)
	return &GitTestRepo{Dir: repo.Path(), t: t}
}

// Run executes a git command in the repository.
func (r *GitTestRepo) Run(args ...string) string {
	r.t.Helper()
	cmd := exec.CommandContext(r.t.Context(), "git", args...)
	cmd.Dir = r.Dir
	out, err := cmd.CombinedOutput()
	require.NoError(r.t, err, "git %v failed\n%s", args, out)
	return strings.TrimSpace(string(out))
}

// CommitFile writes a file and commits it.
func (r *GitTestRepo) CommitFile(name, content, msg string) string {
	r.t.Helper()
	path := filepath.Join(r.Dir, name)
	require.NoError(r.t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(r.t, os.WriteFile(path, []byte(content), 0o644))
	return commitPaths(r.t, r.Dir, msg, name)
}

// MockDaemon encapsulates a mock daemon server and its state.
type MockDaemon struct {
	Server *httptest.Server
	State  *mockRefineState
	hooks  MockRefineHooks
	t      *testing.T
}

// NewMockDaemon creates a new mock daemon.
func NewMockDaemon(t *testing.T, hooks MockRefineHooks) *MockDaemon {
	t.Helper()
	state := newMockRefineState()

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
		{"/api/ping", http.MethodGet, hooks.OnPing, state.handlePing},
		{"/api/comment", "", hooks.OnComment, state.handleComment},
		{"/api/review/close", "", hooks.OnReviewClose, state.handleReviewClose},
		{"/", "", func(w http.ResponseWriter, r *http.Request, state *mockRefineState) bool {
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
		daemon.WriteRuntime(daemon.DaemonEndpoint{Network: "tcp", Address: mockAddr}, nil, version.Version, nil),
		"failed to write daemon runtime")

	origServerAddr, origParsedServerEndpoint := serverAddr, parsedServerEndpoint
	origGetAnyRunningDaemon := getAnyRunningDaemon
	// An endpoint parsed from an earlier test's --server flag would take
	// precedence over this address, so drop it with the address it parsed.
	serverAddr, parsedServerEndpoint = ts.URL, nil

	t.Cleanup(func() {
		ts.Close()
		serverAddr, parsedServerEndpoint = origServerAddr, origParsedServerEndpoint
		getAnyRunningDaemon = origGetAnyRunningDaemon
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

// functionalMockAgent is a configurable mock agent that accepts behavior as a function.
type functionalMockAgent struct {
	nameVal    string
	reviewFunc func(ctx context.Context, repoPath, commitSHA, prompt string, output io.Writer) (string, error)
}

func (f *functionalMockAgent) Name() string { return f.nameVal }

func (f *functionalMockAgent) Review(ctx context.Context, repoPath, commitSHA, prompt string, output io.Writer) (string, error) {
	if f.reviewFunc == nil {
		panic("functionalMockAgent.Review called with nil reviewFunc — set reviewFunc before use")
	}
	return f.reviewFunc(ctx, repoPath, commitSHA, prompt, output)
}

func (f *functionalMockAgent) WithReasoning(level agent.ReasoningLevel) agent.Agent { return f }
func (f *functionalMockAgent) WithAgentic(agentic bool) agent.Agent                 { return f }
func (f *functionalMockAgent) WithModel(model string) agent.Agent                   { return f }
func (f *functionalMockAgent) CommandLine() string                                  { return "" }

// mockHook overrides one mock daemon endpoint. It returns true if it handled
// the request; false falls through to the mock state's default handler.
type mockHook = func(w http.ResponseWriter, r *http.Request, state *mockRefineState) bool

// MockRefineHooks allows overriding specific endpoints in the mock refine handler.
type MockRefineHooks struct {
	OnGetJobs, OnEnqueue, OnReview, OnComments, OnPing, OnStatus,
	OnComment, OnReviewClose, OnUnhandled mockHook
	// Routes serves paths that have no default handler, keyed by exact
	// path. OnUnhandled sees only requests that no route matches.
	Routes map[string]http.HandlerFunc
}

// mockRefineState tracks state for simulating the full refine loop
type mockRefineState struct {
	mu            sync.Mutex
	reviews       map[string]*storage.Review   // SHA -> review
	jobs          map[int64]*storage.ReviewJob // jobID -> job
	responses     map[int64][]storage.Response // jobID -> responses
	closedIDs     []int64                      // job IDs that were closed
	nextJobID     int64
	enqueuedRefs  []string // git refs that were enqueued for review
	respondCalled []struct {
		jobID     int64
		responder string
		response  string
	}
}

func newMockRefineState() *mockRefineState {
	return &mockRefineState{
		reviews:   make(map[string]*storage.Review),
		jobs:      make(map[int64]*storage.ReviewJob),
		responses: make(map[int64][]storage.Response),
		nextJobID: 1,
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

func (state *mockRefineState) handleStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		mockMethodNotAllowed(w)
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"version": version.Version,
	})
}

func (state *mockRefineState) handlePing(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		mockMethodNotAllowed(w)
		return
	}
	_ = json.NewEncoder(w).Encode(daemon.PingInfo{
		OK:      true,
		Service: "roborev",
		Version: version.Version,
		PID:     os.Getpid(),
	})
}

func (state *mockRefineState) handleReview(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		mockMethodNotAllowed(w)
		return
	}
	sha := r.URL.Query().Get("sha")
	jobIDStr := r.URL.Query().Get("job_id")

	state.mu.Lock()
	var review *storage.Review
	if sha != "" {
		review = state.reviews[sha]
	} else if jobIDStr != "" {
		var jobID int64
		_, _ = fmt.Sscanf(jobIDStr, "%d", &jobID)
		// Find review by job ID
		for _, rev := range state.reviews {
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
	state.mu.Unlock()

	if review == nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	_ = json.NewEncoder(w).Encode(reviewCopy)
}

func (state *mockRefineState) handleComments(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		mockMethodNotAllowed(w)
		return
	}
	jobIDStr := r.URL.Query().Get("job_id")
	var jobID int64
	_, _ = fmt.Sscanf(jobIDStr, "%d", &jobID)
	state.mu.Lock()
	// Copy slice under lock before encoding
	origResponses := state.responses[jobID]
	responses := make([]storage.Response, len(origResponses))
	copy(responses, origResponses)
	state.mu.Unlock()
	_ = json.NewEncoder(w).Encode(map[string]any{
		"responses": responses,
	})
}

func (state *mockRefineState) handleComment(w http.ResponseWriter, r *http.Request) {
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
	state.mu.Lock()
	state.respondCalled = append(state.respondCalled, struct {
		jobID     int64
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
	state.mu.Unlock()

	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(resp)
}

func (state *mockRefineState) handleReviewClose(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		mockMethodNotAllowed(w)
		return
	}
	var req struct {
		JobID  int64 `json:"job_id"`
		Closed bool  `json:"closed"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	state.mu.Lock()
	if req.Closed {
		state.closedIDs = append(state.closedIDs, req.JobID)
		// Update the review in state
		for _, rev := range state.reviews {
			if rev.JobID == req.JobID {
				rev.Closed = true
				break
			}
		}
	}
	state.mu.Unlock()
	w.WriteHeader(http.StatusOK)
}

func (state *mockRefineState) handleEnqueue(w http.ResponseWriter, r *http.Request) {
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
	state.mu.Lock()
	state.enqueuedRefs = append(state.enqueuedRefs, req.GitRef)

	job := &storage.ReviewJob{
		ID:     state.nextJobID,
		GitRef: req.GitRef,
		Agent:  req.Agent,
		Status: storage.JobStatusDone,
	}
	state.jobs[job.ID] = job
	state.nextJobID++
	state.mu.Unlock()

	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(job)
}

func (state *mockRefineState) handleJobs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		mockMethodNotAllowed(w)
		return
	}
	state.mu.Lock()
	var jobs []storage.ReviewJob
	for _, job := range state.jobs {
		jobs = append(jobs, *job)
	}
	state.mu.Unlock()
	_ = json.NewEncoder(w).Encode(map[string]any{
		"jobs":     jobs,
		"has_more": false,
	})
}

// daemonFromHandler wraps a legacy http.Handler in a MockDaemon. Status and
// ping keep the mock state's defaults.
func daemonFromHandler(t *testing.T, handler http.Handler) *MockDaemon {
	t.Helper()
	serve := func(w http.ResponseWriter, r *http.Request, _ *mockRefineState) bool {
		handler.ServeHTTP(w, r)
		return true
	}
	return NewMockDaemon(t, MockRefineHooks{
		OnGetJobs: serve, OnEnqueue: serve, OnReview: serve, OnComments: serve,
		OnComment: serve, OnReviewClose: serve, OnUnhandled: serve,
	})
}

// removeAllDaemonFiles removes all daemon runtime files from the runtime
// directory. Tests use this to simulate daemon death: once the runtime
// files are gone, getDaemonEndpoint falls back to the serverAddr global,
// which can be pointed at a dead address.
func removeAllDaemonFiles(t *testing.T) {
	t.Helper()
	runtimeDir := daemon.RuntimeStore().Dir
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

// runWithOutput runs a cobra command within a specific directory and returns its output.
func runWithOutput(t *testing.T, dir string, fn func(cmd *cobra.Command) error) (string, error) {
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
