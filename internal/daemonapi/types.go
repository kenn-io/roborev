package daemonapi

import (
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"uuid"

	"github.com/danielgtaylor/huma/v2"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/agenthook"
	"go.kenn.io/roborev/internal/backfill"
	"go.kenn.io/roborev/internal/goalreview"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/jobcost"
	"go.kenn.io/roborev/internal/storage/listing"
	"go.kenn.io/roborev/internal/storage/reports"
	"go.kenn.io/roborev/internal/tokens"
)

type EnqueueRequest struct {
	ReviewSettings      *SuppliedReviewSettings `json:"review_settings,omitempty"` // Authoritative policy for review_prompt; ignores repository configuration
	SpecFile            *string                 `json:"spec_file,omitempty"`
	PlanFile            *string                 `json:"plan_file,omitempty"`
	RepoPath            string                  `json:"repo_path"`
	CommitSHA           string                  `json:"commit_sha,omitempty"` // Single commit (for backwards compat)
	GitRef              string                  `json:"git_ref,omitempty"`    // Single commit, range like "abc..def", or "dirty"
	Branch              string                  `json:"branch,omitempty"`     // Branch name at time of job creation
	Since               string                  `json:"since,omitempty"`      // RFC3339 lower bound for insights datasets
	Agent               string                  `json:"agent,omitempty"`
	Model               string                  `json:"model,omitempty"`                 // Model to use (for opencode: provider/model format)
	DiffContent         string                  `json:"diff_content,omitempty"`          // Pre-captured diff for dirty reviews
	SecurityDiffContent string                  `json:"security_diff_content,omitempty"` // Pre-captured security diff for dirty reviews (without repo exclude_patterns)
	DirtyFiles          []string                `json:"dirty_files,omitempty"`           // Unfiltered dirty file names for prompt metadata
	Reasoning           string                  `json:"reasoning,omitempty"`             // Legacy or exact reasoning level
	ReviewType          string                  `json:"review_type,omitempty"`           // Review type (e.g., "security") — changes system prompt
	CustomPrompt        string                  `json:"custom_prompt,omitempty"`         // Custom prompt for ad-hoc agent work
	ReviewPrompt        string                  `json:"review_prompt,omitempty"`         // Supplied review prompt for a committed revision; runs in an exact checkout
	Agentic             bool                    `json:"agentic,omitempty"`               // Enable agentic mode (allow file edits)
	OutputPrefix        string                  `json:"output_prefix,omitempty"`         // Prefix to prepend to review output
	AnalysisType        string                  `json:"analysis_type,omitempty"`         // Recorded analyze type
	AnalysisFiles       []string                `json:"analysis_files,omitempty"`        // Repository-relative files supplied to analyze
	AnalysisCommitSHA   string                  `json:"analysis_commit_sha,omitempty"`   // Commit whose contents were supplied to analyze
	JobType             string                  `json:"job_type,omitempty"`              // Explicit job type (review/range/dirty/task/insights/compact/fix)
	Provider            string                  `json:"provider,omitempty"`              // Provider for pi agent (e.g., "anthropic")
	MinSeverity         string                  `json:"min_severity,omitempty"`          // Minimum severity filter: critical, high, medium, low
	Panel               string                  `json:"panel,omitempty"`                 // Panel name; "none" forces single-agent
	HoldSynthesis       bool                    `json:"hold_synthesis,omitempty"`        // Wait for an explicit synthesis request; requires a named foreground panel
	Source              string                  `json:"source,omitempty"`                // Provenance, e.g. "post_commit" (empty = foreground)

	// Receipt is saved with the queued jobs so a retried request queues once.
	Receipt *storage.PanelEnqueueRequest `json:"-"`
}

// EnqueueCreatedResponse is returned when an enqueue creates a single job.
// It documents the stronger contract of a successfully created job without
// changing the general ReviewJob model used by list and legacy APIs: the
// UUID field shadows ReviewJob.UUID (encoding/json keeps the shallower
// field), so the launch UUID that storage assigns atomically at insert is
// always emitted and OpenAPI marks it required.
type EnqueueCreatedResponse struct {
	*storage.ReviewJob
	UUID uuid.UUID `json:"uuid"`
}

// PanelEnqueueResponse is returned when an enqueue fans out into a panel run.
// It embeds the synthesis job (the run handle = its ID) and lists the member
// job IDs and the shared run uuid.
type PanelEnqueueResponse struct {
	Schema string `json:"$schema,omitempty" format:"uri" readOnly:"true" doc:"A URL to the JSON Schema for this object." example:"https://example.com/PanelEnqueueResponse.json"`
	// ReviewJob is the synthesis job (handle = ID). Its own "panel_run_uuid"
	// json tag is intentionally shadowed by PanelRunUUID below: encoding/json
	// keeps the shallower field, so PanelRunUUID is the authoritative response
	// key and (unlike the embedded omitempty field) is always emitted.
	*storage.ReviewJob
	PanelRunUUID uuid.UUID `json:"panel_run_uuid"`
	MemberJobIDs []int64   `json:"member_job_ids"`
}

type ErrorResponse struct {
	Error string `json:"error"`
}

const ReviewsPausedReason = "reviews are paused for this repository"

type EnqueueSkippedResponse struct {
	Skipped bool   `json:"skipped"`
	Reason  string `json:"reason"`
}

// RemapRequest is the request body for POST /api/remap.
type RemapRequest struct {
	RepoPath string         `json:"repo_path"`
	Mappings []RemapMapping `json:"mappings"`
}

// RemapMapping maps a pre-rewrite SHA to its post-rewrite replacement.
type RemapMapping struct {
	OldSHA    string `json:"old_sha"`
	NewSHA    string `json:"new_sha"`
	PatchID   string `json:"patch_id"`
	Author    string `json:"author"`
	Subject   string `json:"subject"`
	Timestamp string `json:"timestamp"` // RFC3339
}

// -- GET /api/jobs --

