package github

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGitHubFailedReadLogsResponseProgress(t *testing.T) {
	for _, tc := range []struct {
		name    string
		handler http.HandlerFunc
		want    string
	}{
		{
			name: "body stalls after headers",
			handler: func(w http.ResponseWriter, r *http.Request) {
				time.Sleep(2 * time.Second)
				w.Header().Set("Content-Length", "1000")
				_, err := w.Write([]byte(`[{"numb`))
				assert.NoError(t, err)
				w.(http.Flusher).Flush()
				<-r.Context().Done()
			},
			want: "GitHub GET /api/v3/repos/acme/api/pulls: body stopped after 30s (headers after 2s, 7 of 1000 bytes): timeout",
		},
		{
			name: "no headers",
			handler: func(w http.ResponseWriter, r *http.Request) {
				<-r.Context().Done()
				panic(http.ErrAbortHandler)
			},
			want: "GitHub GET /api/v3/repos/acme/api/pulls: no response after 30s: timeout",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				server := httptest.NewTestServer(t, tc.handler)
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
				server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if tc.cancel {
						<-r.Context().Done()
						panic(http.ErrAbortHandler)
					}
					_, err := w.Write([]byte(`[{"number":1}]`))
					assert.NoError(t, err)
				}))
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
	context.Context
	deadline time.Time
	err      error
}

func (c deadlineContext) Deadline() (time.Time, bool) { return c.deadline, true }
func (c deadlineContext) Err() error                  { return c.err }

func TestStopReasonNamesPassedDeadlineAsTimeout(t *testing.T) {
	for _, tc := range []struct {
		name       string
		ctxErr     error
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
			name: "named error keeps its reason",
			err:  io.ErrUnexpectedEOF,
			want: "network interruption", wantLogged: true,
		},
		{name: "caller cancel stays unlogged", ctxErr: context.Canceled, err: context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := deadlineContext{
				Context:  context.Background(),
				deadline: time.Now().Add(-time.Second),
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

// A request the client's own timer cancels reaches the retry log as the
// transport's bare cancel error, with no deadline error to name it.
func TestReadFailureDetailNamesClientTimerCancelAsTimeout(t *testing.T) {
	err := &url.Error{Op: "Get", URL: "https://example.com/", Err: errors.New("net/http: request canceled")}
	assert.Equal(t, "timeout", readFailureDetail(err, nil))
}
