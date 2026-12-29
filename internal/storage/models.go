package storage

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"slices"
	"strings"
	"time"
	"uuid"

	"github.com/danielgtaylor/huma/v2"
	gitrepo "go.kenn.io/kit/git/repo"

	"go.kenn.io/roborev/pkg/structuredreview"
)

type Repo struct {
	ID             int64     `json:"id"`
	RootPath       string    `json:"root_path"`
	Name           string    `json:"name"`
	CreatedAt      time.Time `json:"created_at"`
	IdentitySource string    `json:"-"`
	Identity       string    `json:"identity,omitempty"` // Unique identity for sync (git remote URL, .roborev-id, or local path)
}

type Commit struct {
	ID        int64     `json:"id"`
	RepoID    int64     `json:"repo_id"`
	SHA       string    `json:"sha"`
	Author    string    `json:"author"`
	Subject   string    `json:"subject"`
	Timestamp time.Time `json:"timestamp"`
	CreatedAt time.Time `json:"created_at"`
}

type JobStatus string

const (
	JobStatusQueued   JobStatus = "queued"
	JobStatusRunning  JobStatus = "running"
	JobStatusDone     JobStatus = "done"
	JobStatusFailed   JobStatus = "failed"
	JobStatusCanceled JobStatus = "canceled"
	JobStatusApplied  JobStatus = "applied"
	JobStatusRebased  JobStatus = "rebased"
	JobStatusSkipped  JobStatus = "skipped"
)

// JobStatusNames returns every job status in lifecycle order.
func JobStatusNames() []string {
	return []string{
		string(JobStatusQueued), string(JobStatusRunning), string(JobStatusDone), string(JobStatusFailed),
		string(JobStatusCanceled), string(JobStatusApplied), string(JobStatusRebased), string(JobStatusSkipped),
	}
}

// Valid reports whether s is a known job status.
func (s JobStatus) Valid() bool {
	return slices.Contains(JobStatusNames(), string(s))
}

// JobType classifies what kind of work a review job represents.
const (
	JobTypeReview     = "review"      // Single commit review
	JobTypeGoalReview = "goal_review" // Superpowers intent and open Kata graph review
	JobTypeRange      = "range"       // Commit range review
	JobTypeDirty      = "dirty"       // Uncommitted changes review
	JobTypeTask       = "task"        // Run/analyze/design/custom prompt
	JobTypeInsights   = "insights"    // Historical review insights analysis
	JobTypeCompact    = "compact"     // Consolidated review verification
	JobTypeFix        = "fix"         // Background fix using worktree
	JobTypeClassify   = "classify"    // Routing classifier that decides whether to enqueue a design review
	JobTypeSynthesis  = "synthesis"   // Panel synthesis job: produces the canonical review from member reviews
)

// JobTypeNames returns every job type.
func JobTypeNames() []string {
	return []string{
		JobTypeReview, JobTypeGoalReview, JobTypeRange, JobTypeDirty, JobTypeTask,
		JobTypeInsights, JobTypeCompact, JobTypeFix, JobTypeClassify, JobTypeSynthesis,
	}
}

// Panel roles classify a review_jobs row within a panel run. These values
// must equal the bare string literals used in the panel SQL predicates.
const (
	PanelRoleMember    = "member"
	PanelRoleSynthesis = "synthesis"
)

// Job source values identify daemon-created automation rows.
const (
	JobSourceScheduled           = "scheduled"
	JobSourceRebuttal            = "rebuttal"
	JobSourceAutoDesign          = "auto_design"
	JobSourceAutoDesignDuplicate = "auto_design_duplicate"
	JobSourceCI                  = "ci"
	JobSourceCIBranch            = "ci_branch"
	JobSourceReviewPrompt        = "review_prompt"
	JobSourcePostCommit          = "post_commit"
)