// ListJobsInput holds query parameters for listing jobs.
// Huma does not support pointer types for query parameters,
// so we use sentinel defaults to detect presence:
//   - ID, Before: default -1 (valid IDs are always positive)
//   - Limit: default limitNotProvided (so explicit negative
//     values like -1 are treated as unlimited, matching legacy)
//   - Offset: default -1 (negative offsets clamp to 0)
type ListJobsInput struct {
	RangeFallback       bool      `query:"range_fallback" doc:"With shared_history=true, include ranges ending at the commit only when it has no exact review"`
	SharedHistory       bool      `query:"shared_history" doc:"Include committed reviews from checkouts sharing the given local repository’s identity"`
	ID                  int64     `query:"id" default:"-1" doc:"Return a single job by ID"`
	Status              string    `query:"status" doc:"Filter by job status"`
	Repo                []string  `query:"repo,explode" doc:"Filter by repo root path (repeatable)"`
	GitRef              string    `query:"git_ref" doc:"Filter by git ref"`
	Search              string    `query:"search" doc:"Match jobs whose git ref or range head starts with this text or whose branch contains it, or CI reviews of a pull request number (123, #123, or PR 123)"`
	AnalysisType        string    `query:"analysis_type" doc:"Filter by recorded analysis type"`
	AnalysisFile        []string  `query:"analysis_file,explode" doc:"Filter by recorded analysis file (repeatable)"`
	Branch              string    `query:"branch" doc:"Filter by branch name"`
	BranchEmpty         string    `query:"branch_empty" doc:"Only jobs with empty/unset branch or the \"(none)\" placeholder stored when no branch was found" enum:"true,false,"`
	BranchIncludeEmpty  string    `query:"branch_include_empty" doc:"Include jobs with no branch when filtering by branch" enum:"true,false,"`
	Closed              string    `query:"closed" doc:"Filter by review closed state" enum:"true,false,"`
	JobType             string    `query:"job_type" doc:"Filter by job type"`
	ExcludeJobType      string    `query:"exclude_job_type" doc:"Exclude jobs of this type"`
	HideClassifyJobs    string    `query:"hide_classify_jobs" doc:"Hide auto-design-router rows (job_type=classify and status=skipped)" enum:"true,false,"`
	PanelRun            uuid.UUID `query:"panel_run" doc:"Return all jobs (members + synthesis) of one panel run"`
	IncludePanelMembers string    `query:"include_panel_members" doc:"Include individual panel member jobs alongside panel synthesis jobs" enum:"true,false,"`
	IncludeTotals       string    `query:"include_totals" doc:"Include total jobs and distinct repository counts in stats" enum:"true,false,"`
	OmitStats           string    `query:"omit_stats" doc:"Skip the queue counts (stats and filtered_stats) for callers that only read jobs" enum:"true,false,"`
	OmitPrompt          string    `query:"omit_prompt" doc:"Omit prompt and diff content from returned jobs (metadata-only listing; queued/running jobs keep their prompt)" enum:"true,false,"`
	IncludeFindings     string    `query:"include_findings" doc:"Include nullable finding severity counts for eligible completed reviews" enum:"true,false,"`
	RepoPrefix          string    `query:"repo_prefix" doc:"Filter repos by path prefix"`
	Limit               int       `query:"limit" default:"-999999" doc:"Max results (default 50, 0=unlimited, max 10000)"`
	Offset              int       `query:"offset" default:"-1" doc:"Skip N results (requires limit>0)"`
	Before              int64     `query:"before" default:"-1" doc:"Deprecated numeric job cursor retained for compatibility"`
	Cursor              string    `query:"cursor" doc:"Opaque next_cursor from a previous page with the same sort; resumes after its last job"`
	Sort                string    `query:"sort" doc:"Order by id, repo, agent, review_type, status, verdict, closed, elapsed, cost, findings, or enqueued_at (default); ties break by id"`
	Direction           string    `query:"direction" doc:"Sort direction: asc or desc (default)"`
}

// ListJobsOutput is the response for GET /api/jobs.
type ListJobsOutput struct {
	Body struct {
		Jobs          []storage.ReviewJob `json:"jobs"`
		HasMore       bool                `json:"has_more"`
		NextCursor    *string             `json:"next_cursor" doc:"Opaque resume cursor when more jobs are available"`
		Stats         *listing.JobStats   `json:"stats,omitempty"`
		FilteredStats *listing.JobStats   `json:"filtered_stats,omitempty"`
	}
}

// -- GET /api/review --

// GetReviewInput holds query parameters for fetching a review.
type GetReviewInput struct {
	RangeFallback bool   `query:"range_fallback" doc:"Include ranges ending at the commit only when it has no exact review"`
	Repo          string `query:"repo" doc:"Scope SHA lookup to the review history of this local repository path"`
	JobID         int64  `query:"job_id" default:"-1" doc:"Look up review by job ID"`
	SHA           string `query:"sha" doc:"Look up review by commit SHA"`
}

// GetReviewOutput is the response for GET /api/review.
type GetReviewOutput struct {
	Body *storage.Review
}

// -- GET /api/export/reviews --

// exportReviewsSchemaVersion preserves handler-owned HTTP 400 errors for
// malformed and unsupported schema_version values while publishing the integer
// contract consumed by generated clients. Supported versions are documented in
// prose rather than as an OpenAPI enum so the Go client generator does not
// emit bare numeric constants (e.g. N2) that break callers on future additions.
type exportReviewsSchemaVersion string

func (exportReviewsSchemaVersion) Schema(huma.Registry) *huma.Schema {
	minimum := float64(1)
	return &huma.Schema{
		Type:    huma.TypeInteger,
		Default: ExportReviewsSchemaVersion,
		Minimum: &minimum,
	}
}

