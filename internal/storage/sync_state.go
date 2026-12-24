package storage

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"path"
	"strings"
	"uuid"
)

const SyncStateHistoricalReviewsMigrated = "historical_reviews_migrated"

// GetSyncState retrieves a value from the sync_state table.
// Returns empty string if key doesn't exist.
func (db *DB) GetSyncState(key string) (string, error) {
	return GetSyncState(context.Background(), db, key)
}

func GetSyncState(ctx context.Context, store experimentStore, key string) (string, error) {
	var value string
	err := store.QueryRowContext(ctx, `SELECT value FROM sync_state WHERE key = ?`, key).Scan(&value)
	if err == sql.ErrNoRows {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("get sync state %s: %w", key, err)
	}
	return value, nil
}

// SetSyncState sets a value in the sync_state table (upsert).
func (db *DB) SetSyncState(key, value string) error {
	return SetSyncState(context.Background(), db, key, value)
}

func SetSyncState(ctx context.Context, store experimentStore, key, value string) error {
	_, err := store.ExecContext(ctx, `
		INSERT INTO sync_state (key, value) VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value
	`, key, value)
	if err != nil {
		return fmt.Errorf("set sync state %s: %w", key, err)
	}
	return nil
}

// GetMachineID returns this machine's unique identifier, creating one if it doesn't exist.
// Caches the first successful read and regenerates empty stored values.
func (db *DB) GetMachineID() (uuid.UUID, error) {
	db.machineIDMu.Lock()
	defer db.machineIDMu.Unlock()
	if db.machineID != uuid.Nil() {
		return db.machineID, nil
	}

	// Try to insert a new ID, ignoring if one already exists
	newID := uuid.New()
	_, err := db.Exec(`
		INSERT OR IGNORE INTO sync_state (key, value) VALUES (?, ?)
	`, SyncStateMachineID, newID)
	if err != nil {
		return uuid.Nil(), fmt.Errorf("insert machine ID: %w", err)
	}

	// Always select the stored value (either ours or a concurrent caller's)
	var id string
	err = db.QueryRow(`SELECT value FROM sync_state WHERE key = ?`, SyncStateMachineID).Scan(&id)
	if err != nil {
		return uuid.Nil(), fmt.Errorf("get machine ID: %w", err)
	}

	// Treat empty value as missing (could happen from manual edits or past bugs)
	if id == "" {
		_, err = db.Exec(`UPDATE sync_state SET value = ? WHERE key = ?`, newID, SyncStateMachineID)
		if err != nil {
			return uuid.Nil(), fmt.Errorf("update empty machine ID: %w", err)
		}
		db.machineID = newID
		return db.machineID, nil
	}
	parsed, err := uuid.Parse(id) //nolint:forbidigo // sync_state TEXT value boundary.
	if err != nil {
		return uuid.Nil(), fmt.Errorf("parse machine ID: %w", err)
	}
	db.machineID = parsed
	return db.machineID, nil
}

// GetDatabaseID returns this local database's unique identifier, creating one
// if it doesn't exist. It changes only when the SQLite database is recreated.
func (db *DB) GetDatabaseID() (uuid.UUID, error) {
	id, err := db.GetOrCreateSyncStateValue(SyncStateDatabaseID, func() (string, error) {
		return uuid.New().String(), nil //nolint:forbidigo // sync_state TEXT value boundary.
	})
	if err != nil {
		return uuid.Nil(), fmt.Errorf("get database ID: %w", err)
	}
	parsed, err := uuid.Parse(id) //nolint:forbidigo // sync_state TEXT value boundary.
	if err != nil {
		return uuid.Nil(), fmt.Errorf("parse database ID: %w", err)
	}
	return parsed, nil
}

