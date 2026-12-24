package daemon

import (
	"crypto/tls"
	"net"

	"go.kenn.io/roborev/internal/config"
)

// PreparedStartup holds the listener and endpoint validated before replacing
// another daemon that uses the same data directory.
type PreparedStartup struct {
	endpoint        DaemonEndpoint
	listener        net.Listener
	socketActivated bool
}

// PrepareStartup validates startup settings and loads startup credentials.
func PrepareStartup(cfg *config.Config) (*PreparedStartup, error) {
	listener, endpoint, err := getSystemdListenerForServer()
	if err != nil {
		return nil, err
	}
	socketActivated := listener != nil
	if !socketActivated {
		endpoint, err = ParseEndpoint(cfg.ServerAddr)
		if err != nil {
			return nil, err
		}
	}
	closeListenerOnError := func() {
		if listener != nil {
			_ = listener.Close()
		}
	}
	if endpoint.IsUnix() && !socketActivated {
		if err := checkUnixSocketDirectory(endpoint); err != nil {
			return nil, err
		}
		if err := checkUnixSocketPath(endpoint); err != nil {
			return nil, err
		}
	}
	if !endpoint.IsUnix() && cfg.DaemonTLS.Enabled() {
		if _, err := clientTLSConfig(cfg.DaemonTLS); err != nil {
			closeListenerOnError()
			return nil, err
		}
	}
	_, err = prepareListenerTLS(endpoint, cfg.DaemonTLS)
	if err != nil {
		closeListenerOnError()
		return nil, err
	}
	_, err = prepareRemoteStartup(cfg.Remote)
	if err != nil {
		closeListenerOnError()
		return nil, err
	}
	return &PreparedStartup{
		endpoint:        endpoint,
		listener:        listener,
		socketActivated: socketActivated,
	}, nil
}

// Close releases any socket-activated listener retained during preparation.
func (p *PreparedStartup) Close() error {
	if p == nil || p.listener == nil {
		return nil
	}
	err := p.listener.Close()
	p.listener = nil
	return err
}

// WithPreparedStartup uses startup resources validated before daemon takeover.
func WithPreparedStartup(prepared *PreparedStartup) ServerOption {
	return func(server *Server) {
		server.preparedStartup = prepared
	}
}

func prepareListenerTLS(endpoint DaemonEndpoint, settings config.DaemonTLSConfig) (*tls.Config, error) {
	if endpoint.IsUnix() || !settings.Enabled() {
		return nil, nil
	}
	return serverTLSConfig(settings)
}
