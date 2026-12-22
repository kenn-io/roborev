package storage

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// GetOrCreateCommit finds or creates a commit record.
// Lookups are by (repo_id, sha) to handle the same SHA in different repos.
func (db *DB) GetOrCreateCommit(repoID int64, sha, author, subject string, timestamp time.Time) (*Commit, error) {
	return db.GetOrCreateCommitContext(context.Background(), repoID, sha, author, subject, timestamp)
}

// GetOrCreateCommitContext is GetOrCreateCommit with caller-controlled
// cancellation, which also bounds the wait for the write lock.
func (db *DB) GetOrCreateCommitContext(ctx context.Context, repoID int64, sha, author, subject string, timestamp time.Time) (*Commit, error) {
	_, err := db.ExecContext(ctx, `
		INSERT INTO commits (repo_id, sha, author, subject, timestamp)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(repo_id, sha) DO NOTHING
	`, repoID, sha, author, subject, timestamp.Format(time.RFC3339))
	if err != nil {
		return nil, err
	}

	return scanCommit(db.QueryRowContext(ctx, `
		SELECT id, repo_id, sha, author, subject, timestamp, created_at
		FROM commits WHERE repo_id = ? AND sha = ?
	`, repoID, sha))
}

// ErrAmbiguousCommit is returned when a SHA lookup matches multiple repos
var ErrAmbiguousCommit = errors.New("commit matches multiple repositories")

// ResolveCommentCommit prefers the current checkout and otherwise requires a unique SHA.
func (db *DB) ResolveCommentCommit(ctx context.Context, path, sha string) (*Commit, error) {
	if path != "" {
		var err error
		path, err = normalizeRepoPath(path)
		if err != nil {
			return nil, err
		}
	}
	var id sql.NullInt64
	var count int
	err := db.QueryRowContext(ctx, `
		SELECT COALESCE(MAX(CASE WHEN r.root_path = ? THEN c.id END),
			CASE WHEN COUNT(*) = 1 THEN MAX(c.id) END), COUNT(*)
		FROM commits c JOIN repos r ON r.id = c.repo_id WHERE c.sha = ?
	`, path, sha).Scan(&id, &count)
	if err != nil {
		return nil, err
	}
	if count == 0 {
		return nil, sql.ErrNoRows
	}
	if !id.Valid {
		return nil, ErrAmbiguousCommit
	}
	return db.GetCommitByID(id.Int64)
}

// GetCommitBySHA returns a commit by its SHA.
// DEPRECATED: This is a legacy API that doesn't handle the same SHA in different repos.
// Returns sql.ErrNoRows if no commit found, or if multiple repos have this SHA (ambiguous).
// Prefer using GetCommitByRepoAndSHA or job-based lookups instead.
func (db *DB) GetCommitBySHA(sha string) (*Commit, error) {
	// Check for ambiguity first
	var count int
	if err := db.QueryRow(`SELECT COUNT(DISTINCT repo_id) FROM commits WHERE sha = ?`, sha).Scan(&count); err != nil {
		return nil, err
	}
	if count > 1 {
		return nil, sql.ErrNoRows // Ambiguous - multiple repos have this SHA
	}

	return scanCommit(db.QueryRow(`SELECT id, repo_id, sha, author, subject, timestamp, created_at FROM commits WHERE sha = ?`, sha))
}

// GetCommitByRepoAndSHA returns a commit by repo ID and SHA
func (db *DB) GetCommitByRepoAndSHA(repoID int64, sha string) (*Commit, error) {
	return scanCommit(db.QueryRow(`SELECT id, repo_id, sha, author, subject, timestamp, created_at FROM commits WHERE repo_id = ? AND sha = ?`, repoID, sha))
}

// GetCommitByID returns a commit by its ID
func (db *DB) GetCommitByID(id int64) (*Commit, error) {
	return scanCommit(db.QueryRow(`SELECT id, repo_id, sha, author, subject, timestamp, created_at FROM commits WHERE id = ?`, id))
}
