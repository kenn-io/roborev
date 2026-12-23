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

const jobIdentitySourceBackfill = "job_identity_sources_backfilled"

func invalidateJobIdentitySourceBackfill(tx *sql.Tx) error {
	_, err := tx.Exec(`INSERT INTO sync_state (key, value) VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`, jobIdentitySourceBackfill, uuid.New().String()+":")
	return err
}

func normalizeRepoPath(rootPath string) (string, error) {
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

func normalizeReportRepoPath(path string) string {
	if filepath.IsAbs(path) {
		return normalizeRepoPathBestEffort(path)
	}
	return normalizeStoredRepoPath(path)
}

func normalizeRepoPathBestEffort(rootPath string) string {
	normalized, err := normalizeRepoPath(rootPath)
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
	return strings.TrimRight(normalizeRepoPathBestEffort(prefix), "/")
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
type repoIdentity struct {
	value, source string
}

func newRepoIdentity(value, source string) repoIdentity {
	if value == "" || source != "remote" && source != "explicit" {
		source = ""
	}
	return repoIdentity{value, source}
}

// An explicit ID is authoritative. A missing source never erases evidence.
func (id repoIdentity) supersedes(source string) bool {
	return id.source != "" && id.source != source && (source == "" || id.source == "explicit")
}

const repoColumns = "id, root_path, name, COALESCE(identity, ''), identity_source, created_at"

func scanRepo(row sqlScanner) (*Repo, error) {
	var r Repo
	var createdAt string
	if err := row.Scan(&r.ID, &r.RootPath, &r.Name, &r.Identity, &r.IdentitySource, &createdAt); err != nil {
		return nil, err
	}
	r.CreatedAt = parseSQLiteTime(createdAt)
	return &r, nil
}

// GetOrCreateRepo finds or creates a repo by its root path.
// If identity is provided, it will be stored; otherwise the identity field remains NULL.
func (db *DB) GetOrCreateRepo(rootPath string, identity ...string) (*Repo, error) {
	// Normalize path to forward slashes for consistent storage
	// across platforms (LIKE queries use '/' as separator).
	absPath, err := normalizeRepoPath(rootPath)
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
	id := newRepoIdentity(value, source)
	basename := filepath.Base(absPath)
	name := basename
	if id.value != "" {
		name = ExtractRepoNameFromIdentity(id.value)
	}

	const byPath = "SELECT " + repoColumns + " FROM repos WHERE root_path = ?"
	repo, err := scanRepo(db.QueryRow(byPath, absPath))
	if errors.Is(err, sql.ErrNoRows) {
		// A concurrent insert may win. Always read back the stored identity.
		_, err = db.Exec(`INSERT OR IGNORE INTO repos (root_path, name, identity, identity_source)
			VALUES (?, ?, NULLIF(?, ''), ?)`, absPath, name, id.value, id.source)
		if err != nil {
			return nil, err
		}
		repo, err = scanRepo(db.QueryRow(byPath, absPath))
	}
	if err != nil {
		return nil, err
	}
	if id.value == "" || repo.Identity != "" && (id.value != repo.Identity || !id.supersedes(repo.IdentitySource)) {
		return repo, nil
	}

	// Bind the value and its source together. Recheck precedence atomically
	// in case another registration filled them after the initial read.
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	updated, err := scanRepo(tx.QueryRow(`UPDATE repos SET identity = ?, identity_source = ?,
		name = CASE WHEN COALESCE(identity, '') = '' AND name = ? THEN ? ELSE name END
		WHERE id = ? AND (COALESCE(identity, '') = '' OR
			(identity = ? AND identity_source != ? AND (identity_source = '' OR ? = 'explicit')))
		RETURNING `+repoColumns, id.value, id.source, basename, name, repo.ID, id.value, id.source, id.source))
	if errors.Is(err, sql.ErrNoRows) {
		return scanRepo(tx.QueryRow(byPath, absPath))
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
	const query = "SELECT " + repoColumns + " FROM repos WHERE root_path = ?"
	repo, err := scanRepo(db.QueryRow(query, rootPath))
	if !errors.Is(err, sql.ErrNoRows) {
		return repo, err
	}
	absPath, err := normalizeRepoPath(rootPath)
	if err != nil {
		return nil, err
	}

	return scanRepo(db.QueryRow(query, absPath))
}

// RepoWithCount represents a repo with its total job count
type RepoWithCount struct {
	Name        string `json:"name"`
	RootPath    string `json:"root_path"`
	Identity    string `json:"identity,omitempty"`
	Count       int    `json:"count"`
	ReviewCount *int   `json:"review_count,omitempty"`
}

// ListReposOption configures filtering for ListReposWithReviewCounts.
type ListReposOption func(*listReposOptions)

type listReposOptions struct {
	prefix       string
	branch       string
	reviewCounts bool
}

// WithRepoReviewCounts includes completed review counts in the result.
func WithRepoReviewCounts() ListReposOption {
	return func(o *listReposOptions) { o.reviewCounts = true }
}

// WithRepoPathPrefix filters repos whose root_path starts with the given prefix.
func WithRepoPathPrefix(prefix string) ListReposOption {
	return func(o *listReposOptions) {
		o.prefix = normalizeRepoPathPrefix(prefix)
	}
}

// WithRepoBranch filters repos to those having jobs on the given branch.
// Use "(none)" to filter for jobs without a branch.
func WithRepoBranch(branch string) ListReposOption {
	return func(o *listReposOptions) { o.branch = branch }
}

// ListReposWithReviewCounts returns repos with their total job counts.
// Options can filter by path prefix, branch, or both.
func (db *DB) ListReposWithReviewCounts(opts ...ListReposOption) ([]RepoWithCount, int, error) {
	var o listReposOptions
	for _, opt := range opts {
		opt(&o)
	}

	// Branch filtering requires INNER JOIN + HAVING to exclude repos
	// with no matching jobs. Without branch filter, LEFT JOIN shows all repos.
	joinType := "LEFT"
	if o.branch != "" {
		joinType = "INNER"
	}

	reviewCount := "0"
	reviewJoin := ""
	if o.reviewCounts {
		reviewCount = "SUM(CASE WHEN " + exportableReviewExpr + " THEN 1 ELSE 0 END)"
		reviewJoin = "LEFT JOIN reviews rv ON rv.job_id = j.id"
	}
	query := fmt.Sprintf(`
		SELECT r.name, r.root_path, COALESCE(r.identity, ''), COUNT(j.id) as job_count, %s
		FROM repos r
		%s JOIN review_jobs j ON j.repo_id = r.id
		%s
	`, reviewCount, joinType, reviewJoin)

	var args []any
	var conditions []string

	if o.prefix != "" {
		conditions = append(
			conditions,
			"r.root_path LIKE ? || '/%' ESCAPE '!'",
		)
		args = append(args, escapeLike(o.prefix))
	}

	if o.branch != "" {
		branchFilter := o.branch
		if o.branch == "(none)" {
			branchFilter = ""
		}
		conditions = append(
			conditions, "COALESCE(j.branch, '') = ?",
		)
		args = append(args, branchFilter)
	}

	if len(conditions) > 0 {
		query += " WHERE " + strings.Join(conditions, " AND ")
	}

	query += `
		GROUP BY r.id, r.name, r.root_path
	`
	if o.branch != "" {
		query += " HAVING job_count > 0"
	}
	query += " ORDER BY r.name"

	rows, err := db.Query(query, args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	var repos []RepoWithCount
	totalCount := 0
	for rows.Next() {
		var rc RepoWithCount
		var reviewCount int
		if err := rows.Scan(&rc.Name, &rc.RootPath, &rc.Identity, &rc.Count, &reviewCount); err != nil {
			return nil, 0, err
		}
		if o.reviewCounts {
			rc.ReviewCount = &reviewCount
		}
		repos = append(repos, rc)
		totalCount += rc.Count
	}
	return repos, totalCount, rows.Err()
}

// BranchWithCount represents a branch with its total job count
type BranchWithCount struct {
	Name  string `json:"name"`
	Count int    `json:"count"`
}

// BranchListResult contains branches with counts and metadata
type BranchListResult struct {
	Branches       []BranchWithCount
	TotalCount     int
	NullsRemaining int // Number of jobs with NULL/empty branch (for backfill tracking)
}

// ListBranchesWithCounts returns all branches with their job counts
// If repoPaths is non-empty, filters to jobs in those repos only
func (db *DB) ListBranchesWithCounts(repoPaths []string) (*BranchListResult, error) {
	var rows *sql.Rows
	var err error

	if len(repoPaths) == 0 {
		// No repo filter - count branches across all repos
		rows, err = db.Query(`
			SELECT COALESCE(NULLIF(branch, ''), '(none)') as branch_name, COUNT(*) as job_count
			FROM review_jobs
			GROUP BY branch_name
			ORDER BY job_count DESC, branch_name
		`)
	} else if len(repoPaths) == 1 {
		// Single repo filter
		rows, err = db.Query(`
			SELECT COALESCE(NULLIF(rj.branch, ''), '(none)') as branch_name, COUNT(*) as job_count
			FROM review_jobs rj
			INNER JOIN repos r ON rj.repo_id = r.id
			WHERE r.root_path = ?
			GROUP BY branch_name
			ORDER BY job_count DESC, branch_name
		`, repoPaths[0])
	} else {
		// Multiple repo paths - build IN clause with placeholders
		placeholders := make([]string, len(repoPaths))
		args := make([]any, len(repoPaths))
		for i, p := range repoPaths {
			placeholders[i] = "?"
			args[i] = p
		}
		query := fmt.Sprintf(`
			SELECT COALESCE(NULLIF(rj.branch, ''), '(none)') as branch_name, COUNT(*) as job_count
			FROM review_jobs rj
			INNER JOIN repos r ON rj.repo_id = r.id
			WHERE r.root_path IN (%s)
			GROUP BY branch_name
			ORDER BY job_count DESC, branch_name
		`, strings.Join(placeholders, ","))
		rows, err = db.Query(query, args...)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	result := &BranchListResult{}
	for rows.Next() {
		var bc BranchWithCount
		if err := rows.Scan(&bc.Name, &bc.Count); err != nil {
			return nil, err
		}
		result.Branches = append(result.Branches, bc)
		result.TotalCount += bc.Count
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// Count actual NULL branches (not empty string or "(none)" sentinel)
	if err := db.QueryRow("SELECT COUNT(*) FROM review_jobs WHERE branch IS NULL").Scan(&result.NullsRemaining); err != nil {
		return nil, err
	}

	return result, nil
}

// RenameRepo updates the display name of a repository identified by its path.
func (db *DB) RenameRepo(rootPath, newName string) (int64, error) {
	absPath, err := normalizeRepoPath(rootPath)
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
	if err := beginImmediate(ctx, conn); err != nil {
		return nil, err
	}
	committed := false
	defer func() {
		if !committed {
			if err := rollbackConn(conn); err != nil {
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
		identitySource = newRepoIdentity(newIdentity, source[0]).source
	}
	absPath, err := normalizeRepoPath(newPath)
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

	const byID = "SELECT " + repoColumns + " FROM repos WHERE id = ?"
	before, err := scanRepo(tx.QueryRow(byID, repoID))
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
	after, err := scanRepo(tx.QueryRow(byID, repoID))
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
	rows, err := db.Query(`SELECT ` + repoColumns + ` FROM repos ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var repos []Repo
	for rows.Next() {
		r, err := scanRepo(rows)
		if err != nil {
			return nil, err
		}
		repos = append(repos, *r)
	}
	return repos, rows.Err()
}

// GetRepoByID returns a repo by its ID
func (db *DB) GetRepoByID(id int64) (*Repo, error) {
	return scanRepo(db.QueryRow("SELECT "+repoColumns+" FROM repos WHERE id = ?", id))
}

// AmbiguousRepoNameError lists the checkouts sharing a display name.
type AmbiguousRepoNameError struct {
	Name  string
	Paths []string
}

func (e *AmbiguousRepoNameError) Error() string {
	return fmt.Sprintf("repository name %q is ambiguous; use a repository path:\n  %s", e.Name, strings.Join(e.Paths, "\n  "))
}

const repoByNameQuery = `SELECT ` + repoColumns + ` FROM repos WHERE name = ? ORDER BY root_path`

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
		repo, err := scanRepo(rows)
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

// RepoStats contains statistics for a single repo
type RepoStats struct {
	ReviewCounts  *bool `json:"review_counts,omitempty"`
	Repo          *Repo `json:"repo"`
	TotalJobs     int   `json:"total_jobs"`
	QueuedJobs    int   `json:"queued_jobs"`
	RunningJobs   int   `json:"running_jobs"`
	CompletedJobs int   `json:"completed_jobs"`
	FailedJobs    int   `json:"failed_jobs"`
	PassedReviews int   `json:"passed_reviews"`
	FailedReviews int   `json:"failed_reviews"`
	ClosedReviews int   `json:"closed_reviews"`
	OpenReviews   int   `json:"open_reviews"`
}

// GetRepoStats returns detailed statistics for a repo
func (db *DB) GetRepoStats(repoID int64) (*RepoStats, error) {
	repo, err := db.GetRepoByID(repoID)
	if err != nil {
		return nil, err
	}

	stats := &RepoStats{Repo: repo, ReviewCounts: new(true)}

	// Get job counts by status
	rows, err := db.Query(`
		SELECT status, COUNT(*) FROM review_jobs WHERE repo_id = ? GROUP BY status
	`, repoID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	for rows.Next() {
		var status string
		var count int
		if err := rows.Scan(&status, &count); err != nil {
			return nil, err
		}
		stats.TotalJobs += count
		switch JobStatus(status) {
		case JobStatusQueued:
			stats.QueuedJobs = count
		case JobStatusRunning:
			stats.RunningJobs = count
		case JobStatusDone:
			stats.CompletedJobs = count
		case JobStatusFailed:
			stats.FailedJobs = count
		}
	}

	// Get review verdict counts (P/F from output).
	reviewRows, err := db.Query(`
		SELECT rv.output, rv.closed, rv.verdict_bool, j.commit_id, j.git_ref, j.job_type
		FROM reviews rv
		JOIN review_jobs j ON rv.job_id = j.id
		WHERE j.repo_id = ? AND `+exportableReviewExpr+`
	`, repoID)
	if err != nil {
		return nil, err
	}
	defer reviewRows.Close()

	for reviewRows.Next() {
		var output string
		var closed int
		var gitRef string
		var verdictBool sql.NullInt64
		var fields reviewJobScanFields

		if err := reviewRows.Scan(&output, &closed, &verdictBool, &fields.CommitID, &gitRef, &fields.JobType); err != nil {
			return nil, err
		}

		job := ReviewJob{GitRef: gitRef}
		applyReviewJobScan(&job, fields)

		applyJobVerdict(&job, verdictBool, output, output != "" || verdictBool.Valid)
		if job.Verdict != nil {
			if *job.Verdict == string(VerdictPass) {
				stats.PassedReviews++
			} else {
				stats.FailedReviews++
			}
		}

		if closed != 0 {
			stats.ClosedReviews++
		} else {
			stats.OpenReviews++
		}
	}
	if err := reviewRows.Err(); err != nil {
		return nil, err
	}

	return stats, nil
}

// ErrRepoHasJobs is returned when trying to delete a repo with jobs without cascade
var ErrRepoHasJobs = errors.New("repository has existing jobs; use cascade to delete them")

// DeleteRepo deletes a repo and optionally its associated data
// If cascade is true, also deletes all jobs, reviews, and responses for the repo
// If cascade is false and jobs exist, returns ErrRepoHasJobs
func (db *DB) DeleteRepo(repoID int64, cascade bool) error {
	// Use a dedicated connection with BEGIN IMMEDIATE for proper locking
	// This ensures no job can be enqueued between the count check and delete
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()

	// BEGIN IMMEDIATE acquires a write lock immediately, preventing races
	if err := beginImmediate(ctx, conn); err != nil {
		return err
	}

	// Ensure rollback on error
	committed := false
	defer func() {
		if !committed {
			if err := rollbackConn(conn); err != nil {
				log.Printf("repos DeleteRepo: rollback failed: %v", err)
			}
		}
	}()

	// Check for existing jobs (within transaction for consistency)
	var jobCount int
	err = conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM review_jobs WHERE repo_id = ?`, repoID).Scan(&jobCount)
	if err != nil {
		return err
	}

	if !cascade && jobCount > 0 {
		return ErrRepoHasJobs
	}

	if cascade {
		// Delete in correct order due to foreign keys
		// 1a. Delete responses for jobs in this repo (job_id based)
		_, err := conn.ExecContext(ctx, `
			DELETE FROM responses WHERE job_id IN (
				SELECT id FROM review_jobs WHERE repo_id = ?
			)
		`, repoID)
		if err != nil {
			return err
		}

		// 1b. Delete responses for commits in this repo (legacy commit_id based)
		_, err = conn.ExecContext(ctx, `
			DELETE FROM responses WHERE commit_id IN (
				SELECT id FROM commits WHERE repo_id = ?
			)
		`, repoID)
		if err != nil {
			return err
		}

		// 2. Delete reviews for jobs in this repo
		_, err = conn.ExecContext(ctx, `
			DELETE FROM reviews WHERE job_id IN (
				SELECT id FROM review_jobs WHERE repo_id = ?
			)
		`, repoID)
		if err != nil {
			return err
		}

		// Archived reviews belong to the deleted jobs just as active reviews do.
		if _, err := conn.ExecContext(ctx, `DELETE FROM legacy_reviews WHERE job_id IN (SELECT id FROM review_jobs WHERE repo_id = ?)`, repoID); err != nil {
			return err
		}

		if _, err := conn.ExecContext(ctx, `DELETE FROM job_content WHERE job_id IN (SELECT id FROM review_jobs WHERE repo_id = ?)`, repoID); err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, `DELETE FROM review_invocations WHERE job_id IN (SELECT id FROM review_jobs WHERE repo_id = ?)`, repoID); err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, `
			DELETE FROM experiment_assignments
			WHERE (review_unit_kind = ? AND review_unit_uuid IN (
				SELECT uuid FROM review_jobs WHERE repo_id = ? AND uuid IS NOT NULL
			)) OR (review_unit_kind = ? AND review_unit_uuid IN (
				SELECT panel_run_uuid FROM review_jobs WHERE repo_id = ? AND panel_run_uuid IS NOT NULL
			))
		`, ReviewUnitJob, repoID, ReviewUnitPanel, repoID); err != nil {
			return err
		}

		// 3. Delete jobs for this repo
		_, err = conn.ExecContext(ctx, `DELETE FROM review_jobs WHERE repo_id = ?`, repoID)
		if err != nil {
			return err
		}

		// 4. Delete commits for this repo
		_, err = conn.ExecContext(ctx, `DELETE FROM commits WHERE repo_id = ?`, repoID)
		if err != nil {
			return err
		}
	}

	if err := deleteRepoLocalState(ctx, conn, repoID); err != nil {
		return err
	}

	// Delete the repo itself
	result, err := conn.ExecContext(ctx, `DELETE FROM repos WHERE id = ?`, repoID)
	if err != nil {
		return err
	}
	affected, _ := result.RowsAffected()
	if affected == 0 {
		return sql.ErrNoRows
	}

	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return err
	}
	committed = true
	return nil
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

	if err := beginImmediate(ctx, conn); err != nil {
		return 0, err
	}

	committed := false
	defer func() {
		if !committed {
			if err := rollbackConn(conn); err != nil {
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
	for _, table := range []string{"review_jobs", "responses"} {
		_, err = conn.ExecContext(ctx, `
			UPDATE `+table+` SET commit_id = dst.id
			FROM commits AS src JOIN commits AS dst ON dst.sha = src.sha
			WHERE src.repo_id = ? AND dst.repo_id = ? AND commit_id = src.id`, sourceRepoID, targetRepoID)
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
