package storage

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/git"
)

const (
	queuePausedStateKey      = "queue_paused"
	shutdownDrainingStateKey = "shutdown_draining"
	syncRecoveryHoldStateKey = "sync_recovery_hold"
)

// IsQueuePaused returns whether daemon workers should stop claiming new jobs.
func (db *DB) IsQueuePaused() (bool, error) {
	return db.getDaemonBoolState(queuePausedStateKey, "queue paused")
}

// SetQueuePaused persists whether daemon workers should stop claiming new jobs.
func (db *DB) SetQueuePaused(paused bool) error {
	return db.setDaemonBoolState(context.Background(), queuePausedStateKey, paused, "queue paused")
}

// IsShutdownDraining returns whether workers must stop claiming jobs while a
// daemon finishes a graceful shutdown.
func (db *DB) IsShutdownDraining() (bool, error) {
	return db.getDaemonBoolState(shutdownDrainingStateKey, "shutdown draining")
}

// SetShutdownDraining persists the recoverable claim gate used only while a
// daemon finishes a graceful shutdown.
func (db *DB) SetShutdownDraining(draining bool) error {
	return db.SetShutdownDrainingContext(context.Background(), draining)
}

// SetShutdownDrainingContext updates the shutdown claim gate within a caller's
// cleanup deadline.
func (db *DB) SetShutdownDrainingContext(ctx context.Context, draining bool) error {
	return db.setDaemonBoolState(ctx, shutdownDrainingStateKey, draining, "shutdown draining")
}

// IsSyncRecoveryHold returns whether PostgreSQL sync uploads and daemon job
// claiming are paused until backup recovery finishes pulling from PostgreSQL.
func (db *DB) IsSyncRecoveryHold() (bool, error) {
	return db.getDaemonBoolState(syncRecoveryHoldStateKey, "sync recovery hold")
}

// SetSyncRecoveryHold persists whether PostgreSQL sync uploads and daemon job
// claiming are held pending backup recovery completion.
func (db *DB) SetSyncRecoveryHold(ctx context.Context, held bool) error {
	return db.setDaemonBoolState(ctx, syncRecoveryHoldStateKey, held, "sync recovery hold")
}

func (db *DB) getDaemonBoolState(key, label string) (bool, error) {
	var value string
	err := db.QueryRow(`SELECT value FROM daemon_state WHERE key = ?`, key).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("get %s state: %w", label, err)
	}
	return value == "true" || value == "1", nil
}

func (db *DB) setDaemonBoolState(ctx context.Context, key string, enabled bool, label string) error {
	_, err := db.ExecContext(ctx, `
		INSERT INTO daemon_state (key, value, updated_at) VALUES (?, ?, datetime('now'))
		ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at
	`, key, strconv.FormatBool(enabled))
	if err != nil {
		return fmt.Errorf("set %s state: %w", label, err)
	}
	return nil
}

// AnalysisScheduleLastRun returns the last schedule pass for a repo.
func (db *DB) AnalysisScheduleLastRun(ctx context.Context, repoID int64) (time.Time, error) {
	var value string
	err := db.QueryRowContext(ctx, `SELECT value FROM daemon_state WHERE key = ?`, fmt.Sprintf("analysis_schedule_last_run:%d", repoID)).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, fmt.Errorf("get analysis schedule last run: %w", err)
	}
	last, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return time.Time{}, fmt.Errorf("parse analysis schedule last run: %w", err)
	}
	return last, nil
}

// SetAnalysisScheduleLastRun records a schedule pass.
func (db *DB) SetAnalysisScheduleLastRun(ctx context.Context, repoID int64, last time.Time) error {
	_, err := db.ExecContext(ctx, `INSERT INTO daemon_state (key, value, updated_at) VALUES (?, ?, datetime('now'))
		ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`, fmt.Sprintf("analysis_schedule_last_run:%d", repoID), last.UTC().Format(time.RFC3339Nano))
	if err != nil {
		return fmt.Errorf("set analysis schedule last run: %w", err)
	}
	return nil
}

// AnalysisScheduleEntry watches a scheduled job or holds files to retry.
type AnalysisScheduleEntry struct {
	Type  string   `json:"type"`
	Files []string `json:"files"`
	Job   int64    `json:"job"`
}

