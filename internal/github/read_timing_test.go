package github

import (
	"bytes"
	"context"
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
						return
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
