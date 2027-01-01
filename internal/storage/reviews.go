package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
	"uuid"
)

// ErrReviewChanged means a guarded rebuttal mutation targeted an earlier
// review version than the one currently stored for the job.
var ErrReviewChanged = errors.New("review changed since rebuttal was queued")

// GetReviewByJobID finds a review by its job ID
func (db *DB) GetReviewByJobID(jobID int64) (*Review, error) {
	return db.getReviewByJobID(jobID, false)
}

// GetReviewByJobIDWithFindingCounts loads a review and requests its job's
// nullable finding-count projection for queue ID lookups.
func (db *DB) GetReviewByJobIDWithFindingCounts(jobID int64) (*Review, error) {
	return db.getReviewByJobID(jobID, true)
}

func (db *DB) getReviewByJobID(jobID int64, includeFindingCounts bool) (*Review, error) {
	var r Review
	var reviewFields reviewScanFields
	var job ReviewJob
	var jobFields ReviewJobScanFields
	reviewDestinations := reviewScanDestinations(&r, &reviewFields)
	jobDestinations := jobScanDestinations(&job, &jobFields)
	diffContentExpr := FindingCountsDiffContentExpr(includeFindingCounts)
	err := db.QueryRow(`
		SELECT `+reviewSelectColumns+`,
		       `+ResultJobSelectColumns(JobTextColumns{Prompt: "NULL", Diff: diffContentExpr, Patch: "NULL"})+`
		FROM reviews rv
		JOIN review_jobs j ON j.id = rv.job_id
		JOIN repos r ON r.id = j.repo_id
		LEFT JOIN commits c ON c.id = j.commit_id
		LEFT JOIN job_content jc ON jc.job_id = j.id
		WHERE rv.job_id = ?
	`, jobID).Scan(append(reviewDestinations, jobDestinations...)...)
	if errors.Is(err, sql.ErrNoRows) {
		var unresolved int
		archiveErr := db.QueryRow(`SELECT count(*) FROM legacy_reviews WHERE job_id = ? AND resolved_at IS NULL`, jobID).Scan(&unresolved)
		if archiveErr == nil && unresolved > 0 {
			return nil, ErrLegacyReviewMigration
		}
	}

	if err != nil {
		return nil, err
	}
	if err := applyReviewScan(&r, reviewFields); err != nil {
		return nil, err
	}
	ApplyReviewJobScan(&job, jobFields)
	if err := db.attachExperimentAssignments(&job); err != nil {
		return nil, err
	}
	ApplyJobVerdict(&job, reviewFields.VerdictBool, r.Output, r.Output != "")
	if includeFindingCounts {
		applyJobFindingCounts(&job, reviewFields.StructuredOutput)
	}

	r.Job = &job

	return &r, nil
}

// Resolve exact jobs through the git_ref index first. The single-row guard
// drives the CROSS JOIN so SQLite skips the range scan on an exact hit.
func ReviewTargetSQL(ref string, ids []int64, rangeFallback bool) (string, []any) {
	filter, args := "1=1", []any(nil)
	if ids != nil {
		filter, args = RepoIDFilter(ids)
	}
	args = append(args, ref)
	if !rangeFallback {
		return filter + " AND j.git_ref = ? AND " + latestRefReviewSQL, args
	}
	return `j.id IN (
		WITH exact AS (
			SELECT j.id FROM review_jobs j INDEXED BY idx_review_jobs_git_ref
			WHERE ` + filter + ` AND j.git_ref = ? AND ` + latestRefReviewSQL + `
		)
		SELECT id FROM exact
		UNION ALL
		SELECT j.id FROM (SELECT 1 WHERE NOT EXISTS (SELECT 1 FROM exact))
		CROSS JOIN review_jobs j
		WHERE ` + filter + ` AND j.job_type IN ('range','synthesis')
		  AND COALESCE(j.panel_role, '') != 'member'
		  AND substr(j.git_ref, instr(j.git_ref, '..')) = '..' || ?` + notAutoDesignSQL + `
	)`, append(args, args...)
}

const refReviewSQL = `j.job_type IN ('review','range','dirty','synthesis','compact')
		  AND COALESCE(j.panel_role, '') != 'member'`

