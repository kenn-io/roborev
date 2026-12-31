package browser

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func testBrowserPolicy(t *testing.T, authentication string) BrowserPolicy {
	t.Helper()
	endpoint := BrowserEndpoint{
		Address:        "127.0.0.1:7374",
		Origin:         "https://reviews.example.com",
		Enabled:        true,
		Authentication: authentication,
	}
	policy, err := NewBrowserPolicy(endpoint, "http://127.0.0.1:5173")
	require.NoError(t, err)
	return policy
}

func TestBrowserPolicyValidatesExactHostAndOrigin(t *testing.T) {
	policy := testBrowserPolicy(t, "token")
	for _, host := range []string{"127.0.0.1:7374", "reviews.example.com", "127.0.0.1:5173", "REVIEWS.EXAMPLE.COM"} {
		req := httptest.NewRequestWithContext(t.Context(), "GET", "http://example.invalid/", nil)
		req.Host = host
		require.NoError(t, policy.ValidateHost(req), host)
	}
	for _, host := range []string{"", "reviews.example.com.attacker.test", "user@reviews.example.com", "reviews.example.com:bad"} {
		req := httptest.NewRequestWithContext(t.Context(), "GET", "http://example.invalid/", nil)
		req.Host = host
		require.Error(t, policy.ValidateHost(req), host)
	}

	req := httptest.NewRequestWithContext(t.Context(), "POST", "http://example.invalid/", nil)
	req.Header.Set("Origin", "https://reviews.example.com")
	require.NoError(t, policy.ValidateOrigin(req))
	for _, origin := range []string{"", "null", "https://reviews.example.com.attacker.test", "https://reviews.example.com/path"} {
		req.Header.Set("Origin", origin)
		require.Error(t, policy.ValidateOrigin(req), origin)
	}
}

func TestBrowserPolicyLocalSessionRequiresEveryTrustCondition(t *testing.T) {
	policy := testBrowserPolicy(t, "local")
	request := httptest.NewRequestWithContext(t.Context(), "POST", "http://127.0.0.1:7374/api/ui/session/bootstrap", nil)
	request.Host = "127.0.0.1:7374"
	request.RemoteAddr = "127.0.0.1:50000"
	request.Header.Set("Origin", "http://127.0.0.1:5173")
	assert.True(t, policy.AllowsLocalSession(request))
	request.Header.Del("Origin")
	assert.True(t, policy.AllowsLocalSession(request))
	request.Header.Set("Origin", "http://127.0.0.1:5173")

	mutations := []func(*httpRequest){
		func(req *httpRequest) { req.RemoteAddr = "192.0.2.1:50000" },
		func(req *httpRequest) { req.Host = "reviews.example.com" },
		func(req *httpRequest) { req.Header.Set("Origin", "https://reviews.example.com") },
		func(req *httpRequest) { req.Header.Set("Origin", "null") },
		func(req *httpRequest) { req.Header.Set("X-Forwarded-For", "192.0.2.1") },
		func(req *httpRequest) { req.Header.Set("Via", "1.1 proxy") },
		func(req *httpRequest) { req.Header.Set("X-Forwarded-For", "") },
	}
	for _, mutate := range mutations {
		req := httptest.NewRequestWithContext(t.Context(), "POST", "http://127.0.0.1:7374/", nil)
		req.Host = request.Host
		req.RemoteAddr = request.RemoteAddr
		req.Header = request.Header.Clone()
		mutate((*httpRequest)(req))
		assert.False(t, policy.AllowsLocalSession(req))
	}
	assert.False(t, testBrowserPolicy(t, "token").AllowsLocalSession(request))
}

func TestBrowserPolicyProxySessionRequiresEveryTrustCondition(t *testing.T) {
	policy := testBrowserPolicy(t, "proxy")
	request := httptest.NewRequestWithContext(t.Context(), "POST", "http://127.0.0.1:7374/api/ui/session/bootstrap", nil)
	request.Host = "reviews.example.com"
	request.RemoteAddr = "127.0.0.1:50000"
	request.Header.Set("Origin", "https://reviews.example.com")
	request.Header.Set("X-Forwarded-For", "192.0.2.1")
	assert.True(t, policy.AllowsProxySession(request))

	mutations := []func(*httpRequest){
		func(req *httpRequest) { req.Header.Del("X-Forwarded-For") },
		func(req *httpRequest) { req.Header.Set("X-Forwarded-For", "") },
		func(req *httpRequest) {
			req.Header.Del("X-Forwarded-For")
			req.Header.Set("Via", "1.1 proxy")
		},
		func(req *httpRequest) { req.Host = "127.0.0.1:7374" },
		func(req *httpRequest) { req.Header.Set("Origin", "https://attacker.example") },
	}
	for _, mutate := range mutations {
		req := request.Clone(request.Context())
		req.Host = request.Host
		req.RemoteAddr = request.RemoteAddr
		req.Header = request.Header.Clone()
		mutate((*httpRequest)(req))
		assert.False(t, policy.AllowsProxySession(req))
	}
}

type httpRequest = http.Request

func TestBrowserPolicyAcceptsListedOrigins(t *testing.T) {
	endpoint := BrowserEndpoint{
		Address: "0.0.0.0:7374", NonLoopback: true, Authentication: "token",
		Origin:         "https://reviews.example.com",
		AllowedOrigins: []string{"http://server.local:7374", "https://192.0.2.10", "http://localhost:8080"},
	}
	policy, err := NewBrowserPolicy(endpoint, "")
	require.NoError(t, err)
	a := assert.New(t)
	for _, origin := range []string{endpoint.Origin, "http://server.local:7374", "https://192.0.2.10", "http://localhost:8080"} {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, origin, nil)
		req.RemoteAddr = "127.0.0.1:50000"
		req.Header.Set("Origin", origin)
		require.NoError(t, policy.ValidateHost(req))
		require.NoError(t, policy.ValidateOrigin(req))
		a.False(policy.AllowsLocalRequest(req))
	}
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, endpoint.Origin, nil)
	req.Header.Set("X-Forwarded-Host", "reviews.example.com")
	for _, host := range []string{endpoint.Address, "127.0.0.1:7374", "server.local", "other.example.com"} {
		req.Host = host
		require.Error(t, policy.ValidateHost(req), host)
	}
	req.Host = "reviews.example.com"
	for _, origin := range []string{"http://127.0.0.1:7374", "http://reviews.example.com", "https://192.0.2.10", "https://other.example.com"} {
		req.Header.Set("Origin", origin)
		require.Error(t, policy.ValidateOrigin(req), origin)
	}
	req.Header.Set("Origin", endpoint.Origin)
	req.Header.Add("Origin", "https://other.example.com")
	require.Error(t, policy.ValidateOrigin(req))

	// Even an explicitly configured loopback public origin on a wildcard
	// listener must never grant a shared-key login local privileges.
	endpoint.Origin = "http://127.0.0.1:7374"
	policy, err = NewBrowserPolicy(endpoint, "")
	require.NoError(t, err)
	req = httptest.NewRequestWithContext(t.Context(), http.MethodPost, endpoint.Origin, nil)
	req.RemoteAddr = "127.0.0.1:50000"
	req.Header.Set("Origin", endpoint.Origin)
	a.False(policy.AllowsLocalRequest(req))
}
