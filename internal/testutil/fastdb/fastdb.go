// Package fastdb makes SQLite databases in tests skip waiting for the disk.
package fastdb

import (
	"context"

	"modernc.org/sqlite"
)

// DisableSync turns off disk syncing for every SQLite connection this process
// opens from now on. Syncing only protects a database from a power failure or
// an operating system crash, which no test simulates, and it dominates database
// tests on Windows. Call it before a test opens a database.
func DisableSync() {
	sqlite.RegisterConnectionHook(func(conn sqlite.ExecQuerierContext, _ string) error {
		// The driver gives the hook no caller context.
		_, err := conn.ExecContext(context.Background(), "PRAGMA synchronous = OFF", nil)
		return err
	})
}
