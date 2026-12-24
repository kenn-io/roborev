package daemonapi

import (
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	kitdaemon "go.kenn.io/kit/daemon"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/testutil"
)

func TestAuthClientRefusesOtherOriginsAndRedirects(t *testing.T) {
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	writeAuthClientConfig(t, "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef")
	received := 0
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { received++; w.WriteHeader(http.StatusOK) }))
	defer target.Close()
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer origin.Close()
	client := authEndpoint(t, origin.URL).HTTPClient(time.Second)
	getRequest, err := http.NewRequestWithContext(t.Context(), http.MethodGet, target.URL, nil)
	require.NoError(t, err)
	resp, err := client.Do(getRequest)
	assert.Nil(t, resp)
	require.Error(t, err)
	postRequest, err := http.NewRequestWithContext(t.Context(), http.MethodPost, origin.URL, strings.NewReader(`{"secret":"review"}`))
	require.NoError(t, err)
	postRequest.Header.Set("Content-Type", "application/json")
	resp, err = client.Do(postRequest)
	require.NoError(t, err)
	resp.Body.Close()
	assert.Equal(t, http.StatusTemporaryRedirect, resp.StatusCode)
	assert.Zero(t, received)
}

func TestAuthClientKeepsKeyOffGuessedTCPAddress(t *testing.T) {
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	writeAuthClientConfig(t, "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef")
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	enqueue := func(ep DaemonEndpoint) (*http.Response, error) {
		request, err := http.NewRequestWithContext(
			t.Context(), http.MethodPost, server.URL+"/api/enqueue", strings.NewReader(`{"repo_path":"/synthetic/repo"}`),
		)
		if err != nil {
			return nil, err
		}
		request.Header.Set("Content-Type", "application/json")
		return ep.HTTPClient(time.Second).Do(request)
	}

	// While no daemon has published the address, another local account
	// could be listening there.
	resp, err := enqueue(authEndpoint(t, server.URL).AsGuess())
	assert.Nil(t, resp)
	require.ErrorIs(t, err, ErrGuessedEndpointAuth)
	assert.False(t, IsDaemonAccessError(err), "a guessed address means no daemon was found")
	assert.Zero(t, requests.Load(), "neither the key nor the request body may reach a guessed address")

	resp, err = enqueue(authEndpoint(t, server.URL))
	require.NoError(t, err)
	resp.Body.Close()
	assert.Equal(t, int32(1), requests.Load())
}

func TestAuthClientRejectsInvalidKeyConfigBeforeRequest(t *testing.T) {
	for _, contents := range []string{
		`auth_key = "a"`,
		`auth_key = "bad key"`,
		`auth_key = ["0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"]`,
		"auth_key = \"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef\"\ninvalid = [",
	} {
		t.Run(contents, func(t *testing.T) {
			t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
			require.NoError(t, os.WriteFile(config.GlobalConfigPath(), []byte(contents), 0o600))
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				w.WriteHeader(http.StatusOK)
			}))
			defer server.Close()
			getRequest, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+"/api/ping", nil)
			require.NoError(t, err)
			resp, err := authEndpoint(t, server.URL).HTTPClient(time.Second).Do(getRequest)
			require.ErrorIs(t, err, ErrClientConfig)
			assert.Nil(t, resp)
			assert.Zero(t, requests.Load())
			assert.NotContains(t, err.Error(), "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef")
		})
	}
}

func TestAuthDiscoverySkipsStaleProcesses(t *testing.T) {
	for _, state := range []string{"dead", "reused", "live", "unjudged"} {
		t.Run(state, func(t *testing.T) {
			t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
			writeAuthClientConfig(t, "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef")
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				assert.Equal(t, "Bearer 0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef", r.Header.Get("Authorization"))
				fmt.Fprintf(w, `{"ok":true,"service":"roborev","pid":%d}`, os.Getpid())
			}))
			defer server.Close()
			ep := authEndpoint(t, server.URL)
			rec := kitdaemon.NewRuntimeRecord(DaemonServiceName, "test-version", ep.kitEndpoint())
			switch state {
			case "dead":
				rec.PID = math.MaxInt32
				require.False(t, kitdaemon.ProcessAlive(rec.PID))
			case "reused":
				identity, ok := kitdaemon.ReadProcessIdentity(os.Getppid())
				if !ok {
					t.Skip("parent process identity unavailable")
				}
				rec.ProcessIdentityV2 = identity
				require.Equal(t, kitdaemon.ProcessIdentityMismatch, kitdaemon.CompareRuntimeProcessIdentity(rec))
			case "unjudged":
				rec = testutil.UnknownRuntimeRecord(ep.Network, ep.Address)
			}
			path, err := RuntimeStore().Write(rec)
			require.NoError(t, err)
			var before []byte
			if state == "unjudged" {
				before, err = os.ReadFile(path)
				require.NoError(t, err)
			}
			_, err = GetAnyRunningDaemonContext(t.Context())
			if state == "live" {
				require.NoError(t, err)
				assert.EqualValues(t, 1, requests.Load())
				return
			}
			require.ErrorIs(t, err, os.ErrNotExist)
			cleaned := CleanupZombieDaemons(ep)
			assert.Zero(t, requests.Load(), "stale discovery and cleanup must not send credentials")
			if state == "unjudged" {
				assert.Zero(t, cleaned)
				after, err := os.ReadFile(path)
				require.NoError(t, err)
				assert.Equal(t, before, after)
			}
		})
	}
}

func TestAuthClientConfigFailureIsTerminal(t *testing.T) {
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	require.NoError(t, os.WriteFile(config.GlobalConfigPath(), []byte("auth_key = secret-never-print"), 0o600))
	_, err := GetAnyRunningDaemonContext(t.Context())
	require.Error(t, err)
	require.ErrorIs(t, err, ErrClientConfig)
	assert.True(t, IsDaemonAccessError(err))
	assert.NotContains(t, err.Error(), "access denied")
	assert.Contains(t, err.Error(), "config")
	assert.NotContains(t, err.Error(), "secret-never-print")
}

func authEndpoint(t *testing.T, rawURL string) DaemonEndpoint {
	t.Helper()
	ep, err := ParseEndpoint(strings.TrimPrefix(rawURL, "http://"))
	require.NoError(t, err)
	return ep
}

func writeAuthClientConfig(t *testing.T, key string) {
	t.Helper()
	require.NoError(t, os.WriteFile(config.GlobalConfigPath(), []byte(`auth_key = "`+key+`"`), 0o600))
}
