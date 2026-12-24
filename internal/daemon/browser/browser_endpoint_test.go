package browser

import (
	"net"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon/daemontest"
)

func TestBrowserEndpointResolution(t *testing.T) {
	t.Run("disabled", func(t *testing.T) {
		endpoint, err := ResolveBrowserEndpoint(t.Context(), config.WebConfig{Enabled: false}, false)
		require.NoError(t, err)
		assert.False(t, endpoint.Enabled)
		assert.Nil(t, endpoint.Listener)
	})

	t.Run("ephemeral loopback", func(t *testing.T) {
		endpoint, err := ResolveBrowserEndpoint(t.Context(), config.WebConfig{Enabled: true, Listen: "127.0.0.1:0"}, false)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, endpoint.Listener.Close()) })
		assert.True(t, endpoint.Enabled)
		assert.Equal(t, endpoint.Listener.Addr().String(), endpoint.Address)
		assert.Equal(t, "http://"+endpoint.Address, endpoint.Origin)
		assert.NotEmpty(t, endpoint.DialAddress)
	})

	t.Run("public origin does not change bind", func(t *testing.T) {
		endpoint, err := ResolveBrowserEndpoint(t.Context(), config.WebConfig{
			Enabled: true, Listen: "127.0.0.1:0", PublicOrigin: "https://reviews.example.com", AuthToken: daemontest.BrowserAuthToken,
		}, true)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, endpoint.Listener.Close()) })
		assert.Equal(t, "https://reviews.example.com", endpoint.Origin)
		assert.Contains(t, endpoint.Address, "127.0.0.1:")
		assert.Equal(t, "token", endpoint.Authentication)
	})

	t.Run("proxy authentication", func(t *testing.T) {
		endpoint, err := ResolveBrowserEndpoint(t.Context(), config.WebConfig{
			Enabled:      true,
			Listen:       "127.0.0.1:0",
			PublicOrigin: "https://reviews.example.com",
			AuthMode:     config.WebAuthModeProxy,
		}, false)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, endpoint.Listener.Close()) })
		assert.Equal(t, "proxy", endpoint.Authentication)
	})

	const primary = "http://server.local:7374"
	const public = "https://reviews.example.com"
	for _, tc := range []struct {
		name                   string
		origins                []string
		publicOrigin, authMode string
		hasCredential          bool
		wantOrigin, wantErr    string
	}{
		{name: "first listed origin", origins: []string{primary, public}, hasCredential: true, wantOrigin: primary},
		{name: "public origin takes precedence", origins: []string{primary}, publicOrigin: public, hasCredential: true, wantOrigin: public},
		{name: "missing list", publicOrigin: public, hasCredential: true, wantErr: "allowed_origins"},
		{name: "missing credential", origins: []string{primary}, wantErr: "authentication"},
		{name: "proxy mode", origins: []string{primary}, publicOrigin: public, authMode: config.WebAuthModeProxy, hasCredential: true, wantErr: "authentication"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			endpoint, err := ResolveBrowserEndpoint(t.Context(), config.WebConfig{
				Enabled: true, Listen: "0.0.0.0:0", AllowedOrigins: tc.origins,
				PublicOrigin: tc.publicOrigin, AuthMode: tc.authMode,
			}, tc.hasCredential)
			if endpoint.Listener != nil {
				t.Cleanup(func() { require.NoError(t, endpoint.Listener.Close()) })
			}
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				assert.Nil(t, endpoint.Listener)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.wantOrigin, endpoint.Origin)
			assert.Equal(t, "token", endpoint.Authentication)
		})
	}
}

func TestBrowserDialAddressUsesLoopbackForUnspecifiedBind(t *testing.T) {
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "0.0.0.0:0")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, listener.Close()) })
	assert.True(t, net.ParseIP(dialAddress(listener.Addr()).Hostname()).IsLoopback())
}