const notAutoDesignSQL = ` AND COALESCE(j.source, '') != 'auto_design'`

const latestRefReviewSQL = refReviewSQL + notAutoDesignSQL

// GetReviewByCommitSHA finds the review for a commit SHA (searches git_ref
// field). It first resolves the latest review-producing JOB for the ref (newest
// enqueued first), then returns that job's review. The first query is restricted
// to canonical SHA-review job types (review/range/dirty/synthesis/compact) so a
// newer job that merely inherits the ref but produces no SHA review — a fix or
// task job (fix jobs copy the parent's git_ref) — cannot shadow a real review.
// Panel member jobs are also excluded so SHA resolution lands on the synthesis
// (canonical) job, never an individual reviewer — members are reached explicitly
// by job id (GetReviewByJobID). When the latest qualifying job has no review row
// yet (e.g. a queued/running/failed synthesis), this returns sql.ErrNoRows — the
// "no review yet" signal callers already handle — instead of a stale older
// review.
func (db *DB) GetReviewByCommitSHA(sha string) (*Review, error) {
	return db.ReviewByRef(context.Background(), sha, nil)
}

// ReviewByRef selects the latest canonical job within the requested history.
// A nil scope preserves global lookup for callers without a checkout.
func (db *DB) ReviewByRef(ctx context.Context, sha string, ids []int64) (*Review, error) {
	return db.LookupReviewByRef(ctx, sha, ids, false)
}

// LookupReviewByRef optionally falls back to a range ending at sha.
func (db *DB) LookupReviewByRef(ctx context.Context, sha string, ids []int64, rangeFallback bool) (*Review, error) {
	target, args := ReviewTargetSQL(sha, ids, rangeFallback)
	var jobID int64
	err := db.QueryRowContext(ctx, `
		SELECT j.id
		FROM review_jobs j
		WHERE `+target+`
		ORDER BY `+SqliteNormalizedTimestampExpr("j.enqueued_at")+` DESC, j.id DESC
		LIMIT 1
	`, args...).Scan(&jobID)
	if err != nil {
		return nil, err
	}
	return db.GetReviewByJobID(jobID)
}

