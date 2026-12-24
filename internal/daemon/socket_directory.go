package daemon

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

func checkUnixSocketDirectory(ep DaemonEndpoint) error {
	socketDir := filepath.Dir(ep.Address)
	fi, err := os.Stat(socketDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("stat socket directory: %w", err)
	}
	if !fi.IsDir() {
		return fmt.Errorf("socket directory %s is not a directory", socketDir)
	}
	if perm := fi.Mode().Perm(); perm&0o077 != 0 {
		return fmt.Errorf(
			"socket directory %s has unsafe permissions %o (must not be group/world accessible)",
			socketDir, perm,
		)
	}
	return nil
}

// checkUnixSocketPath rejects a path that holds something other than a socket,
// so a mistyped address fails before the daemon replaces a running one.
func checkUnixSocketPath(ep DaemonEndpoint) error {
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
