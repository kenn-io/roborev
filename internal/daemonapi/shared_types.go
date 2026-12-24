package daemonapi

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"math"
	"runtime"
	"strconv"
	"strings"
	"time"
	"uuid"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/git"
	"go.kenn.io/roborev/internal/kata"
	"go.kenn.io/roborev/internal/storage"
)

// ActivityEntry represents a single activity log entry
type ActivityEntry struct {
	Timestamp time.Time         `json:"ts"`
	Event     string            `json:"event"`
	Component string            `json:"component"`
	Message   string            `json:"message"`
	Details   map[string]string `json:"details,omitempty"`
}

// Event represents a review event that can be broadcast
type Event struct {
	RubricSHA256      *string    `json:"rubric_sha256,omitempty"`
	ReviewType        string     `json:"review_type,omitempty"`
	Type              string     `json:"type"`
	TS                time.Time  `json:"ts"`
	JobID             int64      `json:"job_id"`
	JobUUID           *uuid.UUID `json:"job_uuid,omitempty"`
	Repo              string     `json:"repo"`
	RepoName          string     `json:"repo_name"`
	SHA               string     `json:"sha"`
	Branch            string     `json:"branch,omitempty"`
	Source            string     `json:"source,omitempty"`     // Job source; empty for explicit reviews
	PanelRole         string     `json:"panel_role,omitempty"` // "member" or "synthesis" for panel jobs
	Agent             string     `json:"agent,omitempty"`
	Verdict           string     `json:"verdict,omitempty"`
	Findings          string     `json:"findings,omitempty"`
	Error             string     `json:"error,omitempty"`
	WorktreePath      string     `json:"worktree_path,omitempty"`
	SuppressRepoHooks bool       `json:"-"`
	SuppressHooks     bool       `json:"-"`
	StreamOnly        bool       `json:"-"`
	RepoID            int64      `json:"-"`
	// PanelFailureSummary marks a panel failure that no synthesis agent caused.
	// It lets Kata and Beads hooks receive the event despite SuppressHooks: they skip
	// reviewer events, so it is their one issue for the panel, while other
	// hooks and alerts already saw the reviewers' own failures.
	PanelFailureSummary bool `json:"-"`
}

// MarshalJSON converts an Event to JSON for streaming
func (e Event) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Type         string     `json:"type"`
		TS           string     `json:"ts"`
		JobID        int64      `json:"job_id"`
		JobUUID      *uuid.UUID `json:"job_uuid,omitempty"`
		Repo         string     `json:"repo"`
		RepoName     string     `json:"repo_name"`
		SHA          string     `json:"sha"`
		Branch       string     `json:"branch,omitempty"`
		Source       string     `json:"source,omitempty"`
		PanelRole    string     `json:"panel_role,omitempty"`
		Agent        string     `json:"agent,omitempty"`
		ReviewType   string     `json:"review_type,omitempty"`
		RubricSHA256 *string    `json:"rubric_sha256,omitempty"`
		Verdict      string     `json:"verdict,omitempty"`
		Findings     string     `json:"findings,omitempty"`
		Error        string     `json:"error,omitempty"`
		WorktreePath string     `json:"worktree_path,omitempty"`
	}{
		Type:         e.Type,
		TS:           e.TS.UTC().Format(time.RFC3339),
		JobID:        e.JobID,
		JobUUID:      e.JobUUID,
		Repo:         e.Repo,
		RepoName:     e.RepoName,
		SHA:          e.SHA,
		Branch:       e.Branch,
		Source:       e.Source,
		PanelRole:    e.PanelRole,
		Agent:        e.Agent,
		ReviewType:   e.ReviewType,
		RubricSHA256: e.RubricSHA256,
		Verdict:      e.Verdict,
		Findings:     e.Findings,
		Error:        e.Error,
		WorktreePath: e.WorktreePath,
	})
}

type WebSessionCapabilities struct {
	CancelAnyJob    bool `json:"cancel_any_job"`
	CancelReviewJob bool `json:"cancel_review_job"`
	RerunJob        bool `json:"rerun_job"`
	EditSettings    bool `json:"edit_settings"`
}

type WebSessionCredentials struct {
	Session      string                 `json:"session"`
	CSRF         string                 `json:"csrf"`
	ExpiresAt    time.Time              `json:"expires_at"`
	Capabilities WebSessionCapabilities `json:"capabilities"`
}

const WebCSRFHeader = "X-Roborev-CSRF"

const WebSessionHeader = "X-Roborev-Web-Session"

