package daemon

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testAppID          = 12345
	testInstallationID = 67890
)

// sharedTestKey generates one 2048-bit RSA key for the entire test
// binary. Key generation is ~0.5-1s per call, and most tests only
// need a valid key — not a unique one.
var (
	sharedKey     *rsa.PrivateKey
	sharedKeyPEM  string
	sharedKeyErr  error
	sharedKeyOnce sync.Once
)

func testKey(t *testing.T) (*rsa.PrivateKey, string) {
	t.Helper()
	sharedKeyOnce.Do(func() {
		key, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			sharedKeyErr = err
			return
		}
		pemBytes := pem.EncodeToMemory(&pem.Block{
			Type:  "RSA PRIVATE KEY",
			Bytes: x509.MarshalPKCS1PrivateKey(key),
		})
		sharedKey = key
		sharedKeyPEM = string(pemBytes)
	})
	require.NoError(t, sharedKeyErr, "generate test key")
	return sharedKey, sharedKeyPEM
}

func generateTestKeyPKCS8(t *testing.T) (*rsa.PrivateKey, string) {
	t.Helper()
	// PKCS8 parse test needs a PKCS8-encoded key specifically,
	// so generate a fresh one (only called once).
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err, "generate key")
	der, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err, "marshal PKCS8")
	pemBytes := pem.EncodeToMemory(&pem.Block{
		Type:  "PRIVATE KEY",
		Bytes: der,
	})
	return key, string(pemBytes)
}

func setupMockProvider(t *testing.T, handler http.HandlerFunc) (*GitHubAppTokenProvider, *httptest.Server) {
	t.Helper()
	_, pemData := testKey(t)
	tp, err := NewGitHubAppTokenProvider(testAppID, pemData)
	require.NoError(t, err, "new provider")
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	tp.baseURL = srv.URL
	return tp, srv
}

func parseInsecureJWT(t *testing.T, token string) (map[string]any, map[string]any) {
	t.Helper()
	parts := strings.Split(token, ".")
	require.Len(t, parts, 3, "expected 3 JWT parts, got %d", len(parts))

	headerBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
	require.NoError(t, err, "decode header")
	var header map[string]any
	if err := json.Unmarshal(headerBytes, &header); err != nil {
		require.Condition(t, func() bool {
			return false
		}, "parse header: %v", err)
	}

	payloadBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	require.NoError(t, err, "decode payload")
	var payload map[string]any
	if err := json.Unmarshal(payloadBytes, &payload); err != nil {
		require.Condition(t, func() bool {
			return false
		}, "parse payload: %v", err)
	}
	return header, payload
}

func TestParsePrivateKey_PKCS1(t *testing.T) {
	t.Parallel()
	_, pemData := testKey(t)
	key, err := parsePrivateKey([]byte(pemData))
	require.NoError(t, err, "parse PKCS1")
	require.NotNil(t, key)
}

func TestParsePrivateKey_PKCS8(t *testing.T) {
	t.Parallel()
	_, pemData := generateTestKeyPKCS8(t)
	key, err := parsePrivateKey([]byte(pemData))
	require.NoError(t, err, "parse PKCS8")
	require.NotNil(t, key)
}

func TestParsePrivateKey_Invalid(t *testing.T) {
	_, err := parsePrivateKey([]byte("not a PEM"))
	require.Error(t, err)
	require.Contains(t, err.Error(), "no PEM block")
}

func TestSignJWT_Structure(t *testing.T) {
	_, pemData := testKey(t)
	tp, err := NewGitHubAppTokenProvider(testAppID, pemData)
	require.NoError(t, err, "new provider")

	jwt, err := tp.signJWT()
	require.NoError(t, err, "sign JWT")

	header, payload := parseInsecureJWT(t, jwt)

	if header["alg"] != "RS256" {
		assert.Condition(t, func() bool {
			return false
		}, "expected alg RS256, got %v", header["alg"])
	}
	if header["typ"] != "JWT" {
		assert.Condition(t, func() bool {
			return false
		}, "expected typ JWT, got %v", header["typ"])
	}

	iss, ok := payload["iss"].(float64)
	assert.False(t, !ok || int64(iss) != testAppID, "expected iss=%d, got %v", testAppID, payload["iss"])

	iat, ok := payload["iat"].(float64)
	require.True(t, ok, "missing iat")
	exp, ok := payload["exp"].(float64)
	if !ok {
		require.Condition(t, func() bool {
			return false

			// assert relative invariants to avoid flaky tests under slow execution
		}, "missing exp")
	}

	if exp-iat != 660 {
		assert.Condition(t, func() bool {
			return false
		}, "expected duration (exp-iat) to be 660s, got %v", exp-iat)
	}

	now := float64(time.Now().Unix())
	assert.False(t, iat > now+60 || iat < now-600, "iat %v out of bounds (now: %v)", iat, now)
	assert.False(t, exp > now+660 || exp < now+60, "exp %v out of bounds (now: %v)", exp, now)
}