type ReviewJob struct {
	WebURL              string     `json:"web_url,omitempty"`              // Response-only browser link; not persisted.
	OriginalReviewUUID  *uuid.UUID `json:"original_review_uuid,omitempty"` // Response-only rebuttal version token.
	ID                  int64      `json:"id"`
	RepoID              int64      `json:"repo_id"`
	CommitID            *int64     `json:"commit_id,omitempty"`  // nil for ranges
	GitRef              string     `json:"git_ref"`              // SHA or "start..end" for ranges
	Branch              string     `json:"branch,omitempty"`     // Branch name at time of job creation
	CheckLogLabel       string     `json:"-"`                    // Local checker log grouping
	CIBaseBranch        string     `json:"-"`                    // PR base branch for CI jobs; daemon-internal, used only for event/hook branch matching
	SessionID           string     `json:"session_id,omitempty"` // Reused prior session or captured current session ID
	SessionCLI          string     `json:"-"`                    // CLI that created the Gemini-compatible session ID
	ResumeSourceJobUUID *uuid.UUID `json:"resume_source_job_uuid,omitempty"`
	Agent               string     `json:"agent"`
	Model               string     `json:"model,omitempty"`              // Effective model for this run (for opencode: provider/model format)
	Provider            string     `json:"provider,omitempty"`           // Effective provider for this run (e.g., anthropic, openai)
	RequestedModel      string     `json:"requested_model,omitempty"`    // Explicitly requested model; empty means reevaluate on rerun
	RequestedProvider   string     `json:"requested_provider,omitempty"` // Explicitly requested provider; empty means reevaluate on rerun
	Reasoning           string     `json:"reasoning,omitempty"`          // Legacy or exact reasoning level (default: thorough)
	JobType             string     `json:"job_type"`                     // one of the JobType* constants above
	Status              JobStatus  `json:"status"`
	EnqueuedAt          time.Time  `json:"enqueued_at"`
	StartedAt           *time.Time `json:"started_at,omitempty"`
	StartedAtRaw        string     `json:"-"` // Exact persisted value for attempt-scoped writes
	FinishedAt          *time.Time `json:"finished_at,omitempty"`
	WorkerID            string     `json:"worker_id,omitempty"`
	Error               string     `json:"error,omitempty"`
	Prompt              string     `json:"prompt,omitempty"`
	RetryCount          int        `json:"retry_count"`
	DiffContent         *string    `json:"diff_content,omitempty"` // For dirty reviews (uncommitted changes)
	DirtyFiles          []string   `json:"dirty_files,omitempty"`  // Unfiltered dirty file names for prompt metadata
	Agentic             bool       `json:"agentic"`                // Enable agentic mode (allow file edits)
	PromptPrebuilt      bool       `json:"prompt_prebuilt"`        // Prompt was set at enqueue time and should be used as-is
	RubricSHA256        *string    `json:"rubric_sha256,omitempty"`
	ReviewType          string     `json:"review_type,omitempty"`   // Review type (e.g., "security") - changes system prompt
	PatchID             string     `json:"patch_id,omitempty"`      // Stable patch-id for rebase tracking
	OutputPrefix        string     `json:"output_prefix,omitempty"` // Prefix to prepend to review output
	AnalysisType        string     `json:"analysis_type,omitempty"`
	AnalysisFiles       []string   `json:"analysis_files,omitempty"`
	AnalysisCommitSHA   string     `json:"analysis_commit_sha,omitempty"`
	SkipReason          string     `json:"skip_reason,omitempty"`   // Reason a design review was skipped (status=skipped only)
	Source              string     `json:"source,omitempty"`        // Automation source; empty for explicit/user rows
	ParentJobID         *int64     `json:"parent_job_id,omitempty"` // Job being fixed (for fix jobs)
	Patch               *string    `json:"patch,omitempty"`         // Generated diff patch (for completed fix jobs)
	WorktreePath        string     `json:"worktree_path,omitempty"` // Worktree checkout path (empty = use RepoPath)
	CommandLine         string     `json:"command_line,omitempty"`  // Actual agent command line used for this run
	MinSeverity         string     `json:"min_severity,omitempty"`
	// Job-level failover override (F7): when set, the worker prefers these
	// over the workflow-resolved backup agent/model for this job's failover.
	BackupAgent string `json:"backup_agent,omitempty"`
	BackupModel string `json:"backup_model,omitempty"`
	// Set only when review_avoid_author_agent applied to this job. Local-only.
	AuthorAgents     []string `json:"author_agents,omitempty"`      // Agents credited in the reviewed commits' trailers
	SelfReviewReason string   `json:"self_review_reason,omitempty"` // Why one of AuthorAgents reviews its own commits
	// Panel relation (subagent review panels). Synced columns group member
	// + synthesis jobs of one panel run; ClaimBlocked is local-only.
	PanelRunUUID          *uuid.UUID `json:"panel_run_uuid,omitempty"`
	PanelRole             string     `json:"panel_role,omitempty"` // "" (non-panel), "member", or "synthesis"
	PanelName             string     `json:"panel_name,omitempty"`
	PanelMemberName       string     `json:"panel_member_name,omitempty"`
	PanelMemberIndex      int        `json:"panel_member_index,omitempty"`
	PanelMemberConfigJSON string     `json:"panel_member_config_json,omitempty"`
	NonVoting             bool       `json:"non_voting,omitempty"`    // Advisory panel member: excluded from synthesis and verdict
	ClaimBlocked          bool       `json:"claim_blocked,omitempty"` // local-only scheduling gate
	TokenUsage            string     `json:"token_usage,omitempty"`   // JSON blob from agentsview (token consumption)
	// Sync fields
	UUID            *uuid.UUID `json:"uuid,omitempty"`              // Globally unique identifier for sync
	SourceMachineID *uuid.UUID `json:"source_machine_id,omitempty"` // Machine that owns the current attempt
	UpdatedAt       *time.Time `json:"updated_at,omitempty"`        // Last modification time
	SyncedAt        *time.Time `json:"synced_at,omitempty"`         // Last sync time

	// Joined fields for convenience
	RepoPath      string  `json:"repo_path,omitempty"`
	RepoName      string  `json:"repo_name,omitempty"`
	CommitSubject string  `json:"commit_subject,omitempty"` // empty for ranges
	Closed        *bool   `json:"closed,omitempty"`         // nil if no review yet
	Verdict       *string `json:"verdict,omitempty"`        // P/F parsed from review output
	// PanelSummary is the member breakdown for a synthesis (parent) row,
	// attached by the listing handler for collapsed panel display. Nil for
	// non-panel jobs and member rows.
	PanelSummary  *PanelSummary          `json:"panel_summary,omitempty"`
	FindingCounts *FindingCounts         `json:"finding_counts,omitempty"`
	Experiments   []ExperimentAssignment `json:"experiments,omitempty"`
	// FrozenExperimentPlan is loaded only while a worker executes this job.
	// The assignment JSON remains the persisted source of truth.
	FrozenExperimentPlan *ExperimentAssignmentInput `json:"-"`

	// ReusableSessionTarget is a joined, non-serialized SHA used only by
	// session-reuse candidate validation. Dirty jobs keep GitRef="dirty" and
	// carry their base HEAD through this field.
	ReusableSessionTarget string `json:"-"`

	// SortKey holds the values ListJobs ordered this row by, before its ID.
	// A caller resumes the listing after the last row with JobSortPosition.
	SortKey []any `json:"-"`

	BudgetRoutingLocked       bool   `json:"-"` // Local retry/failover scheduling guard
	BudgetOriginalAgent       string `json:"-"` // Reviewer before budget substitution or failover to the author
	BudgetOriginalBackupAgent string `json:"-"`
	BudgetOriginalBackupModel string `json:"-"`
}

