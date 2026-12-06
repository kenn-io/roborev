//go:build windows

package daemon

import (
	"errors"
	"net"
)

var errUnixSocketsUnsupported = errors.New("unix sockets are not supported on Windows")

func prepareUnixSocketDirectory(DaemonEndpoint) error {
	return errUnixSocketsUnsupported
}

func listenUnixEndpoint(DaemonEndpoint) (net.Listener, error) {
	return nil, errUnixSocketsUnsupported
}

func listenAuxiliaryEndpoint(DaemonEndpoint) (net.Listener, *DaemonEndpoint, error) {
	return nil, nil, nil
}
