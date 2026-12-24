//go:build !windows

package daemon

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net"
	"os"
	"path/filepath"

	kitdaemon "go.kenn.io/kit/daemon"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemonapi"
)

func listenUnixEndpoint(ctx context.Context, ep daemonapi.DaemonEndpoint) (net.Listener, error) {
	socketDir := filepath.Dir(ep.Address)
	if err := os.MkdirAll(socketDir, 0o700); err != nil {
		return nil, fmt.Errorf("create socket directory: %w", err)
	}
	if err := daemonapi.CheckUnixSocketDirectory(ep); err != nil {
		return nil, err
	}
	resolved, err := daemonapi.ResolveSocketDirectory(ep)
	if err != nil {
		return nil, fmt.Errorf("resolve socket directory: %w", err)
	}

	// kit removes the path only when it is a socket nobody answers on.
	listener, err := kitdaemon.Listen(ctx, resolved.KitEndpoint())
	if err != nil {
		return nil, fmt.Errorf("listen on %s: %w", ep, err)
	}
	if err := os.Chmod(ep.Address, 0o600); err != nil {
		_ = listener.Close()
		return nil, fmt.Errorf("chmod socket: %w", err)
	}
	return listener, nil
}

func listenAuxiliaryEndpoint(ctx context.Context, primary daemonapi.DaemonEndpoint) (net.Listener, *daemonapi.DaemonEndpoint, error) {
	if primary.IsUnix() {
		return nil, nil, nil
	}
	endpoint := daemonapi.DaemonEndpoint{Network: "unix", Address: auxiliarySocketPath()}
	listener, err := listenUnixEndpoint(ctx, endpoint)
	if err != nil {
		return nil, nil, err
	}
	return listener, &endpoint, nil
}

func auxiliarySocketPath() string {
	dataDir := filepath.Clean(config.DataDir())
	if absolute, err := filepath.Abs(dataDir); err == nil {
		dataDir = absolute
	}
	sum := sha256.Sum256([]byte(dataDir))
	service := fmt.Sprintf("%s-%x", daemonapi.DaemonServiceName, sum[:8])
	return kitdaemon.DefaultSocketPath(service)
}
