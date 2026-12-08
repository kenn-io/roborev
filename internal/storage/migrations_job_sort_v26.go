package storage

import (
	"fmt"
	"strings"
)

// Migration 26 uses a frozen snapshot of the sort expressions. Change the
// live expressions with a new migration rather than changing this snapshot.

const v26PanelParentCond = "j.panel_role = 'synthesis' AND NULLIF(j.panel_run_uuid, '') IS NOT NULL"

const v26PanelMembersFrom = "FROM review_jobs m WHERE m.panel_run_uuid = j.panel_run_uuid AND m.panel_role = 'member'"

func v26VerdictSortExpr() string {
	isTask := "CASE WHEN COALESCE(j.job_type, '') != '' THEN j.job_type IN ('task', 'insights')" +
		" ELSE j.commit_id IS NULL AND jc.diff_content IS NULL" +
		" AND COALESCE(j.git_ref, '') NOT IN ('', 'dirty') AND instr(j.git_ref, '..') = 0 END"
	return "CASE" +
		" WHEN rv.verdict_bool IS NULL AND COALESCE(rv.output, '') = '' THEN ''" +
		" WHEN COALESCE(j.error, '') != '' THEN ''" +
		" WHEN " + isTask + " THEN ''" +
		" WHEN rv.verdict_bool = 1 THEN 'P'" +
		" WHEN rv.verdict_bool IS NOT NULL THEN 'F'" +
		" WHEN COALESCE(j.job_type, '') IN ('', 'review', 'range', 'dirty', 'synthesis', 'compact', 'goal_review') THEN ''" +
		" ELSE roborev_parse_verdict(rv.output) END"
}

func v26ElapsedStartExpr(asOf string) string {
	startOf := func(column string) string {
		started := v26PreciseJulianExpr(column)
		return "CASE WHEN " + started + " <= julianday(" + asOf + ") THEN " + started + " END"
	}
	ownStart := startOf("j.started_at")
	memberStart := "(SELECT MIN(" + startOf("m.started_at") + ") " + v26PanelMembersFrom + ")"
	return "CASE WHEN " + v26PanelParentCond +
		" THEN COALESCE(MIN(" + ownStart + ", " + memberStart + "), " + ownStart + ", " + memberStart + ")" +
		" ELSE " + ownStart + " END"
}

var v26ElapsedSortExpr = func() string {
	start := v26ElapsedStartExpr("?")
	end := "MIN(COALESCE(" + v26PreciseJulianExpr("j.finished_at") + ", julianday(?)), julianday(?))"
	// Julian days are floating point, so round to the millisecond before
	// dropping the fraction; 100 seconds can otherwise come out as 99.
	return "COALESCE(MAX(0, CAST(ROUND((" + end + " - (" + start + ")) * 86400, 3) AS INTEGER)), -1)"
}()

var v26CostSortExpr = func() string {
	cost := func(alias string) string {
		usage := alias + ".token_usage"
		return "CASE WHEN json_valid(" + usage + ") THEN CASE WHEN json_type(" + usage + ", '$.has_cost') = 'true'" +
			" AND json_type(" + usage + ", '$.cost_usd') IN ('integer', 'real')" +
			" THEN json_extract(" + usage + ", '$.cost_usd') END END"
	}
	own := cost("j")
	members := "(SELECT SUM(" + cost("m") + ") " + v26PanelMembersFrom + ")"
	return "CASE WHEN " + v26PanelParentCond +
		" THEN COALESCE((" + own + ") + " + members + ", " + own + ", " + members + ", -1)" +
		" ELSE COALESCE(" + own + ", -1) END"
}()

const (
	v26FindingsSortWeightHigh   = 100_000_000
	v26FindingsSortWeightMedium = 10_000
)

