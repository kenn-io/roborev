package testutil

import (
	"encoding/json"
	"net/http"
	"sync/atomic"

	"go.kenn.io/roborev/internal/storage"
)

// MockServerState tracks counters for API calls made to a mock server.
type MockServerState struct {
	EnqueueCount int32
	JobsCount    int32
	ReviewCount  int32
	CloseCount   int32
	CommentCount int32
}

func (s *MockServerState) Enqueues() int32 { return atomic.LoadInt32(&s.EnqueueCount) }
func (s *MockServerState) Closes() int32   { return atomic.LoadInt32(&s.CloseCount) }
func (s *MockServerState) Comments() int32 { return atomic.LoadInt32(&s.CommentCount) }

// MockServerOpts configures the behavior of a mock roborev server.
type MockServerOpts struct {
	// JobIDStart is the starting job ID for enqueue responses (0 defaults to 1).
	JobIDStart int64
	// Agent is the agent name in responses (default "test").
	Agent string
	// DoneAfterPolls is the number of /api/jobs polls before reporting done (default 2).
	DoneAfterPolls int32
	// ReviewOutput is the review text returned by /api/review.
	ReviewOutput string
	// JobStatusSequence is an optional sequence of job statuses to return on successive /api/jobs polls.
	JobStatusSequence []storage.JobStatus
	// JobError is an optional error string to return in the job response.
	JobError string
	// JobNotFound, if true, simulates a missing job (returns empty jobs array).
	JobNotFound bool
	// OnEnqueue is an optional callback for /api/enqueue requests.
	OnEnqueue func(w http.ResponseWriter, r *http.Request)
	// OnJobs is an optional callback for /api/jobs requests. If set, overrides default behavior.
	OnJobs func(w http.ResponseWriter, r *http.Request)
	// OnClose is an optional callback for /api/review/close requests.
	OnClose func(w http.ResponseWriter, r *http.Request)
}

type mockServerHandler struct {
	opts  MockServerOpts
	state *MockServerState
	jobID int64
}

func (h *mockServerHandler) handleEnqueue(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if h.opts.OnEnqueue != nil {
		atomic.AddInt32(&h.state.EnqueueCount, 1)
		h.opts.OnEnqueue(w, r)
		return
	}
	id := atomic.AddInt64(&h.jobID, 1)
	atomic.AddInt32(&h.state.EnqueueCount, 1)
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(storage.ReviewJob{
		ID:     id,
		Agent:  h.opts.Agent,
		Status: storage.JobStatusQueued,
	})
}

func (h *mockServerHandler) handleJobs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if h.opts.OnJobs != nil {
		atomic.AddInt32(&h.state.JobsCount, 1)
		h.opts.OnJobs(w, r)
		return
	}
	count := atomic.AddInt32(&h.state.JobsCount, 1)

	if h.opts.JobNotFound {
		WriteJobs(w, nil)
		return
	}

	var status storage.JobStatus
	if len(h.opts.JobStatusSequence) > 0 {
		idx := int(count) - 1
		if idx >= len(h.opts.JobStatusSequence) {
			idx = len(h.opts.JobStatusSequence) - 1
		}
		status = h.opts.JobStatusSequence[idx]
	} else {
		status = storage.JobStatusQueued
		if count >= h.opts.DoneAfterPolls {
			status = storage.JobStatusDone
		}
	}

	WriteJobs(w, []storage.ReviewJob{{
		ID:     atomic.LoadInt64(&h.jobID),
		Status: status,
		Error:  h.opts.JobError,
	}})
}

func (h *mockServerHandler) handleReview(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	atomic.AddInt32(&h.state.ReviewCount, 1)
	output := h.opts.ReviewOutput
	if output == "" {
		output = "review output"
	}
	_ = json.NewEncoder(w).Encode(storage.Review{
		VerdictBool: ReviewFixtureVerdict(output),
		JobID:       atomic.LoadInt64(&h.jobID),
		Agent:       h.opts.Agent,
		Output:      output,
	})
}

func (h *mockServerHandler) handleComment(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	atomic.AddInt32(&h.state.CommentCount, 1)
	w.WriteHeader(http.StatusCreated)
}

func (h *mockServerHandler) handleClose(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	atomic.AddInt32(&h.state.CloseCount, 1)
	if h.opts.OnClose != nil {
		h.opts.OnClose(w, r)
		return
	}
	w.WriteHeader(http.StatusOK)
}

// NewMockDaemonHandler serves the daemon API for client tests.
func NewMockDaemonHandler(opts MockServerOpts) (http.Handler, *MockServerState) {
	state := &MockServerState{}

	if opts.Agent == "" {
		opts.Agent = "test"
	}
	if opts.DoneAfterPolls == 0 {
		opts.DoneAfterPolls = 2
	}
	jobIDStart := opts.JobIDStart
	if jobIDStart <= 0 {
		jobIDStart = 1
	}

	h := &mockServerHandler{
		opts:  opts,
		state: state,
		jobID: jobIDStart - 1,
	}

	mux := http.NewServeMux()

	mux.HandleFunc("/api/enqueue", h.handleEnqueue)
	mux.HandleFunc("/api/jobs", h.handleJobs)
	mux.HandleFunc("/api/review", h.handleReview)
	mux.HandleFunc("/api/comment", h.handleComment)
	mux.HandleFunc("/api/review/close", h.handleClose)

	return mux, state
}

// WriteJobs writes the daemon's job list response.
func WriteJobs(w http.ResponseWriter, jobs []storage.ReviewJob) {
	_ = json.NewEncoder(w).Encode(map[string]any{"jobs": append([]storage.ReviewJob{}, jobs...), "has_more": false})
}
