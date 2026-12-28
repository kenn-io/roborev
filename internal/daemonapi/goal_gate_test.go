package daemonapi

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type goalGateRoundTripFunc func(*http.Request) (*http.Response, error)

func (f goalGateRoundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}

func TestGoalGateClientContext(t *testing.T) {
	var receivedDeadline time.Time
	transport := goalGateRoundTripFunc(func(request *http.Request) (*http.Response, error) {
		assert.Equal(t, "/api/goal-review", request.URL.Path)
		if deadline, ok := request.Context().Deadline(); ok {
			receivedDeadline = deadline
		}
		if err := request.Context().Err(); err != nil {
			return nil, err
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(`{"version":1,"mode":"block","status":"pass","findings":[]}`)),
			Request:    request,
		}, nil
	})
	client := &HTTPClient{baseURL: "http://goal-gate.test", httpClient: &http.Client{Timeout: time.Minute, Transport: transport}}
	deadline := time.Now().Add(15 * time.Minute)
	ctx, cancel := context.WithDeadline(t.Context(), deadline)
	defer cancel()
	response, err := client.GoalReview(ctx, GoalGateRequest{RepoPath: "checkout"})
	require.NoError(t, err)
	assert.Equal(t, "pass", response.Status)
	assert.Equal(t, deadline, receivedDeadline)
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = client.GoalReview(canceled, GoalGateRequest{RepoPath: "checkout"})
	require.ErrorIs(t, err, context.Canceled)
}
