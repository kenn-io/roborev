package clitest

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

type MockDaemonBuilder struct {
	t        *testing.T
	handlers map[string]http.HandlerFunc
	reviews  map[int64]storage.Review
}

func NewMockDaemonBuilder(t *testing.T) *MockDaemonBuilder {
	return &MockDaemonBuilder{
		t:        t,
		handlers: make(map[string]http.HandlerFunc),
		reviews:  make(map[int64]storage.Review),
	}
}

func (b *MockDaemonBuilder) WithHandler(path string, handler http.HandlerFunc) *MockDaemonBuilder {
	b.handlers[path] = handler
	return b
}

func (b *MockDaemonBuilder) WithReview(jobID int64, output string) *MockDaemonBuilder {
	b.reviews[jobID] = storage.Review{
		VerdictBool: testutil.ReviewFixtureVerdict(output),
		JobID:       jobID,
		Output:      output,
	}
	return b
}

func (b *MockDaemonBuilder) WithJobs(jobs []storage.ReviewJob) *MockDaemonBuilder {
	return b.WithHandler("/api/jobs", func(w http.ResponseWriter, r *http.Request) {
		WriteJobs(w, jobs)
	})
}

func (b *MockDaemonBuilder) Build() *httptest.Server {
	if _, ok := b.handlers["/api/review"]; !ok && len(b.reviews) > 0 {
		b.handlers["/api/review"] = func(w http.ResponseWriter, r *http.Request) {
			jobIDStr := r.URL.Query().Get("job_id")
			jobID, err := strconv.ParseInt(jobIDStr, 10, 64)
			if err != nil {
				http.Error(w, "invalid job_id", http.StatusBadRequest)
				return
			}

			if review, ok := b.reviews[jobID]; ok {
				_ = json.NewEncoder(w).Encode(review)
			} else {
				http.Error(w, fmt.Sprintf("review for job %d not found", jobID), http.StatusNotFound)
			}
		}
	}

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if h, ok := b.handlers[r.URL.Path]; ok {
			h(w, r)
			return
		}

		switch r.URL.Path {
		case "/api/comment":
			w.WriteHeader(http.StatusCreated)
		case "/api/review/close":
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	return DaemonFromHandler(b.t, handler).Server
}
