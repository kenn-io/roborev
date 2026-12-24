package storage

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"sort"
	"strings"
	"time"

	"go.kenn.io/roborev/pkg/structuredreview"
)

// querier abstracts *sql.DB and *sql.Tx for summary queries.
type querier interface {
	Query(query string, args ...any) (*sql.Rows, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRow(query string, args ...any) *sql.Row
}

// Summary holds aggregate review statistics for a time window.
type Summary struct {
	Findings *FindingStats  `json:"findings,omitempty"`
	Since    time.Time      `json:"since"`
	RepoPath string         `json:"repo_path,omitempty"`
	Branch   string         `json:"branch,omitempty"`
	Overview OverviewStats  `json:"overview"`
	Verdicts VerdictStats   `json:"verdicts"`
	Agents   []AgentStats   `json:"agents"`
	Duration DurationStats  `json:"duration"`
	JobTypes []JobTypeStats `json:"job_types"`
	Failures FailureStats   `json:"failures"`
	Repos    []RepoSummary  `json:"repos,omitempty"`
	Cost     CostAggregate  `json:"cost"`
	CI       *CISummary     `json:"ci,omitempty"`
}

// OverviewStats contains job counts by status.
type OverviewStats struct {
	Total    int `json:"total"`
	Queued   int `json:"queued"`
	Running  int `json:"running"`
	Done     int `json:"done"`
	Failed   int `json:"failed"`
	Canceled int `json:"canceled"`
	Skipped  int `json:"skipped"`
	Applied  int `json:"applied"`
	Rebased  int `json:"rebased"`
}

// VerdictStats contains pass/fail/addressed counts for completed reviews.
type VerdictStats struct {
	Total          int     `json:"total"`
	Passed         int     `json:"passed"`
	Failed         int     `json:"failed"`
	Addressed      int     `json:"addressed"`
	PassRate       float64 `json:"pass_rate"`
	ResolutionRate float64 `json:"resolution_rate"`
}

// AgentStats contains per-agent performance metrics.
// Total counts all jobs by this agent (including task and fix jobs).
// Passed and Failed count only verdict-bearing review jobs, so
// Passed + Failed may be less than Total. PassRate is Passed/(Passed+Failed).
type AgentStats struct {
	Agent      string  `json:"agent"`
	Total      int     `json:"total"`
	Passed     int     `json:"passed"`
	Failed     int     `json:"failed"`
	Errors     int     `json:"errors"`
	PassRate   float64 `json:"pass_rate"`
	MedianSecs float64 `json:"median_duration_secs"`
}

// DurationStats contains duration percentiles in seconds.
type DurationStats struct {
	ReviewP50 float64 `json:"review_p50_secs"`
	ReviewP90 float64 `json:"review_p90_secs"`
	ReviewP99 float64 `json:"review_p99_secs"`
	QueueP50  float64 `json:"queue_p50_secs"`
	QueueP90  float64 `json:"queue_p90_secs"`
	QueueP99  float64 `json:"queue_p99_secs"`
}

// JobTypeStats contains job counts by type with fix terminal status breakdown.
type JobTypeStats struct {
	Type    string `json:"type"`
	Count   int    `json:"count"`
	Applied int    `json:"applied,omitempty"`
	Rebased int    `json:"rebased,omitempty"`
}

// RepoSummary contains per-repo summary when querying across all repos.
type RepoSummary struct {
	Name      string `json:"name"`
	Path      string `json:"path"`
	Total     int    `json:"total"`
	Passed    int    `json:"passed"`
	Failed    int    `json:"failed"`
	Addressed int    `json:"addressed"`
}

// FailureStats contains failure categorization.
type FailureStats struct {
	Total   int            `json:"total"`
	Retries int            `json:"retries"`
	Errors  map[string]int `json:"errors"`
}

// verdictJobFilter excludes job types whose verdict_bool values are meaningless.
// Task jobs produce freeform analysis and fix jobs produce code edits — neither
// returns PASS/FAIL output, so ParseVerdict results are not meaningful.
// NOTE: assumes review_jobs is aliased as "j" in the enclosing query.
const (
	verdictJobFilter     = "COALESCE(j.job_type, 'review') NOT IN ('task', 'fix')"
	logicalVerdictFilter = verdictJobFilter + " AND COALESCE(j.panel_role, '') != 'member'"
)

// SummaryOptions configures the summary query.
type SummaryOptions struct {
	History    *CheckoutHistory
	Findings   bool      // Include the additive completion-window finding snapshot.
	GroupBy    string    // Empty means severity.
	MinSamples int       // Zero uses DefaultFindingMinSamples; a display threshold only.
	AsOf       time.Time // Zero captures now once for the finding snapshot.
	RepoPath   string
	Branch     string
	Since      time.Time
	AllRepos   bool
}

// GetSummary computes aggregate review statistics.
// All sub-queries run inside a single read transaction for snapshot consistency.
func (db *DB) GetSummary(opts SummaryOptions) (*Summary, error) {
	if opts.AsOf.IsZero() {
		opts.AsOf = time.Now()
	}
	if opts.RepoPath != "" {
		opts.RepoPath = normalizeRepoPathBestEffort(opts.RepoPath)
	}

	// This storage API has no caller context yet.
	tx, err := db.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	s := &Summary{
		Since:    opts.Since,
		RepoPath: opts.RepoPath,
		Branch:   opts.Branch,
	}

	from, where, args := summaryWhere(opts)

	s.Overview, err = summaryOverview(tx, from, where, args)
	if err != nil {
		return nil, err
	}

	s.Verdicts, err = summaryVerdicts(tx, from, where, args)
	if err != nil {
		return nil, err
	}

	s.Agents, err = summaryAgents(tx, from, where, args)
	if err != nil {
		return nil, err
	}

	s.Duration, err = summaryDurations(tx, from, where, args)
	if err != nil {
		return nil, err
	}

	s.JobTypes, err = summaryJobTypes(tx, from, where, args)
	if err != nil {
		return nil, err
	}

	s.Failures, err = summaryFailures(tx, from, where, args)
	if err != nil {
		return nil, err
	}

	var costRepos []string
	if opts.RepoPath != "" {
		costRepos = []string{opts.RepoPath}
	}
	s.Cost, err = costAggregate(tx, CostOptions{
		RepoPaths: costRepos,
		History:   opts.History,
		Branch:    opts.Branch,
		Since:     opts.Since,
	})
	if err != nil {
		return nil, err
	}

	s.CI, err = summaryCI(tx, opts)
	if err != nil {
		return nil, err
	}

	if opts.AllRepos || opts.RepoPath == "" {
		s.Repos, err = summaryRepos(tx, from, where, args)
		if err != nil {
			return nil, err
		}
	}

	if opts.Findings {
		s.Findings, err = findingStats(context.Background(), tx, opts, opts.GroupBy)
		if err != nil {
			return nil, err
		}
	}
	return s, nil
}

// aggregateJobScope shares the summary and cost index policy. Branch-only
// queries retain the plain timestamp predicate to keep historical scans cheap.
func aggregateJobScope(hasSince, hasRepo, hasBranch bool) (from, sincePredicate string) {
	from = "FROM review_jobs j"
	// Unscoped windows must seek by time even with competing status indexes.
	if hasSince && !hasRepo && !hasBranch {
		from += " INDEXED BY idx_review_jobs_enqueued_position"
	}
	from += "\n\t\tJOIN repos r ON r.id = j.repo_id"
	sincePredicate = "datetime(j.enqueued_at) >= datetime(?)"
	if hasRepo || !hasBranch {
		sincePredicate = sqliteNormalizedTimestampExpr("j.enqueued_at") + " >= datetime(?)"
	}
	return from, sincePredicate
}

func (opts SummaryOptions) repoFilter() (string, []any) {
	if opts.History != nil {
		return opts.History.filter()
	}
	return "r.root_path = ?", []any{opts.RepoPath}
}

func summaryWhere(opts SummaryOptions) (string, string, []any) {
	from, sincePredicate := aggregateJobScope(true, opts.RepoPath != "", opts.Branch != "")

	sinceStr := opts.Since.UTC().Format("2006-01-02 15:04:05")

	var conditions []string
	var args []any
	conditions = append(conditions, sincePredicate)
	args = append(args, sinceStr)
	if opts.RepoPath != "" {
		clause, values := opts.repoFilter()
		conditions = append(conditions, clause)
		args = append(args, values...)
	}
	if opts.Branch != "" {
		conditions = append(conditions, "j.branch = ?")
		args = append(args, opts.Branch)
	}
	return from, "WHERE " + strings.Join(conditions, " AND "), args
}

func summaryOverview(q querier, from, where string, args []any) (OverviewStats, error) {
	query := `
		SELECT
			COALESCE(SUM(CASE WHEN j.status = 'queued' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN j.status = 'running' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN j.status = 'done' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN j.status = 'failed' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN j.status = 'canceled' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN j.status = 'skipped' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN j.status = 'applied' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN j.status = 'rebased' THEN 1 ELSE 0 END), 0),
			COUNT(*)
		` + from + `
		` + where

	var o OverviewStats
	err := q.QueryRow(query, args...).Scan(
		&o.Queued, &o.Running, &o.Done, &o.Failed,
		&o.Canceled, &o.Skipped, &o.Applied, &o.Rebased, &o.Total,
	)
	return o, err
}

func summaryVerdicts(q querier, from, where string, args []any) (VerdictStats, error) {
	query := `
		SELECT
			COUNT(*),
			COALESCE(SUM(CASE WHEN rv.verdict_bool = 1 THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN rv.verdict_bool = 0 THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN rv.closed = 1 AND rv.verdict_bool = 0 THEN 1 ELSE 0 END), 0)
		` + from + `
		JOIN reviews rv ON rv.job_id = j.id
		` + where + ` AND j.status IN ('done', 'applied', 'rebased')
			AND rv.verdict_bool IS NOT NULL
			AND ` + logicalVerdictFilter

	var v VerdictStats
	err := q.QueryRow(query, args...).Scan(&v.Total, &v.Passed, &v.Failed, &v.Addressed)
	if err != nil {
		return v, err
	}
	if v.Total > 0 {
		v.PassRate = float64(v.Passed) / float64(v.Total)
	}
	if v.Failed > 0 {
		v.ResolutionRate = float64(v.Addressed) / float64(v.Failed)
	}
	return v, nil
}

func summaryAgents(q querier, from, where string, args []any) ([]AgentStats, error) {
	query := `
		SELECT
			j.agent,
			COUNT(*) as total,
			COALESCE(SUM(CASE WHEN rv.verdict_bool = 1
				AND ` + verdictJobFilter + ` THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN rv.verdict_bool = 0
				AND ` + verdictJobFilter + ` THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN j.status = 'failed' THEN 1 ELSE 0 END), 0)
		` + from + `
		LEFT JOIN reviews rv ON rv.job_id = j.id
		` + where + ` AND NOT (` + panelPassthroughExpr + `)
		GROUP BY j.agent
		ORDER BY total DESC`

	rows, err := q.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var agents []AgentStats
	for rows.Next() {
		var a AgentStats
		if err := rows.Scan(&a.Agent, &a.Total, &a.Passed, &a.Failed, &a.Errors); err != nil {
			return nil, err
		}
		reviewed := a.Passed + a.Failed
		if reviewed > 0 {
			a.PassRate = float64(a.Passed) / float64(reviewed)
		}
		agents = append(agents, a)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	for i := range agents {
		median, err := agentMedianDuration(q, from, where, args, agents[i].Agent)
		if err != nil {
			return nil, err
		}
		agents[i].MedianSecs = median
	}

	return agents, nil
}

func agentMedianDuration(q querier, from, where string, args []any, agent string) (float64, error) {
	query := `
		SELECT CAST((julianday(j.finished_at) - julianday(j.started_at)) * 86400 AS REAL)
		` + from + `
		LEFT JOIN reviews rv ON rv.job_id = j.id
		` + where + ` AND NOT (` + panelPassthroughExpr + `)
		AND j.agent = ? AND j.started_at IS NOT NULL AND j.finished_at IS NOT NULL
		ORDER BY 1`

	allArgs := append(append([]any{}, args...), agent)
	rows, err := q.Query(query, allArgs...)
	if err != nil {
		return 0, err
	}
	defer rows.Close()

	var durations []float64
	for rows.Next() {
		var d float64
		if err := rows.Scan(&d); err != nil {
			return 0, err
		}
		durations = append(durations, d)
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}

	return percentile(durations, 0.5), nil
}

func summaryDurations(q querier, from, where string, args []any) (DurationStats, error) {
	reviewQuery := `
		SELECT CAST((julianday(j.finished_at) - julianday(j.started_at)) * 86400 AS REAL)
		` + from + `
		` + where + ` AND j.started_at IS NOT NULL AND j.finished_at IS NOT NULL
		ORDER BY 1`

	reviewDurations, err := collectDurations(q, reviewQuery, args)
	if err != nil {
		return DurationStats{}, err
	}

	queueQuery := `
		SELECT CAST((julianday(j.started_at) - julianday(j.enqueued_at)) * 86400 AS REAL)
		` + from + `
		` + where + ` AND j.started_at IS NOT NULL
		ORDER BY 1`

	queueDurations, err := collectDurations(q, queueQuery, args)
	if err != nil {
		return DurationStats{}, err
	}

	return DurationStats{
		ReviewP50: percentile(reviewDurations, 0.50),
		ReviewP90: percentile(reviewDurations, 0.90),
		ReviewP99: percentile(reviewDurations, 0.99),
		QueueP50:  percentile(queueDurations, 0.50),
		QueueP90:  percentile(queueDurations, 0.90),
		QueueP99:  percentile(queueDurations, 0.99),
	}, nil
}

func collectDurations(q querier, query string, args []any) ([]float64, error) {
	rows, err := q.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var durations []float64
	for rows.Next() {
		var d float64
		if err := rows.Scan(&d); err != nil {
			return nil, err
		}
		if d >= 0 {
			durations = append(durations, d)
		}
	}
	return durations, rows.Err()
}

func summaryJobTypes(q querier, from, where string, args []any) ([]JobTypeStats, error) {
	query := `
		SELECT
			COALESCE(NULLIF(j.job_type, ''), 'review') as jt,
			COUNT(*),
			COALESCE(SUM(CASE WHEN j.status = 'applied' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN j.status = 'rebased' THEN 1 ELSE 0 END), 0)
		` + from + `
		` + where + `
		GROUP BY jt
		ORDER BY COUNT(*) DESC`

	rows, err := q.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var types []JobTypeStats
	for rows.Next() {
		var t JobTypeStats
		if err := rows.Scan(&t.Type, &t.Count, &t.Applied, &t.Rebased); err != nil {
			return nil, err
		}
		types = append(types, t)
	}
	return types, rows.Err()
}

func summaryRepos(q querier, from, where string, args []any) ([]RepoSummary, error) {
	query := `
		SELECT
			r.name,
			r.root_path,
			COUNT(*) as total,
			COALESCE(SUM(CASE WHEN rv.verdict_bool = 1
				AND ` + logicalVerdictFilter + ` THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN rv.verdict_bool = 0
				AND ` + logicalVerdictFilter + ` THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN rv.closed = 1 AND rv.verdict_bool = 0
				AND ` + logicalVerdictFilter + ` THEN 1 ELSE 0 END), 0)
		` + from + `
		LEFT JOIN reviews rv ON rv.job_id = j.id
		` + where + `
		GROUP BY r.id
		ORDER BY total DESC`

	rows, err := q.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var repos []RepoSummary
	for rows.Next() {
		var rs RepoSummary
		if err := rows.Scan(&rs.Name, &rs.Path, &rs.Total, &rs.Passed, &rs.Failed, &rs.Addressed); err != nil {
			return nil, err
		}
		repos = append(repos, rs)
	}
	return repos, rows.Err()
}

func summaryFailures(q querier, from, where string, args []any) (FailureStats, error) {
	countQuery := `
		SELECT
			COALESCE(SUM(CASE WHEN j.status = 'failed' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN j.status = 'failed' THEN j.retry_count ELSE 0 END), 0)
		` + from + `
		` + where

	var f FailureStats
	if err := q.QueryRow(countQuery, args...).Scan(&f.Total, &f.Retries); err != nil {
		return f, err
	}

	errQuery := `
		SELECT j.error
		` + from + `
		` + where + ` AND j.status = 'failed' AND j.error != ''`

	rows, err := q.Query(errQuery, args...)
	if err != nil {
		return f, err
	}
	defer rows.Close()

	f.Errors = make(map[string]int)
	for rows.Next() {
		var errMsg string
		if err := rows.Scan(&errMsg); err != nil {
			return f, err
		}
		category := categorizeError(errMsg)
		f.Errors[category]++
	}
	return f, rows.Err()
}

// BackfillVerdictBool fills missing verdicts from JSON documents and clears
// obsolete verdicts on empty or free-form results. All-failed panel syntheses
// retain their explicit blocking outcome even though no review was produced.
// Returns the number of rows updated.
func (db *DB) BackfillVerdictBool() (int, error) {
	// Clear obsolete verdicts in the same bounded work units as the JSON
	// backfill. Each update commits before the next batch begins.
	clearedCount := int64(0)
	for _, query := range []string{
		`UPDATE reviews SET verdict_bool = NULL WHERE id IN (
 SELECT id FROM reviews WHERE verdict_bool IS NOT NULL AND output = '' AND structured_output IS NULL ORDER BY id LIMIT ?)`,
		`UPDATE reviews SET verdict_bool = NULL WHERE id IN (
 SELECT r.id FROM reviews r JOIN review_jobs j ON j.id = r.job_id
 WHERE r.verdict_bool IS NOT NULL AND j.job_type IN ('task', 'insights') ORDER BY r.id LIMIT ?)`,
	} {
		for {
			result, err := db.Exec(query, legacyReviewBatchSize)
			if err != nil {
				return int(clearedCount), err
			}
			count, err := result.RowsAffected()
			if err != nil {
				return int(clearedCount), err
			}
			clearedCount += count
			if count == 0 {
				break
			}
		}
	}

	var after int64
	total := int(clearedCount)
	for {
		next, scanned, updated, err := db.backfillVerdictBatch(after)
		if err != nil {
			return total, err
		}
		total += updated
		if scanned == 0 {
			return total, nil
		}
		after = next
	}
}

func (db *DB) backfillVerdictBatch(after int64) (int64, int, int, error) {
	scanned := 0
	rows, err := db.Query(`
		SELECT rv.id, rv.structured_output, COALESCE(j.min_severity, '')
		FROM reviews rv
		JOIN review_jobs j ON j.id = rv.job_id
		WHERE rv.structured_output IS NOT NULL AND ((rv.verdict_bool IS NULL AND json_extract(rv.structured_output, '$.verdict') IS NOT 'unable_to_review') OR (rv.verdict_bool IS NOT NULL AND j.job_type != 'synthesis' AND json_extract(rv.structured_output, '$.verdict') = 'unable_to_review'))
		  AND j.job_type NOT IN (?, ?)
 AND rv.id > ? ORDER BY rv.id LIMIT ?
	`, JobTypeTask, JobTypeInsights, after, legacyReviewBatchSize)
	if err != nil {
		return after, scanned, 0, err
	}
	defer rows.Close()

	type pending struct {
		id      int64
		verdict any
	}
	var updates []pending
	for rows.Next() {
		var id int64
		var output, threshold string
		if err := rows.Scan(&id, &output, &threshold); err != nil {
			return after, scanned, 0, err
		}
		after = id
		scanned++
		doc, err := structuredreview.Decode(jsontext.Value(output))
		if err != nil {
			return after, scanned, 0, err
		}
		if doc.Legacy != nil {
			continue
		}
		if doc.UnableToReview() {
			updates = append(updates, pending{id: id})
			continue
		}
		verdict := VerdictFromPassed(doc.Passed(threshold))
		updates = append(updates, pending{
			id:      id,
			verdict: verdictToBool(verdict),
		})
	}
	if err := rows.Err(); err != nil {
		return after, scanned, 0, err
	}

	if err := rows.Close(); err != nil {
		return after, scanned, 0, err
	}
	if len(updates) == 0 {
		return after, scanned, 0, nil
	}

	tx, err := db.Begin()
	if err != nil {
		return after, scanned, 0, err
	}
	defer func() { _ = tx.Rollback() }()

	stmt, err := tx.Prepare(`UPDATE reviews SET verdict_bool = ? WHERE id = ?`)
	if err != nil {
		return after, scanned, 0, err
	}
	defer stmt.Close()

	for _, u := range updates {
		if _, err := stmt.Exec(u.verdict, u.id); err != nil {
			return after, scanned, 0, err
		}
	}

	if err := tx.Commit(); err != nil {
		return after, scanned, 0, err
	}
	return after, scanned, len(updates), nil
}

// categorizeError maps error messages to categories.
func categorizeError(errMsg string) string {
	lower := strings.ToLower(errMsg)
	switch {
	case strings.Contains(lower, "quota") || strings.Contains(lower, "rate limit") || strings.Contains(lower, "429"):
		return "quota"
	case strings.Contains(lower, "timeout") || strings.Contains(lower, "deadline exceeded"):
		return "timeout"
	case strings.Contains(lower, "not found") || strings.Contains(lower, "no such file"):
		return "not_found"
	case strings.Contains(lower, "signal") || strings.Contains(lower, "killed") || strings.Contains(lower, "exit status"):
		return "crash"
	default:
		return "other"
	}
}

// percentile computes the p-th percentile using linear interpolation.
// It sorts the input slice in place. Returns 0 if the slice is empty.
func percentile(values []float64, p float64) float64 {
	sort.Float64s(values)
	return percentileSorted(values, p)
}

// percentileSorted interpolates the p-th percentile of ascending values.
func percentileSorted(values []float64, p float64) float64 {
	n := len(values)
	if n == 0 {
		return 0
	}
	if n == 1 {
		return values[0]
	}
	rank := p * float64(n-1)
	lower := int(rank)
	upper := lower + 1
	if upper >= n {
		return values[n-1]
	}
	frac := rank - float64(lower)
	return values[lower] + frac*(values[upper]-values[lower])
}
