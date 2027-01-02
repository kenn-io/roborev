package daemonapi

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
)

func TestRetryWaitPoll(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		outage := &url.Error{Op: "Get", URL: "http://example.com", Err: errors.New("connection refused")}
		calls := 0
		value, err := RetryWaitPoll(t.Context(), 7, func() (int, error) {
			calls++
			if calls == 1 {
				return 0, outage
			}
			return 42, nil
		})
		require.NoError(t, err)
		assert.Equal(t, 42, value)
		assert.Equal(t, 2, calls)

		terminal := &StatusError{Code: http.StatusForbidden, Message: "forbidden"}
		calls = 0
		_, err = RetryWaitPoll(t.Context(), 7, func() (int, error) { calls++; return 0, terminal })
		require.ErrorIs(t, err, terminal)
		assert.Equal(t, 1, calls)

		accessErr := &url.Error{Op: "Get", URL: "http://example.com", Err: ErrDaemonAccessDenied}
		calls = 0
		_, err = RetryWaitPoll(t.Context(), 7, func() (int, error) { calls++; return 0, accessErr })
		require.ErrorIs(t, err, ErrDaemonAccessDenied)
		assert.Equal(t, 1, calls)

		expired, cancelExpired := context.WithDeadline(t.Context(), time.Now())
		defer cancelExpired()
		calls = 0
		_, err = RetryWaitPoll(expired, 7, func() (int, error) { calls++; return 0, outage })
		require.ErrorIs(t, err, context.DeadlineExceeded)
		assert.Zero(t, calls)

		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() {
			_, err := RetryWaitPoll(ctx, 7, func() (int, error) { return 0, outage })
			done <- err
		}()
		synctest.Wait()
		cancel()
		require.ErrorIs(t, <-done, context.Canceled)

		old := WaitOutageLimit
		WaitOutageLimit = time.Second
		t.Cleanup(func() { WaitOutageLimit = old })
		_, err = RetryWaitPoll(t.Context(), 7, func() (int, error) { return 0, outage })
		var unreachable *DaemonUnreachableError
		require.ErrorAs(t, err, &unreachable)
		assert.EqualValues(t, 7, unreachable.JobID)
		require.ErrorIs(t, err, outage)
		require.ErrorContains(t, err, "job 7 may still be running")
		assert.NotContains(t, err.Error(), "roborev job wait")

		serverError := &StatusError{Code: http.StatusInternalServerError, Message: "database failed"}
		_, err = RetryWaitPoll(t.Context(), 7, func() (int, error) { return 0, serverError })
		require.ErrorIs(t, err, serverError)
		assert.NotErrorAs(t, err, &unreachable)

		ctx, cancel = context.WithCancel(t.Context())
		calls = 0
		_, err = RetryWaitPoll(ctx, 7, func() (int, error) { calls++; cancel(); return 0, outage })
		require.ErrorIs(t, err, context.Canceled)
		assert.Equal(t, 1, calls)
	})
}

// waitForReview fetches a review the way wait commands do.
func waitForReview(ctx context.Context, client *HTTPClient) (*storage.Review, error) {
	return RetryWaitPoll(ctx, 7, func() (*storage.Review, error) { return client.GetReviewByJobID(ctx, 7) })
}

func TestRetryWaitPollTerminalResponses(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"bad request", http.StatusBadRequest, ""},
		{"malformed", http.StatusOK, "{"},
		{"empty", http.StatusOK, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			client := mockAPI(t, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.body)
			})
			_, err := waitForReview(t.Context(), client)
			require.Error(t, err)
			assert.EqualValues(t, 1, calls.Load())
		})
	}
}

type observeFailedDial struct {
	next   http.RoundTripper
	failed chan struct{}
	once   sync.Once
}

func (t *observeFailedDial) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := t.next.RoundTrip(r)
	if err != nil {
		t.once.Do(func() { close(t.failed) })
	}
	return resp, err
}

func TestRetryWaitPollDaemonStartsOnSamePort(t *testing.T) {
	var config net.ListenConfig
	listener, err := config.Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := listener.Addr().String()
	require.NoError(t, listener.Close())
	ep, err := ParseEndpoint("http://" + addr)
	require.NoError(t, err)
	client := NewHTTPClient(ep)
	transport := &observeFailedDial{next: client.httpClient.Transport, failed: make(chan struct{})}
	client.httpClient.Transport = transport
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := waitForReview(ctx, client); done <- err }()
	// Real sockets are needed to exercise rebinding the same port.
	select {
	case <-transport.failed:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	listener, err = config.Listen(t.Context(), "tcp", addr)
	require.NoError(t, err)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(t, w, storage.Review{JobID: 7, Output: "Review complete"})
	}))
	server.Listener.Close()
	server.Listener = listener
	server.Start()
	defer server.Close()
	require.NoError(t, <-done)
}

func TestRetryWaitPollRecoversFromBrokenResponses(t *testing.T) {
	for _, tc := range []struct {
		name  string
		first http.HandlerFunc
	}{
		{"unavailable", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) }},
		{"interrupted body", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", "100")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"partial":`))
		}},
		{"stalled body", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			client := mockAPI(t, func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) == 1 {
					tc.first(w, r)
					return
				}
				writeTestJSON(t, w, storage.Review{JobID: 7, Output: "Review complete"})
			})
			client.httpClient.Timeout = 50 * time.Millisecond //nolint:kennlint // deadlinetest: the server stalls until this HTTP timeout interrupts its body
			review, err := waitForReview(t.Context(), client)
			require.NoError(t, err)
			assert.Equal(t, "Review complete", review.Output)
			assert.EqualValues(t, 2, calls.Load())
		})
	}
}