// ExportReviewsInput holds query parameters for exporting completed reviews.
// GET /api/export/reviews sets SkipValidateParams so schema constraint tags on
// this struct are documentation-only; every parameter constraint must be
// validated in humaExportReviews.
type ExportReviewsInput struct {
	Format        string                     `query:"format" default:"json" doc:"Output format; only json is supported"`
	Profile       string                     `query:"profile" default:"content" doc:"Export profile: content or metadata"`
	SchemaVersion exportReviewsSchemaVersion `query:"schema_version" doc:"Requested export schema version (supported: 2); omit to use the daemon's current default (2)"`
	Since         string                     `query:"since" doc:"Inclusive completed_at lower bound (RFC3339 or YYYY-MM-DD)"`
	Until         string                     `query:"until" doc:"Exclusive completed_at upper bound (RFC3339 or YYYY-MM-DD; date-only means through that UTC day)"`
	ClosedOnly    bool                       `query:"closed_only" doc:"Only include reviews marked closed"`
	UpdatedSince  string                     `query:"updated_since" doc:"Inclusive updated_at lower bound (RFC3339 or YYYY-MM-DD). A filter that combines with since, until, cursor, and the other filters; ordering stays on completed_at."`
	Repo          string                     `query:"repo" doc:"Repository as exported in repo, or its HTTPS, ssh://, or git@host:org/repo remote address"`
	Project       string                     `query:"project" doc:"Exact project display-name filter"`
	Limit         int                        `query:"limit" default:"500" doc:"Maximum top-level reviews in this page"`
	Cursor        string                     `query:"cursor" doc:"Opaque next_cursor from a previous page. Resumes strictly after its (completed_at, review_id) position; mutually exclusive with since."`

	schemaVersionPresent  bool
	schemaVersionMultiple bool
	schemaVersionInvalid  bool
}

// Resolve scans the raw query string for schema_version so the handler can
// distinguish an omitted parameter from an explicit empty, duplicate, or
// invalidly percent-encoded one (which url.URL.Query silently drops).
func (i *ExportReviewsInput) Resolve(ctx huma.Context) []error {
	rawQuery := ctx.URL().RawQuery
	if rawQuery == "" {
		return nil
	}
	count := 0
	for part := range strings.SplitSeq(rawQuery, "&") {
		if part == "" {
			continue
		}
		rawKey, rawVal, hasEq := strings.Cut(part, "=")
		key, keyErr := url.QueryUnescape(rawKey)
		if (keyErr == nil && key == "schema_version") || rawKey == "schema_version" {
			count++
			if hasEq {
				if _, valErr := url.QueryUnescape(rawVal); valErr != nil {
					i.schemaVersionInvalid = true
				}
			}
		}
	}
	if count > 0 {
		i.schemaVersionPresent = true
	}
	if count > 1 {
		i.schemaVersionMultiple = true
	}
	return validateExportFilters(ctx, "since", "until", "updated_since", "repo", "project")
}

func (ExportCIMetricsInput) Resolve(ctx huma.Context) []error {
	return validateExportFilters(ctx, "since", "until")
}

func (ExportCICostInput) Resolve(ctx huma.Context) []error {
	return validateExportFilters(ctx, "since", "until")
}

func validateExportFilters(ctx huma.Context, names ...string) []error {
	u := ctx.URL()
	query := u.Query()
	for _, name := range names {
		for _, value := range query[name] {
			if strings.TrimSpace(value) == "" {
				return []error{huma.Error400BadRequest(name + " cannot be empty")}
			}
		}
	}
	return nil
}

type ExportReviewsWindow struct {
	Field string  `json:"field"`
	Since *string `json:"since"`
	Until *string `json:"until"`
}

type ExportReviewsDocument struct {
	SchemaVersion int                    `json:"schema_version"`
	Tool          string                 `json:"tool"`
	ToolVersion   string                 `json:"tool_version"`
	GeneratedAt   string                 `json:"generated_at"`
	DatabaseID    uuid.UUID              `json:"database_id" doc:"Stable identity for the local review database; changes when the database is recreated."`
	Profile       string                 `json:"profile"`
	Window        ExportReviewsWindow    `json:"window"`
	Truncated     bool                   `json:"truncated" doc:"True when more matching rows are available immediately."`
	NextCursor    *string                `json:"next_cursor" doc:"Opaque resume cursor emitted when reviews is non-empty; pass as cursor to resume after the last returned review."`
	Reviews       []reports.ExportReview `json:"reviews"`
}

// ExportReviewsOutput is the response for GET /api/export/reviews.
type ExportReviewsOutput struct {
	Body ExportReviewsDocument
}

// -- GET /api/search --

// SearchLimit preserves the endpoint's stable handler-owned HTTP 400 errors
// while publishing the integer contract consumed by generated clients.
type SearchLimit string

func (SearchLimit) Schema(huma.Registry) *huma.Schema {
	minimum := float64(1)
	maximum := float64(100)
	return &huma.Schema{
		Type: huma.TypeInteger, Default: 20,
		Minimum: &minimum, Maximum: &maximum,
	}
}

// SearchInput contains review-search text and filters. String query fields are
// validated by the handler so invalid requests consistently return HTTP 400.
type SearchInput struct {
	Query   string      `query:"q" required:"true" minLength:"1" maxLength:"2000" doc:"Required review search query (maximum 2,000 UTF-8 runes)"`
	Mode    string      `query:"mode" default:"auto" enum:"auto,lexical,hybrid,semantic" doc:"Search mode: auto, lexical, hybrid, or semantic"`
	Repo    string      `query:"repo" doc:"Repository path, name, or registered identity"`
	Branch  string      `query:"branch" doc:"Exact branch name"`
	Since   string      `query:"since" doc:"Go duration or RFC3339 lower bound"`
	Verdict string      `query:"verdict" enum:"pass,fail" doc:"Review verdict: pass or fail"`
	State   string      `query:"state" default:"all" enum:"all,open,closed" doc:"Review state: all, open, or closed"`
	Limit   SearchLimit `query:"limit" doc:"Maximum grouped results (default 20, range 1..100)"`
}

type SearchCoverage = storage.SearchCoverage

type SearchHit = storage.SearchHit

type SearchResponse = storage.SearchResponse

type SearchOutput struct {
	Body SearchResponse
}

// -- GET /api/export/ci-metrics --

// ExportCIMetricsInput holds query parameters for exporting finalized CI
// panel metrics.
type ExportCIMetricsInput struct {
	Format string `query:"format" default:"json" doc:"Output format; only json is supported"`
	Since  string `query:"since" doc:"Inclusive posted_at lower bound (RFC3339 or YYYY-MM-DD)"`
	Until  string `query:"until" doc:"Exclusive posted_at upper bound (RFC3339 or YYYY-MM-DD; date-only means through that UTC day)"`
	Limit  int    `query:"limit" default:"500" doc:"Maximum panels in this page"`
	Cursor string `query:"cursor" doc:"Opaque next_cursor from a previous page. Resumes strictly after its (posted_at, panel_id) position; mutually exclusive with since."`
	Legacy bool   `query:"legacy" doc:"Export the frozen pre-panel ci_pr_reviews era instead of panel runs. Cursors are namespaced to this mode and cannot be reused across modes."`
}

