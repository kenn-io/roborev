package lifecycle

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/gofrs/flock"
	"go.kenn.io/kit/pathresolve"
)

var errDaemonDatabaseOwned = errors.New("database is already owned by a daemon")

type DaemonDatabaseOwner struct {
	*flock.Flock
	Path string
}

func CheckDaemonDatabasePath(path string) error {
	info, err := os.Stat(path)
	if err == nil {
		if info.IsDir() {
			return fmt.Errorf("database path %s is a directory", path)
		}
		return nil
	}
	if !os.IsNotExist(err) {
		return err
	}
	for dir := filepath.Dir(path); ; dir = filepath.Dir(dir) {
		info, err := os.Stat(dir)
		if err == nil {
			if !info.IsDir() {
				return fmt.Errorf("database parent %s is not a directory", dir)
			}
			return checkDatabaseDirectoryWritable(dir)
		}
		if !os.IsNotExist(err) {
			return err
		}
		if filepath.Dir(dir) == dir {
			return err
		}
	}
}

func checkDatabaseDirectoryWritable(dir string) error {
	// Probe effective write access without opening the database or creating its directories.
	probe, err := os.CreateTemp(dir, ".roborev-db-write-check-*")
	if err != nil {
		return fmt.Errorf("database parent %s is not writable: %w", dir, err)
	}
	probePath := probe.Name()
	closeErr := probe.Close()
	removeErr := os.Remove(probePath)
	if err := errors.Join(closeErr, removeErr); err != nil {
		return fmt.Errorf("check database parent %s: %w", dir, err)
	}
	return nil
}

// LockDaemonDatabase excludes other daemon processes before SQLite is opened
// or migrated. The owner holds the lock until its database is closed.
func LockDaemonDatabase(dbPath string) (*DaemonDatabaseOwner, error) {
	path, err := filepath.Abs(dbPath)
	if err != nil {
		return nil, fmt.Errorf("resolve database path: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("create database directory: %w", err)
	}
	// Resolve aliases so a symlink cannot give the same database a second owner.
	var resolved string
	for {
		resolved, err = pathresolve.EvalSymlinks(path)
		if err == nil {
			break
		}
		if !os.IsNotExist(err) {
			return nil, fmt.Errorf("resolve database path: %w", err)
		}
		dir, err := pathresolve.EvalSymlinks(filepath.Dir(path))
		if err != nil {
			return nil, fmt.Errorf("resolve database directory: %w", err)
		}
		path = filepath.Join(dir, filepath.Base(path))
		info, err := os.Lstat(path)
		if os.IsNotExist(err) {
			resolved = path
			break
		}
		if err != nil {
			return nil, fmt.Errorf("inspect database path: %w", err)
		}
		if info.Mode()&os.ModeSymlink == 0 {
			resolved = path
			break
		}
		target, err := os.Readlink(path)
		if err != nil {
			return nil, fmt.Errorf("read database symlink: %w", err)
		}
		path = target
		if !filepath.IsAbs(path) {
			path = filepath.Join(dir, path)
		}
	}

	lock := flock.New(resolved + ".daemon.lock")
	locked, err := lock.TryLock()
	if err != nil {
		_ = lock.Close()
		return nil, fmt.Errorf("lock daemon database: %w", err)
	}
	if !locked {
		_ = lock.Close()
		return nil, fmt.Errorf("%w: %s", errDaemonDatabaseOwned, resolved)
	}
	return &DaemonDatabaseOwner{Flock: lock, Path: resolved}, nil
}

// daemonDatabaseOwnerExists checks whether another daemon currently owns the
// database lock without changing the user-visible ownership error.
func daemonDatabaseOwnerExists(dbPath string) (bool, error) {
	owner, err := LockDaemonDatabase(dbPath)
	if errors.Is(err, errDaemonDatabaseOwned) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return false, owner.Close()
}
