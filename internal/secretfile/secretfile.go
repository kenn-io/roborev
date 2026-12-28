// Package secretfile guards the secret file paths handed to kit/secretref.
package secretfile

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"go.kenn.io/kit/safefileio"
	"go.kenn.io/kit/secretref"
)

// CheckPath refuses a path with leading or trailing whitespace. secretref
// trims it, which would select a different file. The error omits the path.
func CheckPath(path string) error {
	if path != strings.TrimSpace(path) {
		return &secretref.SourceError{Source: "file:", Reason: "file path has leading or trailing whitespace"}
	}
	return nil
}

// Resolve reads the private secret file at exactly path.
func Resolve(path string) (secretref.Secret, error) {
	if err := CheckPath(path); err != nil {
		return secretref.Secret{}, err
	}
	return secretref.Ref{File: path}.Resolve()
}

// ExpandHome expands ~ and ~/ without cleaning .. before the trusted walker inspects it.
func ExpandHome(path string) (string, error) {
	if path != "~" && !strings.HasPrefix(path, "~/") {
		return path, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return home + strings.TrimPrefix(path, "~"), nil
}

// ReadOwnerOnly reads a secret file under Resolve's policy, and on macOS and
// Linux also refuses one that group or others can access. Resolve accepts a
// world-readable file owned by root, which would let any local user copy a
// credential that grants access by itself.
func ReadOwnerOnly(path string) (string, error) {
	refuse := func(reason string) (string, error) {
		return "", &secretref.SourceError{Source: "file:", Reason: reason}
	}
	if err := CheckPath(path); err != nil {
		return "", err
	}
	path, err := ExpandHome(path)
	if err != nil {
		return refuse("file home directory is unavailable")
	}
	if runtime.GOOS != "windows" && !filepath.IsAbs(path) {
		cwd, err := os.Getwd()
		if err != nil {
			return refuse("file working directory is unavailable")
		}
		path = cwd + string(os.PathSeparator) + path
	}
	file, err := safefileio.OpenSecretFile(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return refuse("file is missing")
	case errors.Is(err, fs.ErrPermission):
		return refuse("file is unreadable")
	case errors.Is(err, safefileio.ErrWritableParent):
		return refuse("parent directory is writable by group or others")
	case err != nil:
		return refuse("file must be a regular file with trusted ownership, trusted permissions and parents")
	}
	defer func() { _ = file.Close() }()
	// Windows modes do not describe access; OpenSecretFile checks the ACL.
	if runtime.GOOS != "windows" {
		info, err := file.Stat()
		if err != nil {
			return refuse("file is unreadable")
		}
		if info.Mode().Perm()&0o077 != 0 {
			return refuse("file must be accessible to its owner only (0400/0600)")
		}
	}
	// The same 64 KiB bound as secretref.
	data, err := io.ReadAll(io.LimitReader(file, (64<<10)+1))
	if err != nil {
		return refuse("file is unreadable")
	}
	if len(data) > 64<<10 {
		return refuse("file exceeds 64 KiB")
	}
	return strings.TrimRight(string(data), "\r\n"), nil
}