type analysisScheduleEntryJSON struct {
	Type  string          `json:"type"`
	Files json.RawMessage `json:"files"`
	Job   int64           `json:"job"`
}

// AnalysisScheduleRetry returns watched jobs and retries for a repo.
func (db *DB) AnalysisScheduleRetry(ctx context.Context, repoID int64) ([]AnalysisScheduleEntry, error) {
	return analysisScheduleRetry(ctx, db, repoID)
}

func analysisScheduleRetry(ctx context.Context, db interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, repoID int64,
) ([]AnalysisScheduleEntry, error) {
	var value string
	err := db.QueryRowContext(ctx, `SELECT value FROM daemon_state WHERE key = ?`, fmt.Sprintf("analysis_schedule_retry:%d", repoID)).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get analysis schedule retry: %w", err)
	}
	var encoded []analysisScheduleEntryJSON
	if err := json.Unmarshal([]byte(value), &encoded); err != nil {
		return nil, fmt.Errorf("parse analysis schedule retry: %w", err)
	}
	var entries []AnalysisScheduleEntry
	for _, entry := range encoded {
		entries = append(entries, AnalysisScheduleEntry{Type: entry.Type, Files: decodeFileList(string(entry.Files)), Job: entry.Job})
	}
	return entries, nil
}

// SetAnalysisScheduleRetry records watched jobs and retries for a repo.
func (db *DB) SetAnalysisScheduleRetry(ctx context.Context, repoID int64, entries []AnalysisScheduleEntry) error {
	return setAnalysisScheduleRetry(ctx, db, repoID, entries)
}

func setAnalysisScheduleRetry(ctx context.Context, db interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, repoID int64, entries []AnalysisScheduleEntry,
) error {
	var encoded []analysisScheduleEntryJSON
	for _, entry := range entries {
		files, err := encodeAnalysisFiles(entry.Files)
		if err != nil {
			return fmt.Errorf("encode analysis schedule retry: %w", err)
		}
		if files == "" {
			files = "null"
		}
		encoded = append(encoded, analysisScheduleEntryJSON{Type: entry.Type, Files: json.RawMessage(files), Job: entry.Job})
	}
	value, err := json.Marshal(encoded)
	if err != nil {
		return fmt.Errorf("encode analysis schedule retry: %w", err)
	}
	_, err = db.ExecContext(ctx, `INSERT INTO daemon_state (key, value, updated_at) VALUES (?, ?, datetime('now'))
		ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`, fmt.Sprintf("analysis_schedule_retry:%d", repoID), string(value))
	if err != nil {
		return fmt.Errorf("set analysis schedule retry: %w", err)
	}
	return nil
}

// Repository review states. A repository with no state gets automatic reviews.
const (
	RepoReviewsPaused  = "paused"
	RepoReviewsRemoved = "removed"
)

const repoReviewStatePrefix = "repo_reviews:"

// ReviewOrigin is the repository identity that owns automatic review settings.
// Keep explicit IDs separate from similarly spelled remotes, as for history.
// Local worktrees without a remote share the common Git directory.
func (r Repo) ReviewOrigin() string {
	key := r.historyKey()
	switch {
	case key.remote != "":
		return key.remote
	case r.IdentitySource == "remote" && r.Identity != "":
		remote := r.Identity
		if u, err := url.Parse(remote); err == nil && u.Scheme == "file" && (u.Host == "" || u.Host == "localhost") {
			remote = u.Path
			if runtime.GOOS == "windows" && filepath.IsAbs(strings.TrimPrefix(remote, "/")) {
				remote = strings.TrimPrefix(remote, "/")
			}
		}
		// Resolve relative remotes separately for each clone before comparing.
		if !filepath.IsAbs(remote) && !strings.Contains(remote, ":") {
			remote = filepath.Join(r.RootPath, remote)
		}
		if filepath.IsAbs(remote) {
			return "file:" + filepath.ToSlash(filepath.Clean(remote))
		}
		return "remote:" + config.RedactRemoteCredentials(remote)
	case key.exact != "":
		if strings.Contains(key.exact, "://") {
			// Redaction alone can give distinct explicit IDs the same key.
			if label := config.RedactRemoteCredentials(key.exact); label != key.exact {
				return fmt.Sprintf("id:%s#%x", label, sha256.Sum256([]byte(key.exact)))
			}
		}
		return "id:" + key.exact
	}
	if dir, common, err := git.CheckoutGitDirs(r.RootPath); err == nil && dir != common {
		return filepath.ToSlash(common)
	}
	return r.RootPath
}

