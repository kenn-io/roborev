package storage

import (
	"context"
	"database/sql"
	"strings"
)

// A panel with one source and no synthesis instructions copies the member's
// review. Its configured synthesis model never ran. Keep the stored settings
// for callers that rerun the job.
const (
	PanelPassthroughExpr = `CASE WHEN j.job_type = 'synthesis' THEN
		COALESCE(json_array_length(NULLIF(rv.structured_output, ''), '$.source_labels') = 1
			AND COALESCE(json_extract(NULLIF(j.panel_member_config_json, ''), '$.instructions'), '') = '', 0)
		ELSE 0 END`
	ResultAgentExpr = `CASE WHEN rv.agent IS NULL OR rv.agent IN ('', j.agent) THEN j.agent
		WHEN ` + PanelPassthroughExpr + ` THEN rv.agent ELSE j.agent END`
	ResultModelExpr = `CASE WHEN j.model IS NULL THEN NULL WHEN ` + PanelPassthroughExpr + ` THEN NULL ELSE j.model END`
)

// Job reads share one scan order. Use jobSelectColumns for configured settings,
// ResultJobSelectColumns for display, and JobWithReviewSelectColumns to append
// the review summary. Both job projections expect these table aliases:
//
//	FROM review_jobs j
//	JOIN repos r ON r.id = j.repo_id
//	LEFT JOIN commits c ON c.id = j.commit_id
//	LEFT JOIN job_content jc ON jc.job_id = j.id
//
// Result and summary columns also require:
//
//	LEFT JOIN reviews rv ON rv.job_id = j.id

// JobTextColumns names the SQL expressions used for the large TEXT payloads of
// a job row. Callers that do not need a payload select NULL so a listing never
// pulls prompts, diffs, or patches it will not show. The scan shape is the
// same whichever expressions are used.
type JobTextColumns struct {
	Prompt string
	Diff   string
	Patch  string
}

const (
	JobPromptExpr = "zstd_decompress(jc.prompt)"
	jobDiffExpr   = "zstd_decompress(jc.diff_content)"
)

var (
	// jobTextAll loads every payload: the worker and single-job lookups need them.
	jobTextAll = JobTextColumns{Prompt: JobPromptExpr, Diff: jobDiffExpr, Patch: "zstd_decompress(jc.patch)"}
	// jobTextPrompt loads only the prompt: panel member views show it inline.
	jobTextPrompt = JobTextColumns{Prompt: JobPromptExpr, Diff: "NULL", Patch: "NULL"}
	// jobTextNone loads no payload: batch metadata reads.
	jobTextNone = JobTextColumns{Prompt: "NULL", Diff: "NULL", Patch: "NULL"}
)

const jobSelectPrefix = `
		       j.id, j.uuid, j.repo_id, j.commit_id, j.git_ref, j.branch, j.ci_base_branch, COALESCE(j.check_log_label, ''), j.session_id, COALESCE(j.session_cli, ''), j.resume_source_job_uuid,
		       `

const jobSelectSuffix = `, j.provider, j.requested_model, j.requested_provider, j.reasoning, j.status,
		       j.enqueued_at, j.started_at, j.finished_at, j.worker_id, j.error, j.retry_count,
		       COALESCE(j.agentic, 0), COALESCE(j.prompt_prebuilt, 0), j.job_type, j.review_type, j.rubric_sha256, j.patch_id,
		       COALESCE(j.output_prefix, ''), j.parent_job_id, j.token_usage, COALESCE(j.worktree_path, ''), j.command_line,
		       COALESCE(j.min_severity, ''), COALESCE(j.backup_agent, ''), COALESCE(j.backup_model, ''), j.author_agents, j.self_review_reason,
		       COALESCE(j.skip_reason, ''), COALESCE(j.source, ''), j.source_machine_id,
		       NULLIF(j.panel_run_uuid, ''), COALESCE(j.panel_role, ''), COALESCE(j.panel_name, ''), COALESCE(j.panel_member_name, ''), j.panel_member_index, COALESCE(j.panel_member_config_json, ''), COALESCE(j.claim_blocked, 0), COALESCE(j.non_voting, 0), j.budget_routing_locked,
		       j.budget_original_agent, j.budget_original_backup_agent, j.budget_original_backup_model,
		       r.root_path, r.name, c.subject,
		       j.dirty_files, j.analysis_type, j.analysis_files, j.analysis_commit_sha, `

