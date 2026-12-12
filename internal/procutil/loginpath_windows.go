package procutil

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"

	"golang.org/x/sys/windows/registry"
)

// LoginShellPATH reads the current user PATH, including changes made since the daemon started.
func LoginShellPATH(context.Context) (string, error) {
	key, err := registry.OpenKey(registry.CURRENT_USER, `Environment`, registry.QUERY_VALUE)
	if errors.Is(err, registry.ErrNotExist) {
		return os.Getenv("PATH"), nil
	}
	if err != nil {
		return "", err
	}
	defer key.Close()
	path, err := userRegistryPATH(key)
	if err != nil {
		return "", err
	}
	merged, _ := AppendPathDirs(os.Getenv("PATH"), filepath.SplitList(path))
	return merged, nil
}

var environmentReference = regexp.MustCompile(`%[^%]+%`)

func userRegistryPATH(key registry.Key) (string, error) {
	path, kind, err := key.GetStringValue("Path")
	if errors.Is(err, registry.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if kind == registry.EXPAND_SZ {
		path = environmentReference.ReplaceAllStringFunc(path, func(ref string) string {
			value, _, err := key.GetStringValue(ref[1 : len(ref)-1])
			if err != nil {
				return ref
			}
			return value
		})
		return registry.ExpandString(path)
	}
	return path, nil
}