// ExportCIMetricsDocument is the response body for GET /api/export/ci-metrics.
type ExportCIMetricsDocument struct {
	SchemaVersion int                     `json:"schema_version"`
	Tool          string                  `json:"tool"`
	ToolVersion   string                  `json:"tool_version"`
	GeneratedAt   string                  `json:"generated_at"`
	DatabaseID    uuid.UUID               `json:"database_id" doc:"Stable identity for the local review database; changes when the database is recreated."`
	Window        ExportReviewsWindow     `json:"window"`
	Truncated     bool                    `json:"truncated" doc:"True when more matching rows are available immediately."`
	NextCursor    *string                 `json:"next_cursor" doc:"Opaque resume cursor emitted when panels is non-empty."`
	Panels        []reports.ExportCIPanel `json:"panels"`
}

// ExportCIMetricsOutput is the response for GET /api/export/ci-metrics.
type ExportCIMetricsOutput struct {
	Body ExportCIMetricsDocument
}

// -- GET /api/export/ci-costs --

// ExportCICostInput holds query parameters for exporting job-level CI costs.
type ExportCICostInput struct {
	Format string `query:"format" default:"json" doc:"Output format; only json is supported"`
	Since  string `query:"since" doc:"Inclusive finished_at lower bound (RFC3339 or YYYY-MM-DD)"`
	Until  string `query:"until" doc:"Exclusive finished_at upper bound (RFC3339 or YYYY-MM-DD; date-only means through that UTC day)"`
	Limit  int    `query:"limit" default:"500" doc:"Maximum jobs in this page"`
	Cursor string `query:"cursor" doc:"Opaque next_cursor from a previous page. Resumes strictly after its (finished_at, job_id) position and retains the original time bounds; mutually exclusive with since and until."`
	Legacy bool   `query:"legacy" doc:"Export structurally identified pre-panel CI jobs. Cursors cannot be reused across modes."`
}

// ExportCICostDocument is the response body for GET /api/export/ci-costs.
type ExportCICostDocument struct {
	SchemaVersion int                       `json:"schema_version"`
	Tool          string                    `json:"tool"`
	ToolVersion   string                    `json:"tool_version"`
	GeneratedAt   string                    `json:"generated_at"`
	DatabaseID    uuid.UUID                 `json:"database_id" doc:"Stable identity for the local review database; changes when the database is recreated."`
	Legacy        bool                      `json:"legacy"`
	Window        ExportReviewsWindow       `json:"window"`
	Truncated     bool                      `json:"truncated" doc:"True when more matching rows are available immediately."`
	NextCursor    *string                   `json:"next_cursor" doc:"Opaque resume cursor emitted when jobs is non-empty."`
	Jobs          []reports.ExportCICostJob `json:"jobs"`
}

// ExportCICostOutput is the response for GET /api/export/ci-costs.
type ExportCICostOutput struct {
	Body ExportCICostDocument
}

// -- Shared request/response types (used by Huma handlers) --

// CancelJobRequest is the JSON body for POST /api/job/cancel.
type CancelJobRequest struct {
	JobID int64 `json:"job_id"`
}

// RerunJobRequest is the JSON body for POST /api/job/rerun.
type RerunJobRequest struct {
	JobID     int64      `json:"job_id"`
	RequestID *uuid.UUID `json:"request_id,omitempty"`
	Agent     string     `json:"agent,omitempty"`
}

// AddCommentRequest is the JSON body for POST /api/comment.
type AddCommentRequest struct {
	RepoPath           string     `json:"repo_path,omitempty"`
	SHA                string     `json:"sha,omitempty"`    // Legacy: link to commit by SHA
	JobID              int64      `json:"job_id,omitempty"` // Preferred: link to job
	Commenter          string     `json:"commenter"`
	Comment            string     `json:"comment"`
	ExpectedReviewUUID *uuid.UUID `json:"expected_review_uuid,omitempty"`
}

// CloseReviewRequest is the JSON body for POST /api/review/close.
type CloseReviewRequest struct {
	JobID              int64      `json:"job_id"`
	Closed             bool       `json:"closed"`
	ExpectedReviewUUID *uuid.UUID `json:"expected_review_uuid,omitempty"`
}

// JobOutputResponse is the response for GET /api/job/output.
type JobOutputResponse struct {
	JobID   int64        `json:"job_id"`
	Status  string       `json:"status"`
	Lines   []OutputLine `json:"lines"`
	HasMore bool         `json:"has_more"`
}

// -- POST /api/job/cancel --

// CancelJobInput is the request body for canceling a job.
type CancelJobInput struct {
	Body CancelJobRequest
}

// CancelJobOutput is the response for POST /api/job/cancel.
type CancelJobOutput struct {
	Body struct {
		Success bool `json:"success"`
	}
}

// -- POST /api/job/rerun --

// RerunJobInput is the request body for rerunning a job.
type RerunJobInput struct {
	Body RerunJobRequest
}

// RerunJobOutput is the response for POST /api/job/rerun.
type RerunJobOutput struct {
	Body struct {
		Success   bool       `json:"success"`
		JobID     int64      `json:"job_id"`
		RequestID uuid.UUID  `json:"request_id"`
		RunUUID   *uuid.UUID `json:"run_uuid,omitempty"`
	}
}

// -- POST /api/review/close --

// CloseReviewInput is the request body for closing/reopening a review.
type CloseReviewInput struct {
	Body CloseReviewRequest
}

// CloseReviewOutput is the response for POST /api/review/close.
type CloseReviewOutput struct {
	Body struct {
		Success bool `json:"success"`
	}
}

// -- POST /api/comment --

// AddCommentInput is the request body for adding a comment.
type AddCommentInput struct {
	Body AddCommentRequest
}

// AddCommentOutput is the response for POST /api/comment.
type AddCommentOutput struct {
	Body *storage.Response
}

