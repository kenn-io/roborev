package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/gofrs/flock"
	"go.kenn.io/kit/pathresolve"

	"go.kenn.io/roborev/internal/storage"
)

var errDaemonDatabaseOwned = errors.New("database is already owned by a daemon")

type daemonDatabaseOwner struct {
	*flock.Flock
	path string
}

func checkExistingDaemonDatabase(path string) error {
	if _, err := os.Stat(path); os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return err
	}
	db, err := storage.OpenReadOnly(path)
	if err != nil {
		return fmt.Errorf("failed to open database: %w", err)
	}
	defer db.Close()
	var version int
	if err := db.QueryRow("PRAGMA schema_version").Scan(&version); err != nil {
		return fmt.Errorf("failed to open database: %w", err)
	}
	return nil
}

func preflightDaemonDatabase(path string) (*daemonDatabaseOwner, error) {
	exists, err := checkDaemonDatabasePath(path)
	if err != nil || !exists {
		return nil, err
	}
	owner, err := lockDaemonDatabase(path)
	if errors.Is(err, errDaemonDatabaseOwned) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := checkExistingDaemonDatabase(path); err != nil {
		_ = owner.Close()
		return nil, err
	}
	return owner, nil
}

func checkDaemonDatabasePath(path string) (bool, error) {
	info, err := os.Stat(path)
	if err == nil {
		if info.IsDir() {
			return false, fmt.Errorf("database path %s is a directory", path)
		}
		return true, nil
	}
	if !os.IsNotExist(err) {
		return false, err
	}
	for dir := filepath.Dir(path); ; dir = filepath.Dir(dir) {
		info, err := os.Stat(dir)
		if err == nil {
			if !info.IsDir() {
				return false, fmt.Errorf("database parent %s is not a directory", dir)
			}
			return false, nil
		}
		if !os.IsNotExist(err) {
			return false, err
		}
	}
}

// lockDaemonDatabase excludes other daemon processes before SQLite is opened
// or migrated. The owner holds the lock until its database is closed.
func lockDaemonDatabase(dbPath string) (*daemonDatabaseOwner, error) {
	path, err := resolveDaemonDatabasePath(dbPath)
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
	return &daemonDatabaseOwner{Flock: lock, path: resolved}, nil
}

func resolveDaemonDatabasePath(dbPath string) (string, error) {
	path, err := filepath.Abs(dbPath)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(path)
	if err != nil && !os.IsNotExist(err) {
		return "", err
	}
	if err == nil && info.IsDir() {
		return "", fmt.Errorf("database path %s is a directory", path)
	}
	return path, nil
}

// daemonDatabaseOwnerExists checks whether another daemon currently owns the
// database lock without changing the user-visible ownership error.
func daemonDatabaseOwnerExists(dbPath string) (bool, error) {
	owner, err := lockDaemonDatabase(dbPath)
	if errors.Is(err, errDaemonDatabaseOwned) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return false, owner.Close()
}