// IsSelfReview reports whether the job's agent also wrote the reviewed commits.
// It is known only for jobs that review_avoid_author_agent applied to.
func (j ReviewJob) IsSelfReview() bool {
	return slices.Contains(j.AuthorAgents, j.Agent)
}

// HookBranch returns the branch used for event and hook matching. CI jobs use
// the PR base branch; other jobs use the branch under review.
func (j ReviewJob) HookBranch() string {
	if j.CIBaseBranch != "" {
		return j.CIBaseBranch
	}
	return j.Branch
}

// IsCIReview returns true if this job was enqueued by the CI poller:
// PR jobs are tagged Source=ci by CreateCIPanelRun and record the PR base
// branch; default-branch commit jobs use Source=ci_branch. Any marker counts
// so older rows without ci_base_branch are still recognized as CI.
func (j ReviewJob) IsCIReview() bool {
	return j.Source == JobSourceCI || j.Source == JobSourceCIBranch || j.CIBaseBranch != ""
}

// IsDirtyJob returns true if this is a dirty review (uncommitted changes).
func (j ReviewJob) IsDirtyJob() bool {
	if j.JobType != "" {
		return j.JobType == JobTypeDirty
	}
	// Fallback heuristic for jobs without job_type (e.g., from old sync data)
	return j.DiffContent != nil || j.GitRef == "dirty"
}

