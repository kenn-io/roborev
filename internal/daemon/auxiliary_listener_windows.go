//go:build windows

package daemon

import (
	"context"
	"errors"
	"net"
)

var errUnixSocketsUnsupported = errors.New("unix sockets are not supported on Windows")

func listenUnixEndpoint(context.Context, DaemonEndpoint) (net.Listener, error) {
	return nil, errUnixSocketsUnsupported
}

func listenAuxiliaryEndpoint(context.Context, DaemonEndpoint) (net.Listener, *DaemonEndpoint, error) {
	return nil, nil, nil
}
