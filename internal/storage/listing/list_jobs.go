// Package listing lists, filters, sorts and counts stored jobs and
// repositories. It only reads.
package listing

import (
	"context"
	"database/sql"
	"encoding/base64"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"uuid"

	"go.kenn.io/kit/search/textmatch"

	"go.kenn.io/roborev/internal/storage"
)

// searchPRNumber returns the pull request number a search names, or 0 when it
// names none.
func searchPRNumber(query string) int64 {
	digits := strings.TrimSpace(query)
	if len(digits) >= 2 && strings.EqualFold(digits[:2], "pr") {
		digits = strings.TrimSpace(digits[2:])
	}
	digits = strings.TrimPrefix(digits, "#")
	n, err := strconv.ParseInt(digits, 10, 64)
	if err != nil || n <= 0 {
		return 0
	}
	return n
}

// analysisFileCondition matches exact membership in a well-formed file list.
// Entries are plain strings or rawFileEntry objects for non-UTF-8 paths.
const analysisFileCondition = `
	CASE WHEN json_valid(j.analysis_files) THEN json_type(j.analysis_files) ELSE '' END = 'array'
	AND NOT EXISTS (
		SELECT 1
		FROM json_each(CASE WHEN json_valid(j.analysis_files) THEN j.analysis_files ELSE '[]' END) AS analysis_file
		WHERE analysis_file.type NOT IN ('text', 'object')
	)
	AND EXISTS (
		SELECT 1
		FROM json_each(CASE WHEN json_valid(j.analysis_files) THEN j.analysis_files ELSE '[]' END) AS analysis_file
		WHERE (analysis_file.type = 'text' AND analysis_file.value = ?)
		   OR (analysis_file.type = 'object' AND json_extract(analysis_file.value, '$.bytes') = ?)
	)`

