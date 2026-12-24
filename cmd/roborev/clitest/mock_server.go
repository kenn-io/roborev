package clitest

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"

	"go.kenn.io/roborev/internal/storage"
)

// MockReviewDaemon sets up a mock daemon that returns the given review on
// GET /api/review. It returns a function to retrieve the last received query
// string.
func MockReviewDaemon(t *testing.T, review storage.Review) func() string {
	t.Helper()
	var mu sync.Mutex
	var receivedQuery string
	DaemonFromHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/review" && r.Method == "GET" {
			mu.Lock()
			receivedQuery = r.URL.RawQuery
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(review)
			return
		}
	}))
	return func() string {
		mu.Lock()
		defer mu.Unlock()
		return receivedQuery
	}
}

// MockServerState tracks counters for API calls made to a mock server.
type MockServerState struct {
	EnqueueCount int32
	JobsCount    int32
	ReviewCount  int32
	CloseCount   int32
	CommentCount int32
}

func (s *MockServerState) Enqueues() int32 { return atomic.LoadInt32(&s.EnqueueCount) }

func (s *MockServerState) Closes() int32 { return atomic.LoadInt32(&s.CloseCount) }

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

// NewMockServer creates an httptest.Server that mimics the roborev daemon API.
// It handles /api/enqueue, /api/jobs, /api/review, and /api/review/close.
func NewMockServer(t *testing.T, opts MockServerOpts) (*httptest.Server, *MockServerState) {
	t.Helper()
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

	h := &MockServerHandler{
		opts:  opts,
		State: state,
		jobID: jobIDStart - 1,
	}

	mux := http.NewServeMux()

	mux.HandleFunc("/api/enqueue", h.HandleEnqueue)
	mux.HandleFunc("/api/jobs", h.handleJobs)
	mux.HandleFunc("/api/review", h.handleReview)
	mux.HandleFunc("/api/comment", h.handleComment)
	mux.HandleFunc("/api/review/close", h.handleClose)

	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	return ts, state
}
