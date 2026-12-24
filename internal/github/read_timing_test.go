package github

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGitHubFailedReadLogsResponseProgress(t *testing.T) {
	for _, tc := range []struct {
		name    string
		handler func(release <-chan struct{}) http.HandlerFunc
		want    string
	}{
		{
			name: "body stalls after headers",
			handler: func(release <-chan struct{}) http.HandlerFunc {
				return func(w http.ResponseWriter, r *http.Request) {
					time.Sleep(2 * time.Second)
					w.Header().Set("Content-Length", "1000")
					_, err := w.Write([]byte(`[{"numb`))
					assert.NoError(t, err)
					w.(http.Flusher).Flush()
					<-release
				}
			},
			want: "GitHub GET /api/v3/repos/acme/api/pulls: body stopped after 30s (headers after 2s, 7 of 1000 bytes): timeout",
		},
		{
			name: "no headers",
			handler: func(release <-chan struct{}) http.HandlerFunc {
				return func(w http.ResponseWriter, r *http.Request) { <-release }
			},
			want: "GitHub GET /api/v3/repos/acme/api/pulls: no response after 30s: timeout",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				release := make(chan struct{})
				server := httptest.NewTestServer(t, tc.handler(release))
				t.Cleanup(func() { close(release) })
				prevDefault := http.DefaultTransport
				http.DefaultTransport = server.Client().Transport.(*http.Transport).Clone()
				t.Cleanup(func() { http.DefaultTransport = prevDefault })
				var diagnostics bytes.Buffer
				old := log.Writer()
				log.SetOutput(&diagnostics)
				defer log.SetOutput(old)

				client, err := NewClient("", WithBaseURL("https://example.com/"))
				require.NoError(t, err)
				_, err = client.ListOpenPullRequests(t.Context(), "acme/api")
				require.Error(t, err)
				assert.Contains(t, diagnostics.String(), tc.want)
				assert.NotContains(t, diagnostics.String(), "invalid response", "a client timeout must be named as one")
			})
		})
	}
}

func TestGitHubReadTimingStaysQuietWithoutFailure(t *testing.T) {
	for _, tc := range []struct {
		name   string
		cancel bool
	}{
		{name: "successful read"},
		{name: "caller cancels", cancel: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				release := make(chan struct{})
				server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if tc.cancel {
						<-release
						return
					}
					_, err := w.Write([]byte(`[{"number":1}]`))
					assert.NoError(t, err)
				}))
				t.Cleanup(func() { close(release) })
				prevDefault := http.DefaultTransport
				http.DefaultTransport = server.Client().Transport.(*http.Transport).Clone()
				t.Cleanup(func() { http.DefaultTransport = prevDefault })
				var diagnostics bytes.Buffer
				old := log.Writer()
				log.SetOutput(&diagnostics)
				defer log.SetOutput(old)

				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if tc.cancel {
					time.AfterFunc(5*time.Second, cancel)
				}
				client, err := NewClient("", WithBaseURL("https://example.com/"))
				require.NoError(t, err)
				_, err = client.ListOpenPullRequests(ctx, "acme/api")
				assert.Equal(t, tc.cancel, err != nil)
				assert.NotContains(t, diagnostics.String(), "GitHub GET")
			})
		})
	}
}

// deadlineContext reports a fixed deadline and error, as a request context does
// when the client's own timer fires before the context's.
type deadlineContext struct {
	context.Context //nolint:containedctx // stub standing in for a request context
	deadline        time.Time
	err             error
}

func (c deadlineContext) Deadline() (time.Time, bool) { return c.deadline, true }
func (c deadlineContext) Err() error                  { return c.err }

func TestStopReasonNamesPassedDeadlineAsTimeout(t *testing.T) {
	for _, tc := range []struct {
		name       string
		ctxErr     error
		future     bool
		err        error
		want       string
		wantLogged bool
	}{
		{
			name: "client timer cancels first",
			err:  errors.New("net/http: request canceled"),
			want: "timeout", wantLogged: true,
		},
		{
			name: "client timer cancels while waiting for connection",
			err:  errors.New("net/http: request canceled while waiting for connection"),
			want: "timeout", wantLogged: true,
		},
		{
			name: "other error keeps its own name",
			err:  io.ErrUnexpectedEOF,
			want: "network interruption", wantLogged: true,
		},
		{
			name: "future deadline keeps cancel as invalid response", future: true,
			err:  errors.New("net/http: request canceled"),
			want: "invalid response", wantLogged: true,
		},
		{
			name: "expired context names any error timeout", ctxErr: context.DeadlineExceeded,
			err:  io.ErrUnexpectedEOF,
			want: "timeout", wantLogged: true,
		},
		{name: "caller cancel stays unlogged", ctxErr: context.Canceled, err: context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deadline := time.Now().Add(-time.Second)
			if tc.future {
				deadline = time.Now().Add(time.Hour)
			}
			ctx := deadlineContext{
				Context:  t.Context(),
				deadline: deadline,
				err:      tc.ctxErr,
			}
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://example.com/", nil)
			require.NoError(t, err)
			got, logged := stopReason(req, tc.err)
			assert.Equal(t, tc.want, got)
			assert.Equal(t, tc.wantLogged, logged)
		})
	}
}
