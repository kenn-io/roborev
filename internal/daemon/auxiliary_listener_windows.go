//go:build windows

package daemon

import (
	"context"
	"errors"
	"net"

	"go.kenn.io/roborev/internal/daemonapi"
)

var errUnixSocketsUnsupported = errors.New("unix sockets are not supported on Windows")

func listenUnixEndpoint(context.Context, daemonapi.DaemonEndpoint) (net.Listener, error) {
	return nil, errUnixSocketsUnsupported
}

func listenAuxiliaryEndpoint(context.Context, daemonapi.DaemonEndpoint) (net.Listener, *daemonapi.DaemonEndpoint, error) {
	return nil, nil, nil
}