// CommitIDValue returns the commit ID as a plain int64 (0 if nil).
func (j ReviewJob) CommitIDValue() int64 {
	if j.CommitID != nil {
		return *j.CommitID
	}
	return 0
}

// IsTaskJob returns true if this is a task job (run, analyze, custom label) rather than
// a commit review or dirty review. Task jobs have pre-stored prompts and no verdicts.
// Compact jobs are not considered task jobs since they produce P/F verdicts.
func (j ReviewJob) IsTaskJob() bool {
	if j.JobType != "" {
		return j.JobType == JobTypeTask || j.JobType == JobTypeInsights
	}
	// Fallback heuristic for jobs without job_type (e.g., from old sync data)
	if j.CommitID != nil {
		return false
	}
	if j.DiffContent != nil {
		return false
	}
	if j.GitRef == "dirty" {
		return false
	}
	if strings.Contains(j.GitRef, "..") {
		return false
	}
	if j.GitRef == "" {
		return false
	}
	return true
}

// UsesStoredPrompt returns true if this job type uses a pre-stored prompt
// (goal review, task, insights, compact, or fix). These jobs capture their prompt
// at enqueue time instead of constructing it from Git data in the worker.
func (j ReviewJob) UsesStoredPrompt() bool {
	return j.IsGoalReviewJob() || j.JobType == JobTypeTask ||
		j.JobType == JobTypeInsights ||
		j.JobType == JobTypeCompact ||
		j.JobType == JobTypeFix
}

// IsReviewJob returns true for code reviews (single commit, range, or dirty)
// and goal reviews, rather than task, insights, compact, or fix jobs.
// The legacy fallback uses positive review
// signals (CommitID, dirty ref, range ref) to avoid misclassifying
// old stored-prompt jobs that happen to have a GitRef.
func (j ReviewJob) IsReviewJob() bool {
	if j.JobType != "" {
		return j.IsGoalReviewJob() || j.JobType == JobTypeReview ||
			j.JobType == JobTypeRange ||
			j.JobType == JobTypeDirty
	}
	// Positive heuristic for legacy jobs without job_type:
	// a review has a commit, is dirty, or is a range.
	if j.CommitID != nil {
		return true
	}
	if j.GitRef == "dirty" || j.DiffContent != nil {
		return true
	}
	if strings.Contains(j.GitRef, "..") {
		return true
	}
	return false
}

// IsReadableReview reports whether this job produces review findings for a reader.
func (j ReviewJob) IsReadableReview() bool {
	return j.IsReviewJob() || j.IsSynthesisJob() || j.JobType == JobTypeCompact
}

// IsGoalReviewJob reports whether this job reviews intent artifacts and Kata.
func (j ReviewJob) IsGoalReviewJob() bool {
	return j.JobType == JobTypeGoalReview
}

// IsFixJob returns true if this is a background fix job.
func (j ReviewJob) IsFixJob() bool {
	return j.JobType == JobTypeFix
}

// IsSynthesisJob returns true if this is a panel synthesis (parent) job.
// A synthesis job carries the canonical, verdict-parseable review for a
// panel run. It is neither a git-prompt job (review/range/dirty) nor a
// stored-prompt job (task/compact/fix) — it has its own worker path.
func (j ReviewJob) IsSynthesisJob() bool {
	return j.JobType == JobTypeSynthesis
}

// NonVotingBanner opens every non-voting member review so a reader sees at
// once that the result is advisory and did not shape the panel verdict. It is
// composed when the review is loaded, from the job's synced non_voting column,
// so it renders the same on every machine.
const NonVotingBanner = "> **Non-voting reviewer.** This review is advisory only: " +
	"it was excluded from panel synthesis and did not affect the verdict.\n\n"

// LegacyCommentLookupTarget returns the legacy commit-comment lookup key for
// this job. Include single-commit panels. Dirty jobs may carry a
// base HEAD commit_id for session reuse, but that base is not the reviewed
// subject and must not pull commit-scoped comments into dirty-review prompts.
func (j ReviewJob) LegacyCommentLookupTarget() (commitID int64, fallbackSHA string) {
	if j.IsDirtyJob() || strings.Contains(j.GitRef, "..") ||
		j.UsesStoredPrompt() || (j.IsSynthesisJob() && j.GitRef == "dirty") {
		return 0, ""
	}
	if j.CommitID != nil {
		return *j.CommitID, ""
	}
	if gitrepo.LooksLikeSHA(j.GitRef) {
		return 0, j.GitRef
	}
	return 0, ""
}