// -- GET /api/comments --

// ListCommentsInput holds query parameters for listing comments.
type ListCommentsInput struct {
	JobID    int64  `query:"job_id" default:"-1" doc:"List comments by job ID"`
	CommitID int64  `query:"commit_id" default:"-1" doc:"List comments by commit ID"`
	SHA      string `query:"sha" doc:"List comments by commit SHA"`
}

// ListCommentsOutput is the response for GET /api/comments.
type ListCommentsOutput struct {
	Body struct {
		Responses []storage.Response `json:"responses"`
	}
}

// -- GET /api/repos --

// ListReposInput holds query parameters for listing repos.
type ListReposInput struct {
	Branch       string `query:"branch" doc:"Filter to repos with jobs on this branch"`
	Prefix       string `query:"prefix" doc:"Filter repos by path prefix"`
	ReviewCounts bool   `query:"review_counts" doc:"Include completed review counts"`
}

// ListReposOutput is the response for GET /api/repos.
type ListReposOutput struct {
	Body struct {
		Repos      []listing.RepoWithCount `json:"repos"`
		TotalCount int                     `json:"total_count"`
	}
}

// -- GET /api/repos/resolve --

// ResolveRepoInput holds query parameters for resolving a tracked repo.
type ResolveRepoInput struct {
	Path   string `query:"path" doc:"Absolute path or path inside a repository"`
	Branch string `query:"branch" doc:"Current branch for agent-hook snooze lookup"`
}

// ResolvedRepo is the tracked repo metadata returned by GET /api/repos/resolve.
type ResolvedRepo struct {
	ReviewState           string     `json:"review_state,omitempty"`
	RootPath              string     `json:"root_path"`
	Identity              string     `json:"identity"`
	Name                  string     `json:"name"`
	AgentHookSnoozedUntil *time.Time `json:"agent_hook_snoozed_until,omitempty"`
}

// ResolveRepoOutput is the response for GET /api/repos/resolve.
type ResolveRepoOutput struct {
	Body struct {
		Tracked bool          `json:"tracked"`
		Repo    *ResolvedRepo `json:"repo,omitempty"`
	}
}

// AgentHookSnoozeRequest updates the local agent-hook snooze for one checkout
// and branch. Enabled=false clears the record.
type AgentHookSnoozeRequest struct {
	RepoPath     string    `json:"repo_path"`
	WorktreePath string    `json:"worktree_path"`
	Branch       string    `json:"branch,omitempty"`
	Enabled      bool      `json:"enabled"`
	SnoozedUntil time.Time `json:"snoozed_until,omitempty"`
}

type AgentHookSnoozeInput struct {
	Body AgentHookSnoozeRequest
}

type AgentHookSnoozeOutput struct {
	Body struct {
		Snoozed      bool       `json:"snoozed"`
		SnoozedUntil *time.Time `json:"snoozed_until,omitempty"`
	}
}

type AgentHookSessionsInput struct{}

type AgentHookSessionsOutput struct {
	Body struct {
		Sessions map[string]agenthook.SessionState `json:"sessions"`
	}
}

type AgentHookFixDoneRequest struct {
	FixSessionID uuid.UUID `json:"fix_session_id"`
}

type AgentHookFixDoneInput struct {
	Body AgentHookFixDoneRequest
}

type AgentHookFixDoneOutput struct {
	Body struct {
		OK bool `json:"ok"`
	}
}

type AgentHookEventInput struct {
	Body agenthook.Request
}

type AgentHookEventOutput struct {
	Body agenthook.Response
}

type AgentHookResetRequest struct {
	All       bool   `json:"all,omitempty"`
	SessionID string `json:"session_id,omitempty"`
}

type AgentHookResetInput struct {
	Body AgentHookResetRequest
}

type AgentHookResetOutput struct {
	Body struct {
		OK bool `json:"ok"`
	}
}

// -- GET /api/branches --

// ListBranchesInput holds query parameters for listing branches.
type ListBranchesInput struct {
	SharedHistory bool     `query:"shared_history" doc:"Include committed reviews from checkouts sharing the given local repository’s identity"`
	Repo          []string `query:"repo,explode" doc:"Filter to branches in these repo paths"`
}

// ListBranchesOutput is the response for GET /api/branches.
type ListBranchesOutput struct {
	Body struct {
		Branches       []listing.BranchWithCount `json:"branches"`
		TotalCount     int                       `json:"total_count"`
		NullsRemaining int                       `json:"nulls_remaining"`
	}
}

// -- GET /api/status --

// GetStatusInput is an empty input for the status endpoint.
type GetStatusInput struct{}

// GetStatusOutput is the response for GET /api/status.
type GetStatusOutput struct {
	Body storage.DaemonStatus
}

type RecheckAgentsOutput struct {
	Body struct {
		ReviewAgentsAvailable          bool `json:"review_agents_available"`
		AutomaticReviewAgentsAvailable bool `json:"automatic_review_agents_available"`
	}
}

// -- POST /api/update/{prepare,renew,release} --

type UpdateDrainRequestBody struct {
	OwnerID string `json:"owner_id" minLength:"1"`
	Policy  string `json:"policy" enum:"wait,interrupt,abort"`
}

type PrepareUpdateInput struct {
	Body UpdateDrainRequestBody
}

type UpdateLeaseRequestBody struct {
	LeaseToken string `json:"lease_token" minLength:"1"`
}

type RenewUpdateInput struct {
	Body UpdateLeaseRequestBody
}

type ReleaseUpdateInput struct {
	Body UpdateLeaseRequestBody
}

type UpdateDrainStatus struct {
	LeaseToken          string    `json:"lease_token,omitempty"`
	Policy              string    `json:"policy"`
	ExpiresAt           time.Time `json:"expires_at"`
	RunningJobs         int       `json:"running_jobs"`
	TargetedRunningJobs int       `json:"targeted_running_jobs"`
	ActiveWorkers       int       `json:"active_workers"`
	Recovering          bool      `json:"recovering"`
}

type PrepareUpdateOutput struct {
	Body UpdateDrainStatus
}

type RenewUpdateOutput struct {
	Body UpdateDrainStatus
}