type mockResponse struct {
	path string
	body map[string]any
}

type mockServer struct {
	callCount int
	responses []mockResponse
	t         *testing.T
}

func (m *mockServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	m.callCount++
	if !assert.LessOrEqual(m.t, m.callCount, len(m.responses), "unexpected call %d", m.callCount) {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}

	resp := m.responses[m.callCount-1]

	// Verify Authorization header has Bearer JWT
	auth := r.Header.Get("Authorization")
	assert.True(m.t, strings.HasPrefix(auth, "Bearer "), "expected Bearer auth, got: %s", auth)

	if resp.path != "" {
		assert.Equal(m.t, resp.path, r.URL.Path, "unexpected path")
	}

	// Verify User-Agent is set
	ua := r.Header.Get("User-Agent")
	assert.Equal(m.t, "roborev", ua, "expected User-Agent")

	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(resp.body)
}

func TestTokenCaching(t *testing.T) {
	mock := &mockServer{
		t: t,
		responses: []mockResponse{
			{
				path: fmt.Sprintf("/app/installations/%d/access_tokens", testInstallationID),
				body: map[string]any{
					"token":      "ghs_test_token_123",
					"expires_at": time.Now().Add(1 * time.Hour).Format(time.RFC3339),
				},
			},
		},
	}
	tp, _ := setupMockProvider(t, mock.ServeHTTP)

	// First call should hit the server
	token1, err := tp.TokenForInstallation(t.Context(), testInstallationID)
	require.NoError(t, err, "first TokenForInstallation(t.Context())")
	assert.Equal(t, "ghs_test_token_123", token1)
	assert.Equal(t, 1, mock.callCount)

	// Second call should use cache
	token2, err := tp.TokenForInstallation(t.Context(), testInstallationID)
	require.NoError(t, err, "second TokenForInstallation(t.Context())")
	assert.Equal(t, token1, token2)
	assert.Equal(t, 1, mock.callCount)
}

func TestTokenRefreshOnExpiry(t *testing.T) {
	mock := &mockServer{
		t: t,
		responses: []mockResponse{
			{
				path: fmt.Sprintf("/app/installations/%d/access_tokens", testInstallationID),
				body: map[string]any{
					"token":      "ghs_old",
					"expires_at": time.Now().Add(1 * time.Second).Format(time.RFC3339),
				},
			},
			{
				path: fmt.Sprintf("/app/installations/%d/access_tokens", testInstallationID),
				body: map[string]any{
					"token":      "ghs_refreshed",
					"expires_at": time.Now().Add(1 * time.Hour).Format(time.RFC3339),
				},
			},
		},
	}
	tp, _ := setupMockProvider(t, mock.ServeHTTP)

	// First call caches expiring token
	token1, err := tp.TokenForInstallation(t.Context(), testInstallationID)
	require.NoError(t, err, "first TokenForInstallation(t.Context())")
	assert.Equal(t, "ghs_old", token1)

	// Second call should refresh since token is within 5 min buffer
	token2, err := tp.TokenForInstallation(t.Context(), testInstallationID)
	require.NoError(t, err, "second TokenForInstallation(t.Context())")
	assert.Equal(t, "ghs_refreshed", token2)
	assert.Equal(t, 2, mock.callCount)
}

func TestTokenExchangeError(t *testing.T) {
	tp, _ := setupMockProvider(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		w.Write([]byte(`{"message":"Bad credentials"}`))
	})

	_, err := tp.TokenForInstallation(t.Context(), testInstallationID)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "401")
}

