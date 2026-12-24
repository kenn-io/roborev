// Package daemontest holds test fixtures that the daemon and its parts share.
package daemontest

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	ghpkg "go.kenn.io/roborev/internal/github"
)

type DiagnosticTransport func(*http.Request) (*http.Response, error)

func (f DiagnosticTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func DiscoveryHTTP503Error(t *testing.T) error {
	t.Helper()
	client, err := ghpkg.NewClient("", ghpkg.WithHTTPClient(&http.Client{Transport: DiagnosticTransport(func(r *http.Request) (*http.Response, error) {
		assert.Equal(t, "/orgs/acme/repos", r.URL.Path)
		return &http.Response{StatusCode: 503, Request: r, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"message":"sensitive-provider-text"}`))}, nil
	})}))
	require.NoError(t, err)
	_, readErr := client.ListOwnerRepos(t.Context(), "acme", 100)
	require.Error(t, readErr)
	return readErr
}
