package clitest

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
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

type MockServerOpts = testutil.MockServerOpts

func NewMockServer(t *testing.T, opts MockServerOpts) (*httptest.Server, *testutil.MockServerState) {
	t.Helper()
	handler, state := testutil.NewMockDaemonHandler(opts)
	ts := httptest.NewServer(handler)
	t.Cleanup(ts.Close)
	return ts, state
}
