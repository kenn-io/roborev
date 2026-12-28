package listing

import (
	"errors"
	"slices"
	"strings"

	"go.kenn.io/roborev/internal/storage"
)

// ErrInvalidSortPosition reports a resume position whose key count does not
// match the listing's sort column.
var ErrInvalidSortPosition = errors.New("sort position does not match the sort column")

// jobSortKeys returns the SQL expressions a listing sorts by before the job
// ID, and the arguments those expressions bind, in order. Expressions are
// non-NULL so row-value comparisons against a resume position stay defined.
// NOT NULL columns appear bare, so a sort on an indexed column such as status
// can read the index in order. The enqueue time is the one nullable
// expression: it must match idx_review_jobs_enqueued_position,
// idx_review_jobs_branch_position, and idx_review_jobs_closed_position for
// the default listing to use those indexes. It is NULL only for timestamp
// text SQLite cannot parse.
// The expressions reproduce what the web table showed when it sorted rows
// itself, so the server order matches the displayed values.
func jobSortKeys(sort storage.JobSort, includeFindings bool) ([]string, []any) {
	switch sort.Column {
	case storage.JobSortID:
		return nil, nil
	case storage.JobSortRepo:
		return []string{"r.name", "COALESCE(j.branch, '')"}, nil
	case storage.JobSortAgent:
		return []string{storage.ResultAgentExpr}, nil
	case storage.JobSortReviewType:
		return []string{jobReviewTypeLabelExpr}, nil
	case storage.JobSortStatus:
		return []string{"j.status"}, nil
	case storage.JobSortVerdict:
		if includeFindings {
			return []string{"j.sort_verdict"}, nil
		}
		// Without finding counts, legacy jobs do not load their diff, which can change their verdict.
		return []string{jobVerdictSortExpr()}, nil
	case storage.JobSortClosed:
		return []string{"j.sort_closed"}, nil
	case storage.JobSortElapsed:
		asOf := storage.PreciseTimestampAt(sort.AsOf)
		return []string{jobElapsedSortExpr}, slices.Repeat([]any{asOf}, strings.Count(jobElapsedSortExpr, "?"))
	case storage.JobSortCost:
		return []string{"j.sort_cost"}, nil
	case storage.JobSortFindings:
		return []string{"j.sort_findings"}, nil
	default:
		return []string{storage.SqliteNormalizedTimestampExpr("j.enqueued_at")}, nil
	}
}

// jobReviewTypeLabelExpr is the text of the table's type column: the review
// type ("panel" for a synthesis row, "default" for a plain review), prefixed
// with the job type for jobs other than plain reviews and syntheses.
var jobReviewTypeLabelExpr = func() string {
	label := "CASE WHEN j.panel_role = 'synthesis' THEN 'panel'" +
		" WHEN COALESCE(j.review_type, '') IN ('', 'default', 'general', 'review') THEN 'default'" +
		" ELSE j.review_type END"
	return "CASE WHEN COALESCE(j.job_type, '') IN ('" + storage.JobTypeReview + "', '" + storage.JobTypeSynthesis + "') THEN " + label +
		" ELSE COALESCE(j.job_type, '') || ' ' || char(183) || ' ' || " + label + " END"
}()

// Live refreshes use today's verdict rules without changing migration 26.
func liveSortRefreshSQL(where string) string {
	return strings.Replace(storage.V26SortRefreshSQL(where), storage.V26VerdictSortExpr(), "CASE WHEN j.job_type = 'fix' THEN '' ELSE "+storage.V26VerdictSortExpr()+" END", 1)
}

// jobVerdictSortExpr is the verdict ListJobs reports ('P', 'F', or ” for
// none), following ApplyJobVerdict. Free-form job types have no stored
// verdict, so their review text is parsed as the listing does.
func jobVerdictSortExpr() string {
	// The listing loads a legacy row's diff only with finding counts, and
	// IsTaskJob treats a loaded diff as a review.
	isTask := "CASE WHEN COALESCE(j.job_type, '') != '' THEN j.job_type IN ('" + storage.JobTypeFix + "', '" + storage.JobTypeTask + "', '" + storage.JobTypeInsights + "')" +
		" ELSE j.commit_id IS NULL" +
		" AND COALESCE(j.git_ref, '') NOT IN ('', 'dirty') AND instr(j.git_ref, '..') = 0 END"
	reviewDocumentTypes := []string{"", storage.JobTypeReview, storage.JobTypeRange, storage.JobTypeDirty, storage.JobTypeSynthesis, storage.JobTypeCompact, storage.JobTypeGoalReview}
	return "CASE" +
		" WHEN rv.verdict_bool IS NULL AND COALESCE(rv.output, '') = '' THEN ''" +
		" WHEN COALESCE(j.error, '') != '' THEN ''" +
		" WHEN " + isTask + " THEN ''" +
		" WHEN rv.verdict_bool = 1 THEN 'P'" +
		" WHEN rv.verdict_bool IS NOT NULL THEN 'F'" +
		" WHEN COALESCE(j.job_type, '') IN ('" + strings.Join(reviewDocumentTypes, "', '") + "') THEN ''" +
		" ELSE roborev_parse_verdict(rv.output) END"
}

// jobElapsedSortExpr is a job's run time in whole seconds as of the bound
// AsOf time, or -1 for a job that had not started by then. Every "?" binds
// AsOf. Measuring at AsOf keeps a job in place when it starts or finishes
// between pages: its real finish time would otherwise move it past the cursor
// and out of every later page. Times keep their fractional seconds, so a job
// that starts later in the same second as AsOf still counts as not started.
// A panel synthesis row starts with its earliest member.
var jobElapsedSortExpr = func() string {
	// Use migration 26's frozen start expression to keep stored and live keys aligned.
	start := storage.V26ElapsedStartExpr("?")
	end := "MIN(COALESCE(" + sqlitePreciseJulianExpr("j.finished_at") + ", julianday(?)), julianday(?))"
	// Julian days are floating point, so round to the millisecond before
	// dropping the fraction; 100 seconds can otherwise come out as 99.
	return "COALESCE(MAX(0, CAST(ROUND((" + end + " - (" + start + ")) * 86400, 3) AS INTEGER)), -1)"
}()

// sqlitePreciseJulianExpr is SqliteNormalizedTimestampExpr as a Julian day
// number. It keeps the fractional seconds that datetime() drops, to the
// millisecond SQLite resolves.
func sqlitePreciseJulianExpr(expr string) string {
	return "julianday(" + storage.SqliteZonedTimestampExpr(expr) + ")"
}