type ReleaseUpdateOutput struct {
	Body struct {
		Released bool `json:"released"`
	}
}

// QueuePauseInput is an empty input for queue pause/unpause endpoints.
type QueuePauseInput struct{}

// QueuePauseOutput is the response for queue pause/unpause endpoints.
type QueuePauseOutput struct {
	Body struct {
		QueuePaused bool `json:"queue_paused"`
	}
}

// -- GET /api/summary --

// GetSummaryInput holds query parameters for the summary endpoint.
type GetSummaryInput struct {
	SharedHistory bool   `query:"shared_history" doc:"Include committed reviews from checkouts sharing the given local repository’s identity"`
	Findings      string `query:"findings" doc:"Include finding outcomes" enum:"true,false"`
	By            string `query:"by" doc:"Finding grouping" enum:"severity,review-type,agent,model,arm,member"`
	MinSamples    int    `query:"min_samples" minimum:"1" doc:"Minimum labeled findings for displaying a rate (default 5)"`
	Since         string `query:"since" doc:"Time window (e.g. 7d, 24h). Default: 7d"`
	Repo          string `query:"repo" doc:"Filter by repo root path"`
	Branch        string `query:"branch" doc:"Filter by branch name"`
	All           string `query:"all" doc:"Include per-repo breakdown" enum:"true,false"`
}

// GetSummaryOutput is the response for GET /api/summary.
type GetSummaryOutput struct {
	Body *reports.Summary
}

// -- GET /api/cost --

// GetCostInput holds query parameters for the cost endpoint.
type GetCostInput struct {
	SharedHistory bool     `query:"shared_history" doc:"Include committed reviews from checkouts sharing the given local repository’s identity"`
	Repo          []string `query:"repo,explode" doc:"Repo root paths (repeatable)"`
	Branch        string   `query:"branch" doc:"Filter by branch name"`
	BranchEmpty   string   `query:"branch_empty" doc:"Only jobs with empty/unset branch or the \"(none)\" placeholder stored when no branch was found" enum:"true,false"`
	Since         string   `query:"since" doc:"Time window (e.g. 7d); default all-time"`
}

// GetCostOutput is the response for GET /api/cost.
type GetCostOutput struct {
	Body jobcost.CostAggregate
}

// RawJSONOutput is used by endpoints with union response shapes while their
// core behavior is represented by Huma request types.
type RawJSONOutput struct {
	Status int
	Body   any
}

// EnqueueInput is the request body for POST /api/enqueue.
type EnqueueInput struct {
	Body EnqueueRequest
}

// BatchJobsRequest is the request body for POST /api/jobs/batch.
type BatchJobsRequest struct {
	JobIDs []int64 `json:"job_ids"`
}

// BatchJobsInput is the request body for POST /api/jobs/batch.
type BatchJobsInput struct {
	Body BatchJobsRequest
}

// BatchJobsOutput is the response for POST /api/jobs/batch.
type BatchJobsOutput struct {
	Body struct {
		Results map[int64]storage.JobWithReview `json:"results"`
	}
}

// RegisterRepoRequest is the request body for POST /api/repos/register.
type RegisterRepoRequest struct {
	RepoPath string `json:"repo_path"`
}

// RegisterRepoInput is the request body for POST /api/repos/register.
type RegisterRepoInput struct {
	Body RegisterRepoRequest
}

// RegisterRepoResponse is the registered repository, plus the review agent
// and the reason when this checkout's automatic reviews can't run.
type RegisterRepoResponse struct {
	Schema string `json:"$schema,omitempty" format:"uri" readOnly:"true" doc:"A URL to the JSON Schema for this object." example:"https://example.com/RegisterRepoResponse.json"`
	storage.Repo
	ReviewAgent        string `json:"review_agent,omitempty"`
	ReviewAgentProblem string `json:"review_agent_problem,omitempty"`
}

// RegisterRepoOutput is the response for POST /api/repos/register.
type RegisterRepoOutput struct {
	Body *RegisterRepoResponse
}

// UpdateJobBranchRequest is the request body for POST /api/job/update-branch.
type UpdateJobBranchRequest struct {
	JobID  int64  `json:"job_id"`
	Branch string `json:"branch"`
}

// UpdateJobBranchInput is the request body for POST /api/job/update-branch.
type UpdateJobBranchInput struct {
	Body UpdateJobBranchRequest
}

// UpdateJobBranchOutput is the response for POST /api/job/update-branch.
type UpdateJobBranchOutput struct {
	Body struct {
		Success bool `json:"success"`
		Updated bool `json:"updated"`
	}
}

// RemapInput is the request body for POST /api/remap.
type RemapInput struct {
	Body RemapRequest
}

// RemapOutput is the response for POST /api/remap.
type RemapOutput struct {
	Body RemapResult
}

// ActivityInput holds query parameters for GET /api/activity.
type ActivityInput struct {
	Limit string `query:"limit" doc:"Maximum entries to return"`
}

// ActivityOutput is the response for GET /api/activity.
type ActivityOutput struct {
	Body struct {
		Entries []ActivityEntry `json:"entries"`
	}
}

// HealthOutput is the response for GET /api/health.
type HealthOutput struct {
	Body storage.HealthStatus
}

// PingOutput is the response for GET /api/ping.
type PingOutput struct {
	Body PingInfo
}

// ShutdownOutput is the response for POST /api/shutdown.
type ShutdownOutput struct {
	Body struct {
		Status string `json:"status"`
	}
}

// SyncPendingCounts reports the same capped pending queues used by sync status.
type SyncPendingCounts struct {
	Jobs     int `json:"jobs"`
	Reviews  int `json:"reviews"`
	Comments int `json:"comments"`
}

// SyncStatusOutput is the response for GET /api/sync/status.
type SyncStatusOutput struct {
	Body struct {
		Enabled           bool              `json:"enabled"`
		Connected         bool              `json:"connected"`
		Message           string            `json:"message"`
		Interval          string            `json:"interval"`
		MachineName       string            `json:"machine_name"`
		MachineID         *uuid.UUID        `json:"machine_id,omitempty"`
		Warnings          []string          `json:"warnings"`
		PendingPush       SyncPendingCounts `json:"pending_push"`
		PendingLimit      int               `json:"pending_limit"`
		PendingIncomplete bool              `json:"pending_incomplete"`
	}
}