// HasViewableOutput returns true if this job has completed and its review/patch
// can be viewed. This covers done, applied, and rebased terminal states.
func (j ReviewJob) HasViewableOutput() bool {
	return j.Status == JobStatusDone || j.Status == JobStatusApplied || j.Status == JobStatusRebased
}

// JobWithReview pairs a job with its review for batch operations
type JobWithReview struct {
	Job    ReviewJob `json:"job"`
	Review *Review   `json:"review,omitempty"`
}

// StructuredOutput is the schema-constrained JSON object returned by a custom
// review. Its schema keeps arbitrary nested values available to generated API
// clients instead of reducing them to empty structs.
type StructuredOutput map[string]any

// StructuredReviewSchemaVersion is the version stored in schema-constrained
// review documents. Writers reject documents with any other version.
const StructuredReviewSchemaVersion = structuredreview.SchemaVersion

func (StructuredOutput) Schema(huma.Registry) *huma.Schema {
	return &huma.Schema{
		Type:                 huma.TypeObject,
		AdditionalProperties: true,
	}
}

type Review struct {
	WebURL    string    `json:"web_url,omitempty"` // Response-only browser link; not persisted.
	ID        int64     `json:"id"`
	JobID     int64     `json:"job_id"`
	Agent     string    `json:"agent"`
	Prompt    string    `json:"prompt"`
	Output    string    `json:"output"`
	CreatedAt time.Time `json:"created_at"`
	Closed    bool      `json:"closed"`

	// Sync fields
	UUID               *uuid.UUID `json:"uuid,omitempty"`                  // Globally unique identifier for sync
	UpdatedAt          *time.Time `json:"updated_at,omitempty"`            // Last modification time
	UpdatedByMachineID *uuid.UUID `json:"updated_by_machine_id,omitempty"` // Machine that last modified this review
	SyncedAt           *time.Time `json:"synced_at,omitempty"`             // Last sync time

	// Stored verdict: 1=pass, 0=fail, NULL=legacy (not yet backfilled)
	VerdictBool      *int                `json:"verdict_bool,omitempty"`
	StructuredOutput StructuredOutput    `json:"structured_output,omitempty"`
	FileCoverage     *ReviewFileCoverage `json:"file_coverage,omitempty"`

	// Joined fields
	Job *ReviewJob `json:"job,omitempty"`
}

// FoldedOutput returns a compact display without changing the stored review.
func (r Review) FoldedOutput() (string, bool) {
	if r.Job == nil || r.StructuredOutput == nil {
		return r.Output, false
	}
	raw, err := json.Marshal(r.StructuredOutput)
	if err != nil {
		return r.Output, false
	}
	doc, err := structuredreview.Decode(raw)
	if err != nil {
		return r.Output, false
	}
	full, folded := doc.Markdown(r.Job.MinSeverity), doc.FoldedMarkdown(r.Job.MinSeverity)
	if full == folded || !strings.HasSuffix(r.Output, full) {
		return r.Output, false
	}
	return strings.TrimSuffix(r.Output, full) + folded, true
}

type Response struct {
	ID        int64     `json:"id"`
	CommitID  *int64    `json:"commit_id,omitempty"` // For commit-based responses (legacy)
	JobID     *int64    `json:"job_id,omitempty"`    // For job/review-based responses
	Responder string    `json:"responder"`
	Response  string    `json:"response"`
	Source    string    `json:"source,omitempty"`
	CreatedAt time.Time `json:"created_at"`

	// Sync fields
	UUID            *uuid.UUID `json:"uuid,omitempty"`              // Globally unique identifier for sync
	SourceMachineID *uuid.UUID `json:"source_machine_id,omitempty"` // Machine that created this response
	SyncedAt        *time.Time `json:"synced_at,omitempty"`         // Last sync time
}

// CompareResponses orders responses by creation time and stable sync identity,
// falling back to the database-local ID only when UUIDs do not distinguish them.
func CompareResponses(left Response, right Response) int {
	if comparison := left.CreatedAt.Compare(right.CreatedAt); comparison != 0 {
		return comparison
	}
	leftHasUUID := left.UUID != nil
	rightHasUUID := right.UUID != nil
	if leftHasUUID != rightHasUUID {
		if leftHasUUID {
			return -1
		}
		return 1
	}
	if leftHasUUID {
		if comparison := strings.Compare(left.UUID.String(), right.UUID.String()); comparison != 0 {
			return comparison
		}
	}
	if left.ID < right.ID {
		return -1
	}
	if left.ID > right.ID {
		return 1
	}
	return 0
}

