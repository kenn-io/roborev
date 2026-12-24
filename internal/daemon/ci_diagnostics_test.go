package daemon

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/daemon/cipoll"
	"go.kenn.io/roborev/internal/daemon/daemontest"
	"go.kenn.io/roborev/internal/daemon/events"
	ghpkg "go.kenn.io/roborev/internal/github"
	"go.kenn.io/roborev/internal/storage"
)

func TestCIHealthSafeReadDiagnosticsAndRecovery(t *testing.T) {
	for _, category := range []string{"HTTP 503", "timeout", "network interruption", "rate limit (HTTP 429)"} {
		t.Run(category, func(t *testing.T) {
			var readErr error
			synctest.Test(t, func(t *testing.T) {
				client, err := ghpkg.NewClient("synthetic-token", ghpkg.WithHTTPClient(&http.Client{Timeout: time.Second, Transport: daemontest.DiagnosticTransport(func(r *http.Request) (*http.Response, error) {
					if category == "timeout" {
						<-r.Context().Done()
						return nil, r.Context().Err()
					}
					if category == "network interruption" {
						return nil, io.ErrUnexpectedEOF
					}
					status := 503
					if category == "rate limit (HTTP 429)" {
						status = 429
					}
					return &http.Response{StatusCode: status, Request: r, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"message":"sensitive-provider-text synthetic-token"}`))}, nil
				})}))
				require.NoError(t, err)
				_, readErr = client.ListOpenPullRequests(t.Context(), "acme/api")
				require.Error(t, readErr)
			})
			h, server := newCIHealthHarness(t)
			h.Cfg.CI.Repos = []string{"acme/api"}
			logPath := filepath.Join(t.TempDir(), "errors.log")
			errorLog, err := events.NewErrorLog(logPath)
			require.NoError(t, err)
			require.NoError(t, server.errorLog.Close())
			server.errorLog = errorLog
			h.Poller.ErrorLog = errorLog
			h.Poller.ListOpenPRsFn = func(context.Context, string) ([]cipoll.GhPR, error) { return nil, readErr }
			h.Poller.Poll(t.Context())
			health := decodeHealthStatus(t, executeHealthCheck(t.Context(), server, http.MethodGet))
			message := "polling failed for acme/api: list pull requests: " + category
			assert.False(t, health.Healthy)
			assert.False(t, health.Ready)
			assert.Contains(t, health.Components, storage.ComponentHealth{Name: "ci", Healthy: false, Message: message})
			require.NotEmpty(t, health.RecentErrors)
			assert.Contains(t, health.RecentErrors[0].Message, message)
			data, err := os.ReadFile(logPath)
			require.NoError(t, err)
			assert.Contains(t, string(data), message)
			assert.NotContains(t, string(data), "sensitive-provider-text")
			assert.NotContains(t, string(data), "synthetic-token")
			h.Poller.ListOpenPRsFn = func(context.Context, string) ([]cipoll.GhPR, error) { return nil, nil }
			h.Poller.Poll(t.Context())
			health = decodeHealthStatus(t, executeHealthCheck(t.Context(), server, http.MethodGet))
			assert.True(t, health.Healthy)
			assert.True(t, health.Ready)
			assert.NotEmpty(t, health.RecentErrors)
		})
	}
}

func TestCIHealthSafeDiscoveryDiagnosticsAndRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		readErr := daemontest.DiscoveryHTTP503Error(t)
		h, server := newCIHealthHarness(t)
		h.Cfg.CI.Repos = []string{"acme/*"}
		h.Poller.RepoResolver.ListReposFn = func(context.Context, string, string) ([]string, error) { return nil, readErr }
		h.Poller.Poll(t.Context())
		health := decodeHealthStatus(t, executeHealthCheck(t.Context(), server, http.MethodGet))
		assert.False(t, health.Healthy)
		assert.Contains(t, health.Components, storage.ComponentHealth{Name: "ci", Healthy: false, Message: "repository discovery failed: list organization repositories: HTTP 503"})
		require.NotEmpty(t, health.RecentErrors)
		assert.Contains(t, health.RecentErrors[0].Message, "list organization repositories: HTTP 503")
		assert.NotContains(t, health.RecentErrors[0].Message, "sensitive-provider-text")
		h.Poller.RepoResolver.ListReposFn = func(context.Context, string, string) ([]string, error) { return []string{"acme/api"}, nil }
		h.Poller.ListOpenPRsFn = func(context.Context, string) ([]cipoll.GhPR, error) { return nil, nil }
		time.Sleep(15 * time.Minute)
		h.Poller.Poll(t.Context())
		assert.True(t, decodeHealthStatus(t, executeHealthCheck(t.Context(), server, http.MethodGet)).Healthy)
	})
}