// JobOutputInput holds query parameters for GET /api/job/output.
type JobOutputInput struct {
	JobID  string `query:"job_id" doc:"Job ID"`
	Stream string `query:"stream" doc:"Stream output as NDJSON when set to 1"`
}

// JobLogInput holds query parameters for GET /api/job/log.
type JobLogInput struct {
	Raw           bool   `query:"raw" doc:"Return the complete raw log, including orphaned logs"`
	Path          bool   `query:"path" doc:"Return the daemon log path without reading the file"`
	JobID         string `query:"job_id" doc:"Job ID"`
	Offset        string `query:"offset" doc:"Byte offset into the log file"`
	PreviousAgent string `header:"X-Job-Agent" doc:"Agent identity used for the previous log chunk"`
}

// SyncNowInput holds query parameters for POST /api/sync/now.
type SyncNowInput struct {
	Stream string `query:"stream" doc:"Stream sync progress as NDJSON when set to 1"`
}

// SyncRecoveryConflict describes one local close, reopen, or rerun that backup
// recovery will overwrite with PostgreSQL's record.
type SyncRecoveryConflict struct {
	Kind             string `json:"kind" enum:"close,reopen,rerun" doc:"Kind of local change that recovery will overwrite"`
	JobID            int64  `json:"job_id" doc:"Local job ID"`
	JobUUID          string `json:"job_uuid" doc:"Job UUID"`
	ReviewUUID       string `json:"review_uuid,omitempty" doc:"Review UUID for close or reopen conflicts"`
	RepoName         string `json:"repo_name,omitempty" doc:"Local repository display name"`
	GitRef           string `json:"git_ref,omitempty" doc:"Git reference for the job"`
	LocalClosed      *bool  `json:"local_closed,omitempty" doc:"Local review closed state for close/reopen conflicts"`
	ServerClosed     *bool  `json:"server_closed,omitempty" doc:"PostgreSQL review closed state for close/reopen conflicts"`
	LocalStatus      string `json:"local_status,omitempty" doc:"Local job status for rerun conflicts"`
	ServerStatus     string `json:"server_status,omitempty" doc:"PostgreSQL job status for rerun conflicts"`
	LocalEnqueuedAt  string `json:"local_enqueued_at,omitempty" doc:"Local attempt timestamp (RFC3339Nano) for rerun conflicts"`
	ServerEnqueuedAt string `json:"server_enqueued_at,omitempty" doc:"PostgreSQL attempt timestamp (RFC3339Nano) for rerun conflicts"`
}

// SyncRecoverPrepareResponse is returned by POST /api/sync/recover/prepare.
type SyncRecoverPrepareResponse struct {
	AlreadyHeld      bool                   `json:"already_held" doc:"Whether sync_recovery_hold was already active before prepare was called"`
	TargetDatabaseID string                 `json:"target_database_id" doc:"PostgreSQL database_id bound to this recovery preview"`
	PreviewDigest    string                 `json:"preview_digest" doc:"SHA-256 digest binding confirmation to target_database_id and conflicts"`
	Conflicts        []SyncRecoveryConflict `json:"conflicts" doc:"Local closes, reopens, and reruns that PostgreSQL recovery will overwrite"`
}

// SyncRecoverPrepareOutput is the Huma output for POST /api/sync/recover/prepare.
type SyncRecoverPrepareOutput struct {
	Body SyncRecoverPrepareResponse
}

// SyncRecoverRequest binds POST /api/sync/recover to the exact preview shown to the user.
type SyncRecoverRequest struct {
	TargetDatabaseID string `json:"target_database_id" minLength:"1" doc:"PostgreSQL database_id returned by /api/sync/recover/prepare"`
	PreviewDigest    string `json:"preview_digest" minLength:"1" doc:"Preview digest returned by /api/sync/recover/prepare"`
}

// SyncRecoverInput holds query parameters and body for POST /api/sync/recover.
type SyncRecoverInput struct {
	Stream string `query:"stream" doc:"Stream recovery progress as NDJSON when set to 1"`
	Body   SyncRecoverRequest
}

// SyncRecoverClearHoldResponse is returned by POST /api/sync/recover/clear-hold.
type SyncRecoverClearHoldResponse struct {
	Cleared bool `json:"cleared" doc:"Whether a recovery hold was active and has now been cleared"`
}

// SyncRecoverClearHoldOutput is the Huma output for POST /api/sync/recover/clear-hold.
type SyncRecoverClearHoldOutput struct {
	Body SyncRecoverClearHoldResponse
}

// BackfillTokensRequest is the request body for POST /api/tokens/backfill.
type BackfillTokensRequest struct {
	DryRun   bool                         `json:"dry_run,omitempty"`
	Sessions []tokens.SessionUsagePayload `json:"sessions"`
}

// BackfillTokensInput is the request body for POST /api/tokens/backfill.
type BackfillTokensInput struct {
	Body BackfillTokensRequest
}

// BackfillTokensOutput is the response for POST /api/tokens/backfill.
type BackfillTokensOutput struct {
	Body backfill.TokenSummary
}

// StreamEventsInput holds query parameters for GET /api/stream/events.
type StreamEventsInput struct {
	Repo string `query:"repo" doc:"Filter events by repo root path"`
}

// -- GET /api/doctor/agents --

// DoctorAgentsInput holds query parameters for the daemon's agent diagnosis.
type DoctorAgentsInput struct {
	Repo  string   `query:"repo" doc:"Repository root whose .roborev.toml supplies ACP agents, overrides, and hooks"`
	Agent []string `query:"agent,explode" doc:"Agent names to resolve exactly as the daemon would (repeatable)"`
}