// GetAllReviewsForGitRef returns all reviews for a git ref (commit SHA or range) for re-review context
func (db *DB) GetAllReviewsForGitRef(ctx context.Context, gitRef string, ids []int64) ([]Review, error) {
	filter, args := RepoIDFilter(ids)
	rows, err := db.QueryContext(ctx, `
		SELECT `+reviewSelectColumns+`
		FROM reviews rv
		JOIN review_jobs j ON j.id = rv.job_id
		WHERE `+filter+` AND j.git_ref = ?
		  AND `+refReviewSQL+`
		ORDER BY `+SqliteNormalizedTimestampExpr("rv.created_at")+` ASC, rv.id ASC
	`, append(args, gitRef)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var reviews []Review
	for rows.Next() {
		r, err := scanReview(rows)
		if err != nil {
			return nil, err
		}
		reviews = append(reviews, r)
	}

	return reviews, rows.Err()
}

// RangeReviewCandidate identifies a canonical review row whose ref may be
// resolved and checked against the range currently being prompted.
type RangeReviewCandidate struct {
	JobID  int64
	GitRef string
}

// GetRecentRangeReviewCandidates returns canonical range review metadata,
// newest first. Read it once: OFFSET pages repeatedly join and sort the same
// history before Git topology can decide which candidates are contained.
func (db *DB) GetRecentRangeReviewCandidates(ctx context.Context, repoID int64) ([]RangeReviewCandidate, error) {
	if repoID <= 0 {
		return nil, nil
	}
	ids, err := db.HistoryRepoIDs(ctx, Repo{ID: repoID})
	if err != nil {
		return nil, err
	}
	filter, args := RepoIDFilter(ids)
	rows, err := db.QueryContext(ctx, `
		SELECT j.id, j.git_ref
		FROM reviews rv
		JOIN review_jobs j ON j.id = rv.job_id
		WHERE `+filter+`
		  AND COALESCE(NULLIF(j.job_type, ''), 'review') IN ('review', 'range', 'dirty', 'synthesis', 'compact')
		  AND j.git_ref LIKE '%..%'
		  AND COALESCE(j.panel_role, '') != 'member'
		ORDER BY `+SqliteNormalizedTimestampExpr("rv.created_at")+` DESC, rv.id DESC
	`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var candidates []RangeReviewCandidate
	for rows.Next() {
		var candidate RangeReviewCandidate
		if err := rows.Scan(&candidate.JobID, &candidate.GitRef); err != nil {
			return nil, err
		}
		candidates = append(candidates, candidate)
	}
	return candidates, rows.Err()
}

// ReusableSessionQuery is the fully resolved compatibility key for a new
// review job. PanelMemberName is empty for standalone reviews.
type ReusableSessionQuery struct {
	RepoID                int64
	Branch                string
	Source                string
	Agent                 string
	Model                 string
	Provider              string
	Reasoning             string
	ReviewType            string
	WorktreePath          string
	PanelName             string
	PanelMemberName       string
	PanelMemberConfigJSON string
	SourceMachineID       uuid.UUID
	SessionCLI            string // when set, only sessions created by this CLI
	CIPRNumber            int
	Experiment            *ExperimentAssignmentInput
	Limit                 int
}

// FindCompatibleReusableSessionCandidates returns successful prior reviews
// whose resolved execution plan and experiment attribution match q.
func (db *DB) FindCompatibleReusableSessionCandidates(q ReusableSessionQuery) ([]ReviewJob, error) {
	if q.RepoID == 0 || q.Branch == "" || q.Agent == "" || q.SourceMachineID == uuid.Nil() {
		return nil, nil
	}
	if q.ReviewType == "" {
		q.ReviewType = "default"
	}
	query := `
		SELECT j.id, j.uuid, j.git_ref, j.session_id, COALESCE(j.session_cli, ''), COALESCE(c.sha, '')
		FROM review_jobs j
		LEFT JOIN commits c ON c.id = j.commit_id
		LEFT JOIN experiment_assignments a ON (
			(COALESCE(j.panel_role, '') = '' AND a.review_unit_kind = 'job' AND a.review_unit_uuid = j.uuid)
			OR
			(j.panel_role = 'member' AND a.review_unit_kind = 'panel' AND a.review_unit_uuid = j.panel_run_uuid)
		)
		LEFT JOIN experiment_definitions d ON d.experiment_id = a.experiment_id
		WHERE j.repo_id = ?
		  AND j.branch = ?
		  AND COALESCE(j.source, '') = ?
		  AND j.agent = ?
		  AND COALESCE(j.model, '') = ?
		  AND COALESCE(j.provider, '') = ?
		  AND COALESCE(j.reasoning, '') = ?
		  AND COALESCE(NULLIF(j.review_type, ''), 'default') = ?
		  AND COALESCE(j.worktree_path, '') = ?
		  AND j.source_machine_id = ?
		  AND j.status = 'done'
		  AND COALESCE(NULLIF(j.job_type, ''), 'review') IN ('review', 'range', 'dirty')
		  AND j.session_id IS NOT NULL
		  AND j.session_id <> ''
		  AND j.session_isolated = 0
		  AND EXISTS (SELECT 1 FROM reviews rv WHERE rv.job_id = j.id)`
	args := []any{
		q.RepoID, q.Branch, q.Source, q.Agent, q.Model, q.Provider,
		q.Reasoning, q.ReviewType, q.WorktreePath, q.SourceMachineID,
	}
	if q.PanelMemberName == "" {
		query += ` AND COALESCE(j.panel_role, '') = ''`
	} else {
		query += `
		  AND j.panel_role = 'member'
		  AND COALESCE(j.panel_name, '') = ?
		  AND COALESCE(j.panel_member_name, '') = ?
		  AND COALESCE(j.panel_member_config_json, '') = ?`
		args = append(args, q.PanelName, q.PanelMemberName, q.PanelMemberConfigJSON)
	}
	if q.SessionCLI != "" {
		query += ` AND COALESCE(j.session_cli, '') = ?`
		args = append(args, q.SessionCLI)
	}
	if q.CIPRNumber > 0 {
		query += `
		  AND EXISTS (
		      SELECT 1 FROM ci_pr_panels cp
		      WHERE cp.panel_run_uuid = j.panel_run_uuid
		        AND cp.pr_number = ?
		  )`
		args = append(args, q.CIPRNumber)
	}
	if q.Experiment == nil {
		query += ` AND a.experiment_id IS NULL`
	} else {
		query += `
		  AND a.experiment_id = ?
		  AND a.arm = ?
		  AND d.definition_hash = ?`
		args = append(args, q.Experiment.ExperimentID, q.Experiment.Arm,
			q.Experiment.DefinitionHash)
	}
	query += ` ORDER BY ` + SqliteNormalizedTimestampExpr("COALESCE(j.finished_at, j.updated_at, j.enqueued_at)") + ` DESC, j.id DESC`
	if q.Limit > 0 {
		query += ` LIMIT ?`
		args = append(args, q.Limit)
	}

	rows, err := db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var jobs []ReviewJob
	for rows.Next() {
		var job ReviewJob
		var sessionID string
		var commitSHA string
		if err := rows.Scan(&job.ID, &job.UUID, &job.GitRef, &sessionID, &job.SessionCLI, &commitSHA); err != nil {
			return nil, err
		}
		target := reusableSessionCandidateTarget(job.GitRef, commitSHA)
		if target == "" {
			continue
		}
		job.SessionID = sessionID
		job.ReusableSessionTarget = target
		jobs = append(jobs, job)
	}
	return jobs, rows.Err()
}

func reusableSessionCandidateTarget(gitRef, commitSHA string) string {
	gitRef = strings.TrimSpace(gitRef)
	if gitRef == "" {
		return ""
	}
	if gitRef == "dirty" {
		return strings.TrimSpace(commitSHA)
	}
	if strings.Contains(gitRef, "..") {
		parts := strings.SplitN(gitRef, "..", 2)
		return strings.TrimSpace(parts[1])
	}
	return gitRef
}

func nextReviewCloseTimestamp(prevClosedAt string, now time.Time) string {
	next := now.UTC().Truncate(time.Microsecond)
	prev := ParseSQLiteTime(prevClosedAt).UTC().Truncate(time.Microsecond)
	if !prev.IsZero() && !next.After(prev) {
		next = prev.Add(time.Microsecond)
	}
	return PreciseTimestampAt(next)
}

// MarkReviewClosed marks a review as closed (or reopened) by review ID
func (db *DB) MarkReviewClosed(reviewID int64, closed bool) error {
	val := 0
	if closed {
		val = 1
	}
	machineID, _ := db.GetMachineID()
	// This pre-context API has no caller context yet.
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	if err := BeginImmediate(ctx, conn); err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_ = RollbackConn(conn)
		}
	}()
	var prevClosedAt string
	err = conn.QueryRowContext(ctx, `SELECT COALESCE(closed_updated_at, '') FROM reviews WHERE id = ?`, reviewID).Scan(&prevClosedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return sql.ErrNoRows
	}
	if err != nil {
		return err
	}
	now := nextReviewCloseTimestamp(prevClosedAt, time.Now())
	result, err := conn.ExecContext(ctx, `
		UPDATE reviews
		SET closed = ?, closed_updated_at = ?, closed_updated_by_machine_id = ?,
		    updated_by_machine_id = ?, updated_at = ?, synced_at = NULL
		WHERE id = ?`,
		val, now, machineID, machineID, now, reviewID)
	if err != nil {
		return err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rows == 0 {
		return sql.ErrNoRows
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return err
	}
	committed = true
	return nil
}

// MarkReviewClosedByJobID marks a review as closed (or reopened) by job ID
func (db *DB) MarkReviewClosedByJobID(jobID int64, closed bool) error {
	return db.markReviewClosedByJobID(jobID, nil, closed)
}

// MarkReviewClosedByJobIDIfReviewUUID changes the review state only while the
// job still has the review UUID captured when the operation was requested.
func (db *DB) MarkReviewClosedByJobIDIfReviewUUID(jobID int64, expectedUUID uuid.UUID, closed bool) error {
	return db.markReviewClosedByJobID(jobID, &expectedUUID, closed)
}

func (db *DB) markReviewClosedByJobID(jobID int64, expectedUUID *uuid.UUID, closed bool) error {
	machineID, _ := db.GetMachineID()
	// This pre-context API has no caller context yet.
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	if err := BeginImmediate(ctx, conn); err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_ = RollbackConn(conn)
		}
	}()
	rows, err := updateReviewClosed(ctx, conn, jobID, expectedUUID, closed, machineID, time.Now())
	if err != nil {
		return err
	}
	if rows == 0 {
		if expectedUUID == nil {
			return sql.ErrNoRows
		}
		var exists bool
		if err := conn.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM reviews WHERE job_id = ?)`, jobID).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return sql.ErrNoRows
		}
		return ErrReviewChanged
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return err
	}
	committed = true
	return nil
}

// updateReviewClosed shares the closure update with compact's completion transaction.
func updateReviewClosed(ctx context.Context, store experimentStore, jobID int64, expectedUUID *uuid.UUID, closed bool, machineID uuid.UUID, at time.Time) (int64, error) {
	val := 0
	if closed {
		val = 1
	}
	selectQuery := `SELECT COALESCE(closed_updated_at, '') FROM reviews WHERE job_id = ?`
	selectArgs := []any{jobID}
	if expectedUUID != nil {
		selectQuery += ` AND uuid = ?`
		selectArgs = append(selectArgs, *expectedUUID)
	}
	var prevClosedAt string
	err := store.QueryRowContext(ctx, selectQuery, selectArgs...).Scan(&prevClosedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	now := nextReviewCloseTimestamp(prevClosedAt, at)
	query := `UPDATE reviews SET closed = ?, closed_updated_at = ?, closed_updated_by_machine_id = ?, updated_by_machine_id = ?, updated_at = ?, synced_at = NULL WHERE job_id = ?`
	args := []any{val, now, machineID, machineID, now, jobID}
	if expectedUUID != nil {
		query += ` AND uuid = ?`
		args = append(args, *expectedUUID)
	}
	result, err := store.ExecContext(ctx, query, args...)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

// reviewChangedOrMissing explains why a review-version-guarded write matched
// no row: the job has no review (sql.ErrNoRows) or a newer review version
// replaced the expected one (ErrReviewChanged).
func (db *DB) reviewChangedOrMissing(jobID int64) error {
	var exists bool
	if err := db.QueryRow(`SELECT EXISTS (SELECT 1 FROM reviews WHERE job_id = ?)`, jobID).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		return sql.ErrNoRows
	}
	return ErrReviewChanged
}

// GetJobsWithReviewsByIDs fetches jobs and their reviews in batch for the given job IDs.
// Returns a map of job ID to JobWithReview. Jobs without reviews are included with a nil Review.
func (db *DB) GetJobsWithReviewsByIDs(jobIDs []int64) (map[int64]JobWithReview, error) {
	if len(jobIDs) == 0 {
		return nil, nil
	}

	// Build placeholders for IN clause
	placeholders := make([]string, len(jobIDs))
	args := make([]any, len(jobIDs))
	for i, id := range jobIDs {
		placeholders[i] = "?"
		args[i] = id
	}
	inClause := strings.Join(placeholders, ",")

	// Fetch jobs
	// Note: The IN clause is built dynamically, but this is safe from SQL injection.
	// The `placeholders` slice contains only "?" characters, and the `args` slice
	// contains the integer IDs, which are passed to the DB driver for parameterization.
	// This prevents user-controlled input from being part of the SQL query string itself.
	jobQuery := fmt.Sprintf(`
		SELECT %s
		FROM review_jobs j
		JOIN repos r ON r.id = j.repo_id
		LEFT JOIN commits c ON c.id = j.commit_id
		LEFT JOIN job_content jc ON jc.job_id = j.id
		WHERE j.id IN (%s)
	`, jobSelectColumns(jobTextNone), inClause)

	rows, err := db.Query(jobQuery, args...)
	if err != nil {
		return nil, fmt.Errorf("query jobs: %w", err)
	}
	defer rows.Close()

	jobs := make([]ReviewJob, 0, len(jobIDs))
	for rows.Next() {
		var j ReviewJob
		var fields ReviewJobScanFields
		if err := rows.Scan(jobScanDestinations(&j, &fields)...); err != nil {
			return nil, fmt.Errorf("scan job: %w", err)
		}
		ApplyReviewJobScan(&j, fields)
		jobs = append(jobs, j)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate jobs: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("close jobs: %w", err)
	}
	if err := db.AttachExperimentAssignmentsToJobs(jobs); err != nil {
		return nil, fmt.Errorf("attach experiment assignments: %w", err)
	}
	result := make(map[int64]JobWithReview, len(jobs))
	for _, job := range jobs {
		result[job.ID] = JobWithReview{Job: job}
	}

	// Fetch reviews for these jobs
	reviewQuery := fmt.Sprintf(`
		SELECT %s
		FROM reviews rv
		WHERE rv.job_id IN (%s)
	`, reviewSelectColumns, inClause)

	reviewRows, err := db.Query(reviewQuery, args...)
	if err != nil {
		return nil, fmt.Errorf("query reviews: %w", err)
	}
	defer reviewRows.Close()

	for reviewRows.Next() {
		r, fields, err := scanReviewFields(reviewRows)
		if err != nil {
			return nil, fmt.Errorf("scan review: %w", err)
		}

		if entry, ok := result[r.JobID]; ok {
			entry.Review = &r
			ApplyJobVerdict(&entry.Job, fields.VerdictBool, r.Output, r.Output != "")
			result[r.JobID] = entry
		}
	}
	if err := reviewRows.Err(); err != nil {
		return nil, fmt.Errorf("iterate reviews: %w", err)
	}

	return result, nil
}

const (
	ResponseSourceLocal         = "local"
	ResponseSourceRemoteBrowser = "browser_remote"
)

// PromptTrustedResponses returns only comments created through trusted local
// control paths. Unknown provenance is excluded so a newer, untrusted source
// cannot become agent instructions when read by an older prompt builder.
func PromptTrustedResponses(responses []Response) []Response {
	trusted := make([]Response, 0, len(responses))
	for _, response := range responses {
		if response.Source == "" || response.Source == ResponseSourceLocal {
			trusted = append(trusted, response)
		}
	}
	return trusted
}

func NormalizeResponseSource(source string) string {
	if source == "" {
		return ResponseSourceLocal
	}
	return source
}

// AddComment adds a comment to a commit (legacy - use AddCommentToJob for new code)
func (db *DB) AddComment(commitID int64, responder, response string) (*Response, error) {
	return db.AddCommentWithSource(
		commitID, responder, response, ResponseSourceLocal,
	)
}

// AddCommentWithSource adds a legacy commit comment with explicit provenance.
func (db *DB) AddCommentWithSource(commitID int64, responder, response, source string) (*Response, error) {
	source = NormalizeResponseSource(source)
	responseUUID := uuid.New()
	machineID, _ := db.GetMachineID()
	now := time.Now()
	nowStr := now.Format(time.RFC3339)

	result, err := db.Exec(`INSERT INTO responses (commit_id, responder, response, source, uuid, source_machine_id, created_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		commitID, responder, response, source, responseUUID, machineID, nowStr)
	if err != nil {
		return nil, err
	}

	id, _ := result.LastInsertId()
	return &Response{
		ID:              id,
		CommitID:        &commitID,
		Responder:       responder,
		Response:        response,
		Source:          source,
		CreatedAt:       now,
		UUID:            &responseUUID,
		SourceMachineID: &machineID,
	}, nil
}