func (db *DB) reviewOrigin(ctx context.Context, path string) (string, error) {
	r, err := ScanRepo(db.QueryRowContext(ctx, "SELECT "+RepoColumns+" FROM repos WHERE root_path = ?", path))
	if errors.Is(err, sql.ErrNoRows) {
		return path, nil
	}
	if err != nil {
		return "", err
	}
	return r.ReviewOrigin(), nil
}

// RepoReviewState reads the shared setting, falling back to a pre-existing
// checkout setting until the user changes the repository's state.
func (db *DB) RepoReviewState(ctx context.Context, rootPath string) (string, error) {
	path := NormalizeRepoPathBestEffort(rootPath)
	origin, err := db.reviewOrigin(ctx, path)
	if err != nil {
		return "", err
	}
	var value string
	err = db.QueryRowContext(ctx, `SELECT value FROM daemon_state WHERE key IN (?, ?)
		ORDER BY key = ? DESC LIMIT 1`, repoReviewStatePrefix+origin, repoReviewStatePrefix+path, repoReviewStatePrefix+origin).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("get repo review state: %w", err)
	}
	return validateRepoReviewState(value)
}

func validateRepoReviewState(value string) (string, error) {
	if value != RepoReviewsPaused && value != RepoReviewsRemoved {
		return "", fmt.Errorf("unknown repo review state %q", value)
	}
	return value, nil
}

// SetRepoReviewState stores a repository's review state; "" clears it.
func (db *DB) SetRepoReviewState(ctx context.Context, rootPath, state string) error {
	path := NormalizeRepoPathBestEffort(rootPath)
	origin, err := db.reviewOrigin(ctx, path)
	if err != nil {
		return err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	key := repoReviewStatePrefix + origin
	if state == "" {
		_, err = tx.ExecContext(ctx, `DELETE FROM daemon_state WHERE key = ?`, key)
	} else {
		_, err = tx.ExecContext(ctx, `INSERT INTO daemon_state (key, value, updated_at) VALUES (?, ?, datetime('now'))
			ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`, key, state)
	}
	if err != nil {
		return fmt.Errorf("set repo review state: %w", err)
	}
	// Clear legacy path settings together so resuming cannot expose an old
	// pause or removal on a different checkout.
	if state == "" && origin != path {
		repos, err := historyRepos(ctx, tx, Repo{})
		if err != nil {
			return err
		}
		for _, repo := range repos {
			if filepath.IsAbs(repo.RootPath) && repo.ReviewOrigin() == origin {
				if _, err := tx.ExecContext(ctx, `DELETE FROM daemon_state WHERE key = ?`, repoReviewStatePrefix+repo.RootPath); err != nil {
					return err
				}
			}
		}
	}
	return tx.Commit()
}

// RepoReviewStates returns every stored repository review state keyed by
// review origin or legacy checkout path.
func (db *DB) RepoReviewStates(ctx context.Context) (map[string]string, error) {
	rows, err := db.QueryContext(ctx, `SELECT key, value FROM daemon_state WHERE substr(key, 1, ?) = ?`, len(repoReviewStatePrefix), repoReviewStatePrefix)
	if err != nil {
		return nil, fmt.Errorf("list repo review states: %w", err)
	}
	defer rows.Close()
	states := map[string]string{}
	for rows.Next() {
		var key, value string
		if err := rows.Scan(&key, &value); err != nil {
			return nil, fmt.Errorf("scan repo review state: %w", err)
		}
		if _, err := validateRepoReviewState(value); err != nil {
			return nil, err
		}
		states[strings.TrimPrefix(key, repoReviewStatePrefix)] = value
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list repo review states: %w", err)
	}
	return states, nil
}
