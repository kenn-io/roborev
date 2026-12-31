package listing

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"go.kenn.io/roborev/internal/storage"
)

// RepoWithCount represents a repo with its total job count
type RepoWithCount struct {
	Name        string `json:"name"`
	RootPath    string `json:"root_path"`
	Identity    string `json:"identity,omitempty"`
	Count       int    `json:"count"`
	ReviewCount *int   `json:"review_count,omitempty"`
}

// ListReposWithReviewCounts returns repos with their total job counts.
// Options can filter by path prefix, branch, or both.
func ListReposWithReviewCounts(db *storage.DB, opts ...storage.ListReposOption) ([]RepoWithCount, int, error) {
	var o storage.ListReposOptions
	for _, opt := range opts {
		opt(&o)
	}

	// Branch filtering requires INNER JOIN + HAVING to exclude repos
	// with no matching jobs. Without branch filter, LEFT JOIN shows all repos.
	joinType := "LEFT"
	if o.Branch != "" {
		joinType = "INNER"
	}

	reviewCount := "0"
	reviewJoin := ""
	if o.ReviewCounts {
		reviewCount = "SUM(CASE WHEN " + storage.ExportableReviewExpr + " THEN 1 ELSE 0 END)"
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

	if o.Prefix != "" {
		conditions = append(
			conditions,
			"r.root_path LIKE ? || '/%' ESCAPE '!'",
		)
		args = append(args, storage.EscapeLike(o.Prefix))
	}

	if o.Branch != "" {
		branchFilter := o.Branch
		if o.Branch == "(none)" {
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
	if o.Branch != "" {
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
		if o.ReviewCounts {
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
// If RepoPaths is non-empty, filters to jobs in those repos only
func ListBranchesWithCounts(ctx context.Context, db *storage.DB, repoPaths []string, history *storage.CheckoutHistory) (*BranchListResult, error) {
	scope := ""
	var args []any
	if history != nil {
		clause, values := history.Filter()
		scope, args = " WHERE "+clause, values
	} else if len(repoPaths) > 0 {
		placeholders := make([]string, len(repoPaths))
		for i, path := range repoPaths {
			placeholders[i] = "?"
			args = append(args, path)
		}
		scope = " JOIN repos r ON j.repo_id = r.id WHERE r.root_path IN (" + strings.Join(placeholders, ",") + ")"
	}
	rows, err := db.QueryContext(ctx, `
		SELECT COALESCE(NULLIF(j.branch, ''), '(none)') as branch_name, COUNT(*) as job_count
		FROM review_jobs j`+scope+`
		GROUP BY branch_name
		ORDER BY job_count DESC, branch_name`, args...)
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
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM review_jobs WHERE branch IS NULL").Scan(&result.NullsRemaining); err != nil {
		return nil, err
	}

	return result, nil
}

// RepoStats contains statistics for a single repo
type RepoStats struct {
	ReviewCounts  *bool         `json:"review_counts,omitempty"`
	Repo          *storage.Repo `json:"repo"`
	TotalJobs     int           `json:"total_jobs"`
	QueuedJobs    int           `json:"queued_jobs"`
	RunningJobs   int           `json:"running_jobs"`
	CompletedJobs int           `json:"completed_jobs"`
	FailedJobs    int           `json:"failed_jobs"`
	PassedReviews int           `json:"passed_reviews"`
	FailedReviews int           `json:"failed_reviews"`
	ClosedReviews int           `json:"closed_reviews"`
	OpenReviews   int           `json:"open_reviews"`
}

// GetRepoStats returns detailed statistics for a repo
func GetRepoStats(db *storage.DB, repoID int64) (*RepoStats, error) {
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
		switch storage.JobStatus(status) {
		case storage.JobStatusQueued:
			stats.QueuedJobs = count
		case storage.JobStatusRunning:
			stats.RunningJobs = count
		case storage.JobStatusDone:
			stats.CompletedJobs = count
		case storage.JobStatusFailed:
			stats.FailedJobs = count
		}
	}

	// Get review verdict counts (P/F from output).
	reviewRows, err := db.Query(`
		SELECT rv.output, rv.closed, rv.verdict_bool, j.commit_id, j.git_ref, j.job_type
		FROM reviews rv
		JOIN review_jobs j ON rv.job_id = j.id
		WHERE j.repo_id = ? AND `+storage.ExportableReviewExpr+`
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
		var fields storage.ReviewJobScanFields

		if err := reviewRows.Scan(&output, &closed, &verdictBool, &fields.CommitID, &gitRef, &fields.JobType); err != nil {
			return nil, err
		}

		job := storage.ReviewJob{GitRef: gitRef}
		storage.ApplyReviewJobScan(&job, fields)

		storage.ApplyJobVerdict(&job, verdictBool, output, output != "" || verdictBool.Valid)
		if job.Verdict != nil {
			if *job.Verdict == string(storage.VerdictPass) {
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