// AddCommentToJob adds a comment linked to a job/review
func (db *DB) AddCommentToJob(jobID int64, responder, response string) (*Response, error) {
	return db.AddCommentToJobWithSource(
		jobID, responder, response, ResponseSourceLocal,
	)
}

// AddCommentToJobWithSource adds a job comment with explicit provenance.
func (db *DB) AddCommentToJobWithSource(jobID int64, responder, response, source string) (*Response, error) {
	return db.addCommentToJob(jobID, nil, responder, response, source)
}

// AddCommentToJobWithSourceIfReviewUUID atomically adds a comment only while
// the review row still has the UUID captured for the rebuttal.
func (db *DB) AddCommentToJobWithSourceIfReviewUUID(
	jobID int64, expectedUUID uuid.UUID, responder, response, source string,
) (*Response, error) {
	return db.addCommentToJob(jobID, &expectedUUID, responder, response, source)
}

// addCommentToJob inserts the comment only when its target exists: the job,
// or, when expectedUUID is set, that exact review version of the job. Checking
// in the INSERT returns a proper not-found error instead of an FK violation or
// orphaned row.
func (db *DB) addCommentToJob(
	jobID int64, expectedUUID *uuid.UUID, responder, response, source string,
) (*Response, error) {
	source = NormalizeResponseSource(source)
	responseUUID := uuid.New()
	machineID, _ := db.GetMachineID()
	now := time.Now()
	nowStr := now.Format(time.RFC3339)

	target := `SELECT 1 FROM review_jobs WHERE id = ?`
	args := []any{jobID, responder, response, source, responseUUID, machineID, nowStr, jobID}
	if expectedUUID != nil {
		target = `SELECT 1 FROM reviews WHERE job_id = ? AND uuid = ?`
		args = append(args, *expectedUUID)
	}
	result, err := db.Exec(`
		INSERT INTO responses (job_id, responder, response, source, uuid, source_machine_id, created_at)
		SELECT ?, ?, ?, ?, ?, ?, ?
		WHERE EXISTS (`+target+`)
	`, args...)
	if err != nil {
		return nil, err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return nil, err
	}
	if rows == 0 {
		if expectedUUID == nil {
			return nil, sql.ErrNoRows
		}
		return nil, db.reviewChangedOrMissing(jobID)
	}

	id, _ := result.LastInsertId()
	return &Response{
		ID:              id,
		JobID:           &jobID,
		Responder:       responder,
		Response:        response,
		Source:          source,
		CreatedAt:       now,
		UUID:            &responseUUID,
		SourceMachineID: &machineID,
	}, nil
}

