package daemonapi

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

func CheckUnixSocketDirectory(ep DaemonEndpoint) error {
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