func TestTokenCaching_MultipleInstallations(t *testing.T) {
	mock := &mockServer{
		t: t,
		responses: []mockResponse{
			{
				path: "/app/installations/111/access_tokens",
				body: map[string]any{
					"token":      "ghs_token_for_111",
					"expires_at": time.Now().Add(1 * time.Hour).Format(time.RFC3339),
				},
			},
			{
				path: "/app/installations/222/access_tokens",
				body: map[string]any{
					"token":      "ghs_token_for_222",
					"expires_at": time.Now().Add(1 * time.Hour).Format(time.RFC3339),
				},
			},
		},
	}
	tp, _ := setupMockProvider(t, mock.ServeHTTP)

	// Get token for installation 111
	token1, err := tp.TokenForInstallation(t.Context(), 111)
	require.NoError(t, err, "TokenForInstallation(t.Context(), 111)")
	assert.Equal(t, "ghs_token_for_111", token1)
	assert.Equal(t, 1, mock.callCount)

	// Get token for installation 222
	token2, err := tp.TokenForInstallation(t.Context(), 222)
	require.NoError(t, err, "TokenForInstallation(t.Context(), 222)")
	assert.Equal(t, "ghs_token_for_222", token2)
	assert.Equal(t, 2, mock.callCount)

	// Re-request installation 111 — should be cached
	token1b, err := tp.TokenForInstallation(t.Context(), 111)
	require.NoError(t, err, "TokenForInstallation(t.Context(), 111) cached")
	assert.Equal(t, "ghs_token_for_111", token1b)
	assert.Equal(t, 2, mock.callCount)

	// Re-request installation 222 — should be cached
	token2b, err := tp.TokenForInstallation(t.Context(), 222)
	require.NoError(t, err, "TokenForInstallation(t.Context(), 222) cached")
	assert.Equal(t, "ghs_token_for_222", token2b)
	assert.Equal(t, 2, mock.callCount)
}

type tokenBlackholeConn struct {
	*tls.Conn
	drop *atomic.Bool
}

func (c *tokenBlackholeConn) Write(b []byte) (int, error) {
	if c.drop.Load() {
		return len(b), nil
	}
	return c.Conn.Write(b)
}

func TestTokenExchangeRecoversFromBlackholedHTTP2Connection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, 2, r.ProtoMajor)
			n := calls.Add(1)
			w.WriteHeader(http.StatusCreated)
			expires := time.Now().Add(time.Hour)
			if n == 1 {
				// Within the 5-minute refresh buffer so the second lookup refreshes.
				expires = time.Now().Add(time.Second)
			}
			err := json.NewEncoder(w).Encode(map[string]any{
				"token":      fmt.Sprintf("ghs_token_%d", n),
				"expires_at": expires.Format(time.RFC3339),
			})
			assert.NoError(t, err)
		}))
		srv.EnableHTTP2 = true

		// Install a plain fake-network *http.Transport (no HTTP/2 ping config) as
		// http.DefaultTransport so TokenForInstallation exercises the real
		// DefaultHTTPTransport() wiring.
		transport := srv.Client().Transport.(*http.Transport).Clone()
		origDialTLS := transport.DialTLSContext

		var dials atomic.Int32
		var dropFirst atomic.Bool
		transport.DialTLSContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			conn, err := origDialTLS(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			tc, ok := conn.(*tls.Conn)
			if !ok {
				return conn, nil
			}
			if err := tc.HandshakeContext(ctx); err != nil {
				tc.Close()
				return nil, err
			}
			if dials.Add(1) == 1 {
				return &tokenBlackholeConn{Conn: tc, drop: &dropFirst}, nil
			}
			return tc, nil
		}

		prevDefault := http.DefaultTransport
		http.DefaultTransport = transport
		t.Cleanup(func() { http.DefaultTransport = prevDefault })

		_, pemData := testKey(t)
		tp, err := NewGitHubAppTokenProvider(testAppID, pemData)
		require.NoError(t, err)
		tp.baseURL = "https://example.com"

		token1, err := tp.TokenForInstallation(t.Context(), testInstallationID)
		require.NoError(t, err)
		assert.Equal(t, "ghs_token_1", token1)
		assert.Equal(t, int32(1), dials.Load())

		// Silently drop writes on the pooled HTTP/2 connection.
		dropFirst.Store(true)

		token2, err := tp.TokenForInstallation(t.Context(), testInstallationID)
		require.NoError(t, err)
		assert.Equal(t, "ghs_token_2", token2)
		assert.Equal(t, int32(2), dials.Load())
	})
}

func TestTokenExchangeDoesNotRetryTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			// Stay alive on the wire (HTTP/2 PINGs still succeed) without
			// sending response headers, simulating a slow server.
			<-r.Context().Done()
		}))
		srv.EnableHTTP2 = true

		prevDefault := http.DefaultTransport
		http.DefaultTransport = srv.Client().Transport
		t.Cleanup(func() { http.DefaultTransport = prevDefault })

		_, pemData := testKey(t)
		tp, err := NewGitHubAppTokenProvider(testAppID, pemData)
		require.NoError(t, err)
		tp.baseURL = "https://example.com"

		start := time.Now()
		_, err = tp.TokenForInstallation(t.Context(), testInstallationID)
		elapsed := time.Since(start)
		require.Error(t, err)
		assert.Equal(t, int32(1), calls.Load())
		assert.Equal(t, 30*time.Second, elapsed)
	})
}