type KataCommentRequest struct {
	JobID    int64   `json:"job_id,omitempty" doc:"Local roborev job ID"`
	Issue    string  `json:"issue,omitempty" doc:"Explicit Kata issue reference (project#short, short ID, or UID)"`
	Workdir  string  `json:"workdir,omitempty" doc:"Optional working directory for resolving a bare Kata short ID"`
	Target   string  `json:"target" doc:"1-based finding number, exact comment UID, or exact c:<handle>"`
	Kind     string  `json:"kind" doc:"Reply kind: reply, confirm, refute, or supersede"`
	Reason   *string `json:"reason,omitempty" doc:"Optional refute classification: false-positive, spurious, or risk-accepted"`
	Teammate string  `json:"teammate,omitempty" doc:"Optional teammate handle overriding [integrations.kata].teammate"`
	Body     string  `json:"body" doc:"Reply message or evidence"`
	Force    bool    `json:"force,omitempty" doc:"Allow a duplicate reply kind from the same actor and teammate"`
}

type KataCommentResponse struct {
	IssueUID   string `json:"issue_uid"`
	IssueRef   string `json:"issue_ref,omitempty"`
	Project    string `json:"project,omitempty"`
	CommentUID string `json:"comment_uid"`
	Author     string `json:"author"`
	Teammate   string `json:"teammate,omitempty"`
	Kind       string `json:"kind"`
	Reason     string `json:"reason,omitempty"`
	ReplyToUID string `json:"reply_to_uid"`
	Changed    bool   `json:"changed"`
}

// KataDiscussionResponse is the response payload for GET /api/kata/discussion
// and POST /api/kata/publish.
type KataDiscussionResponse struct {
	State           string              `json:"state"` // not_published, partial, complete, deleted, issue
	Expired         bool                `json:"expired,omitempty"`
	Policy          string              `json:"policy,omitempty"`
	JobID           int64               `json:"job_id,omitempty"`
	ReviewUUID      *uuid.UUID          `json:"review_uuid,omitempty"`
	Project         string              `json:"project,omitempty"`
	IssueUID        string              `json:"issue_uid,omitempty"`
	IssueShortID    string              `json:"issue_short_id,omitempty"`
	IssueStatus     string              `json:"issue_status,omitempty"`
	IssueTitle      string              `json:"issue_title,omitempty"`
	Roots           []kata.FindingRoot  `json:"roots"`
	GeneralComments []kata.FindingReply `json:"general_comments,omitempty"`
	Message         string              `json:"message,omitempty"`
	PromptText      string              `json:"prompt_text,omitempty"`
}

type KataPublishRequest struct {
	JobID int64 `json:"job_id" doc:"Local roborev job ID to publish or resume"`
}

type ConvertLegacyReviewsInput struct {
	Body struct {
		LegacyMaintenanceTarget
		DryRun bool `json:"dry_run"`
	}
}

type ImportLegacyReviewInput struct {
	Body struct {
		LegacyMaintenanceTarget
		ID       int64          `json:"id,omitempty"`
		UUID     uuid.UUID      `json:"uuid,omitzero"`
		Document jsontext.Value `json:"document"`
	}
}

// LegacyMaintenanceTarget selects the daemon database or a PostgreSQL archive.
// DB only verifies the daemon's database identity; it never opens another file.
type LegacyMaintenanceTarget struct {
	DB          string `json:"db,omitempty"`
	PostgresURL string `json:"postgres_url,omitempty"`
}

// OutputLine represents a single line of normalized output
type OutputLine struct {
	Timestamp time.Time `json:"ts"`
	Text      string    `json:"text"`
	Type      string    `json:"line_type"` // "text", "tool", "thinking", "error"
}

type PostCommitScheduleRequest struct {
	RepoPath string `json:"repo_path" minLength:"1"`
	Branch   string `json:"branch" minLength:"1"`
	Head     string `json:"head" minLength:"1"`
}

// RebuttalRequest selects a finding and supplies context for its original agent.
type RebuttalRequest struct {
	JobID     int64  `json:"job_id"`
	Finding   string `json:"finding"`
	Comment   string `json:"comment"`
	Commenter string `json:"commenter"`
}

type ReleaseNotesResponse struct {
	Releases  []storage.ReleaseNote `json:"releases"`
	FetchedAt time.Time             `json:"fetched_at"`
	Stale     bool                  `json:"stale"`
}

// SuppliedReviewSettings replaces repository review policy for review_prompt.
// Empty values are authoritative; the daemon still owns credentials and runtime controls.
type SuppliedReviewSettings struct {
	Tools           *config.ReviewToolPolicy `json:"tools,omitempty"`
	BinaryEvidence  bool                     `json:"binary_evidence,omitempty"`
	ExcludePatterns []string                 `json:"exclude_patterns,omitempty"`
	BackupAgent     string                   `json:"backup_agent,omitempty"`
	BackupModel     string                   `json:"backup_model,omitempty"`
}