func buildJobFilterClause(statusFilter, repoFilter string, o storage.ListJobsOptions, enqueueOrder bool) (string, []any) {
	var args []any
	var conditions []string
	if o.OpenFailedReviews {
		conditions = append(conditions, `j.id IN (
			SELECT job_id FROM reviews INDEXED BY idx_reviews_open_failed
			WHERE closed = 0 AND verdict_bool = 0)`)
	}

	if statusFilter != "" {
		statusColumn := "j.status"
		if statusFilter == string(storage.JobStatusDone) && enqueueOrder {
			// Done usually matches most jobs. Disqualify the status index so
			// SQLite can walk enqueue positions and stop when the page is full.
			statusColumn = "+j.status"
		}
		conditions = append(conditions, statusColumn+" = ?")
		args = append(args, statusFilter)
	}
	if o.FailedReviewsSince != nil {
		// The indexed probe lets SQLite skip non-failing reviews before the full verdict check.
		conditions = append(conditions,
			"j.finished_at IS NOT NULL",
			"datetime(j.finished_at) BETWEEN datetime(?) AND datetime(?)",
			"julianday(j.finished_at) BETWEEN julianday(?) AND julianday(?)",
			"rv.verdict_bool = 0",
			"COALESCE(j.error, '') = ''",
			storage.LogicalCodeReviewJobSQL)
		since := o.FailedReviewsSince.UTC().Format(time.RFC3339Nano)
		asOf := o.FailedReviewsAsOf.UTC().Format(time.RFC3339Nano)
		args = append(args, since, asOf, since, asOf)
	}

	// Repo scoping precedence: a single positional repoFilter wins, then a
	// multi-repo IN set (display names spanning repos), then a path prefix.
	// At most one applies so the clauses never compound into an empty result.
	switch {
	case repoFilter != "":
		conditions = append(conditions, "r.root_path = ?")
		args = append(args, repoFilter)
	case len(o.RepoPaths) > 0:
		placeholders := make([]string, len(o.RepoPaths))
		for i, p := range o.RepoPaths {
			placeholders[i] = "?"
			args = append(args, p)
		}
		conditions = append(conditions, "r.root_path IN ("+strings.Join(placeholders, ",")+")")
	case o.RepoPrefix != "":
		conditions = append(conditions, "r.root_path LIKE ? || '/%' ESCAPE '!'")
		args = append(args, o.RepoPrefix)
	}
	conditions, args = o.AppendHistoryFilter(conditions, args)

	if o.GitRef != "" && o.RangeFallback {
		target, values := storage.ReviewTargetSQL(o.GitRef, o.RepoIDs, true)
		conditions = append(conditions, target)
		args = append(args, values...)
	} else if o.GitRef != "" {
		conditions = append(conditions, "j.git_ref = ?")
		args = append(args, o.GitRef)
	}
	if o.PatchID != "" {
		conditions = append(conditions, "j.patch_id = ?", "COALESCE(j.source, '') != ?")
		args = append(args, o.PatchID, storage.JobSourceReviewPrompt)
	}
	if o.ActiveOrJobIDsSet {
		clause := "j.status IN ('queued', 'running')"
		refs := "j.git_ref LIKE '%..%'"
		if len(o.GitRefs) > 0 {
			placeholders := make([]string, len(o.GitRefs))
			for i, ref := range o.GitRefs {
				placeholders[i] = "?"
				args = append(args, ref)
			}
			refs += " OR j.git_ref IN (" + strings.Join(placeholders, ",") + ")"
		}
		// A later sync can insert an older attempt with a higher local ID.
		// The ref index avoids scanning the whole repository for every range.
		clause += " OR ((" + refs + `)
				AND j.id = (SELECT l.id FROM review_jobs l INDEXED BY idx_review_jobs_git_ref
					WHERE l.repo_id = j.repo_id AND l.git_ref = j.git_ref
						AND COALESCE(l.branch, '') = COALESCE(j.branch, '')
						AND COALESCE(l.panel_role, '') != 'member'
						AND COALESCE(l.review_type, '') != 'design'
						AND COALESCE(l.job_type, '') IN ('', 'review', 'range', 'dirty', 'compact', 'synthesis')
					ORDER BY ` + sqlitePreciseJulianExpr("l.enqueued_at") + ` DESC, l.id DESC LIMIT 1))`
		if len(o.ActiveOrJobIDs) > 0 {
			placeholders := make([]string, len(o.ActiveOrJobIDs))
			for i, id := range o.ActiveOrJobIDs {
				placeholders[i] = "?"
				args = append(args, id)
			}
			clause += " OR j.id IN (" + strings.Join(placeholders, ",") + ")"
		}
		conditions = append(conditions, "("+clause+")")
	}
	if o.GitRefsOrRanges {
		clause := "j.git_ref LIKE '%..%'"
		if len(o.GitRefs) > 0 {
			placeholders := make([]string, len(o.GitRefs))
			for i, ref := range o.GitRefs {
				placeholders[i] = "?"
				args = append(args, ref)
			}
			clause = "j.git_ref IN (" + strings.Join(placeholders, ",") + ") OR " + clause
		}
		conditions = append(conditions, "("+clause+")")
	}
	if o.Search != "" {
		folded := textmatch.Fold(o.Search)
		escaped := storage.EscapeLike(folded)
		ref, branch := storage.FoldedColumn("j.git_ref"), storage.FoldedColumn("j.branch")
		clause := "(" + ref + " LIKE ? ESCAPE '!' OR " + ref + ` LIKE ? ESCAPE '!'
			OR ` + branch + ` LIKE ? ESCAPE '!'`
		args = append(args, escaped+"%", "%.."+escaped+"%", "%"+escaped+"%")
		if pr := searchPRNumber(folded); pr > 0 {
			// Uncorrelated subqueries read the PR tables once per search. A
			// correlated EXISTS here scans them again for every job.
			clause += `
			OR j.id IN (SELECT synthesis_job_id FROM ci_pr_panels WHERE pr_number = ?)
			OR j.panel_run_uuid IN (SELECT panel_run_uuid FROM ci_pr_panels WHERE pr_number = ?)
			OR j.id IN (SELECT job_id FROM ci_pr_reviews WHERE pr_number = ?)`
			args = append(args, pr, pr, pr)
		}
		conditions = append(conditions, clause+")")
	}
	if o.AnalysisType != "" {
		conditions = append(conditions, "j.analysis_type = ?")
		args = append(args, o.AnalysisType)
	}
	for _, analysisFile := range o.AnalysisFiles {
		conditions = append(conditions, analysisFileCondition)
		args = append(args, analysisFile, base64.StdEncoding.EncodeToString([]byte(analysisFile)))
	}
	if o.BranchEmpty {
		conditions = append(conditions, storage.EmptyBranchCondition)
	} else if o.Branch != "" {
		if o.BranchIncludeEmpty {
			conditions = append(conditions, "(j.branch = ? OR j.branch = '' OR j.branch IS NULL)")
		} else {
			conditions = append(conditions, "j.branch = ?")
		}
		args = append(args, o.Branch)
	}
	if o.Closed != nil {
		if *o.Closed {
			if o.ClosedJobColumn {
				conditions = append(conditions, "j.review_closed = 1")
			} else {
				conditions = append(conditions, "rv.closed = 1")
			}
		} else {
			if o.ClosedJobColumn {
				conditions = append(conditions, "j.review_closed = 0")
			} else {
				conditions = append(conditions, "(rv.closed IS NULL OR rv.closed = 0)")
			}
			// Failed, canceled, and skipped jobs never produce a review to
			// resolve, so they are not open. An explicit status filter wins:
			// asking for failed jobs with the open filter on must still list
			// them.
			if statusFilter == "" {
				conditions = append(conditions, "j.status NOT IN (?, ?, ?)")
				args = append(args, storage.JobStatusFailed, storage.JobStatusCanceled, storage.JobStatusSkipped)
			}
		}
	}
	if o.JobType != "" {
		conditions = append(conditions, "j.job_type = ?")
		args = append(args, o.JobType)
	}
	if o.ExcludeJobType != "" {
		conditions = append(conditions, "j.job_type != ?")
		args = append(args, o.ExcludeJobType)
	}
	if o.HideClassifyJobs {
		// source is nullable, so guard the comparison with COALESCE.
		// Without it, j.source = 'auto_design' returns NULL for rows
		// where source IS NULL, NOT (TRUE AND NULL) is also NULL, and
		// the row gets silently dropped from results.
		//
		// Both predicates are scoped to source='auto_design' so a
		// future pipeline that adopts classify jobs or status='skipped'
		// for an unrelated reason isn't silently hidden.
		conditions = append(conditions,
			"NOT (COALESCE(j.source, '') = 'auto_design' AND (j.job_type = ? OR j.status = ?))")
		args = append(args,
			storage.JobTypeClassify, string(storage.JobStatusSkipped))
	}
	if o.PanelRun != uuid.Nil() {
		conditions = append(conditions, "j.panel_run_uuid = ?")
		args = append(args, o.PanelRun)
	}
	if o.ExcludePanelRole != "" {
		// panel_role is nullable, so guard with COALESCE — a NULL role
		// (non-panel job) must NOT be excluded.
		conditions = append(conditions, "COALESCE(j.panel_role, '') != ?")
		args = append(args, o.ExcludePanelRole)
	}
	if o.BeforeCursor != nil {
		conditions = append(conditions, "("+
			"(EXISTS (SELECT 1 FROM review_jobs cursor WHERE cursor.id = ?) AND ("+
			storage.SqliteNormalizedTimestampExpr("j.enqueued_at")+", j.id) < (SELECT "+
			storage.SqliteNormalizedTimestampExpr("cursor.enqueued_at")+", cursor.id "+
			"FROM review_jobs cursor WHERE cursor.id = ?)) OR "+
			"(NOT EXISTS (SELECT 1 FROM review_jobs cursor WHERE cursor.id = ?) AND j.id < ?))")
		args = append(args, *o.BeforeCursor, *o.BeforeCursor, *o.BeforeCursor, *o.BeforeCursor)
	}

	if len(conditions) == 0 {
		return "", args
	}
	return " WHERE " + strings.Join(conditions, " AND "), args
}