// v26FindingsSortExpr ranks a job by the finding counts ListJobs reports with
// WithFindingCounts: critical and high findings first, then medium, then low,
// grouped as the TUI and web tables show them. A job without counts sorts as
// -1, below a review with no findings. The conditions follow
// HasFindingCountsOutput and ReviewFindingCounts.
var v26FindingsSortExpr = func() string {
	doc := "rv.structured_output"
	readable := "CASE WHEN COALESCE(j.job_type, '') != '' THEN j.job_type IN ('" + strings.Join([]string{
		"review", "range", "dirty", "goal_review", "synthesis", "compact",
	}, "', '") + "')" +
		" ELSE j.commit_id IS NOT NULL OR j.git_ref = 'dirty' OR jc.diff_content IS NOT NULL OR instr(j.git_ref, '..') > 0 END"
	hasCounts := "j.status IN ('" + strings.Join([]string{
		"done", "applied", "rebased",
	}, "', '") + "')" +
		" AND COALESCE(j.error, '') = '' AND (" + readable + ")" +
		" AND json_valid(" + doc + ") AND json_type(" + doc + ", '$.legacy') IS NULL" +
		" AND COALESCE(json_extract(" + doc + ", '$.verdict'), '') != 'unable_to_review'"
	// Decoding trims and lowercases a severity and rejects a finding without a
	// known severity, a problem, or a fix, which leaves the review without
	// counts.
	trimmed := func(field string) string {
		return "CASE WHEN f.type = 'object' THEN roborev_v26_normalize_finding(CAST(f.value ->> '" + field + "' AS TEXT)) END"
	}
	weight := fmt.Sprintf("CASE %[3]s WHEN 'critical' THEN %[1]d WHEN 'high' THEN %[1]d"+
		" WHEN 'medium' THEN %[2]d WHEN 'low' THEN 1 END",
		v26FindingsSortWeightHigh, v26FindingsSortWeightMedium, trimmed("severity"))
	invalid := "(" + weight + ") IS NULL OR COALESCE(" + trimmed("problem") + ", '') = '' OR COALESCE(" + trimmed("fix") + ", '') = ''"
	total := "(SELECT CASE WHEN MAX(" + invalid + ") THEN -1 ELSE COALESCE(SUM(" + weight + "), 0) END" +
		" FROM json_each(" + doc + ", '$.findings') f)"
	return "CASE WHEN " + hasCounts + " THEN " + total + " ELSE -1 END"
}()

func v26SortRefreshSQL(where string) string {
	return v26SortRefreshColumnsSQL(where, false)
}

// v26InsertSortExprs reads a candidate job as j, including existing panel members.
func v26InsertSortExprs() string {
	const asOf = "'9999-12-31'"
	start := v26ElapsedStartExpr(asOf)
	finish := v26PreciseJulianExpr("j.finished_at")
	return v26CostSortExpr + ", " + strings.ReplaceAll(v26ElapsedSortExpr, "?", asOf) +
		", CASE WHEN " + finish + " IS NOT NULL THEN COALESCE(MAX(" + finish + ", " + start + "), " + finish + ") END"
}

func v26SortRefreshColumnsSQL(where string, reviewInsert bool) string {
	asOf := "'9999-12-31'"
	elapsed := strings.ReplaceAll(v26ElapsedSortExpr, "?", asOf)
	start := v26ElapsedStartExpr(asOf)
	finish := v26PreciseJulianExpr("j.finished_at")
	from := "CASE WHEN " + finish + " IS NOT NULL THEN COALESCE(MAX(" + finish + ", " + start + "), " + finish + ") END"
	columns := "sort_verdict, sort_closed, sort_cost, sort_findings, sort_elapsed, sort_elapsed_from"
	expressions := v26VerdictSortExpr() + `, COALESCE(rv.closed, -1), ` + v26CostSortExpr + `, ` + v26FindingsSortExpr + `, ` + elapsed + `, ` + from
	if reviewInsert {
		columns = "sort_verdict, sort_closed, sort_findings"
		expressions = v26VerdictSortExpr() + `, COALESCE(rv.closed, -1), ` + v26FindingsSortExpr
	}
	return `UPDATE review_jobs SET (` + columns + `) =
  (SELECT ` + expressions + `
   FROM review_jobs j LEFT JOIN reviews rv ON rv.job_id = j.id LEFT JOIN job_content jc ON jc.job_id = j.id WHERE j.id = review_jobs.id)
  WHERE ` + where + `;`
}

func v26PreciseJulianExpr(expr string) string {
	zoned := "CASE WHEN " + expr + " GLOB '*[+-][0-9][0-9]:[0-9][0-9]' OR " + expr + " LIKE '%Z' THEN " + expr + " ELSE " + expr + " || 'Z' END"
	return "julianday(" + zoned + ")"
}