// ErrUpdateDrainActive is returned by InterruptShutdown while an update drain
// waits for running jobs.
var ErrUpdateDrainActive = errors.New("an update drain is active")

// ExportReviewsSchemaVersion is the current wire schema version for
// GET /api/export/reviews and `roborev export reviews`. Within a schema
// version, wire changes are strictly additive: existing fields are never
// removed, renamed, or changed in type or nullability, and consumers must
// ignore unknown fields. Breaking changes bump this version while keeping
// previously supported versions selectable via schema_version.
//
// Version 2 added `document` on reviews and subagents plus `closed` and
// `updated_at` on top-level reviews, and emits structured `document`
// objects in document version 3 (or version 0 for historical unstructured
// Markdown reviews). Breaking changes to nested `document` require a new
// export schema_version while keeping v2 serving document version 3.
// When bumping this constant, also update the OpenAPI doc string in
// internal/daemonapi/types.go, docs/commands.md, and regenerate clients.
// The CI metrics and CI cost documents version separately.
const ExportReviewsSchemaVersion = 2

// FormatSupportedExportReviewsSchemaVersions formats the supported export
// schema versions for CLI help and error messages.
func FormatSupportedExportReviewsSchemaVersions() string {
	versions := SupportedExportReviewsSchemaVersions()
	parts := make([]string, len(versions))
	for i, v := range versions {
		parts[i] = strconv.Itoa(v)
	}
	return strings.Join(parts, ", ")
}

// ParseReportDuration parses a positive report lookback in hours, days, or weeks.
func ParseReportDuration(s string) (time.Duration, error) {
	if len(s) < 2 {
		return 0, fmt.Errorf("duration too short: %s", s)
	}
	unit := s[len(s)-1]
	val, err := strconv.Atoi(s[:len(s)-1])
	if err != nil {
		return 0, fmt.Errorf("invalid duration number: %s", s)
	}
	if val <= 0 {
		return 0, fmt.Errorf("duration must be positive: %s", s)
	}
	var scale time.Duration
	switch unit {
	case 'h':
		scale = time.Hour
	case 'd':
		scale = 24 * time.Hour
	case 'w':
		scale = 7 * 24 * time.Hour
	default:
		return 0, fmt.Errorf("unknown duration unit: %c (use h, d, or w)", unit)
	}
	if time.Duration(val) > math.MaxInt64/scale {
		return 0, fmt.Errorf("duration too large: %s", s)
	}
	return time.Duration(val) * scale, nil
}

// SupportedExportReviewsSchemaVersions returns the export schema versions
// served by GET /api/export/reviews and `roborev export reviews`.
func SupportedExportReviewsSchemaVersions() []int {
	return []int{ExportReviewsSchemaVersion}
}

var ShutdownCleanupRetryInterval = 200 * time.Millisecond

var ShutdownCleanupTimeout = 35 * time.Second

// TelemetryAgentCallPath accepts core-only notifications; the daemon owns the count.
const TelemetryAgentCallPath = "/api/telemetry/agent-call"

// TelemetryEventsPath is the core-listener route the web UI, the TUI and the CLI post product events to.
const TelemetryEventsPath = "/api/telemetry/events"

// ShellEscape quotes a value for safe interpolation into a shell command.
// Wraps in single quotes on all platforms, with embedded single quotes escaped.
// On Windows (PowerShell), a doubled single-quote escapes a literal one. On Unix, uses the quote-break-quote idiom.
func ShellEscape(s string) string {
	if runtime.GOOS == "windows" {
		// PowerShell single-quoted strings: only escape is '' for literal '.
		if s == "" {
			return "''"
		}
		return "'" + strings.ReplaceAll(s, "'", "''") + "'"
	}
	if s == "" {
		return "''"
	}
	return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'"
}

// GoalReviewConfigRepoPath selects the policy for a captured goal review.
// Watcher jobs use the registered main checkout; explicit requests use their
// checkout while it still exists.
func GoalReviewConfigRepoPath(job *storage.ReviewJob) string {
	if job.Source != "goal_watch" {
		if root := ValidatedWorktreePath(job.WorktreePath, job.RepoPath); root != "" {
			return root
		}
	}
	return job.RepoPath
}

func ValidatedWorktreePath(worktreePath, repoPath string) string {
	if worktreePath == "" {
		return ""
	}
	if !git.ValidateWorktreeForRepo(worktreePath, repoPath) {
		return ""
	}
	return worktreePath
}