// ExtractRepoNameFromIdentity extracts a human-readable name from a git identity.
// Examples:
//   - "git@github.com:org/repo.git" -> "repo"
//   - "https://github.com/org/my-project.git" -> "my-project"
//   - "https://github.com/org/repo" -> "repo"
//   - "" -> "unknown"
func ExtractRepoNameFromIdentity(identity string) string {
	// Handle empty identity
	if identity == "" {
		return "unknown"
	}

	name := identity
	if strings.HasPrefix(name, "local://") {
		name = strings.TrimRight(strings.ReplaceAll(name, `\`, "/"), "/")
	}
	// Name a filesystem origin after the directory it points at.
	name = path.Clean(name)
	// Remove trailing .git if present
	name = strings.TrimSuffix(name, ".git")

	// Find the last path component
	// Handle both SSH (git@host:path) and HTTPS (https://host/path) formats
	if idx := strings.LastIndex(name, "/"); idx >= 0 {
		name = name[idx+1:]
	} else if idx := strings.LastIndex(name, ":"); idx >= 0 {
		// SSH format like git@github.com:org/repo - get part after last /
		afterColon := name[idx+1:]
		if _, after, ok := strings.CutLast(afterColon, "/"); ok {
			name = after
		} else {
			name = afterColon
		}
	}

	// If we ended up with empty string, use the identity as-is
	if name == "" {
		return identity
	}
	return name
}

// NullString returns nil if s is empty, otherwise returns s
func NullString(s string) any {
	if s == "" {
		return nil
	}
	return s
}

const SyncStateMachineID = "machine_id"

const SyncStateDatabaseID = "database_id" // Stable identity of this local SQLite database

// GetOrCreateSyncStateValue returns a durable key/value entry, creating it when absent.
// Empty stored values are treated as missing and replaced.
func (db *DB) GetOrCreateSyncStateValue(key string, create func() (string, error)) (string, error) {
	return GetOrCreateSyncStateValueWith(db, key, create, nil)
}

// GetOrCreateSyncStateValueWith returns key's value, creating it when absent
// or empty. Only the caller that creates the value also writes extra, in the
// same transaction, so a crash or a concurrent caller never leaves the value
// without its extra entries or overwrites them later.
func GetOrCreateSyncStateValueWith(db *DB, key string, create func() (string, error), extra map[string]string) (string, error) {
	key = strings.TrimSpace(key)
	if key == "" {
		return "", errors.New("sync state key is required")
	}
	if create == nil {
		return "", errors.New("sync state create func is required")
	}

	value, err := db.GetSyncState(key)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(value) != "" {
		return value, nil
	}

	created, err := create()
	if err != nil {
		return "", err
	}
	created = strings.TrimSpace(created)
	if created == "" {
		return "", errors.New("created sync state value is required")
	}

	tx, err := db.Begin()
	if err != nil {
		return "", fmt.Errorf("begin sync state %s: %w", key, err)
	}
	defer func() { _ = tx.Rollback() }()

	// The write comes first so the transaction takes SQLite's write lock up
	// front instead of upgrading from a read. A blank row is replaced only if
	// it still holds the blank value read above, so a concurrent creation wins.
	result, err := tx.Exec(`
		INSERT INTO sync_state (key, value) VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value
		WHERE sync_state.value = ?
	`, key, created, value)
	if err != nil {
		return "", fmt.Errorf("create sync state %s: %w", key, err)
	}
	inserted, err := result.RowsAffected()
	if err != nil {
		return "", fmt.Errorf("create sync state %s: %w", key, err)
	}
	if inserted == 1 {
		for extraKey, extraValue := range extra {
			if _, err := tx.Exec(`
				INSERT INTO sync_state (key, value) VALUES (?, ?)
				ON CONFLICT(key) DO UPDATE SET value = excluded.value
			`, extraKey, extraValue); err != nil {
				return "", fmt.Errorf("set sync state %s: %w", extraKey, err)
			}
		}
	}

	if err := tx.QueryRow(`SELECT value FROM sync_state WHERE key = ?`, key).Scan(&value); err != nil {
		return "", fmt.Errorf("get sync state %s: %w", key, err)
	}
	if err := tx.Commit(); err != nil {
		return "", fmt.Errorf("commit sync state %s: %w", key, err)
	}
	return value, nil
}

// IsSyncPlaceholder reports whether the repository has no local checkout.
func (r Repo) IsSyncPlaceholder() bool {
	return r.RootPath == r.Identity || strings.HasPrefix(r.RootPath, SyncRootPrefix)
}

const SyncRootPrefix = "sync://"