// jobSelectColumns is the job-only column list. text chooses which large
// payloads are loaded.
func jobSelectColumns(text JobTextColumns) string {
	return jobSelectPrefix + "j.agent, j.model" + jobSelectSuffix + text.sql()
}

// ResultJobSelectColumns requires a joined review and reports its producer.
func ResultJobSelectColumns(text JobTextColumns) string {
	return jobSelectPrefix + ResultAgentExpr + ", " + ResultModelExpr + jobSelectSuffix + text.sql()
}

func (text JobTextColumns) sql() string {
	return text.Prompt + ", " + text.Diff + ", " + text.Patch
}

// JobWithReviewSelectColumns is the job column list plus the review summary
// (closed flag, verdict, and output presence) from the LEFT JOINed reviews
// row. structuredOutputExpr is the expression for the stored review JSON;
// callers that do not need finding counts pass "”".
func JobWithReviewSelectColumns(columns, structuredOutputExpr string) string {
	return columns + `,
		       rv.closed,
		       CASE WHEN rv.verdict_bool IS NULL THEN rv.output ELSE '' END,
		       rv.verdict_bool,
		       CASE WHEN rv.verdict_bool IS NOT NULL THEN 1 ELSE COALESCE(rv.output != '', 0) END,
		       ` + structuredOutputExpr
}

// jobScanDestinations returns the scan targets for jobSelectColumns, in order.
func jobScanDestinations(j *ReviewJob, f *ReviewJobScanFields) []any {
	return []any{
		&j.ID, &f.UUID, &j.RepoID, &f.CommitID, &j.GitRef, &f.Branch, &f.CIBaseBranch, &j.CheckLogLabel, &f.SessionID, &j.SessionCLI, &f.ResumeSourceUUID,
		&j.Agent, &f.Model, &f.Provider, &f.RequestedModel, &f.RequestedProvider, &j.Reasoning, &j.Status,
		&f.EnqueuedAt, &f.StartedAt, &f.FinishedAt, &f.WorkerID, &f.Error, &j.RetryCount,
		&f.Agentic, &f.PromptPrebuilt, &f.JobType, &f.ReviewType, &j.RubricSHA256, &f.PatchID,
		&f.OutputPrefix, &f.ParentJobID, &f.TokenUsage, &f.WorktreePath, &f.CommandLine,
		&f.MinSeverity, &f.BackupAgent, &f.BackupModel, &f.AuthorAgents, &j.SelfReviewReason,
		&f.SkipReason, &f.Source, &f.SourceMachineID,
		&f.PanelRunUUID, &f.PanelRole, &f.PanelName, &f.PanelMemberName, &f.PanelMemberIndex, &f.PanelMemberConfig, &f.ClaimBlocked, &f.NonVoting, &j.BudgetRoutingLocked,
		&j.BudgetOriginalAgent, &j.BudgetOriginalBackupAgent, &j.BudgetOriginalBackupModel,
		&j.RepoPath, &j.RepoName, &f.CommitSubject,
		&f.DirtyFiles, &f.AnalysisType, &f.AnalysisFiles, &f.AnalysisCommitSHA,
		&f.Prompt, &f.DiffContent, &f.Patch,
	}
}

// JobReviewScanFields receives the review summary columns appended by
// JobWithReviewSelectColumns.
type JobReviewScanFields struct {
	Closed           sql.NullInt64
	Output           sql.NullString
	VerdictBool      sql.NullInt64
	HasOutput        bool
	StructuredOutput sql.NullString
}