// GetCommentsForCommit returns all comments for a commit
func (db *DB) GetCommentsForCommit(commitID int64) ([]Response, error) {
	rows, err := db.Query(`
		SELECT id, commit_id, job_id, responder, response, source, created_at, uuid
		FROM responses
		WHERE commit_id = ?
		ORDER BY created_at ASC
	`, commitID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var responses []Response
	for rows.Next() {
		var r Response
		var createdAt string
		var commitIDNull, jobIDNull sql.NullInt64
		var responseUUID sql.Null[uuid.UUID]
		if err := rows.Scan(&r.ID, &commitIDNull, &jobIDNull, &r.Responder, &r.Response, &r.Source, &createdAt, &responseUUID); err != nil {
			return nil, err
		}
		if commitIDNull.Valid {
			r.CommitID = &commitIDNull.Int64
		}
		if jobIDNull.Valid {
			r.JobID = &jobIDNull.Int64
		}
		if responseUUID.Valid {
			r.UUID = &responseUUID.V
		}
		r.CreatedAt = ParseSQLiteTime(createdAt)
		responses = append(responses, r)
	}

	return responses, rows.Err()
}

// GetCommentsForJob returns all comments linked to a job
func (db *DB) GetCommentsForJob(jobID int64) ([]Response, error) {
	rows, err := db.Query(`
		SELECT id, commit_id, job_id, responder, response, source, created_at, uuid
		FROM responses
		WHERE job_id = ?
		ORDER BY created_at ASC
	`, jobID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var responses []Response
	for rows.Next() {
		var r Response
		var createdAt string
		var commitIDNull, jobIDNull sql.NullInt64
		var responseUUID sql.Null[uuid.UUID]
		if err := rows.Scan(&r.ID, &commitIDNull, &jobIDNull, &r.Responder, &r.Response, &r.Source, &createdAt, &responseUUID); err != nil {
			return nil, err
		}
		if commitIDNull.Valid {
			r.CommitID = &commitIDNull.Int64
		}
		if jobIDNull.Valid {
			r.JobID = &jobIDNull.Int64
		}
		if responseUUID.Valid {
			r.UUID = &responseUUID.V
		}
		r.CreatedAt = ParseSQLiteTime(createdAt)
		responses = append(responses, r)
	}

	return responses, rows.Err()
}

// GetCommentsForCommitSHA returns all comments for a commit by SHA
func (db *DB) GetCommentsForCommitSHA(sha string) ([]Response, error) {
	commit, err := db.GetCommitBySHA(sha)
	if err != nil {
		return nil, err
	}
	return db.GetCommentsForCommit(commit.ID)
}

// GetAllCommentsForJob returns all comments for a job, merging legacy
// commit-based comments via MergeResponses. When commitID > 0, fetches
// legacy comments by commit ID. Otherwise, if fallbackSHA is non-empty,
// fetches by SHA. Callers should validate the SHA (e.g. via
// git.LooksLikeSHA) before passing it here.
func (db *DB) GetAllCommentsForJob(jobID, commitID int64, fallbackSHA string) ([]Response, error) {
	responses, err := db.GetCommentsForJob(jobID)
	if err != nil {
		return nil, err
	}

	var legacyResponses []Response
	var legacyErr error
	if commitID > 0 {
		legacyResponses, legacyErr = db.GetCommentsForCommit(commitID)
	} else if fallbackSHA != "" {
		legacyResponses, legacyErr = db.GetCommentsForCommitSHA(fallbackSHA)
	}
	if legacyErr != nil {
		return responses, fmt.Errorf("legacy comment lookup: %w", legacyErr)
	}

	return MergeResponses(responses, legacyResponses), nil
}

// MergeResponses deduplicates two Response slices by ID and returns
// a chronologically sorted result. This is used wherever job-based
// and legacy commit-based comments are merged.
func MergeResponses(primary, extra []Response) []Response {
	if len(extra) == 0 {
		return primary
	}
	seen := make(map[int64]bool, len(primary))
	for _, r := range primary {
		seen[r.ID] = true
	}
	for _, r := range extra {
		if !seen[r.ID] {
			seen[r.ID] = true
			primary = append(primary, r)
		}
	}
	sort.Slice(primary, func(i, j int) bool {
		return primary[i].CreatedAt.Before(primary[j].CreatedAt)
	})
	return primary
}

// KataPublicationState records local-only Kata finding publication facts for a
// review. It is never synced: other machines find published issues via Kata
// issue metadata keyed by the synced review UUID.
type KataPublicationState struct {
	Policy   string
	IssueUID string
}

// GetReviewKataPublicationByUUID returns the local Kata publication state for
// jobID only if the current review row still carries reviewUUID.
func (db *DB) GetReviewKataPublicationByUUID(ctx context.Context, jobID int64, reviewUUID uuid.UUID) (KataPublicationState, error) {
	var policy, issueUID sql.NullString
	err := db.QueryRowContext(ctx, `SELECT kata_policy, kata_issue_uid FROM reviews WHERE job_id = ? AND uuid = ?`, jobID, reviewUUID.String()).Scan(&policy, &issueUID)
	if err != nil {
		return KataPublicationState{}, err
	}
	return KataPublicationState{Policy: policy.String, IssueUID: issueUID.String}, nil
}

// SetReviewKataPublication updates the local Kata publication columns for
// jobID and reviewUUID, preserving any existing non-empty value when the
// argument is empty. Matching reviewUUID prevents a concurrent rerun from
// pinning an older review's Kata issue onto the replacement review row.
func (db *DB) SetReviewKataPublication(ctx context.Context, jobID int64, reviewUUID uuid.UUID, policy, issueUID string) error {
	res, err := db.ExecContext(ctx, `
		UPDATE reviews
		SET kata_policy = CASE WHEN ? != '' THEN ? ELSE kata_policy END,
		    kata_issue_uid = CASE WHEN ? != '' THEN ? ELSE kata_issue_uid END
		WHERE job_id = ? AND uuid = ?`,
		policy, policy, issueUID, issueUID, jobID, reviewUUID.String(),
	)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return sql.ErrNoRows
	}
	return nil
}
