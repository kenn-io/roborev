package procutil

import (
	"context"
	"errors"

	"golang.org/x/sys/windows/registry"
)

// LoginShellPATH reads the current user PATH, including changes made since the daemon started.
func LoginShellPATH(context.Context) (string, error) {
	key, err := registry.OpenKey(registry.CURRENT_USER, `Environment`, registry.QUERY_VALUE)
	if errors.Is(err, registry.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	defer key.Close()
	return userRegistryPATH(key)
}

func userRegistryPATH(key registry.Key) (string, error) {
	path, kind, err := key.GetStringValue("Path")
	if errors.Is(err, registry.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if kind == registry.EXPAND_SZ {
		return registry.ExpandString(path)
	}
	return path, nil
}
