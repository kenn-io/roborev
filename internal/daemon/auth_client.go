package daemon

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	kitdaemon "go.kenn.io/kit/daemon"

	"go.kenn.io/roborev/internal/auth"
	"go.kenn.io/roborev/internal/config"
)

// ErrClientConfig means the global configuration could not be loaded.
var ErrClientConfig = errors.New("cannot load daemon client config")

func loadClientAuth() (config.ClientAuth, error) {
	clientAuth, err := config.LoadGlobalClientAuth()
	if err != nil {
		return config.ClientAuth{}, fmt.Errorf("%w: %w", ErrClientConfig, err)
	}
	return clientAuth, nil
}

// readinessHTTPClient probes a listener this process just bound. No other
// process can hold that endpoint, so the key is sent over any transport.
// Ordinary CLI and TUI clients use HTTPClient instead.
func (e DaemonEndpoint) readinessHTTPClient(timeout time.Duration, startup config.ClientAuth) *http.Client {
	return auth.HTTPClient(e.BaseURL(), e.transportClient(timeout, startup.TLS), func() (string, error) {
		return startup.Key, nil
	})
}

// withoutKey keeps the endpoint's TLS settings and sends no auth_key.
func (e DaemonEndpoint) withoutKey() DaemonEndpoint {
	settings := e.startupAuth
	if settings == nil {
		loaded, err := loadClientAuth()
		if err != nil {
			return e // The request fails on the same error before it is sent.
		}
		settings = &loaded
	}
	e.startupAuth = &config.ClientAuth{TLS: settings.TLS}
	return e
}

// WithAccessError prevents an endpoint-selection failure from falling back to
// an unrelated daemon. Clients constructed from this endpoint return err.
func (e DaemonEndpoint) WithAccessError(err error) DaemonEndpoint {
	e.accessErr = err
	return e
}

const LocalAuthKeyHint = "check the daemon auth key source (auth_key, auth_key_file, ROBOREV_AUTH_KEY or ROBOREV_AUTH_KEY_FILE)"

// AuthKeyHint identifies the credentials used by this endpoint.
func (e DaemonEndpoint) AuthKeyHint() string {
	if e.IsRemote() {
		return "check key_id and secret_file (or secret_env) under [remote_client]; if the server just restarted, retry in a few seconds"
	}
	return LocalAuthKeyHint
}

type probeAuthTransport struct {
	base http.RoundTripper
	ep   DaemonEndpoint
}

func (t probeAuthTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(r)
	if err == nil && resp.StatusCode == http.StatusUnauthorized {
		resp.Body.Close()
		return nil, fmt.Errorf("%w: %s", ErrDaemonAccessDenied, t.ep.AuthKeyHint())
	}
	return resp, err
}

func probeDaemonHTTP(ctx context.Context, ep DaemonEndpoint, timeout time.Duration, client *http.Client) (*PingInfo, error) {
	clone := *client
	clone.Transport = probeAuthTransport{base: client.Transport, ep: ep}
	info, err := kitdaemon.ProbeHTTP(ctx, &clone, ep.BaseURL(), kitdaemon.ProbeOptions{ExpectedService: daemonServiceName, Timeout: timeout})
	if err != nil {
		return nil, err
	}
	return pingInfoFromKit(info), nil
}