// listJobsQuery builds the ListJobs query. It returns the query, its
// arguments, and how many sort key columns follow the job columns.
func listJobsQuery(statusFilter, repoFilter string, limit, offset int, options storage.ListJobsOptions) (string, []any, int, error) {
	// Without a limit there are no bounded candidate pages to merge, so calculate elapsed for the full listing.
	if options.Sort.Column != storage.JobSortElapsed || limit <= 0 {
		return listJobsQueryArm(statusFilter, repoFilter, limit, offset, options, 0)
	}
	first, firstArgs, count, err := listJobsQueryArm(statusFilter, repoFilter, limit+offset, 0, options, 1)
	if err != nil {
		return "", nil, 0, err
	}
	second, secondArgs, _, err := listJobsQueryArm(statusFilter, repoFilter, limit+offset, 0, options, 2)
	if err != nil {
		return "", nil, 0, err
	}
	direction := " DESC"
	if options.Sort.Ascending {
		direction = " ASC"
	}
	query := "SELECT * FROM (" + first + ") UNION ALL SELECT * FROM (" + second + ") ORDER BY sort_key_0" + direction + ", id" + direction + " LIMIT ? OFFSET ?"
	args := append(firstArgs, secondArgs...)
	args = append(args, limit, offset)
	return query, args, count, nil
}