// DoctorAgentsOutput is the response for GET /api/doctor/agents. It reports
// agent and hook-tool availability as the daemon process sees it, which can
// differ from a user's shell when the daemon started with a different PATH.
type DoctorAgentsOutput struct {
	Body struct {
		PathEnv         string                `json:"path_env" doc:"PATH environment variable of the daemon process"`
		Agents          []agent.Diagnosis     `json:"agents" doc:"Every agent the daemon knows"`
		Requested       []agent.Diagnosis     `json:"requested" doc:"The requested agent names, resolved by the daemon; unknown names report an error"`
		HookTools       []agent.Diagnosis     `json:"hook_tools" doc:"CLI tools used by configured kata and beads hooks or enabled rubric transport, resolved on the daemon PATH"`
		Panels          []DoctorPanel         `json:"panels" doc:"Review panels selected for this repository, resolved the way the daemon resolves them when queueing a panel review"`
		RubricSetup     *DoctorRubricSetup    `json:"rubric_setup,omitempty" doc:"Rubric archiving diagnosis from the daemon process"`
		KataConnection  *DoctorKataConnection `json:"kata_connection,omitempty" doc:"The daemon's Kata API connection, evaluated for the repository"`
		UsageProvider   *DoctorUsageProvider  `json:"usage_provider,omitempty" doc:"Usage provider and authenticated probe result from the daemon process"`
		PanelsError     string                `json:"panels_error,omitempty" doc:"Why the review experiment configuration could not be applied; panels were not checked"`
		RepoConfigError string                `json:"repo_config_error,omitempty" doc:"Why the repository config could not be loaded; results use global config only"`
	}
}

// DoctorRubricSetup is a secret-free diagnosis of rubric archiving.
type DoctorRubricSetup struct {
	Mode    string `json:"mode" doc:"Resolved rubric archiving mode"`
	State   string `json:"state" doc:"Diagnostic state"`
	Project string `json:"project,omitempty" doc:"Bound Kata project"`
	Error   string `json:"error,omitempty" doc:"Safe binding or health error"`
}

// DoctorKataConnection is the daemon's view of its [integrations.kata]
// connection. It carries no credential and no endpoint.
type DoctorKataConnection struct {
	Enabled          bool   `json:"enabled" doc:"Whether [integrations.kata] is enabled on the daemon"`
	State            string `json:"state" doc:"Connection state: disabled, unreachable, authentication_required, incompatible, project_not_found, or ready"`
	Project          string `json:"project,omitempty" doc:"Project a review hook files into for this repository: its binding, else the default project"`
	DefaultProject   string `json:"default_project,omitempty" doc:"The configured default project"`
	ServerVersion    string `json:"server_version,omitempty" doc:"Kata server version"`
	APISchemaVersion string `json:"api_schema_version,omitempty" doc:"Kata API schema version"`
	Message          string `json:"message" doc:"Plain description of the state"`
	SecurityNote     string `json:"security_note,omitempty" doc:"Reduced security guarantee on this platform, if any"`
}

// DoctorUsageProvider is the daemon's secret-free usage provider diagnosis.
type DoctorUsageProvider struct {
	Provider string `json:"provider" doc:"Selected provider: local_cli, cost_endpoint, or agentsview"`
	URL      string `json:"url,omitempty" doc:"Validated AgentsView base URL, when selected"`
	Error    string `json:"error,omitempty" doc:"Configuration or probe failure; empty means the diagnosis succeeded"`
}

// DoctorPanel is one selected review panel as the daemon would queue it.
type DoctorPanel struct {
	Name       string              `json:"name"`
	UsedFor    []string            `json:"used_for" doc:"Which reviews select this panel: post_commit, manual, or both"`
	Experiment string              `json:"experiment,omitempty" doc:"ID of the review experiment whose experimental arm runs this panel; empty for the default configuration"`
	Error      string              `json:"error,omitempty" doc:"Why queueing this panel would be rejected"`
	Members    []DoctorPanelMember `json:"members"`
	Synthesis  agent.Diagnosis     `json:"synthesis" doc:"The agent that combines member results; its name is empty when the panel has one voting member, because that member's result is passed through"`
}

// DoctorPanelMember is one panel member and the agent queueing selects for it.
type DoctorPanelMember struct {
	Name  string `json:"name"`
	Agent string `json:"agent"`
}

type GoalGateRequest struct {
	RepoPath  string                `json:"repo_path"`
	SpecFile  *string               `json:"spec_file,omitempty"`
	PlanFile  *string               `json:"plan_file,omitempty"`
	Candidate *goalreview.Candidate `json:"candidate,omitempty"`
}

type GoalGateResponse struct {
	Version    int                  `json:"version"`
	Status     string               `json:"status"`
	Mode       string               `json:"mode"`
	Blocked    bool                 `json:"blocked"`
	SnapshotID string               `json:"snapshot_id,omitempty"`
	Findings   []goalreview.Finding `json:"findings"`
	Error      string               `json:"error,omitempty"`
}

// IsSupportedExportReviewsSchemaVersion reports whether GET /api/export/reviews
// and `roborev export reviews` can serve the requested schema version.
func IsSupportedExportReviewsSchemaVersion(version int) bool {
	return slices.Contains(SupportedExportReviewsSchemaVersions(), version)
}

func ParseExportReviewsSchemaVersion(input *ExportReviewsInput) (int, error) {
	if input.schemaVersionMultiple {
		return 0, errors.New("duplicate export schema_version parameter")
	}
	if input.schemaVersionInvalid {
		return 0, fmt.Errorf("invalid export schema_version (supported: %s)", FormatSupportedExportReviewsSchemaVersions())
	}
	raw := string(input.SchemaVersion)
	if !input.schemaVersionPresent && raw == "" {
		return ExportReviewsSchemaVersion, nil
	}
	if raw == "" || strings.TrimSpace(raw) != raw {
		return 0, fmt.Errorf("invalid export schema_version %q (supported: %s)", raw, FormatSupportedExportReviewsSchemaVersions())
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		return 0, fmt.Errorf("invalid export schema_version %q (supported: %s)", raw, FormatSupportedExportReviewsSchemaVersions())
	}
	if !IsSupportedExportReviewsSchemaVersion(v) {
		if v == 1 {
			return 0, fmt.Errorf(
				"unsupported export schema_version %d (supported: %s; schema_version 2 is a backwards-compatible superset of version 1)",
				v, FormatSupportedExportReviewsSchemaVersions(),
			)
		}
		return 0, fmt.Errorf(
			"unsupported export schema_version %d (supported: %s)",
			v, FormatSupportedExportReviewsSchemaVersions(),
		)
	}
	return v, nil
}
