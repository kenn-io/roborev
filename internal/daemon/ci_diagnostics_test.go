package daemon

import (
	"context"
	"fmt"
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

	ghpkg "go.kenn.io/roborev/internal/github"
	"go.kenn.io/roborev/internal/storage"
)

type diagnosticTransport func(*http.Request) (*http.Response, error)

func (f diagnosticTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// githubReadError returns the error a client read gets from one fixed GitHub
// response at path.
func githubReadError(t *testing.T, status int, path string, read func(*ghpkg.Client) error) error {
	t.Helper()
	client, err := ghpkg.NewClient("", ghpkg.WithHTTPClient(&http.Client{Transport: diagnosticTransport(func(r *http.Request) (*http.Response, error) {
		assert.Equal(t, path, r.URL.Path)
		return &http.Response{StatusCode: status, Request: r, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"message":"sensitive-provider-text"}`))}, nil
	})}))
	require.NoError(t, err)
	readErr := read(client)
	require.Error(t, readErr)
	return readErr
}

func discoveryHTTP503Error(t *testing.T) error {
	t.Helper()
	return githubReadError(t, 503, "/orgs/acme/repos", func(client *ghpkg.Client) error {
		_, err := client.ListOwnerRepos(t.Context(), "acme", 100)
		return err
	})
}

func TestCIHealthSafeReadDiagnosticsAndRecovery(t *testing.T) {
	for _, category := range []string{"HTTP 503", "timeout", "network interruption", "rate limit (HTTP 429)"} {
		t.Run(category, func(t *testing.T) {
			var readErr error
			synctest.Test(t, func(t *testing.T) {
				client, err := ghpkg.NewClient("synthetic-token", ghpkg.WithHTTPClient(&http.Client{Timeout: time.Second, Transport: diagnosticTransport(func(r *http.Request) (*http.Response, error) {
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
			synctest.Test(t, func(t *testing.T) {
				h, server := newCIHealthHarness(t)
				h.Cfg.CI.Repos = []string{"acme/api"}
				logPath := filepath.Join(t.TempDir(), "errors.log")
				errorLog, err := NewErrorLog(logPath)
				require.NoError(t, err)
				require.NoError(t, server.errorLog.Close())
				server.errorLog = errorLog
				h.Poller.errorLog = errorLog
				h.Poller.listOpenPRsFn = func(context.Context, string) ([]ghPR, error) { return nil, readErr }
				h.Poller.poll(t.Context())
				health := decodeHealthStatus(t, executeHealthCheck(t.Context(), server, http.MethodGet))
				message := "polling failed for acme/api: list pull requests: " + category
				assert.False(t, health.Healthy)
				assert.True(t, health.Ready, "a retryable read stays ready so its recovery evidence is published")
				now := time.Now().UTC()
				assert.Contains(t, health.Components, storage.ComponentHealth{
					Name: "ci", Healthy: false, Message: message,
					Recovery: &storage.ComponentRecovery{ObservedAt: now, Deadline: now.Add(15 * time.Minute)},
				})
				require.NotEmpty(t, health.RecentErrors)
				assert.Contains(t, health.RecentErrors[0].Message, message)
				data, err := os.ReadFile(logPath)
				require.NoError(t, err)
				assert.Contains(t, string(data), message)
				assert.NotContains(t, string(data), "sensitive-provider-text")
				assert.NotContains(t, string(data), "synthetic-token")
				h.Poller.listOpenPRsFn = func(context.Context, string) ([]ghPR, error) { return nil, nil }
				h.Poller.poll(t.Context())
				health = decodeHealthStatus(t, executeHealthCheck(t.Context(), server, http.MethodGet))
				assert.True(t, health.Healthy)
				assert.True(t, health.Ready)
				assert.NotEmpty(t, health.RecentErrors)
			})
		})
	}
}

func TestCIHealthRetryableReadRecoveryExpiresAfterWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, server := newCIHealthHarness(t)
		h.Cfg.CI.Repos = []string{"acme/api"}
		readErr := listPRsHTTPError(t, 503)
		h.Poller.listOpenPRsFn = func(context.Context, string) ([]ghPR, error) { return nil, readErr }
		start := time.Now().UTC()
		h.Poller.poll(t.Context())
		time.Sleep(10 * time.Minute)
		h.Poller.poll(t.Context())
		health, ci := readCIHealth(t, server)
		assert.True(t, health.Ready)
		require.NotNil(t, ci.Recovery)
		assert.Equal(t, start.Add(15*time.Minute), ci.Recovery.Deadline, "repeated failures cannot extend the window")

		time.Sleep(5 * time.Minute)
		health, ci = readCIHealth(t, server)
		assert.False(t, health.Healthy)
		assert.False(t, health.Ready)
		assert.Nil(t, ci.Recovery, "a read still failing after the window needs attention")
		assert.Equal(t, "polling failed for acme/api: list pull requests: HTTP 503", ci.Message)
	})
}

func TestCIHealthPermanentReadFailureHasNoRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, server := newCIHealthHarness(t)
		h.Cfg.CI.Repos = []string{"acme/api"}
		readErr := listPRsHTTPError(t, 404)
		h.Poller.listOpenPRsFn = func(context.Context, string) ([]ghPR, error) { return nil, readErr }
		h.Poller.poll(t.Context())
		health, ci := readCIHealth(t, server)
		assert.False(t, health.Healthy)
		assert.False(t, health.Ready)
		assert.Nil(t, ci.Recovery)
	})
}

func TestCIHealthEarlierFailureBlocksLaterListRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, server := newCIHealthHarness(t)
		h.Cfg.CI.Repos = []string{"acme/api"}
		readErr := listPRsHTTPError(t, 404)
		h.Poller.listOpenPRsFn = func(context.Context, string) ([]ghPR, error) { return nil, readErr }
		h.Poller.poll(t.Context())
		readErr = listPRsHTTPError(t, 503)
		h.Poller.poll(t.Context())
		health, ci := readCIHealth(t, server)
		assert.False(t, health.Ready)
		assert.Nil(t, ci.Recovery, "the unconfirmed 404 still needs attention")
	})
}

func TestCIHealthRecoveryCoversOnlyPullRequestListFailures(t *testing.T) {
	readErr := listPRsHTTPError(t, 503)
	assert.False(t, recoverableListRead(fmt.Errorf("PR #1: %w", readErr)),
		"a GitHub read failure while processing a pull request can hide other failures")
}

func listPRsHTTPError(t *testing.T, status int) error {
	t.Helper()
	return githubReadError(t, status, "/repos/acme/api/pulls", func(client *ghpkg.Client) error {
		_, err := client.ListOpenPullRequests(t.Context(), "acme/api")
		return err
	})
}

func TestCIHealthSafeDiscoveryDiagnosticsAndRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		readErr := discoveryHTTP503Error(t)
		h, server := newCIHealthHarness(t)
		h.Cfg.CI.Repos = []string{"acme/*"}
		h.Poller.repoResolver.listReposFn = func(context.Context, string, string) ([]string, error) { return nil, readErr }
		h.Poller.poll(t.Context())
		health := decodeHealthStatus(t, executeHealthCheck(t.Context(), server, http.MethodGet))
		assert.False(t, health.Healthy)
		assert.False(t, health.Ready, "discovery failures alert without a recovery window")
		assert.Contains(t, health.Components, storage.ComponentHealth{Name: "ci", Healthy: false, Message: "repository discovery failed: list organization repositories: HTTP 503"})
		require.NotEmpty(t, health.RecentErrors)
		assert.Contains(t, health.RecentErrors[0].Message, "list organization repositories: HTTP 503")
		assert.NotContains(t, health.RecentErrors[0].Message, "sensitive-provider-text")
		h.Poller.repoResolver.listReposFn = func(context.Context, string, string) ([]string, error) { return []string{"acme/api"}, nil }
		h.Poller.listOpenPRsFn = func(context.Context, string) ([]ghPR, error) { return nil, nil }
		time.Sleep(15 * time.Minute)
		h.Poller.poll(t.Context())
		assert.True(t, decodeHealthStatus(t, executeHealthCheck(t.Context(), server, http.MethodGet)).Healthy)
	})
}