func listJobsQueryArm(statusFilter, repoFilter string, limit, offset int, options storage.ListJobsOptions, elapsedArm int) (string, []any, int, error) {
	// Metadata-only listings skip the prompt column for terminal jobs; the
	// scan still binds the same positional field, it just never touches the
	// large TEXT payload. Queued/running rows keep their prompt: the active
	// set is small and the TUI prompt view reads it straight from list rows.
	promptExpr := storage.JobPromptExpr
	if options.OmitActivePrompt {
		promptExpr = "''"
	} else if options.OmitPrompt {
		promptExpr = "CASE WHEN j.status IN ('queued', 'running') THEN " + storage.JobPromptExpr + " ELSE '' END"
	}
	structuredOutputExpr := "''"
	diffContentExpr := storage.FindingCountsDiffContentExpr(options.IncludeFindings)
	if options.IncludeFindings {
		structuredOutputExpr = "rv.structured_output"
	}
	// Each row also selects its sort keys, so the caller can resume after the
	// last row from the values this query ordered by.
	sortKeys, sortKeyArgs := jobSortKeys(options.Sort, options.IncludeFindings)
	if elapsedArm == 1 {
		sortKeys, sortKeyArgs = []string{"j.sort_elapsed"}, nil
	}
	if options.SortAfter != nil && len(options.SortAfter.Keys) != len(sortKeys) {
		return "", nil, 0, fmt.Errorf("%w: %s sort takes %d keys, got %d",
			ErrInvalidSortPosition, options.Sort.Column, len(sortKeys), len(options.SortAfter.Keys))
	}
	var sortKeyColumns strings.Builder
	for i, expr := range sortKeys {
		fmt.Fprintf(&sortKeyColumns, ",\n\t\t       %s AS sort_key_%d", expr, i)
	}
	enqueueOrder := options.Sort.Column == "" || options.Sort.Column == storage.JobSortEnqueuedAt
	queryFilters, filterArgs := buildJobFilterClause(statusFilter, repoFilter, options, enqueueOrder)
	if elapsedArm != 0 {
		condition := "j.sort_elapsed_from <= julianday(?)"
		if elapsedArm == 2 {
			condition = "(j.sort_elapsed_from IS NULL OR j.sort_elapsed_from > julianday(?))"
		}
		if queryFilters == "" {
			queryFilters = " WHERE " + condition
		} else {
			queryFilters += " AND " + condition
		}
		filterArgs = append(filterArgs, storage.PreciseTimestampAt(options.Sort.AsOf))
	}
	jobsTable := "review_jobs j"
	if options.Closed != nil && *options.Closed && (options.Sort.Column == "" || options.Sort.Column == storage.JobSortEnqueuedAt) &&
		!options.Selective(statusFilter, repoFilter) {
		// Closed-position pages skip open history. Selectively filtered pages keep
		// their own repo, branch, ref, panel, status, or finished-time index.
		jobsTable += " INDEXED BY idx_review_jobs_closed_position"
		queryFilters += " AND j.review_closed = 1"
	} else if options.OpenFailedReviews {
		// Without statistics, SQLite otherwise scans the repo's job index.
		// NOT INDEXED keeps rowid lookups driven by the failed-review IN list.
		jobsTable += " NOT INDEXED"
	} else if options.FailedReviewsSince != nil {
		// Like analyticsRowsQuery, seek the finished window through the covering
		// analytics index instead of scanning the repo in enqueue order.
		jobsTable += " INDEXED BY idx_review_jobs_analytics"
	}
	// Stored verdicts avoid loading a result body in queue listings. Review
	// verdicts come from JSON at write time; only free-form job types may
	// still need their output here. Keep the large text expressions lazy.
	query := `
		SELECT ` + storage.JobWithReviewSelectColumns(
		storage.ResultJobSelectColumns(storage.JobTextColumns{Prompt: promptExpr, Diff: diffContentExpr, Patch: "NULL"}), structuredOutputExpr,
	) + sortKeyColumns.String() + `
		FROM ` + jobsTable + `
		JOIN repos r ON r.id = j.repo_id
		LEFT JOIN commits c ON c.id = j.commit_id
		LEFT JOIN job_content jc ON jc.job_id = j.id
		LEFT JOIN reviews rv ON rv.job_id = j.id
	`
	args := append(slices.Clone(sortKeyArgs), filterArgs...)
	query += queryFilters

	direction, after := " DESC", "<"
	if options.Sort.Ascending {
		direction, after = " ASC", ">"
	}
	if position := options.SortAfter; position != nil {
		if queryFilters == "" {
			query += " WHERE "
		} else {
			query += " AND "
		}
		query += "(" + strings.Join(append(slices.Clone(sortKeys), "j.id"), ", ") + ") " + after +
			" (" + strings.Repeat("?, ", len(sortKeys)) + "?)"
		args = append(args, sortKeyArgs...)
		args = append(args, position.Keys...)
		args = append(args, position.JobID)
	}

	orderBy := make([]string, 0, len(sortKeys)+1)
	for i := range sortKeys {
		orderBy = append(orderBy, fmt.Sprintf("sort_key_%d%s", i, direction))
	}
	query += " ORDER BY " + strings.Join(append(orderBy, "j.id"+direction), ", ")

	if limit > 0 {
		query += " LIMIT ?"
		args = append(args, limit)
		// OFFSET requires LIMIT in SQLite
		if offset > 0 {
			query += " OFFSET ?"
			args = append(args, offset)
		}
	}

	return query, args, len(sortKeys), nil
}