// SearchReviewSource is the allowlisted canonical data used to derive one
// review search document. It deliberately excludes prompts, diffs, patches,
// logs, paths, remote identities, and token data.
type SearchReviewSource struct {
	ReviewID int64
	JobID    int64
	RepoID   int64

	ReviewUUID string
	JobUUID    string

	RepoName string
	Branch   string

	GitRef    string
	CommitSHA string

	CommitSubject string

	ReviewType string
	PanelRole  string

	PanelRunUUID string

	Agent   string
	Verdict string

	Closed     bool
	FinishedAt time.Time

	Output           string
	StructuredOutput StructuredOutput
	Responses        []Response
}

// AutoDesignStatus carries per-outcome counters for the automatic
// design-review router. Only emitted when the feature is effectively
// enabled for at least one repo on the daemon.
type AutoDesignStatus struct {
	Enabled             bool  `json:"enabled"`
	TriggeredHeuristic  int64 `json:"triggered_heuristic"`
	SkippedHeuristic    int64 `json:"skipped_heuristic"`
	TriggeredClassifier int64 `json:"triggered_classifier"`
	SkippedClassifier   int64 `json:"skipped_classifier"`
	ClassifierFailed    int64 `json:"classifier_failed"`
}

type DaemonStatus struct {
	ActiveSnoozes        []AgentHookSnooze `json:"active_snoozes"`
	Version              string            `json:"version"`
	QueuedJobs           int               `json:"queued_jobs"`
	RunningJobs          int               `json:"running_jobs"`
	CompletedJobs        int               `json:"completed_jobs"`
	FailedJobs           int               `json:"failed_jobs"`
	CanceledJobs         int               `json:"canceled_jobs"`
	AppliedJobs          int               `json:"applied_jobs"`
	RebasedJobs          int               `json:"rebased_jobs"`
	SkippedJobs          int               `json:"skipped_jobs"`
	ActiveWorkers        int               `json:"active_workers"`
	MaxWorkers           int               `json:"max_workers"`
	QueuePaused          bool              `json:"queue_paused"`
	UpdateDraining       bool              `json:"update_draining"`
	UpdateDrainPolicy    string            `json:"update_drain_policy,omitempty"`
	UpdateDrainExpiresAt string            `json:"update_drain_expires_at,omitempty"`
	Network              string            `json:"network,omitempty"`
	Address              string            `json:"address,omitempty"`
	Port                 int               `json:"port,omitempty,omitzero"`
	MachineID            *uuid.UUID        `json:"machine_id,omitempty"`            // Local machine ID for remote job detection
	ConfigReloadedAt     string            `json:"config_reloaded_at,omitempty"`    // Last config reload timestamp (RFC3339Nano)
	ConfigReloadCounter  uint64            `json:"config_reload_counter,omitempty"` // Monotonic reload counter (for sub-second detection)
	WebCapabilities      []string          `json:"web_capabilities"`
	// ReviewAgentsAvailable reports whether a manual review can run.
	ReviewAgentsAvailable bool `json:"review_agents_available"`
	// AutomaticReviewAgentsAvailable reports whether an automatic (post-commit)
	// review can run for eligible repositories, or with the global config when
	// none exist.
	AutomaticReviewAgentsAvailable bool `json:"automatic_review_agents_available"`
	// ReviewAgentsChecking is set while the first agent check is running, when
	// neither kind of review is known to run or to be blocked.
	ReviewAgentsChecking bool `json:"review_agents_checking,omitempty"`
	// ReviewAgentSignIn is the instruction for signing in when a signed-out
	// review agent keeps manual reviews from running.
	ReviewAgentSignIn string `json:"review_agent_sign_in,omitempty"`
	// AutomaticReviewAgent names the single agent selected for automatic reviews.
	AutomaticReviewAgent string `json:"automatic_review_agent,omitempty"`
	// AutomaticReviewAgentSignIn is the same for automatic reviews.
	AutomaticReviewAgentSignIn string `json:"automatic_review_agent_sign_in,omitempty"`

	AutoDesign *AutoDesignStatus `json:"auto_design,omitempty"` // Auto design review counters; nil when disabled everywhere
}

