package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"strings"
	"uuid"
)

const JobIdentitySourceBackfill = "job_identity_sources_backfilled"

func invalidateJobIdentitySourceBackfill(tx *sql.Tx) error {
	_, err := tx.Exec(`INSERT INTO sync_state (key, value) VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`, JobIdentitySourceBackfill, uuid.New().String()+":")
	return err
}

func NormalizeRepoPath(rootPath string) (string, error) {
	if IsWindowsAbsPath(rootPath) {
		return normalizeStoredRepoPath(rootPath), nil
	}

	absPath, err := filepath.Abs(rootPath)
	if err != nil {
		return "", err
	}
	return filepath.ToSlash(absPath), nil
}

func normalizeStoredRepoPath(rootPath string) string {
	if IsWindowsAbsPath(rootPath) {
		return strings.ReplaceAll(rootPath, `\`, "/")
	}
	return rootPath
}

func NormalizeReportRepoPath(path string) string {
	if filepath.IsAbs(path) {
		return NormalizeRepoPathBestEffort(path)
	}
	return normalizeStoredRepoPath(path)
}

func NormalizeRepoPathBestEffort(rootPath string) string {
	normalized, err := NormalizeRepoPath(rootPath)
	if err == nil {
		return normalized
	}
	if IsWindowsAbsPath(rootPath) {
		return strings.ReplaceAll(rootPath, `\`, "/")
	}
	return filepath.ToSlash(rootPath)
}

func normalizeRepoPathPrefix(prefix string) string {
	if prefix == "" {
		return ""
	}
	return strings.TrimRight(NormalizeRepoPathBestEffort(prefix), "/")
}

// IsWindowsAbsPath recognizes absolute drive paths even on non-Windows hosts.
func IsWindowsAbsPath(p string) bool {
	return len(p) >= 3 && isASCIIAlpha(p[0]) && p[1] == ':' && (p[2] == '\\' || p[2] == '/')
}

func isASCIIAlpha(b byte) bool {
	return (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z')
}

// A value alone cannot distinguish a Git remote from a URL-shaped .roborev-id.
// Carry the source with the value until the checkout or placeholder is stored.
type RepoIdentity struct {
	Value, Source string
}

func NewRepoIdentity(value, source string) RepoIdentity {
	if value == "" || source != "remote" && source != "explicit" {
		source = ""
	}
	return RepoIdentity{value, source}
}

// An explicit ID is authoritative. A missing source never erases evidence.
func (id RepoIdentity) supersedes(source string) bool {
	return id.Source != "" && id.Source != source && (source == "" || id.Source == "explicit")
}

const RepoColumns = "id, root_path, name, COALESCE(identity, ''), identity_source, created_at"

func ScanRepo(row SqlScanner) (*Repo, error) {
	var r Repo
	var createdAt string
	if err := row.Scan(&r.ID, &r.RootPath, &r.Name, &r.Identity, &r.IdentitySource, &createdAt); err != nil {
		return nil, err
	}
	r.CreatedAt = ParseSQLiteTime(createdAt)
	return &r, nil
}

// GetOrCreateRepo finds or creates a repo by its root path.
// If identity is provided, it will be stored; otherwise the identity field remains NULL.
func (db *DB) GetOrCreateRepo(rootPath string, identity ...string) (*Repo, error) {
	// Normalize path to forward slashes for consistent storage
	// across platforms (LIKE queries use '/' as separator).
	absPath, err := NormalizeRepoPath(rootPath)
	if err != nil {
		return nil, err
	}

	var value, source string
	if len(identity) > 0 {
		value = identity[0]
	}
	if len(identity) > 1 {
		source = identity[1]
	}
	id := NewRepoIdentity(value, source)
	basename := filepath.Base(absPath)
	name := basename
	if id.Value != "" {
		name = ExtractRepoNameFromIdentity(id.Value)
	}

	const byPath = "SELECT " + RepoColumns + " FROM repos WHERE root_path = ?"
	repo, err := ScanRepo(db.QueryRow(byPath, absPath))
	if errors.Is(err, sql.ErrNoRows) {
		// A concurrent insert may win. Always read back the stored identity.
		_, err = db.Exec(`INSERT OR IGNORE INTO repos (root_path, name, identity, identity_source)
			VALUES (?, ?, NULLIF(?, ''), ?)`, absPath, name, id.Value, id.Source)
		if err != nil {
			return nil, err
		}
		repo, err = ScanRepo(db.QueryRow(byPath, absPath))
	}
	if err != nil {
		return nil, err
	}
	if id.Value == "" || repo.Identity != "" && (id.Value != repo.Identity || !id.supersedes(repo.IdentitySource)) {
		return repo, nil
	}

	// Bind the value and its source together. Recheck precedence atomically
	// in case another registration filled them after the initial read.
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	updated, err := ScanRepo(tx.QueryRow(`UPDATE repos SET identity = ?, identity_source = ?,
		name = CASE WHEN COALESCE(identity, '') = '' AND name = ? THEN ? ELSE name END
		WHERE id = ? AND (COALESCE(identity, '') = '' OR
			(identity = ? AND identity_source != ? AND (identity_source = '' OR ? = 'explicit')))
		RETURNING `+RepoColumns, id.Value, id.Source, basename, name, repo.ID, id.Value, id.Source, id.Source))
	if errors.Is(err, sql.ErrNoRows) {
		return ScanRepo(tx.QueryRow(byPath, absPath))
	}
	if err != nil {
		return nil, err
	}
	if err := invalidateJobIdentitySourceBackfill(tx); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return updated, nil
}

// GetRepoByPath returns a repo by its path
func (db *DB) GetRepoByPath(rootPath string) (*Repo, error) {
	// Synced repositories can have an identity instead of an absolute path.
	const query = "SELECT " + RepoColumns + " FROM repos WHERE root_path = ?"
	repo, err := ScanRepo(db.QueryRow(query, rootPath))
	if !errors.Is(err, sql.ErrNoRows) {
		return repo, err
	}
	absPath, err := NormalizeRepoPath(rootPath)
	if err != nil {
		return nil, err
	}

	return ScanRepo(db.QueryRow(query, absPath))
}

// ListReposOption configures filtering for ListReposWithReviewCounts.
type ListReposOption func(*ListReposOptions)

type ListReposOptions struct {
	Prefix       string
	Branch       string
	ReviewCounts bool
}

// WithRepoReviewCounts includes completed review counts in the result.
func WithRepoReviewCounts() ListReposOption {
	return func(o *ListReposOptions) { o.ReviewCounts = true }
}

// WithRepoPathPrefix filters repos whose root_path starts with the given prefix.
func WithRepoPathPrefix(prefix string) ListReposOption {
	return func(o *ListReposOptions) {
		o.Prefix = normalizeRepoPathPrefix(prefix)
	}
}

// WithRepoBranch filters repos to those having jobs on the given branch.
// Use "(none)" to filter for jobs without a branch.
func WithRepoBranch(branch string) ListReposOption {
	return func(o *ListReposOptions) { o.Branch = branch }
}

// RenameRepo updates the display name of a repository identified by its path.
func (db *DB) RenameRepo(rootPath, newName string) (int64, error) {
	absPath, err := NormalizeRepoPath(rootPath)
	if err != nil {
		return 0, err
	}
	result, err := db.Exec(`UPDATE repos SET name = ? WHERE root_path = ?`, newName, absPath)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

// RenameRepoByName resolves and renames a uniquely named repository
// under one write lock, returning the exact record that was renamed.
func (db *DB) RenameRepoByName(name, newName string) (*Repo, error) {
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	if err := BeginImmediate(ctx, conn); err != nil {
		return nil, err
	}
	committed := false
	defer func() {
		if !committed {
			if err := RollbackConn(conn); err != nil {
				log.Printf("repos rename: rollback failed: %v", err)
			}
		}
	}()
	rows, err := conn.QueryContext(ctx, repoByNameQuery, name)
	if err != nil {
		return nil, err
	}
	repo, err := readRepoByName(rows, name)
	if err != nil {
		return nil, err
	}
	if _, err := conn.ExecContext(ctx, `UPDATE repos SET name = ? WHERE id = ?`, newName, repo.ID); err != nil {
		return nil, err
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return nil, err
	}
	committed = true
	repo.Name = newName
	return repo, nil
}

// ErrRepoPathConflict is returned when MoveRepo would create a duplicate root_path.
var ErrRepoPathConflict = errors.New("a different repository already has the target path; use 'roborev repo merge' instead")

// MoveRepo updates the root_path of an existing repo. The newPath is normalized
// to an absolute path with forward slashes. Optionally updates the identity if
// newIdentity is non-empty.
//
// Returns ErrRepoPathConflict if another repo (different ID) already has the
// target path - users should `repo merge` in that case.
func (db *DB) MoveRepo(repoID int64, newPath, newIdentity string, source ...string) error {
	identitySource := ""
	if len(source) > 0 {
		identitySource = NewRepoIdentity(newIdentity, source[0]).Source
	}
	absPath, err := NormalizeRepoPath(newPath)
	if err != nil {
		return fmt.Errorf("resolve new path: %w", err)
	}

	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	// Detect conflict: another repo already at this path
	var existingID int64
	err = tx.QueryRow(`SELECT id FROM repos WHERE root_path = ?`, absPath).Scan(&existingID)
	if err == nil && existingID != repoID {
		return ErrRepoPathConflict
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("check path conflict: %w", err)
	}

	const byID = "SELECT " + RepoColumns + " FROM repos WHERE id = ?"
	before, err := ScanRepo(tx.QueryRow(byID, repoID))
	if err != nil {
		return err
	}
	_, err = tx.Exec(`UPDATE daemon_state SET key = ? WHERE key = ?`, repoReviewStatePrefix+absPath, repoReviewStatePrefix+before.RootPath)
	if err != nil {
		return fmt.Errorf("move repo review state: %w", err)
	}
	if newIdentity != "" {
		_, err = tx.Exec(`UPDATE repos SET root_path = ?,
			identity_source = CASE WHEN identity = ? AND (identity_source = 'explicit' OR ? = '')
				THEN identity_source ELSE ? END, identity = ? WHERE id = ?`,
			absPath, newIdentity, identitySource, identitySource, newIdentity, repoID)
		if err == nil {
			err = invalidateJobIdentitySourceBackfill(tx)
		}
	} else {
		_, err = tx.Exec(`UPDATE repos SET root_path = ? WHERE id = ?`, absPath, repoID)
	}
	if err != nil {
		return fmt.Errorf("update repo path: %w", err)
	}
	after, err := ScanRepo(tx.QueryRow(byID, repoID))
	if err != nil {
		return err
	}
	// Other clones can still use the old origin. Carry its setting to a
	// renamed repository without overwriting a choice at the destination.
	if old, next := before.ReviewOrigin(), after.ReviewOrigin(); old != next {
		// Path settings already moved to absPath above, including the
		// setting of a local repository gaining its first remote.
		_, err = tx.Exec(`INSERT OR IGNORE INTO daemon_state (key, value, updated_at)
			SELECT ?, value, updated_at FROM daemon_state WHERE key IN (?, ?)
			ORDER BY key = ? DESC LIMIT 1`,
			repoReviewStatePrefix+next, repoReviewStatePrefix+old, repoReviewStatePrefix+absPath, repoReviewStatePrefix+old)
		if err != nil {
			return fmt.Errorf("copy repository review state: %w", err)
		}
	}
	return tx.Commit()
}

// ListRepos returns all repos in the database
func (db *DB) ListRepos() ([]Repo, error) {
	rows, err := db.Query(`SELECT ` + RepoColumns + ` FROM repos ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var repos []Repo
	for rows.Next() {
		r, err := ScanRepo(rows)
		if err != nil {
			return nil, err
		}
		repos = append(repos, *r)
	}
	return repos, rows.Err()
}

// GetRepoByID returns a repo by its ID
func (db *DB) GetRepoByID(id int64) (*Repo, error) {
	return ScanRepo(db.QueryRow("SELECT "+RepoColumns+" FROM repos WHERE id = ?", id))
}

// AmbiguousRepoNameError lists the checkouts sharing a display name.
type AmbiguousRepoNameError struct {
	Name  string
	Paths []string
}

func (e *AmbiguousRepoNameError) Error() string {
	return fmt.Sprintf("repository name %q is ambiguous; use a repository path:\n  %s", e.Name, strings.Join(e.Paths, "\n  "))
}

const repoByNameQuery = `SELECT ` + RepoColumns + ` FROM repos WHERE name = ? ORDER BY root_path`

// GetRepoByName returns a uniquely named repo, or AmbiguousRepoNameError when
// multiple checkouts share that display name.
func (db *DB) GetRepoByName(name string) (*Repo, error) {
	rows, err := db.Query(repoByNameQuery, name)
	if err != nil {
		return nil, err
	}
	return readRepoByName(rows, name)
}

func readRepoByName(rows *sql.Rows, name string) (*Repo, error) {
	defer rows.Close()
	var found *Repo
	var paths []string
	for rows.Next() {
		repo, err := ScanRepo(rows)
		if err != nil {
			return nil, err
		}
		found = repo
		paths = append(paths, repo.RootPath)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(paths) > 1 {
		return nil, &AmbiguousRepoNameError{Name: name, Paths: paths}
	}
	if found == nil {
		return nil, sql.ErrNoRows
	}
	return found, nil
}

// ErrRepoHasJobs is returned when trying to delete a repo with jobs without cascade
var ErrRepoHasJobs = errors.New("repository has existing jobs; use cascade to delete them")

// DeleteRepo deletes a repo and optionally its associated data
// If cascade is true, also deletes all jobs, reviews, and responses for the repo
// If cascade is false and jobs exist, returns ErrRepoHasJobs
func (db *DB) DeleteRepo(repoID int64, cascade bool) error {
	_, err := db.DeleteRepoWithJobIDs(context.Background(), repoID, cascade)
	return err
}

// DeleteRepoWithJobIDs deletes a repo and, when cascade is true, its
// associated jobs, reviews, and responses, returning the IDs of the deleted
// jobs so callers can remove their on-disk log files after the transaction commits.
func (db *DB) DeleteRepoWithJobIDs(ctx context.Context, repoID int64, cascade bool) ([]int64, error) {
	// Use a dedicated connection with BEGIN IMMEDIATE for proper locking
	// This ensures no job can be enqueued between the count check and delete
	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.Close()

	// BEGIN IMMEDIATE acquires a write lock immediately, preventing races
	if err := BeginImmediate(ctx, conn); err != nil {
		return nil, err
	}

	// Ensure rollback on error
	committed := false
	defer func() {
		if !committed {
			if err := RollbackConn(conn); err != nil {
				log.Printf("repos DeleteRepo: rollback failed: %v", err)
			}
		}
	}()

	// Check for existing jobs (within transaction for consistency)
	var jobCount int
	err = conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM review_jobs WHERE repo_id = ?`, repoID).Scan(&jobCount)
	if err != nil {
		return nil, err
	}

	if !cascade && jobCount > 0 {
		return nil, ErrRepoHasJobs
	}

	var deletedJobIDs []int64
	if cascade {
		rows, err := conn.QueryContext(ctx, `SELECT id FROM review_jobs WHERE repo_id = ?`, repoID)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return nil, err
			}
			deletedJobIDs = append(deletedJobIDs, id)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()

		// Delete in correct order due to foreign keys
		// 1a. Delete responses for jobs in this repo (job_id based)
		_, err = conn.ExecContext(ctx, `
			DELETE FROM responses WHERE job_id IN (
				SELECT id FROM review_jobs WHERE repo_id = ?
			)
		`, repoID)
		if err != nil {
			return nil, err
		}

		// 1b. Delete responses for commits in this repo (legacy commit_id based)
		_, err = conn.ExecContext(ctx, `
			DELETE FROM responses WHERE commit_id IN (
				SELECT id FROM commits WHERE repo_id = ?
			)
		`, repoID)
		if err != nil {
			return nil, err
		}

		// 2. Delete reviews for jobs in this repo
		_, err = conn.ExecContext(ctx, `
			DELETE FROM reviews WHERE job_id IN (
				SELECT id FROM review_jobs WHERE repo_id = ?
			)
		`, repoID)
		if err != nil {
			return nil, err
		}

		// Archived reviews belong to the deleted jobs just as active reviews do.
		if _, err := conn.ExecContext(ctx, `DELETE FROM legacy_reviews WHERE job_id IN (SELECT id FROM review_jobs WHERE repo_id = ?)`, repoID); err != nil {
			return nil, err
		}

		if _, err := conn.ExecContext(ctx, `DELETE FROM job_content WHERE job_id IN (SELECT id FROM review_jobs WHERE repo_id = ?)`, repoID); err != nil {
			return nil, err
		}
		if _, err := conn.ExecContext(ctx, `DELETE FROM review_invocations WHERE job_id IN (SELECT id FROM review_jobs WHERE repo_id = ?)`, repoID); err != nil {
			return nil, err
		}
		if _, err := conn.ExecContext(ctx, `
			DELETE FROM experiment_assignments
			WHERE (review_unit_kind = ? AND review_unit_uuid IN (
				SELECT uuid FROM review_jobs WHERE repo_id = ? AND uuid IS NOT NULL
			)) OR (review_unit_kind = ? AND review_unit_uuid IN (
				SELECT panel_run_uuid FROM review_jobs WHERE repo_id = ? AND panel_run_uuid IS NOT NULL
			))
		`, ReviewUnitJob, repoID, ReviewUnitPanel, repoID); err != nil {
			return nil, err
		}

		// 3. Delete jobs for this repo
		_, err = conn.ExecContext(ctx, `DELETE FROM review_jobs WHERE repo_id = ?`, repoID)
		if err != nil {
			return nil, err
		}

		// 4. Delete commits for this repo
		_, err = conn.ExecContext(ctx, `DELETE FROM commits WHERE repo_id = ?`, repoID)
		if err != nil {
			return nil, err
		}
	}

	if err := deleteRepoLocalState(ctx, conn, repoID); err != nil {
		return nil, err
	}

	// Delete the repo itself
	result, err := conn.ExecContext(ctx, `DELETE FROM repos WHERE id = ?`, repoID)
	if err != nil {
		return nil, err
	}
	affected, _ := result.RowsAffected()
	if affected == 0 {
		return nil, sql.ErrNoRows
	}

	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return nil, err
	}
	committed = true
	return deletedJobIDs, nil
}

// MergeRepos moves all jobs and commits from sourceRepoID to targetRepoID, then deletes the source repo
func (db *DB) MergeRepos(sourceRepoID, targetRepoID int64) (int64, error) {
	if sourceRepoID == targetRepoID {
		return 0, nil
	}

	// Use a dedicated connection with BEGIN IMMEDIATE for proper locking
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		return 0, err
	}
	defer conn.Close()

	if err := BeginImmediate(ctx, conn); err != nil {
		return 0, err
	}

	committed := false
	defer func() {
		if !committed {
			if err := RollbackConn(conn); err != nil {
				log.Printf("repos MergeRepos: rollback failed: %v", err)
			}
		}
	}()

	// Preserve machine-local Agent Hook snoozes when duplicate repository rows
	// are consolidated. For an identical worktree/branch key, keep the later
	// deadline so merging cannot shorten an active quiet period.
	_, err = conn.ExecContext(ctx, `
		INSERT INTO agent_hook_snoozes
			(repo_id, worktree_path, branch, snoozed_until, updated_at)
		SELECT ?, worktree_path, branch, snoozed_until, updated_at
		FROM agent_hook_snoozes
		WHERE repo_id = ?
		ON CONFLICT(repo_id, worktree_path, branch) DO UPDATE SET
			snoozed_until = CASE
				WHEN julianday(excluded.snoozed_until) >
					julianday(agent_hook_snoozes.snoozed_until)
				THEN excluded.snoozed_until
				ELSE agent_hook_snoozes.snoozed_until
			END,
			updated_at = CASE
				WHEN julianday(excluded.updated_at) >
					julianday(agent_hook_snoozes.updated_at)
				THEN excluded.updated_at
				ELSE agent_hook_snoozes.updated_at
			END`, targetRepoID, sourceRepoID)
	if err != nil {
		return 0, err
	}
	if err := deleteRepoLocalState(ctx, conn, sourceRepoID); err != nil {
		return 0, err
	}

	// Keep the target's commit for shared SHAs. Legacy comments reference
	// commits directly, while job comments follow their existing job IDs.
	for _, ref := range []struct{ table, col string }{
		{"review_jobs", "commit_id"},
		{"review_jobs", "owner_commit_id"},
		{"responses", "commit_id"},
	} {
		_, err = conn.ExecContext(ctx, `
			UPDATE `+ref.table+` SET `+ref.col+` = dst.id
			FROM commits AS src JOIN commits AS dst ON dst.sha = src.sha
			WHERE src.repo_id = ? AND dst.repo_id = ? AND `+ref.col+` = src.id`, sourceRepoID, targetRepoID)
		if err != nil {
			return 0, err
		}
	}
	_, err = conn.ExecContext(ctx, `
		DELETE FROM commits WHERE repo_id = ?
		AND sha IN (SELECT sha FROM commits WHERE repo_id = ?)`, sourceRepoID, targetRepoID)
	if err != nil {
		return 0, err
	}

	// Source-only commits keep their IDs.
	_, err = conn.ExecContext(ctx, `UPDATE commits SET repo_id = ? WHERE repo_id = ?`, targetRepoID, sourceRepoID)
	if err != nil {
		return 0, err
	}

	// Move all jobs from source to target
	result, err := conn.ExecContext(ctx, `UPDATE review_jobs SET repo_id = ? WHERE repo_id = ?`, targetRepoID, sourceRepoID)
	if err != nil {
		return 0, err
	}
	affected, _ := result.RowsAffected()

	// Delete the source repo (now empty)
	_, err = conn.ExecContext(ctx, `DELETE FROM repos WHERE id = ?`, sourceRepoID)
	if err != nil {
		return 0, err
	}

	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return 0, err
	}
	committed = true

	return affected, nil
}

// deleteRepoLocalState removes a repository's Agent Hook snoozes and scheduler
// state. SQLite foreign-key enforcement is connection-local and may be
// disabled, so repository lifecycle operations must clean up local state
// explicitly rather than relying on ON DELETE CASCADE.
func deleteRepoLocalState(ctx context.Context, conn *sql.Conn, repoID int64) error {
	if _, err := conn.ExecContext(ctx, `DELETE FROM agent_hook_snoozes WHERE repo_id = ?`, repoID); err != nil {
		return err
	}
	_, err := conn.ExecContext(ctx, `DELETE FROM daemon_state WHERE key IN (?, ?, (SELECT ? || root_path FROM repos WHERE id = ?))`,
		fmt.Sprintf("analysis_schedule_last_run:%d", repoID), fmt.Sprintf("analysis_schedule_retry:%d", repoID), repoReviewStatePrefix, repoID)
	return err
}