// JobWithReviewScanDestinations returns the scan targets for
// JobWithReviewSelectColumns, in order.
func JobWithReviewScanDestinations(j *ReviewJob, f *ReviewJobScanFields, rv *JobReviewScanFields) []any {
	return append(jobScanDestinations(j, f),
		&rv.Closed, &rv.Output, &rv.VerdictBool, &rv.HasOutput, &rv.StructuredOutput)
}

// ApplyJobWithReviewScan hydrates a job from both scan field sets: the job
// columns, then the review summary (closed flag, verdict, and optionally the
// finding counts from the stored review JSON).
func ApplyJobWithReviewScan(j *ReviewJob, f ReviewJobScanFields, rv JobReviewScanFields, includeFindings bool) {
	f.Closed = rv.Closed
	ApplyReviewJobScan(j, f)
	ApplyJobVerdict(j, rv.VerdictBool, rv.Output.String, rv.HasOutput)
	if includeFindings {
		applyJobFindingCounts(j, rv.StructuredOutput)
	}
}

// querier abstracts *sql.DB and *sql.Tx for summary queries.
type Querier interface {
	Query(query string, args ...any) (*sql.Rows, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRow(query string, args ...any) *sql.Row
}

// AggregateJobScope shares the summary and cost index policy. Branch-only
// queries retain the plain timestamp predicate to keep historical scans cheap.
func AggregateJobScope(hasSince, hasRepo, hasBranch bool) (from, sincePredicate string) {
	from = "FROM review_jobs j"
	// Unscoped windows must seek by time even with competing status indexes.
	if hasSince && !hasRepo && !hasBranch {
		from += " INDEXED BY idx_review_jobs_enqueued_position"
	}
	from += "\n\t\tJOIN repos r ON r.id = j.repo_id"
	sincePredicate = "datetime(j.enqueued_at) >= datetime(?)"
	if hasRepo || !hasBranch {
		sincePredicate = SqliteNormalizedTimestampExpr("j.enqueued_at") + " >= datetime(?)"
	}
	return from, sincePredicate
}

// analyticsJobsIndexSQL creates the index that answers analyticsRowsQuery
// without reading review_jobs rows. Most analytics columns are stored after
// the large prompt column, so reading them from the table walks each
// prompt's overflow pages. The leading datetime(finished_at), id key matches
// the query's ORDER BY, so rows come out sorted.
func analyticsJobsIndexSQL() string {
	return `CREATE INDEX IF NOT EXISTS idx_review_jobs_analytics ON review_jobs(
		datetime(finished_at), id, julianday(finished_at), repo_id, source, agent, model,
		job_type, panel_role, status, finished_at, ` +
		strings.ReplaceAll(strings.Join(AnalyticsJobExprs, ", "), "j.", "") + `)
		WHERE finished_at IS NOT NULL`
}

// analyticsReviewsIndexSQL creates the index analyticsRowsQuery reads review
// verdicts from, so it does not read the review output stored in each row.
const analyticsReviewsIndexSQL = `CREATE INDEX IF NOT EXISTS idx_reviews_job_verdict
	ON reviews(job_id, verdict_bool, closed)`

// ExportableReviewExpr defines the review rows included in exports and counts.
const ExportableReviewExpr = `j.status = 'done'
 AND COALESCE(j.job_type, 'review') IN ('review','range','dirty','synthesis','goal_review')
 AND COALESCE(j.panel_role, '') != 'member'
 AND ` + ExportReviewHasVerdictExpr

// AnalyticsJobExprs are the values Analytics derives from each review_jobs
// row. idx_review_jobs_analytics stores their results, so SQLite reads them
// from the index instead of parsing timestamps and token_usage JSON for every
// row. The index definition is built from the same strings because SQLite
// only substitutes an indexed expression that matches exactly. Changing an
// expression therefore needs a new index name: CREATE INDEX IF NOT EXISTS
// keeps an existing index's old definition.
// Update the INDEXED BY in listJobsQuery when renaming the index too.
var AnalyticsJobExprs = []string{
	"COALESCE(CAST((julianday(j.finished_at) - julianday(j.enqueued_at)) * 86400 AS REAL), 0)",
	"COALESCE(CAST((julianday(j.finished_at) - julianday(j.started_at)) * 86400 AS REAL), 0)",
	"CASE WHEN " + CostEligible + " THEN 1 ELSE 0 END",
	"CASE WHEN " + CostEligible + " AND " + HasCost + " THEN 1 ELSE 0 END",
	"CASE WHEN " + CostEligible + " AND " + HasCost + " THEN json_extract(j.token_usage, '$.cost_usd') ELSE 0 END",
}

// Legacy documents preserve historical reviews even without a recorded verdict.
// Other results without a verdict keep their existing export exclusion.
const ExportReviewHasVerdictExpr = "(rv.verdict_bool IS NOT NULL OR json_extract(rv.structured_output, '$.schema_version') = 0)"

// HasCost is the SQL predicate for a row carrying a recorded dollar cost. It
// gates total_usd; CostComplete gates the priced numerator (jobs_with_cost). Requires
// review_jobs aliased as "j".
//
// The flag alone is not enough: rows written while agentsview reported cost in a
// shape roborev could not read carry has_cost with no cost_usd, and counting
// them would report $0 spend at full coverage while real money went unrecorded.
// json_extract yields NULL for both an absent key and an explicit null, while a
// genuine free run stores 0 and still counts.
const HasCost = "json_valid(j.token_usage) AND " +
	"COALESCE(json_extract(j.token_usage, '$.has_cost'), 0) " +
	"AND json_extract(j.token_usage, '$.cost_usd') IS NOT NULL"

const (
	AgentRan     = "j.agent_invoked = 1 OR (" + AgentRanByUsage + ")"
	CostEligible = CostTerminal + " AND (" + AgentRan + ")"
)

// AgentRanByUsage is the fallback agent-ran signal: a token_usage blob that
// records real consumption — a cost flag, output tokens, peak context, or a
// dollar figure. Only an agent run can produce any of these, so it backs
// eligibility for rows whose agent_invoked marker is absent: rows from before
// the column existed, rows backfilled from token_usage, or remote rows synced
// before the marker was added. Requires review_jobs aliased as "j".
const AgentRanByUsage = "json_valid(j.token_usage) AND (" +
	"json_extract(j.token_usage, '$.has_cost') " +
	"OR json_extract(j.token_usage, '$.total_output_tokens') > 0 " +
	"OR json_extract(j.token_usage, '$.peak_context_tokens') > 0 " +
	"OR json_extract(j.token_usage, '$.cache_creation_tokens') > 0 " +
	"OR json_extract(j.token_usage, '$.cost_usd') > 0)"

// CostEligible is the shared eligibility predicate: a terminal job where an
// agent actually ran. It gates total_usd and jobs_with_cost so
// coverage cannot exceed 100%. Requires review_jobs aliased as "j".
//
// "An agent ran" is the agent_invoked marker — the worker sets it immediately
// before the agent call, after all pre-agent gates, and it syncs across
// machines — or a token_usage blob proving consumption (AgentRanByUsage), which
// covers rows predating the marker. Terminal rows that never run an agent (panel
// synthesis passthrough/all-failed/all-passed, or a job that failed a pre-agent
// gate) carry neither signal and stay out of the denominator, so coverage is not
// dragged below 100% by rows that could never report cost. Invoked classifier
// attempts remain eligible when their terminal review row is marked skipped.
const CostTerminal = "j.started_at IS NOT NULL AND j.finished_at IS NOT NULL " +
	"AND j.status IN ('done','applied','rebased','failed','canceled','skipped')"

// CiPanelColumns is the canonical SELECT column list for scanCIPanel. Kept in
// one place so every Get* query and the scanner stay in lockstep.
const CiPanelColumns = `id, github_repo, pr_number, head_sha, panel_run_uuid,
	synthesis_job_id, created_at, posting_claimed_at, posted_at, retired_at,
	outcome, first_attempt_at, attempt_count, synthesis_agent, synthesis_model,
	allow_stale_post`