// ListJobs returns jobs with optional status, repo, branch, and closed filters.
func ListJobs(db *storage.DB, statusFilter string, repoFilter string, limit, offset int, opts ...storage.ListJobsOption) ([]storage.ReviewJob, error) {
	options := storage.CollectListJobsOptions(opts...)
	query, args, sortKeyCount, err := listJobsQuery(statusFilter, repoFilter, limit, offset, options)
	if err != nil {
		return nil, err
	}
	// ListJobs has no context parameter; use a background context at this boundary.
	ctx := context.Background()
	var q storage.Querier = db.DB
	var tx *sql.Tx
	cached := options.Sort.Column == storage.JobSortClosed || options.Sort.Column == storage.JobSortCost ||
		options.Sort.Column == storage.JobSortFindings || (options.Sort.Column == storage.JobSortVerdict && options.IncludeFindings) ||
		(options.Sort.Column == storage.JobSortElapsed && limit > 0)
	if cached {
		tx, err = db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			return nil, err
		}
		defer func() {
			if tx != nil {
				_ = tx.Rollback()
			}
		}()
		// Refresh all rows eligible for the listing before applying its cursor.
		filterOptions := options
		filterOptions.BeforeCursor = nil
		filters, filterArgs := buildJobFilterClause(statusFilter, repoFilter, filterOptions, false)
		if filters == "" {
			filters = " WHERE j.sort_stale = 1"
		} else {
			filters += " AND j.sort_stale = 1"
		}
		staleJobs := `SELECT j.id FROM review_jobs j
			JOIN repos r ON r.id = j.repo_id
			LEFT JOIN reviews rv ON rv.job_id = j.id` + filters
		var stale bool
		if err = tx.QueryRowContext(ctx, `SELECT EXISTS(`+staleJobs+`)`, filterArgs...).Scan(&stale); err != nil {
			return nil, err
		}
		if stale {
			if err = tx.Rollback(); err != nil {
				return nil, err
			}
			tx, err = db.BeginTx(ctx, nil)
			if err != nil {
				return nil, err
			}
			if _, err = tx.ExecContext(ctx, liveSortRefreshSQL("id IN ("+staleJobs+")"), filterArgs...); err != nil {
				return nil, err
			}
		}
		q = tx
	}
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var jobs []storage.ReviewJob
	for rows.Next() {
		var j storage.ReviewJob
		var fields storage.ReviewJobScanFields
		var review storage.JobReviewScanFields
		j.SortKey = make([]any, sortKeyCount)
		destinations := storage.JobWithReviewScanDestinations(&j, &fields, &review)
		for i := range j.SortKey {
			destinations = append(destinations, &j.SortKey[i])
		}
		if err := rows.Scan(destinations...); err != nil {
			return nil, err
		}
		storage.ApplyJobWithReviewScan(&j, fields, review, options.IncludeFindings)
		jobs = append(jobs, j)
	}

	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if tx != nil {
		if err := tx.Commit(); err != nil {
			return nil, err
		}
	}
	if err := db.AttachExperimentAssignmentsToJobs(jobs); err != nil {
		return nil, err
	}
	return jobs, nil
}

