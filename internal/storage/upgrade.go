package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"go.kenn.io/kit/atomicfile"
)

// NeedsStagedUpgrade reports whether an existing database still needs content
// compression or historical review conversion. New databases open normally.
func NeedsStagedUpgrade(ctx context.Context, path string) (bool, error) {
	if _, err := os.Stat(path); os.IsNotExist(err) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	db, err := OpenReadOnly(path)
	if err != nil {
		return false, err
	}
	defer db.Close()
	var jobs, migrations bool
	if err := db.QueryRowContext(ctx, `SELECT
		EXISTS(SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = 'review_jobs'),
		EXISTS(SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = 'schema_migrations')`).Scan(&jobs, &migrations); err != nil {
		return false, err
	}
	if !jobs || !migrations {
		return jobs, nil
	}
	var version int
	if err := db.QueryRowContext(ctx, `SELECT COALESCE(MAX(version), 0) FROM schema_migrations`).Scan(&version); err != nil {
		return false, err
	}
	if version > schemaMigrations[len(schemaMigrations)-1].version {
		return false, nil
	}
	if version < 2 {
		return true, nil
	}
	var stateTable bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = 'sync_state')`).Scan(&stateTable); err != nil {
		return false, err
	}
	if !stateTable {
		return true, nil
	}
	var done bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sync_state WHERE key = ? AND value = 'done')`, SyncStateHistoricalReviewsMigrated).Scan(&done); err != nil {
		return false, err
	}
	return !done, nil
}

// StageUpgrade copies the read-only source, including its WAL, and migrates
// the copy. The caller must publish or abort the returned file.
func StageUpgrade(ctx context.Context, path string, source *DB) (_ *atomicfile.File, err error) {
	stage, err := atomicfile.Create(path, atomicfile.WithPreserveMode())
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, stage.Abort())
		}
	}()
	// VACUUM INTO fails on the source's view connections, which shadow indexed tables.
	plain, err := OpenReadOnly(path)
	if err != nil {
		return nil, err
	}
	defer plain.Close()
	if _, err = plain.ExecContext(ctx, `VACUUM INTO ?`, stage.TempName()); err != nil {
		return nil, fmt.Errorf("copy database for upgrade: %w", err)
	}
	var db *DB
	db, err = Open(stage.TempName())
	if err != nil {
		return nil, fmt.Errorf("upgrade staged database: %w", err)
	}
	if err = db.SetSyncState(SyncStateDatabaseID, source.upgradeID.String()); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("preserve upgrade cursor identity: %w", err)
	}
	if err = db.Close(); err != nil {
		return nil, fmt.Errorf("close staged database: %w", err)
	}
	return stage, nil
}

// RemoveAbandonedUpgrades removes staged files left by an interrupted daemon.
// Call only while holding the daemon database lock.
func RemoveAbandonedUpgrades(path string) error {
	entries, err := os.ReadDir(filepath.Dir(path))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	prefix := "." + filepath.Base(path) + ".tmp-"
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), prefix) {
			continue
		}
		name := filepath.Join(filepath.Dir(path), entry.Name())
		if err := os.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove abandoned upgrade: %w", err)
		}
	}
	return nil
}

// UpgradeFingerprint detects changes to the source database and its WAL.
type UpgradeFingerprint struct {
	files [2]os.FileInfo
}

func FingerprintUpgradeSource(path string) (UpgradeFingerprint, error) {
	var fingerprint UpgradeFingerprint
	for i, name := range []string{path, path + "-wal"} {
		info, err := os.Stat(name)
		if errors.Is(err, os.ErrNotExist) && i == 1 {
			continue
		}
		if err != nil {
			return fingerprint, err
		}
		fingerprint.files[i] = info
	}
	return fingerprint, nil
}

func (f UpgradeFingerprint) Equal(other UpgradeFingerprint) bool {
	for i := range f.files {
		a, b := f.files[i], other.files[i]
		if a == nil || b == nil {
			if a != nil || b != nil {
				return false
			}
			continue
		}
		if !os.SameFile(a, b) || a.Size() != b.Size() || !a.ModTime().Equal(b.ModTime()) {
			return false
		}
	}
	return true
}

// CheckpointUpgradeSource flushes the old WAL before the replacement appears.
// All source readers must be closed first.
func CheckpointUpgradeSource(ctx context.Context, path string) error {
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return err
	}
	var busy, frames, checkpointed int
	err = db.QueryRowContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&busy, &frames, &checkpointed)
	closeErr := db.Close()
	if err != nil {
		return errors.Join(err, closeErr)
	}
	if busy != 0 {
		return errors.Join(errors.New("database checkpoint is busy"), closeErr)
	}
	if closeErr != nil {
		return closeErr
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		name := path + suffix
		info, err := os.Stat(name)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if info.Size() != 0 {
			return fmt.Errorf("database sidecar %s is not empty", suffix)
		}
		if err := os.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}
