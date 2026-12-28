package daemonapi

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"go.kenn.io/kit/safefileio"
)

// ResolveSocketDirectory follows a symlinked socket directory, which the
// listener refuses. Clients keep using the path from the configuration.
func ResolveSocketDirectory(ep DaemonEndpoint) (DaemonEndpoint, error) {
	dir, err := filepath.EvalSymlinks(filepath.Dir(ep.Address))
	if err != nil {
		return ep, err
	}
	ep.Address = filepath.Join(dir, filepath.Base(ep.Address))
	return ep, nil
}

// CheckUnixSocketDirectory applies the listener's rules for the socket
// directory, so an unusable one fails before the daemon replaces a running one.
// A missing directory is fine: the daemon creates it.
func CheckUnixSocketDirectory(ep DaemonEndpoint) error {
	ep, err := ResolveSocketDirectory(ep)
	if err == nil {
		err = safefileio.ValidatePrivateDir(filepath.Dir(ep.Address))
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("socket directory: %w", err)
	}
	return nil
}

// CheckUnixSocketPath rejects a path that holds something other than a socket,
// so a mistyped address fails before the daemon replaces a running one.
func CheckUnixSocketPath(ep DaemonEndpoint) error {
	info, err := os.Lstat(ep.Address)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect socket path: %w", err)
	}
	if info.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("socket path %s exists and is not a socket", ep.Address)
	}
	return nil
}