// GetJobByID returns a job by ID with joined fields
// JobStats holds aggregate counts for the queue status line.
type JobStats struct {
	Total     *int `json:"total,omitempty"`
	RepoCount *int `json:"repo_count,omitempty"`

	Queued   int `json:"queued"`
	Running  int `json:"running"`
	Done     int `json:"done"`
	Failed   int `json:"failed"`
	Canceled int `json:"canceled"`
	Skipped  int `json:"skipped"`
	Closed   int `json:"closed"`
	Open     int `json:"open"`
}

// CountJobStats returns aggregate status and resolution counts using the same
// filter logic as ListJobs.
func CountJobStats(db *storage.DB, statusFilter, repoFilter string, opts ...storage.ListJobsOption) (JobStats, error) {
	query, args := jobStatsQuery(statusFilter, repoFilter, opts...)
	var stats JobStats
	err := db.QueryRow(query, args...).Scan(
		&stats.Total,
		&stats.RepoCount,
		&stats.Queued,
		&stats.Running,
		&stats.Done,
		&stats.Failed,
		&stats.Canceled,
		&stats.Skipped,
		&stats.Closed,
		&stats.Open,
	)
	return stats, err
}

func jobStatsQuery(statusFilter, repoFilter string, opts ...storage.ListJobsOption) (string, []any) {
	o := storage.CollectListJobsOptions(opts...)
	o.ClosedJobColumn = true
	totals := "NULL, NULL,"
	if o.IncludeTotals {
		totals = "COUNT(*), COUNT(DISTINCT j.repo_id),"
	}
	query := `
		SELECT ` + totals + `
			COALESCE(SUM(CASE WHEN j.status = 'queued' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN j.status = 'running' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN j.status = 'done' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN j.status = 'failed' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN j.status = 'canceled' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN j.status = 'skipped' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN j.status = 'done' AND j.review_closed = 1 THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN j.status = 'done' AND j.review_closed = 0 THEN 1 ELSE 0 END), 0)
		FROM review_jobs j
	`
	if repoFilter != "" || len(o.RepoPaths) > 0 || o.RepoPrefix != "" {
		query += " JOIN repos r ON r.id = j.repo_id"
	}
	queryFilters, args := buildJobFilterClause(statusFilter, repoFilter, o, false)
	return query + queryFilters, args
}