// HealthStatus represents the overall daemon health
type HealthStatus struct {
	Healthy      bool              `json:"healthy"`
	Ready        bool              `json:"ready" doc:"Daemon can process work; CI review failures remain unhealthy while recovery runs"`
	Uptime       string            `json:"uptime"`
	Version      string            `json:"version"`
	Components   []ComponentHealth `json:"components"`
	RecentErrors []ErrorEntry      `json:"recent_errors"`
	ErrorCount   int               `json:"error_count_24h"`
	Search       *SearchHealth     `json:"search,omitempty"`
}

// SearchHealth is a compact, sanitized snapshot of search reconciliation.
type SearchHealth struct {
	Credential           string     `json:"credential,omitempty" enum:"missing,rejected,ok" doc:"Embedding credential availability; ok means a key resolved, not provider acceptance"`
	CredentialSource     string     `json:"credential_source,omitempty" doc:"Credential source (inline, env:NAME, or file:path), never its value"`
	CredentialReason     string     `json:"credential_reason,omitempty" doc:"Sanitized reason semantic search is unavailable because of credentials"`
	Indexed              int64      `json:"indexed"`
	MirrorComplete       bool       `json:"mirror_complete"`
	MirrorBacklog        *int64     `json:"mirror_backlog,omitempty"`
	EmbeddingsConfigured bool       `json:"embeddings_configured"`
	Embedded             int64      `json:"embedded"`
	Skipped              int64      `json:"skipped"`
	EmbeddingBacklog     int64      `json:"embedding_backlog"`
	VectorState          string     `json:"vector_state"`
	ActiveGeneration     string     `json:"active_generation,omitempty"`
	LastSuccessAt        *time.Time `json:"last_success_at,omitempty"`
	LastProgressAt       *time.Time `json:"last_progress_at,omitempty"`
	RatePerSecond        *float64   `json:"rate_per_second,omitempty"`
	ETASeconds           *int64     `json:"eta_seconds,omitempty"`
	LastError            string     `json:"last_error,omitempty"`
	LastErrorStatus      int        `json:"last_error_status,omitempty"`
}

// ComponentHealth represents the health of a single component
type ComponentHealth struct {
	Name     string             `json:"name"`
	Healthy  bool               `json:"healthy"`
	Message  string             `json:"message,omitempty"`
	Recovery *ComponentRecovery `json:"recovery,omitempty"`
}

// ComponentRecovery describes current retry work, not a successful health check.
type ComponentRecovery struct {
	ObservedAt time.Time `json:"observed_at"`
	Deadline   time.Time `json:"deadline"`
}

// ErrorEntry represents a single error log entry (mirrors daemon.ErrorEntry for API)
type ErrorEntry struct {
	Timestamp time.Time `json:"ts"`
	Level     string    `json:"level"`
	Component string    `json:"component"`
	Message   string    `json:"message"`
	JobID     int64     `json:"job_id,omitempty"`
}

// RubricID formats the review type and digest prefix for display. It returns
// empty unless the digest is 64 lowercase hex characters, the SHA-256 form.
func RubricID(reviewType string, digest *string) string {
	if digest == nil || len(*digest) != 64 || strings.Trim(*digest, "0123456789abcdef") != "" || reviewType == "" {
		return ""
	}
	return reviewType + "@" + (*digest)[:16]
}

// BatchReviewResult holds the output of a single review job within a panel run.
type BatchReviewResult struct {
	JobID                 int64          `json:"job_id"`
	Agent                 string         `json:"agent"`
	ReviewType            string         `json:"review_type"`
	PanelMemberName       string         `json:"panel_member_name,omitempty"`
	Output                string         `json:"output"`
	VerdictBool           *int           `json:"verdict_bool,omitempty"`
	StructuredOutput      jsontext.Value `json:"structured_output,omitempty"`
	MinSeverity           string         `json:"min_severity,omitempty"`
	Status                string         `json:"status"` // "done", "failed", "skipped", etc.
	Error                 string         `json:"error"`
	SkipReason            string         `json:"skip_reason,omitempty"`
	PanelMemberConfigJSON string         `json:"panel_member_config_json,omitempty"`
	StartedAt             string         `json:"started_at,omitempty"`
	FinishedAt            string         `json:"finished_at,omitempty"`
	TokenUsage            string         `json:"token_usage,omitempty"`
}
