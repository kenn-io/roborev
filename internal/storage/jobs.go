package storage

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	stdjson "encoding/json"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
	"uuid"

	"go.kenn.io/kit/search/textmatch"
	"go.kenn.io/kit/textcut"

	"go.kenn.io/roborev/pkg/structuredreview"
)

// preservePrebuiltRubricSQL keeps the digest tied to an immutable CI prompt.
const preservePrebuiltRubricSQL = `CASE WHEN source IN ('` + JobSourceCI + `', '` + JobSourceCIBranch + `') AND prompt_prebuilt = 1 THEN rubric_sha256 ELSE NULL END`

// SQLite evaluates both assignments against the attempt being discarded.
var resetAgentInvocationSQL = `attempt_dropped = CASE WHEN ` +
	strings.ReplaceAll(agentRan, "j.", "") +
	` THEN 1 ELSE attempt_dropped END, agent_invoked = 0`

// preciseTimestampLayout is a fixed-width timestamp layout used for the
// retry_not_before column, attempt boundaries (started_at), and finished_at.
// Two reasons it differs from RFC3339Nano:
//   - The 9-digit padded fractional seconds avoid the RFC3339Nano quirk
//     of stripping trailing zeros (".5" vs ".500000000"), which would
//     break lexicographic SQL comparison around fractional widths.
//   - Callers must format in UTC (see preciseTimestampAt). Mixing local
//     offsets would break comparison during DST fall-back, where the
//     same local clock time repeats with different UTC offsets.
const preciseTimestampLayout = "2006-01-02T15:04:05.000000000Z07:00"

// preciseTimestampAt keeps retry boundaries ordered and attempt boundaries
// distinct even when two attempts start within the same second. finished_at
// uses it too, so a job's elapsed time keeps the sub-second precision of its
// start, and the elapsed sort measures a job the same way before and after it
// finishes. Always normalizes to UTC so DST fall-back can't produce two
// ordered-differently-but-equal local strings.
func preciseTimestampAt(t time.Time) string {
	return t.UTC().Format(preciseTimestampLayout)
}

// parseSQLiteTime parses a time string from SQLite which may be in different formats.
// Handles RFC3339 (what we write), SQLite datetime('now') format, and timezone variants.
// Returns zero time for empty strings. Logs a warning for non-empty unrecognized formats
// to surface driver/schema issues instead of silently producing zero times.
func parseSQLiteTime(s string) time.Time {
	if s == "" {
		return time.Time{}
	}
	// Try RFC3339 first (what we write for started_at, finished_at)
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t
	}
	// Try SQLite datetime format (from datetime('now'))
	if t, err := time.Parse(sqliteTimestampLayout, s); err == nil {
		return t
	}
	// Try with timezone
	if t, err := time.Parse("2006-01-02T15:04:05Z07:00", s); err == nil {
		return t
	}
	log.Printf("storage: warning: unrecognized time format %q", s)
	return time.Time{}
}

// EnqueueOpts contains options for creating any type of review job.
// The job type is inferred from which fields are set (in priority order):
//   - Prompt != "" → "task" (custom prompt job)
//   - DiffContent != "" or DirtyFiles != empty → "dirty" (uncommitted changes)
//   - CommitID > 0 → "review" (single commit)
//   - otherwise → "range" (commit range)
type EnqueueOpts struct {
	RepoID              int64
	CommitID            int64  // >0 for single-commit reviews
	GitRef              string // SHA, "start..end" range, or "dirty"
	Branch              string
	CheckLogLabel       string // Local label for checker session logs
	CIBaseBranch        string // PR base branch for CI event and hook matching
	SessionID           string
	SessionCLI          string
	ResumeSourceJobUUID *uuid.UUID
	Agent               string
	Model               string // Effective model for this run
	Provider            string // Effective provider for this run (e.g. "anthropic", "openai")
	RequestedModel      string // Explicitly requested model; empty means reevaluate on rerun
	RequestedProvider   string // Explicitly requested provider; empty means reevaluate on rerun
	Reasoning           string
	RubricSHA256        *string // Digest of an immutable prebuilt CI rubric
	ReviewType          string  // e.g. "security" — changes which system prompt is used
	PatchID             string  // Stable patch-id for rebase tracking
	DiffContent         string  // For dirty reviews (captured at enqueue time)
	DirtyFiles          []string
	Prompt              string   // For task jobs (pre-stored prompt)
	OutputPrefix        string   // Prefix to prepend to review output
	AnalysisType        string   // Recorded analyze type
	AnalysisFiles       []string // Repository-relative files supplied to analyze
	AnalysisCommitSHA   string   // Commit whose contents were supplied to analyze
	Agentic             bool     // Allow file edits and command execution
	PromptPrebuilt      bool     // Prompt is prebuilt and should be used as-is by the worker
	Label               string   // Display label in TUI for task jobs (default: "prompt")
	JobType             string   // Explicit job type (review/range/dirty/task/compact/fix); inferred if empty
	Source              string   // Automation source (empty = explicit/user row)
	ParentJobID         int64    // Parent job being fixed (for fix jobs)
	WorktreePath        string   // Worktree checkout path (empty = use main repo root)
	MinSeverity         string   // Minimum severity filter (canonical: critical/high/medium/low or empty)
	// Job-level failover override (F7): preferred over the workflow-resolved
	// backup agent/model when the worker fails this job over to a backup.
	BackupAgent string
	BackupModel string
	// Panel relation (subagent review panels).
	PanelRunUUID          *uuid.UUID                 // Groups member + synthesis jobs of one run
	PanelRole             string                     // "", "member", or "synthesis"
	PanelName             string                     // Config panel name that produced the run
	PanelMemberName       string                     // Subagent name for a member
	PanelMemberIndex      int                        // Stable order of a member within the run
	PanelMemberConfigJSON string                     // Resolved member spec JSON (reproducibility)
	NonVoting             bool                       // Advisory member: stored and labeled, excluded from synthesis and verdict
	ClaimBlocked          bool                       // Local-only gate: ClaimJob must not claim while set
	Experiment            *ExperimentAssignmentInput // Standalone assignment, or panel assignment when set on synthesis
	// Receipt records that this request ID queued the job, in the same
	// transaction. A second save of the same ID fails and rolls back its job.
	Receipt *PanelEnqueueRequest
}

// execer is satisfied by *DB (it embeds *sql.DB), *sql.Conn, and *sql.Tx.
// It lets the single INSERT path run on either the pooled DB or a dedicated
// transaction connection.
type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// EnqueueJob creates a new review job. The job type is inferred from opts.
func (db *DB) EnqueueJob(opts EnqueueOpts) (*ReviewJob, error) {
	uid := uuid.New()
	machineID, _ := db.GetMachineID()
	now := time.Now()
	// The job row and its payload commit together, so a worker never claims a
	// queued job whose prompt or frozen diff is not stored yet.
	ctx := context.Background()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	job, err := db.insertJobTx(ctx, tx, opts, uid, machineID, now)
	if err != nil {
		return nil, err
	}
	if opts.Experiment != nil {
		if err := insertExperimentAssignmentTx(ctx, tx, ReviewUnitJob, uid, opts.Experiment, machineID, now); err != nil {
			return nil, err
		}
	}
	if opts.Receipt != nil {
		if _, err := tx.ExecContext(ctx, `INSERT INTO panel_enqueue_requests
 (request_id, request_hash, result_job_id, panel_run_uuid) VALUES (?, ?, ?, ?)`,
			opts.Receipt.ID, opts.Receipt.Hash, job.ID, uuid.Nil()); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	if opts.Experiment == nil {
		return job, nil
	}
	job.Experiments, err = db.GetExperimentAssignments(ReviewUnitJob, uid)
	return job, err
}

// EnqueuePostCommitJob atomically inserts a hook-originated job unless a
// non-canceled job already occupies the same (repo, ref, job type) key. ctx
// bounds the wait for the write lock: when the hook stops waiting, it keeps
// the commit pending for its next run, so the insert is abandoned rather than
// queued behind other writers to create a review the hook will request again.
func (db *DB) EnqueuePostCommitJob(ctx context.Context, opts EnqueueOpts) (*ReviewJob, bool, error) {
	opts.Source = JobSourcePostCommit
	machineID, _ := db.GetMachineID()
	now := time.Now()

	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, false, err
	}
	defer conn.Close()

	if err := beginImmediate(ctx, conn); err != nil {
		return nil, false, err
	}
	committed := false
	defer func() {
		if !committed {
			if err := rollbackConn(conn); err != nil {
				log.Printf("jobs EnqueuePostCommitJob: rollback failed: %v", err)
			}
		}
	}()

	duplicate, err := hasNonCanceledJob(ctx, conn, opts)
	if err != nil {
		return nil, false, err
	}
	if duplicate {
		if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
			return nil, false, err
		}
		committed = true
		return nil, true, nil
	}

	job, err := db.insertJobTx(ctx, conn, opts, uuid.New(), machineID, now)
	if err != nil {
		return nil, false, err
	}
	if err := insertExperimentAssignmentTx(ctx, conn, ReviewUnitJob, *job.UUID, opts.Experiment, machineID, now); err != nil {
		return nil, false, err
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return nil, false, err
	}
	committed = true
	if err := db.attachExperimentAssignments(job); err != nil {
		return nil, false, err
	}
	return job, false, nil
}

func hasNonCanceledJob(
	ctx context.Context, conn *sql.Conn, opts EnqueueOpts,
) (bool, error) {
	ids := []int64{opts.RepoID}
	if opts.GitRef != "" && opts.GitRef != "dirty" && JobTypeForEnqueue(opts) != JobTypeDirty {
		var err error
		ids, err = repoHistoryIDs(ctx, conn, Repo{ID: opts.RepoID})
		if err != nil {
			return false, err
		}
	}
	filter, args := repoIDFilter(ids)
	var exists bool
	err := conn.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM review_jobs j
			WHERE `+filter+` AND git_ref = ? AND job_type = ? AND status != ?
		)`, append(args, opts.GitRef, JobTypeForEnqueue(opts), JobStatusCanceled)...).Scan(&exists)
	if err != nil {
		return false, fmt.Errorf("query post-commit duplicate: %w", err)
	}
	return exists, nil
}

// JobTypeForEnqueue returns the canonical job type that storage persists for
// an enqueue request.
func JobTypeForEnqueue(opts EnqueueOpts) string {
	if opts.JobType != "" {
		return opts.JobType
	}
	switch {
	case opts.Prompt != "":
		return JobTypeTask
	case opts.DiffContent != "" || len(opts.DirtyFiles) > 0:
		return JobTypeDirty
	case opts.CommitID > 0:
		return JobTypeReview
	default:
		return JobTypeRange
	}
}

// insertJobTx inserts one review_jobs row via exec and returns the built
// ReviewJob. The caller supplies uid/machineID/now so a multi-row panel
// transaction shares one timestamp/machine id and assigns one uuid per row.
func (db *DB) insertJobTx(ctx context.Context, exec execer, opts EnqueueOpts, uid, machineID uuid.UUID, now time.Time) (*ReviewJob, error) {
	reasoning := opts.Reasoning
	if reasoning == "" {
		reasoning = "thorough"
	}

	jobType := JobTypeForEnqueue(opts)

	// For task jobs, use Label as git_ref display value
	gitRef := opts.GitRef
	if jobType == JobTypeTask {
		if opts.Label != "" {
			gitRef = opts.Label
		} else if gitRef == "" {
			gitRef = "prompt"
		}
	}

	agenticInt := 0
	if opts.Agentic {
		agenticInt = 1
	}

	nowStr := now.Format(time.RFC3339)

	// Use NULL for commit_id when not a single-commit review
	var commitIDParam any
	if opts.CommitID > 0 {
		commitIDParam = opts.CommitID
	}

	// Use NULL for parent_job_id when not a fix job
	var parentJobIDParam any
	if opts.ParentJobID > 0 {
		parentJobIDParam = opts.ParentJobID
	}

	promptPrebuiltInt := 0
	if opts.PromptPrebuilt {
		promptPrebuiltInt = 1
	}
	dirtyFilesJSON, err := encodeDirtyFiles(opts.DirtyFiles)
	if err != nil {
		return nil, err
	}
	analysisFilesJSON, err := encodeAnalysisFiles(opts.AnalysisFiles)
	if err != nil {
		return nil, err
	}

	claimBlockedInt := 0
	if opts.ClaimBlocked {
		claimBlockedInt = 1
	}
	nonVotingInt := 0
	if opts.NonVoting {
		nonVotingInt = 1
	}
	sessionResumedInt := 0
	if opts.SessionID != "" {
		sessionResumedInt = 1
	}

	result, err := exec.ExecContext(ctx, `
		INSERT INTO review_jobs (repo_id, commit_id, git_ref, branch, ci_base_branch, session_id, session_cli, session_resumed, resume_source_job_uuid, agent, model, provider, requested_model, requested_provider, reasoning,
			status, job_type, review_type, patch_id, dirty_files, agentic, prompt_prebuilt, output_prefix,
			parent_job_id, uuid, source_machine_id, updated_at, worktree_path, min_severity, backup_agent, backup_model,
			panel_run_uuid, panel_role, panel_name, panel_member_name, panel_member_index, panel_member_config_json, non_voting, claim_blocked, source,
			analysis_type, analysis_files, analysis_commit_sha, check_log_label, rubric_sha256)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'queued', ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		opts.RepoID, commitIDParam, gitRef, nullString(opts.Branch), nullString(opts.CIBaseBranch), nullString(opts.SessionID), nullString(opts.SessionCLI),
		sessionResumedInt, opts.ResumeSourceJobUUID,
		opts.Agent, nullString(opts.Model), nullString(opts.Provider), nullString(opts.RequestedModel), nullString(opts.RequestedProvider), reasoning,
		jobType, opts.ReviewType, nullString(opts.PatchID),
		nullString(dirtyFilesJSON), agenticInt, promptPrebuiltInt,
		nullString(opts.OutputPrefix), parentJobIDParam,
		uid, machineID, nowStr, opts.WorktreePath, normalizeMinSeverityForWrite(opts.MinSeverity), opts.BackupAgent, opts.BackupModel,
		opts.PanelRunUUID, nullString(opts.PanelRole), nullString(opts.PanelName),
		nullString(opts.PanelMemberName), opts.PanelMemberIndex, nullString(opts.PanelMemberConfigJSON), nonVotingInt, claimBlockedInt, nullString(opts.Source),
		nullString(opts.AnalysisType), nullString(analysisFilesJSON), nullString(opts.AnalysisCommitSHA), nullString(opts.CheckLogLabel), opts.RubricSHA256)
	if err != nil {
		return nil, err
	}

	id, _ := result.LastInsertId()
	if opts.Prompt != "" || opts.DiffContent != "" {
		if _, err := exec.ExecContext(ctx,
			`INSERT INTO job_content (job_id, prompt, diff_content) VALUES (?, zstd_compress(?), zstd_compress(?))`,
			id, opts.Prompt, opts.DiffContent); err != nil {
			return nil, fmt.Errorf("store job %d content: %w", id, err)
		}
	}
	job := &ReviewJob{
		ID:                    id,
		RepoID:                opts.RepoID,
		GitRef:                gitRef,
		Branch:                opts.Branch,
		CIBaseBranch:          opts.CIBaseBranch,
		CheckLogLabel:         opts.CheckLogLabel,
		SessionID:             opts.SessionID,
		SessionCLI:            opts.SessionCLI,
		ResumeSourceJobUUID:   opts.ResumeSourceJobUUID,
		Agent:                 opts.Agent,
		Model:                 opts.Model,
		Provider:              opts.Provider,
		RequestedModel:        opts.RequestedModel,
		RequestedProvider:     opts.RequestedProvider,
		Reasoning:             reasoning,
		JobType:               jobType,
		ReviewType:            opts.ReviewType,
		RubricSHA256:          opts.RubricSHA256,
		PatchID:               opts.PatchID,
		DirtyFiles:            append([]string(nil), opts.DirtyFiles...),
		AnalysisType:          opts.AnalysisType,
		AnalysisFiles:         append([]string(nil), opts.AnalysisFiles...),
		AnalysisCommitSHA:     opts.AnalysisCommitSHA,
		Status:                JobStatusQueued,
		EnqueuedAt:            now,
		Prompt:                opts.Prompt,
		Agentic:               opts.Agentic,
		PromptPrebuilt:        opts.PromptPrebuilt,
		OutputPrefix:          opts.OutputPrefix,
		UUID:                  &uid,
		SourceMachineID:       &machineID,
		UpdatedAt:             &now,
		WorktreePath:          opts.WorktreePath,
		MinSeverity:           normalizeMinSeverityForWrite(opts.MinSeverity),
		BackupAgent:           opts.BackupAgent,
		BackupModel:           opts.BackupModel,
		PanelRunUUID:          opts.PanelRunUUID,
		PanelRole:             opts.PanelRole,
		PanelName:             opts.PanelName,
		PanelMemberName:       opts.PanelMemberName,
		PanelMemberIndex:      opts.PanelMemberIndex,
		PanelMemberConfigJSON: opts.PanelMemberConfigJSON,
		NonVoting:             opts.NonVoting,
		ClaimBlocked:          opts.ClaimBlocked,
		Source:                opts.Source,
	}
	if opts.ParentJobID > 0 {
		job.ParentJobID = &opts.ParentJobID
	}
	if opts.CommitID > 0 {
		job.CommitID = &opts.CommitID
	}
	if opts.DiffContent != "" {
		job.DiffContent = &opts.DiffContent
	}
	return job, nil
}

// EnqueuePanelRun atomically inserts the member jobs then the gated synthesis
// job in a single BEGIN IMMEDIATE transaction. It enforces the panel-run
// invariants itself — members are stored with panel_role=member and the
// synthesis with job_type=synthesis, panel_role=synthesis, claim_blocked=1 — so
// a caller that forgets the gate still cannot let the synthesis row be claimed
// before its members run. On any insert error the whole run rolls back and no
// rows persist. The older enqueue entry points below have no caller context;
// request-aware enqueue passes its handler context into the shared transaction.
func (db *DB) EnqueuePanelRun(members []EnqueueOpts, synthesis EnqueueOpts) ([]*ReviewJob, *ReviewJob, error) {
	memberJobs, synthJob, _, err := db.enqueuePanelRun(context.Background(), members, synthesis, false, uuid.Nil(), 0, nil)
	return memberJobs, synthJob, err
}

// EnqueuePanelRerun atomically creates one replacement for a source panel and
// records the result. Repeating a request ID always returns its original
// result. A different request returns an existing successor only while that
// panel is active; once it finishes, the source may be rerun again.
func (db *DB) EnqueuePanelRerun(
	members []EnqueueOpts, synthesis EnqueueOpts, requestID uuid.UUID, sourceJobID int64,
) ([]*ReviewJob, *ReviewJob, bool, error) {
	return db.enqueuePanelRun(context.Background(), members, synthesis, false, requestID, sourceJobID, nil)
}

// EnqueuePostCommitPanelRun atomically inserts a hook-originated panel unless
// a non-canceled job already occupies the target member's deduplication key.
// Like EnqueuePostCommitJob, ctx bounds the wait for the write lock.
func (db *DB) EnqueuePostCommitPanelRun(
	ctx context.Context, members []EnqueueOpts, synthesis EnqueueOpts,
) ([]*ReviewJob, *ReviewJob, bool, error) {
	if len(members) == 0 {
		return nil, nil, false, errors.New("post-commit panel requires at least one member")
	}
	members = append([]EnqueueOpts(nil), members...)
	for i := range members {
		members[i].Source = JobSourcePostCommit
	}
	synthesis.Source = JobSourcePostCommit
	return db.enqueuePanelRun(ctx, members, synthesis, true, uuid.Nil(), 0, nil)
}

func (db *DB) enqueuePanelRun(
	ctx context.Context, members []EnqueueOpts, synthesis EnqueueOpts, deduplicate bool,
	rerunRequestID uuid.UUID, rerunSourceJobID int64,
	enqueueRequest *PanelEnqueueRequest,
) ([]*ReviewJob, *ReviewJob, bool, error) {
	machineID, _ := db.GetMachineID()
	now := time.Now()

	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, nil, false, err
	}
	defer conn.Close()

	if err := beginImmediate(ctx, conn); err != nil {
		return nil, nil, false, err
	}
	committed := false
	defer func() {
		if !committed {
			if err := rollbackConn(conn); err != nil {
				log.Printf("jobs EnqueuePanelRun: rollback failed: %v", err)
			}
		}
	}()
	if enqueueRequest != nil {
		job, found, err := lookupPanelEnqueueRequest(ctx, conn, *enqueueRequest)
		if err != nil {
			return nil, nil, false, err
		}
		if found {
			if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
				return nil, nil, false, err
			}
			committed = true
			return nil, job, true, nil
		}
	}
	if rerunRequestID != uuid.Nil() {
		result, found, err := lookupRerunRequest(ctx, conn, rerunRequestID, rerunSourceJobID)
		if err != nil {
			return nil, nil, false, err
		}
		if found {
			synthJob, err := db.getJobByIDTx(ctx, conn, result.JobID)
			if err != nil {
				return nil, nil, false, err
			}
			if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
				return nil, nil, false, err
			}
			committed = true
			return nil, synthJob, true, nil
		}
	}
	if rerunSourceJobID != 0 {
		result, found, err := lookupPanelRerunBySource(ctx, conn, rerunSourceJobID)
		if err != nil {
			return nil, nil, false, err
		}
		if found {
			synthJob, err := db.getJobByIDTx(ctx, conn, result.JobID)
			if err != nil {
				return nil, nil, false, err
			}
			if rerunRequestID != uuid.Nil() {
				if err := recordRerunRequest(
					ctx, conn, rerunRequestID, rerunSourceJobID,
					result.JobID, result.PanelRunUUID,
				); err != nil {
					return nil, nil, false, err
				}
			}
			if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
				return nil, nil, false, err
			}
			committed = true
			return nil, synthJob, true, nil
		}
	}
	if deduplicate {
		duplicate, err := hasNonCanceledJob(ctx, conn, members[0])
		if err != nil {
			return nil, nil, false, err
		}
		if duplicate {
			if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
				return nil, nil, false, err
			}
			committed = true
			return nil, nil, true, nil
		}
	}

	memberJobs, synthJob, err := db.enqueuePanelRunTx(ctx, conn, members, synthesis, machineID, now)
	if err != nil {
		return nil, nil, false, err
	}
	if enqueueRequest != nil {
		_, err := conn.ExecContext(ctx, `INSERT INTO panel_enqueue_requests
 (request_id, request_hash, result_job_id, panel_run_uuid) VALUES (?, ?, ?, ?)`,
			enqueueRequest.ID, enqueueRequest.Hash, synthJob.ID, synthJob.PanelRunUUID)
		if err != nil {
			return nil, nil, false, err
		}
	}
	if rerunSourceJobID != 0 {
		if err := rerunCIPanelTx(ctx, conn, rerunSourceJobID, synthJob, now); err != nil {
			return nil, nil, false, err
		}
		ledgerRequestID := rerunRequestID
		if ledgerRequestID == uuid.Nil() {
			ledgerRequestID = uuid.New()
		}
		if err := recordRerunRequest(ctx, conn, ledgerRequestID, rerunSourceJobID, synthJob.ID, synthesis.PanelRunUUID); err != nil {
			return nil, nil, false, err
		}
	}

	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return nil, nil, false, err
	}
	committed = true
	if err := db.attachPanelExperimentAssignments(memberJobs, synthJob); err != nil {
		return nil, nil, false, err
	}
	return memberJobs, synthJob, false, nil
}

// enqueuePanelRunTx inserts members then synthesis via exec (caller owns the
// transaction). Returns on the first insert error so the caller can roll back.
// Each row gets a fresh uuid while sharing one machineID/now.
func (db *DB) enqueuePanelRunTx(ctx context.Context, exec execer, members []EnqueueOpts, synthesis EnqueueOpts, machineID uuid.UUID, now time.Time) ([]*ReviewJob, *ReviewJob, error) {
	memberJobs := make([]*ReviewJob, 0, len(members))
	for _, m := range members {
		// m is a loop copy; enforcing the role here does not mutate the
		// caller's slice. Members are members regardless of what the caller set.
		m.PanelRole = PanelRoleMember
		job, err := db.insertJobTx(ctx, exec, m, uuid.New(), machineID, now)
		if err != nil {
			return nil, nil, fmt.Errorf("insert panel member %d: %w", m.PanelMemberIndex, err)
		}
		memberJobs = append(memberJobs, job)
	}

	// Enforce the synthesis gate (synthesis is a value-copy parameter, so this
	// does not mutate the caller). A synthesis row that is not claim_blocked
	// could be claimed and run before its members produce reviews.
	synthesis.JobType = JobTypeSynthesis
	synthesis.PanelRole = PanelRoleSynthesis
	synthesis.ClaimBlocked = true
	synthJob, err := db.insertJobTx(ctx, exec, synthesis, uuid.New(), machineID, now)
	if err != nil {
		return nil, nil, fmt.Errorf("insert panel synthesis: %w", err)
	}
	if synthesis.Experiment != nil {
		store, ok := exec.(experimentStore)
		if !ok {
			return nil, nil, errors.New("panel experiment storage does not support queries")
		}
		if err := insertExperimentAssignmentTx(
			ctx, store, ReviewUnitPanel, *synthesis.PanelRunUUID,
			synthesis.Experiment, machineID, now,
		); err != nil {
			return nil, nil, err
		}
	}
	return memberJobs, synthJob, nil
}

// claimJobBusyAttempts / claimJobBusyAttemptTimeout / claimJobBusyBackoff
// keep each SQLite claim attempt below the 30s busy_timeout while leaving
// enough room for all attempts and backoffs inside claimJobRetryWindow.
const (
	claimJobBusyAttempts       = 4
	claimJobBusyAttemptTimeout = 7 * time.Second
	claimJobBusyBackoff        = 50 * time.Millisecond
	claimJobRetryWindow        = 30 * time.Second
)

// claimJobBeforeCommitForTest coordinates cancellation-boundary coverage.
var claimJobBeforeCommitForTest func()

// ClaimJob atomically claims the next queued job for a worker.
// Jobs whose retry_not_before is in the future are skipped so the retry
// backoff applies regardless of which worker happened to fail the prior
// attempt.
func (db *DB) ClaimJob(workerID string) (*ReviewJob, error) {
	return db.ClaimJobContext(context.Background(), workerID)
}

// ClaimJobContext is ClaimJob with caller-controlled cancellation. The
// caller's context and the claim retry window both bound the operation. The
// retry boundary owns a fresh connection and BEGIN IMMEDIATE transaction so
// an interrupted SQLite statement cannot be retried on an invalid transaction.
//
// A claim with no candidate returns before it opens a write transaction, so a
// woken worker that finds nothing never makes other writers wait for the
// write gate.
func (db *DB) ClaimJobContext(ctx context.Context, workerID string) (*ReviewJob, error) {
	if claimable, err := db.HasClaimableJob(ctx); err != nil || !claimable {
		return nil, err
	}
	deadline := time.Now().Add(claimJobRetryWindow)
	operationCtx, cancelOperation := context.WithDeadline(ctx, deadline)
	defer cancelOperation()

	attemptTimeout := cmp.Or(db.claimAttemptTimeout, claimJobBusyAttemptTimeout)
	return retryOnSQLiteBusy(operationCtx, claimJobBusyAttempts, attemptTimeout, claimJobBusyBackoff, db.claimRetryNotify, func(attemptCtx context.Context) (*ReviewJob, error) {
		return db.claimJobAttempt(attemptCtx, operationCtx, workerID)
	})
}

// HasClaimableJob reports whether a claim could take a job now. It tests the
// claim's own candidate predicate, so it is false while the queue is paused or
// draining and for jobs blocked by a busy session, a pending synthesis, or a
// retry delay.
func (db *DB) HasClaimableJob(ctx context.Context) (bool, error) {
	var claimable bool
	err := db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM review_jobs candidate WHERE `+claimCandidate+`)`,
		claimCandidateArgs(time.Now())...).Scan(&claimable)
	if err != nil {
		return false, fmt.Errorf("check for claimable jobs: %w", err)
	}
	return claimable, nil
}

// claimCandidate is shared by claims, the claimable-job probe, and foreground
// demand checks.
const claimCandidate = `candidate.status = 'queued'
 AND candidate.claim_blocked = 0
 AND (candidate.retry_not_before IS NULL OR candidate.retry_not_before <= ?)
 AND (COALESCE(candidate.session_id, '') = '' OR NOT EXISTS (
   SELECT 1 FROM review_jobs busy
   WHERE (busy.status = 'running' OR (busy.status = 'canceled' AND COALESCE(busy.worker_id, '') <> ''))
     AND busy.session_id = candidate.session_id
     AND (candidate.source = ? OR busy.source = ?)
 ))
 AND NOT EXISTS (SELECT 1 FROM daemon_state WHERE key IN (?, ?) AND value IN ('true', '1'))`

// foregroundReviewCandidate mirrors ReviewJob.IsReviewJob for legacy rows.
const foregroundReviewCandidate = `(
 candidate.job_type IN (?, ?, ?, ?, ?) OR
 (COALESCE(candidate.job_type, '') = '' AND (
   candidate.commit_id IS NOT NULL OR candidate.git_ref = 'dirty' OR instr(candidate.git_ref, '..') > 0 OR
   EXISTS (SELECT 1 FROM job_content content WHERE content.job_id = candidate.id AND content.diff_content IS NOT NULL)
 )))`

func claimCandidateArgs(now time.Time) []any {
	return []any{preciseTimestampAt(now), JobSourceRebuttal, JobSourceRebuttal, queuePausedStateKey, shutdownDrainingStateKey}
}

func foregroundReviewArgs() []any {
	return []any{JobTypeReview, JobTypeRange, JobTypeDirty, JobTypeGoalReview, JobTypeSynthesis}
}

func claimUpdateArgs(workerID, nowStr string, now time.Time) []any {
	args := append([]any{workerID, nowStr, nowStr}, claimCandidateArgs(now)...)
	return append(args, foregroundReviewArgs()...)
}

// claimPriority orders foreground reviews, then ordinary tasks, then scheduled work.
const claimPriority = `CASE WHEN ` + foregroundReviewCandidate + ` THEN 0 WHEN candidate.source = 'scheduled' THEN 2 ELSE 1 END`

// ClaimableForegroundReviews counts reviews that can start now.
func (db *DB) ClaimableForegroundReviews(ctx context.Context) (int, error) {
	args := claimCandidateArgs(time.Now())
	args = append(args, foregroundReviewArgs()...)
	var count int
	err := db.QueryRowContext(ctx, `SELECT count(*) FROM review_jobs candidate WHERE `+claimCandidate+` AND `+foregroundReviewCandidate, args...).Scan(&count)
	return count, err
}

func (db *DB) claimJobAttempt(
	ctx context.Context, commitCtx context.Context, workerID string,
) (*ReviewJob, error) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	if err := beginImmediate(ctx, conn); err != nil {
		return nil, err
	}
	committed := false
	defer func() {
		if !committed {
			if err := rollbackConn(conn); err != nil {
				log.Printf("jobs ClaimJob: rollback failed: %v", err)
			}
		}
	}()

	now := time.Now()
	nowStr := preciseTimestampAt(now)
	// retry_not_before is stored UTC + fixed-width nano (see
	// preciseTimestampLayout) so the SQL comparison stays monotonic with
	// time. Format the comparison value the same way.
	args := claimUpdateArgs(workerID, nowStr, now)
	var claimedID int64
	err = conn.QueryRowContext(ctx, `UPDATE review_jobs
	 SET status = 'running', worker_id = ?, started_at = ?, updated_at = ?, session_isolated = 0
	 WHERE id = (SELECT candidate.id FROM review_jobs candidate WHERE `+claimCandidate+`
	 ORDER BY `+claimPriority+`, `+sqliteNormalizedTimestampExpr("enqueued_at")+`, id LIMIT 1)
	 RETURNING id`, args...).Scan(&claimedID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil // No jobs available
	}
	if err != nil {
		return nil, err
	}

	// Now fetch the job we just claimed
	var job ReviewJob
	var fields reviewJobScanFields
	err = conn.QueryRowContext(ctx, `
		SELECT `+jobSelectColumns(jobTextAll)+`
		FROM review_jobs j
		JOIN repos r ON r.id = j.repo_id
		LEFT JOIN commits c ON c.id = j.commit_id
		LEFT JOIN job_content jc ON jc.job_id = j.id
		WHERE j.id = ?
	`, claimedID).Scan(jobScanDestinations(&job, &fields)...)
	if err != nil {
		return nil, err
	}
	applyReviewJobScan(&job, fields)
	job.Status = JobStatusRunning
	job.WorkerID = workerID
	job.StartedAt = &now
	job.StartedAtRaw = nowStr
	if err := releaseContestedSession(ctx, conn, &job, nowStr); err != nil {
		return nil, err
	}
	if claimJobBeforeCommitForTest != nil {
		claimJobBeforeCommitForTest()
	}
	if _, err := conn.ExecContext(commitCtx, "COMMIT"); err != nil {
		return nil, err
	}
	committed = true
	return &job, nil
}

// releaseContestedSession drops the session a just-claimed job was assigned to
// resume when another running job is already resuming it. Sessions are picked
// at enqueue time from finished jobs, so reviews queued back to back on one
// branch share a session, and agents such as Codex reject a second concurrent
// writer on a thread. The claim transaction serializes this check, so exactly
// one running job resumes a session and the others start fresh. The job stays
// eligible as a future reuse source for the fresh session it captures.
//
// A canceled job keeps its worker_id until the worker sees its agent exit and
// calls ReleaseCanceledJob, so it still counts as the session's writer until
// then.
func releaseContestedSession(
	ctx context.Context, conn *sql.Conn, job *ReviewJob, nowStr string,
) error {
	if job.SessionID == "" {
		return nil
	}
	result, err := conn.ExecContext(ctx, `
		UPDATE review_jobs
		SET session_id = NULL, session_resumed = 0, resume_source_job_uuid = NULL,
		    updated_at = ?, synced_at = NULL
		WHERE id = ? AND EXISTS (
			SELECT 1 FROM review_jobs other
			WHERE (other.status = 'running'
			       OR (other.status = 'canceled' AND COALESCE(other.worker_id, '') <> ''))
			  AND other.id <> review_jobs.id
			  AND other.session_id = review_jobs.session_id
		)
	`, nowStr, job.ID)
	if err != nil {
		return fmt.Errorf("release contested session: %w", err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("release contested session: %w", err)
	}
	if rows > 0 {
		log.Printf("Job %d: session %s is in use by another running job; starting a fresh session",
			job.ID, job.SessionID)
		job.SessionID = ""
		job.ResumeSourceJobUUID = nil
	}
	return nil
}

// SaveJobPrompt stores the prompt for a running job
func (db *DB) SaveJobPrompt(jobID int64, prompt string) error {
	return setJobContent(context.Background(), db, jobID, jobContentPrompt, prompt)
}

// MarkJobAgentInvoked records that an agent was actually invoked for this
// attempt and stores the command line that was executed. The worker calls it
// immediately before the agent runs — after all pre-agent gates (prompt size,
// worktree creation) — so jobs that fail a gate are never marked. agent_invoked
// is the authoritative, synced "an agent ran" signal for cost eligibility (see
// costEligible); command_line stays a local display/debug field. Attempt resets
// clear both. Set fresh on each run.
//
// The update is scoped to the current attempt (status='running' and the given
// workerID), so a stale worker unwinding after a cancel/retry cannot stamp the
// marker onto a row a new attempt now owns — that would wrongly make the
// terminal row cost-eligible. Mirrors SaveJobSessionID.
func (db *DB) MarkJobAgentInvoked(jobID int64, workerID, cmdLine string) error {
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if err := beginImmediate(ctx, conn); err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			if err := rollbackConn(conn); err != nil {
				log.Printf("jobs MarkJobAgentInvoked: rollback failed: %v", err)
			}
		}
	}()

	result, err := conn.ExecContext(ctx,
		`UPDATE review_jobs SET command_line = ?, agent_invoked = 1
		 WHERE id = ? AND status = 'running' AND worker_id = ?`,
		cmdLine, jobID, workerID)
	if err != nil {
		return err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rows > 0 {
		if err := insertJobSessionHistory(ctx, conn, jobID); err != nil {
			return err
		}
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return err
	}
	committed = true
	return nil
}

func insertJobSessionHistory(
	ctx context.Context, exec execer, jobID int64,
) error {
	_, err := exec.ExecContext(ctx, `
		INSERT OR IGNORE INTO review_job_session_history
			(source_machine_id, session_id, job_uuid, started_at)
		SELECT source_machine_id, session_id, uuid, started_at
		FROM review_jobs
		WHERE id = ?
		  AND source_machine_id IS NOT NULL AND source_machine_id != ''
		  AND session_id IS NOT NULL AND session_id != ''
		  AND uuid IS NOT NULL AND uuid != ''
		  AND started_at IS NOT NULL`, jobID)
	return err
}

// RequeueUpdateInterruptedJob returns an update-interrupted attempt to the
// queue without consuming a retry. A rebuttal keeps its input session. The
// worker ownership guard prevents a stale attempt from changing a row that was
// canceled or reclaimed concurrently.
func (db *DB) RequeueUpdateInterruptedJob(
	jobID int64, workerID string,
) (bool, error) {
	result, err := db.Exec(`
		UPDATE review_jobs
		SET status = 'queued',
		    worker_id = NULL,
		    started_at = NULL,
		    session_id = CASE WHEN source = ? THEN session_id ELSE NULL END,
		    session_resumed = CASE WHEN source = ? THEN session_resumed ELSE 0 END,
		    resume_source_job_uuid = NULL,
		    token_usage = NULL,
		    command_line = NULL,
		    `+resetAgentInvocationSQL+`, rubric_sha256 = `+preservePrebuiltRubricSQL+`,
		    synced_at = NULL
		WHERE id = ? AND status = 'running' AND worker_id = ?
	`, JobSourceRebuttal, JobSourceRebuttal, jobID, workerID)
	if err != nil {
		return false, err
	}
	rows, err := result.RowsAffected()
	return rows > 0, err
}

// ListRunningJobIDs returns the jobs that own worker attempts at the time of
// the query. Update preparation calls this after persisting the claim gate, so
// the result is the complete cutover set.
func (db *DB) ListRunningJobIDs() ([]int64, error) {
	rows, err := db.Query(`
		SELECT id FROM review_jobs WHERE status = 'running' ORDER BY id
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// RunningAttempt identifies a running job and the local worker that claimed it.
type RunningAttempt struct {
	JobID    int64
	WorkerID string
}

// ListRunningAttemptsContext returns running jobs claimed by a local worker.
// Rows without a worker ID were not claimed on this machine and are omitted.
func (db *DB) ListRunningAttemptsContext(ctx context.Context) ([]RunningAttempt, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT id, worker_id FROM review_jobs
		WHERE status = 'running' AND COALESCE(worker_id, '') <> ''
		ORDER BY id
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var attempts []RunningAttempt
	for rows.Next() {
		var attempt RunningAttempt
		if err := rows.Scan(&attempt.JobID, &attempt.WorkerID); err != nil {
			return nil, err
		}
		attempts = append(attempts, attempt)
	}
	return attempts, rows.Err()
}

// CountRunningJobsByID reports how many update-targeted rows still own a
// running attempt. Non-running terminal and retry states are already unwound.
func (db *DB) CountRunningJobsByID(jobIDs []int64) (int, error) {
	count := 0
	for _, jobID := range jobIDs {
		var running int
		if err := db.QueryRow(`
			SELECT COUNT(*) FROM review_jobs
			WHERE id = ? AND status = 'running'
		`, jobID).Scan(&running); err != nil {
			return 0, err
		}
		count += running
	}
	return count, nil
}

// MarkClassifyAgentInvoked records the actual classifier selected for an
// auto-design attempt. Classify rows start with the auto-design sentinel, so
// retaining that placeholder would misattribute invoked skips in analytics.
// The active-attempt guard matches MarkJobAgentInvoked.
func (db *DB) MarkClassifyAgentInvoked(
	jobID int64, workerID, agent, model, cmdLine string,
) error {
	result, err := db.Exec(`
		UPDATE review_jobs
		SET agent = ?, model = ?, command_line = ?, agent_invoked = 1
		WHERE id = ?
		  AND job_type = 'classify'
		  AND source = 'auto_design'
		  AND status = 'running'
		  AND worker_id = ?
	`, agent, nullString(model), cmdLine, jobID, workerID)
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
	return nil
}

// JobSessionIsolated reports whether the job's session was captured in an
// isolated checkout, so it must not be resumed from the original checkout.
func (db *DB) JobSessionIsolated(ctx context.Context, jobID int64) (bool, error) {
	var isolated bool
	err := db.QueryRowContext(ctx, `SELECT session_isolated FROM review_jobs WHERE id = ?`, jobID).Scan(&isolated)
	return isolated, err
}

// IsolateJobSession clears inherited resume metadata and marks this attempt's
// session ineligible for reuse, including sessions later found by usage backfill.
func (db *DB) IsolateJobSession(jobID int64, workerID string) error {
	result, err := db.Exec(`
		UPDATE review_jobs
		SET session_id = NULL, session_resumed = 0, resume_source_job_uuid = NULL,
		    session_isolated = 1, updated_at = ?, synced_at = NULL
		WHERE id = ? AND status = 'running' AND worker_id = ?
	`, time.Now().Format(time.RFC3339), jobID, workerID)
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
	return nil
}

// ClearJobSessionID drops inherited resume metadata without isolating a fresh session.
func (db *DB) ClearJobSessionID(jobID int64, workerID string) error {
	result, err := db.Exec(`
		UPDATE review_jobs
		SET session_id = NULL, session_cli = NULL, session_resumed = 0,
		    resume_source_job_uuid = NULL, updated_at = ?, synced_at = NULL
		WHERE id = ? AND status = 'running' AND worker_id = ?
	`, time.Now().Format(time.RFC3339), jobID, workerID)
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
	return nil
}

// SaveJobSessionID stores the captured agent session ID for a job.
// The first captured ID wins so repeated lifecycle events do not
// overwrite it. The update is scoped to the current execution
// attempt: it requires status='running' and the given workerID so
// that a stale worker unwinding after cancel/retry cannot overwrite
// a session ID that belongs to a new attempt of the same job.
func (db *DB) SaveJobSessionID(
	jobID int64, workerID, sessionID string,
) error {
	return db.SaveJobSessionIDWithCLI(jobID, workerID, sessionID, "")
}

// SaveJobSessionIDWithCLI stores the session ID and the CLI that created it.
// The CLI reports a different ID only for a new conversation, so that ID
// replaces the stored one.
func (db *DB) SaveJobSessionIDWithCLI(
	jobID int64, workerID, sessionID, sessionCLI string,
) error {
	if sessionID == "" {
		return nil
	}
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if err := beginImmediate(ctx, conn); err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			if err := rollbackConn(conn); err != nil {
				log.Printf("jobs SaveJobSessionID: rollback failed: %v", err)
			}
		}
	}()

	now := time.Now().Format(time.RFC3339)
	result, err := conn.ExecContext(ctx, `
		UPDATE review_jobs
		SET session_id = ?, session_cli = NULLIF(?, ''), session_resumed = 0,
		    resume_source_job_uuid = NULL, updated_at = ?
		WHERE id = ?
		  AND status = 'running'
		  AND worker_id = ?
		  AND (session_id IS NULL OR session_id = '' OR (? != '' AND session_id != ?))
	`, sessionID, sessionCLI, now, jobID, workerID, sessionCLI, sessionID)
	if err != nil {
		return err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rows > 0 {
		if err := insertJobSessionHistory(ctx, conn, jobID); err != nil {
			return err
		}
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return err
	}
	committed = true
	return nil
}

// SaveJobPatch stores the generated patch for a completed fix job
func (db *DB) SaveJobPatch(jobID int64, patch string) error {
	return setJobContent(context.Background(), db, jobID, jobContentPatch, patch)
}

// SaveJobTokenUsage stores a JSON blob of token consumption data, scoped to
// the attempt that produced it. The write only lands if the row still carries
// sessionID, so a delayed usage fetch from a prior attempt cannot stamp its
// cost onto a row that was re-enqueued (and cleared) and is now running or
// done under a different session.
//
// It also clears synced_at to invalidate the push cursor directly. A job is
// marked terminal before its cost is captured, so this write can land in the
// same RFC3339 second as a prior sync mark; updated_at vs synced_at is only
// second-precise, so the cursor would compare equal and never re-select the
// row. A NULL synced_at always re-selects it, so the cost reaches PostgreSQL.
func (db *DB) SaveJobTokenUsage(jobID int64, sessionID, tokenUsageJSON string) error {
	if tokenUsageJSON == "" {
		return nil
	}
	now := time.Now().Format(time.RFC3339)
	_, err := db.Exec(
		`UPDATE review_jobs SET token_usage = ?, updated_at = ?, synced_at = NULL
		 WHERE id = ? AND session_id = ?`,
		tokenUsageJSON, now, jobID, sessionID,
	)
	return err
}

// SaveRunningJobTokenUsage persists phase usage metadata while its attempt is
// still running. ExpectedStartedAt and workerID prevent a stale worker from
// exposing usage metadata for a retried attempt.
func (db *DB) SaveRunningJobTokenUsage(
	jobID int64, workerID, expectedStartedAt, tokenUsageJSON string,
) (bool, error) {
	if tokenUsageJSON == "" {
		return false, nil
	}
	now := time.Now().Format(time.RFC3339)
	result, err := db.Exec(`
		UPDATE review_jobs
		SET token_usage = ?, updated_at = ?, synced_at = NULL
		WHERE id = ? AND status = 'running' AND worker_id = ? AND started_at = ?
	`, tokenUsageJSON, now, jobID, workerID, expectedStartedAt)
	if err != nil {
		return false, err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	return rows > 0, nil
}

// TokenUsageWrite describes a guarded token-usage write for one job attempt.
// ExpectedTokenUsage is the usage snapshot the row must still hold (the
// compare half of the compare-and-swap). ExpectedStartedAt, when non-empty,
// pins the write to the attempt it was captured from. RequireUniqueSession
// rejects the write when another started attempt is known to have used the
// same provider session; cumulative provider usage needs it, per-job log
// usage does not.
type TokenUsageWrite struct {
	JobID                int64
	SessionID            string
	ExpectedTokenUsage   string
	TokenUsageJSON       string
	ExpectedStartedAt    string
	RequireUniqueSession bool
}

// SetUsageStoredListener registers a listener before writes begin.
func (db *DB) SetUsageStoredListener(listener func(int64)) { db.onUsageStored = listener }

// BackfillJobTokenUsageIfCurrent stores recovered token usage only while the
// terminal row still has the expected usage snapshot. The compare-and-swap
// guard lets callers reload and re-merge when normal capture writes newer token
// counts during a provider lookup. The write is not restricted to locally
// owned rows: a job that ran here may sit on an imported row (a local rerun of
// a synced job), and the attempt guards scope the write regardless of
// ownership. Background candidate discovery stays ownership-restricted.
func (db *DB) BackfillJobTokenUsageIfCurrent(w TokenUsageWrite) (bool, error) {
	if w.TokenUsageJSON == "" {
		return false, nil
	}
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		return false, err
	}
	defer conn.Close()
	if err := beginImmediate(ctx, conn); err != nil {
		return false, err
	}
	committed := false
	defer func() {
		if !committed {
			if err := rollbackConn(conn); err != nil {
				log.Printf("jobs BackfillJobTokenUsageIfCurrent: rollback failed: %v", err)
			}
		}
	}()

	if w.SessionID != "" {
		if _, err := conn.ExecContext(ctx, `
			INSERT OR IGNORE INTO review_job_session_history
				(source_machine_id, session_id, job_uuid, started_at)
			SELECT source_machine_id, ?, uuid, started_at
			FROM review_jobs
			WHERE id = ?
			  AND source_machine_id IS NOT NULL AND source_machine_id != ''
			  AND uuid IS NOT NULL AND uuid != ''
			  AND started_at IS NOT NULL
			  AND (session_id IS NULL OR session_id = '' OR session_id = ?)
			  AND (? = '' OR started_at = ?)`,
			w.SessionID, w.JobID, w.SessionID,
			w.ExpectedStartedAt, w.ExpectedStartedAt,
		); err != nil {
			return false, err
		}
	}

	now := time.Now().Format(time.RFC3339)
	result, err := conn.ExecContext(ctx,
		`UPDATE review_jobs
		 SET token_usage = ?,
		     session_id = CASE
		       WHEN ? != '' AND (session_id IS NULL OR session_id = '') THEN ?
		       ELSE session_id
		     END,
		     updated_at = ?,
		     synced_at = NULL
		 WHERE id = ?
		   AND status IN ('done', 'applied', 'rebased', 'failed', 'canceled', 'skipped')
		   AND (session_id IS NULL OR session_id = '' OR session_id = ?)
		   AND COALESCE(token_usage, '') = ?
		   AND (? = '' OR started_at = ?)
		   AND (? = 0 OR (? != '' AND NOT EXISTS (
		     SELECT 1
		     FROM review_jobs other
		     WHERE other.id != review_jobs.id
		       AND other.source_machine_id = review_jobs.source_machine_id
		       AND other.started_at IS NOT NULL
		       AND other.session_id IS NOT NULL
		       AND other.session_id != ''
		       AND other.session_id = ?
		   ) AND NOT EXISTS (
		     SELECT 1
		     FROM review_job_session_history history
		     WHERE history.source_machine_id = review_jobs.source_machine_id
		       AND history.session_id = ?
		       AND (history.job_uuid != review_jobs.uuid OR history.started_at != review_jobs.started_at)
		   )))`,
		w.TokenUsageJSON, w.SessionID, w.SessionID, now, w.JobID, w.SessionID,
		w.ExpectedTokenUsage, w.ExpectedStartedAt, w.ExpectedStartedAt,
		w.RequireUniqueSession, w.SessionID, w.SessionID, w.SessionID,
	)
	if err != nil {
		return false, err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return false, err
	}
	committed = true
	if rows > 0 && w.TokenUsageJSON != w.ExpectedTokenUsage && db.onUsageStored != nil {
		conn.Close()
		db.onUsageStored(w.JobID)
	}
	return rows > 0, nil
}

// CompleteFixJob atomically marks a fix job as done, stores the review,
// and persists the patch in a single transaction. This prevents invalid
// states where a patch is written but the job isn't done, or vice versa.
func (db *DB) CompleteFixJob(jobID int64, agent, output, patch string) error {
	finished := time.Now()
	now := finished.Format(time.RFC3339)
	machineID, _ := db.GetMachineID()
	reviewUUID := uuid.New()

	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()

	if err := beginImmediate(ctx, conn); err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			if err := rollbackConn(conn); err != nil {
				log.Printf("jobs CompleteFixJob: rollback failed: %v", err)
			}
		}
	}()

	// Fetch output_prefix and job_type from job (if any)
	var outputPrefix sql.NullString
	var jobType string
	err = conn.QueryRowContext(ctx, `SELECT output_prefix, job_type FROM review_jobs WHERE id = ?`, jobID).Scan(&outputPrefix, &jobType)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}

	finalOutput := output
	if outputPrefix.Valid && outputPrefix.String != "" {
		finalOutput = outputPrefix.String + output
	}

	// Set status=done and store the patch in the same transaction.
	result, err := conn.ExecContext(ctx,
		`UPDATE review_jobs SET status = 'done', finished_at = ?, updated_at = ? WHERE id = ? AND status = 'running'`,
		preciseTimestampAt(finished), now, jobID)
	if err != nil {
		return err
	}

	rows, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rows == 0 {
		return nil // Job was canceled
	}
	if err := setJobContent(ctx, conn, jobID, jobContentPatch, patch); err != nil {
		return err
	}

	_, err = conn.ExecContext(ctx,
		`INSERT INTO reviews (job_id, agent, output, uuid, updated_by_machine_id, updated_at) VALUES (?, ?, ?, ?, ?, ?)`,
		jobID, agent, finalOutput, reviewUUID, machineID, now)
	if err != nil {
		return err
	}

	_, err = conn.ExecContext(ctx, "COMMIT")
	if err != nil {
		return err
	}
	committed = true
	return nil
}

// CompleteJob marks a job as done and stores the review.
// Only updates if job is still in 'running' state (respects cancellation).
// Review jobs require a JSON document. Prefixes are applied only when rendering.
func (db *DB) CompleteJob(jobID int64, agent, output string) error {
	return db.completeJob(context.Background(), jobID, agent, ReviewCompletion{Output: output}, nil)
}

// ReviewCompletion is the canonical result persisted for one completed review.
type ReviewCompletion struct {
	Output           string
	Verdict          Verdict
	StructuredOutput jsontext.Value
	MinSeverity      string
	FileCoverage     *ReviewFileCoverage
}

// CompleteJobResult marks a job done and stores the result produced by the
// review runner without reinterpreting its rendered output.
func (db *DB) CompleteJobResult(
	jobID int64,
	agent string,
	result ReviewCompletion,
) error {
	return db.completeJob(context.Background(), jobID, agent, result, nil)
}

// CompactSourceIdentity binds a source job to the review version reconciled by compact.
type CompactSourceIdentity struct {
	JobID         int64
	ReviewUUID    uuid.UUID
	ContentDigest string
}

// StructuredOutputDigest identifies the canonical JSON content of a review.
func StructuredOutputDigest(value any) (string, error) {
	raw, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	canonical := jsontext.Value(raw)
	if err := canonical.Canonicalize(); err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(canonical)), nil
}

// CompleteCompactJobResult commits the result and matching open source closures
// together. A canceled job remains unchanged.
func (db *DB) CompleteCompactJobResult(ctx context.Context, jobID int64, agent string, result ReviewCompletion, sources []CompactSourceIdentity) error {
	return db.completeJob(ctx, jobID, agent, result, sources)
}

func (db *DB) completeJob(
	ctx context.Context,
	jobID int64,
	agent string,
	completion ReviewCompletion,
	sources []CompactSourceIdentity,
) error {
	if err := validateStructuredOutputForWrite(completion.StructuredOutput); err != nil {
		return err
	}
	// Get machine ID and generate UUIDs before starting transaction
	// to avoid potential lock conflicts with GetMachineID's writes
	finished := time.Now()
	now := finished.Format(time.RFC3339)
	machineID, _ := db.GetMachineID()
	reviewUUID := uuid.New()

	// Use BEGIN IMMEDIATE to acquire write lock upfront, avoiding deadlocks
	// when concurrent goroutines (workers, sync) try to upgrade from read to write.
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()

	if err := beginImmediate(ctx, conn); err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			if err := rollbackConn(conn); err != nil {
				log.Printf("jobs CompleteJob: rollback failed: %v", err)
			}
		}
	}()

	// Fetch output_prefix and job_type from job (if any)
	var outputPrefix sql.NullString
	var jobType, storedThreshold string
	err = conn.QueryRowContext(ctx, `SELECT output_prefix, job_type, COALESCE(min_severity, '') FROM review_jobs WHERE id = ?`, jobID).Scan(&outputPrefix, &jobType, &storedThreshold)
	if completion.MinSeverity == "" {
		completion.MinSeverity = storedThreshold
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}

	// Review documents are the only persisted review body. Free-form task
	// and fix results retain their separate output contract.
	finalOutput := completion.Output
	if requiresReviewDocument(jobType) {
		if len(completion.StructuredOutput) == 0 {
			completion.StructuredOutput = jsontext.Value(completion.Output)
		}
		doc, err := structuredreview.Decode(completion.StructuredOutput)
		if err != nil {
			return fmt.Errorf("review JSON document is required; Markdown records are no longer accepted: %w", err)
		}
		if doc.Legacy != nil {
			return fmt.Errorf("new reviews cannot use the legacy document format")
		}
		if jobType == JobTypeSynthesis {
			if err := doc.RequireSources(len(doc.SourceLabels)); err != nil {
				return fmt.Errorf("synthesis JSON sources are required: %w", err)
			}
		}
		if completion.Verdict == VerdictUnknown && !doc.UnableToReview() {
			completion.Verdict = VerdictFromPassed(doc.Passed(completion.MinSeverity))
		}
		finalOutput = ""
	} else if outputPrefix.Valid {
		finalOutput = outputPrefix.String + finalOutput
	}

	// Update job status only if still running (not canceled)
	result, err := conn.ExecContext(ctx, `
		UPDATE review_jobs
		SET status = 'done', finished_at = ?, updated_at = ?,
		    min_severity = COALESCE(NULLIF(?, ''), min_severity)
		WHERE id = ? AND status = 'running'
	`, preciseTimestampAt(finished), now, normalizeMinSeverityForWrite(completion.MinSeverity), jobID)
	if err != nil {
		return err
	}

	// Check if we actually updated (job wasn't canceled)
	rows, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rows == 0 {
		// Job was canceled or in unexpected state, don't store review
		return nil
	}

	// Insert review with sync columns. Task and insights output is free-form
	// prose, so it never carries a parsed verdict.
	var verdictBoolVal any
	if completion.Verdict != VerdictUnknown {
		verdictBoolVal = verdictToBool(completion.Verdict)
	} else if !isFreeFormJobType(jobType) {
		verdictBoolVal = verdictBoolFromOutput(finalOutput)
	}
	coverage := NormalizeReviewFileCoverage(completion.FileCoverage)
	var reviewedFileCount, excludedFileCount any
	if coverage != nil {
		if coverage.Reviewed != nil {
			reviewedFileCount = *coverage.Reviewed
		}
		if coverage.Excluded != nil {
			excludedFileCount = *coverage.Excluded
		}
	}
	_, err = conn.ExecContext(ctx, `INSERT INTO reviews (job_id, agent, output, verdict_bool, structured_output, reviewed_file_count, excluded_file_count, uuid, updated_by_machine_id, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		jobID, agent, finalOutput, verdictBoolVal,
		nullString(string(completion.StructuredOutput)), reviewedFileCount, excludedFileCount,
		reviewUUID, machineID, now)
	if err != nil {
		return err
	}

	for _, source := range sources {
		var raw sql.NullString
		err := conn.QueryRowContext(ctx, `SELECT structured_output FROM reviews WHERE job_id=? AND uuid=? AND closed=0`, source.JobID, source.ReviewUUID).Scan(&raw)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && !raw.Valid) {
			return fmt.Errorf("compact source changed or was closed; rerun roborev compact")
		}
		if err != nil {
			return err
		}
		digest, err := StructuredOutputDigest(jsontext.Value(raw.String))
		if err != nil || digest != source.ContentDigest {
			return fmt.Errorf("compact source changed or was closed; rerun roborev compact")
		}
		if _, err := updateReviewClosed(ctx, conn, source.JobID, &source.ReviewUUID, true, machineID, preciseTimestampAt(finished)); err != nil {
			return err
		}
	}
	if err := copySourceComments(ctx, conn, jobID, machineID, sources); err != nil {
		return err
	}

	_, err = conn.ExecContext(ctx, "COMMIT")
	if err != nil {
		return err
	}
	committed = true
	return nil
}

// copySourceComments copies the user's comments on closed compact sources to
// the compact job, so later fixes still see them. Tool notes stay behind. A
// comment on a commit that several sources share is copied once.
func copySourceComments(ctx context.Context, conn *sql.Conn, jobID int64, machineID uuid.UUID, sources []CompactSourceIdentity) error {
	copied := make(map[int64]bool)
	for _, source := range sources {
		var job ReviewJob
		if err := conn.QueryRowContext(ctx,
			`SELECT repo_id, commit_id, git_ref, COALESCE(job_type, 'review') FROM review_jobs WHERE id = ?`, source.JobID,
		).Scan(&job.RepoID, &job.CommitID, &job.GitRef, &job.JobType); err != nil {
			return fmt.Errorf("read compact source %d: %w", source.JobID, err)
		}
		commitID, sha := job.LegacyCommentLookupTarget()
		rows, err := conn.QueryContext(ctx, `
			SELECT id, responder, response, source, created_at FROM responses
			WHERE (job_id = ? OR commit_id = ? OR commit_id = (SELECT id FROM commits WHERE repo_id = ? AND sha = ?))
			AND responder NOT LIKE 'roborev-%'
			ORDER BY created_at, id`, source.JobID, commitID, job.RepoID, sha)
		if err != nil {
			return fmt.Errorf("read comments of compact source %d: %w", source.JobID, err)
		}
		type comment struct {
			id                                     int64
			responder, response, origin, createdAt string
		}
		var comments []comment
		for rows.Next() {
			var c comment
			if err := rows.Scan(&c.id, &c.responder, &c.response, &c.origin, &c.createdAt); err != nil {
				_ = rows.Close()
				return fmt.Errorf("scan comment of compact source %d: %w", source.JobID, err)
			}
			comments = append(comments, c)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return fmt.Errorf("read comments of compact source %d: %w", source.JobID, err)
		}
		for _, c := range comments {
			if copied[c.id] {
				continue
			}
			copied[c.id] = true
			if _, err := conn.ExecContext(ctx, `
				INSERT INTO responses (job_id, responder, response, source, uuid, source_machine_id, created_at)
				VALUES (?, ?, ?, ?, ?, ?, ?)`,
				jobID, c.responder, fmt.Sprintf("[Comment on job %d] %s", source.JobID, c.response),
				c.origin, uuid.New(), machineID, c.createdAt); err != nil {
				return fmt.Errorf("copy comment of compact source %d: %w", source.JobID, err)
			}
		}
	}
	return nil
}

func validateStructuredOutputForWrite(raw jsontext.Value) error {
	if len(raw) == 0 {
		return nil
	}
	if _, err := structuredreview.Decode(raw); err != nil {
		return fmt.Errorf("validate structured review output: %w", err)
	}
	return nil
}

// FailJob marks a job as failed with an error message.
// Only updates if job is still in 'running' state and owned by the given worker
// (respects cancellation and prevents stale workers from failing reclaimed jobs).
// Pass empty workerID to skip the ownership check (for admin/test callers).
// Returns true if the job was actually updated (false when ownership or status
// check prevented the update).
func (db *DB) FailJob(jobID int64, workerID string, errorMsg string) (bool, error) {
	if workerID != "" {
		return db.failJob(context.Background(), jobID, errorMsg, " AND worker_id = ?", workerID)
	}
	return db.failJob(context.Background(), jobID, errorMsg, "")
}

// FailJobAttempt fails only the running attempt with the given worker and start time.
func (db *DB) FailJobAttempt(ctx context.Context, jobID int64, workerID, startedAt, errorMsg string) (bool, error) {
	return db.failJob(ctx, jobID, errorMsg, " AND worker_id = ? AND started_at = ?", workerID, startedAt)
}

func (db *DB) failJob(ctx context.Context, jobID int64, errorMsg, predicate string, attemptArgs ...any) (bool, error) {
	finished := time.Now()
	now := finished.Format(time.RFC3339)
	args := append([]any{preciseTimestampAt(finished), errorMsg, now, jobID}, attemptArgs...)
	result, err := db.ExecContext(ctx, `UPDATE review_jobs SET status = 'failed', finished_at = ?, error = ?, updated_at = ? WHERE id = ? AND status = 'running'`+predicate, args...)
	if err != nil {
		return false, err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	return rows > 0, nil
}

// SkipJob ends the worker's running attempt as skipped, with a reason. A
// skipped review ran no agent and has no verdict. It reports whether the job
// was still running on that worker.
func (db *DB) SkipJob(ctx context.Context, jobID int64, workerID, reason string) (bool, error) {
	finished := time.Now()
	result, err := db.ExecContext(ctx, `
		UPDATE review_jobs
		SET status = 'skipped', skip_reason = ?, finished_at = ?, updated_at = ?
		WHERE id = ? AND status = 'running' AND worker_id = ?
	`, sanitizeSkipReason(reason), preciseTimestampAt(finished), finished.Format(time.RFC3339), jobID, workerID)
	if err != nil {
		return false, err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	return rows > 0, nil
}

// CancelScheduledForReview cancels only the specified running attempt while review demand remains.
func (db *DB) CancelScheduledForReview(ctx context.Context, jobID int64, workerID, startedAt string) (bool, error) {
	now := time.Now()
	args := []any{preciseTimestampAt(now), now.Format(time.RFC3339), jobID, JobSourceScheduled, workerID, startedAt}
	args = append(args, claimCandidateArgs(now)...)
	args = append(args, foregroundReviewArgs()...)
	result, err := db.ExecContext(ctx, `UPDATE review_jobs SET status = 'canceled', finished_at = ?, updated_at = ?
 WHERE id = ? AND status = 'running' AND source = ? AND worker_id = ? AND started_at = ? AND EXISTS
 (SELECT 1 FROM review_jobs candidate WHERE `+claimCandidate+` AND `+foregroundReviewCandidate+`)`, args...)
	if err != nil {
		return false, err
	}
	count, err := result.RowsAffected()
	return count > 0, err
}

// CancelJob marks a running or queued job as canceled
func (db *DB) CancelJob(jobID int64) error {
	finished := time.Now()
	now := finished.Format(time.RFC3339)
	result, err := db.Exec(`
		UPDATE review_jobs
		SET status = 'canceled', finished_at = ?, updated_at = ?
		WHERE id = ? AND status IN ('queued', 'running')
	`, preciseTimestampAt(finished), now, jobID)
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
	return nil
}

// MarkJobApplied transitions a fix job from done to applied.
func (db *DB) MarkJobApplied(jobID int64) error {
	now := time.Now().Format(time.RFC3339)
	result, err := db.Exec(`
		UPDATE review_jobs
		SET status = 'applied', updated_at = ?
		WHERE id = ? AND status = 'done' AND job_type = 'fix'
	`, now, jobID)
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
	return nil
}

// MarkJobRebased transitions a done fix job to the "rebased" terminal state.
// This indicates the patch was stale and a new rebase job was triggered.
func (db *DB) MarkJobRebased(jobID int64) error {
	now := time.Now().Format(time.RFC3339)
	result, err := db.Exec(`
		UPDATE review_jobs
		SET status = 'rebased', updated_at = ?
		WHERE id = ? AND status = 'done' AND job_type = 'fix'
	`, now, jobID)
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
	return nil
}

type ReenqueueOpts struct {
	Agent         string
	Model         string
	Provider      string
	Reasoning     string
	ReviewType    string
	MinSeverity   string
	BackupAgent   string
	BackupModel   string
	RestorePlan   bool
	ScheduleRetry *AnalysisScheduleEntry
}

// ErrAccountableCompactRerun protects the sole saved compact result after its
// sources may have closed and it is their only remaining actionable carrier.
var ErrAccountableCompactRerun = errors.New("this completed compact review cannot be rerun; run roborev compact again")

// ReenqueueJob resets a completed, failed, or canceled job back to queued status.
// This allows manual re-running of jobs to get a fresh review.
// For done jobs, the existing review is deleted to avoid unique constraint violations.
func (db *DB) ReenqueueJob(jobID int64, opts ReenqueueOpts) error {
	_, _, err := db.ReenqueueJobWithRequest(jobID, opts, uuid.Nil())
	return err
}

// ReenqueueJobWithRequest resets a terminal job and records a stable result for
// requestID in the same transaction. Repeating requestID returns the original
// result with replayed=true without resetting the active attempt again.
func (db *DB) ReenqueueJobWithRequest(
	jobID int64, opts ReenqueueOpts, requestID uuid.UUID,
) (resultJobID int64, replayed bool, err error) {
	db.attempts.mu.Lock()
	defer db.attempts.mu.Unlock()
	machineID, err := db.GetMachineID()
	if err != nil {
		return 0, false, err
	}
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		return 0, false, err
	}
	defer conn.Close()

	if err := beginImmediate(ctx, conn); err != nil {
		return 0, false, err
	}
	committed := false
	defer func() {
		if !committed {
			if err := rollbackConn(conn); err != nil {
				log.Printf("jobs ReenqueueJob: rollback failed: %v", err)
			}
		}
	}()
	if requestID != uuid.Nil() {
		result, found, err := lookupRerunRequest(ctx, conn, requestID, jobID)
		if err != nil {
			return 0, false, err
		}
		if found {
			if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
				return 0, false, err
			}
			committed = true
			return result.JobID, true, nil
		}
	}

	// A pulled terminal job can still have a displaced local agent unwinding.
	// Keep its output and cancellation registration exclusive until cleanup.
	if db.attempts.active[jobID] != nil {
		return 0, false, sql.ErrNoRows
	}
	var previousEnqueuedAt, jobType, jobStatus string
	var hasReview bool
	if err := conn.QueryRowContext(ctx, `SELECT j.enqueued_at, j.job_type, j.status,
		EXISTS(SELECT 1 FROM reviews rv WHERE rv.job_id=j.id)
		FROM review_jobs j
		WHERE j.id=?`, jobID).Scan(&previousEnqueuedAt, &jobType, &jobStatus, &hasReview); err != nil {
		return 0, false, err
	}
	// Reject under the same transaction lock as deletion/reset, including direct
	// storage callers.
	if jobType == JobTypeCompact && jobStatus == string(JobStatusDone) && hasReview {
		return 0, false, ErrAccountableCompactRerun
	}
	// Delete any existing review for this job (for done jobs being rerun)
	_, err = conn.ExecContext(ctx, `DELETE FROM reviews WHERE job_id = ?`, jobID)
	if err != nil {
		return 0, false, err
	}

	now := time.Now()
	// PostgreSQL stores microseconds. Advance beyond the stored attempt at
	// that precision even if this machine's clock is behind its predecessor.
	nextAttempt := now.Truncate(time.Microsecond)
	previousAttempt := parseSQLiteTime(previousEnqueuedAt).Truncate(time.Microsecond)
	if !nextAttempt.After(previousAttempt) {
		nextAttempt = previousAttempt.Add(time.Microsecond)
	}
	enqueuedAt := preciseTimestampAt(nextAttempt)
	updatedAt := now.Format(time.RFC3339)

	// Preserve the archive, but do not restore an earlier attempt as this
	// rerun's canonical review if the new execution fails without output.
	if _, err := conn.ExecContext(ctx, `UPDATE legacy_reviews SET resolved_at = ? WHERE job_id = ? AND resolved_at IS NULL`, updatedAt, jobID); err != nil {
		return 0, false, err
	}

	// Reset job status and replace effective execution settings with the
	// newly resolved values for this rerun. Clear prompt_prebuilt and prompt
	// for ordinary review jobs so they rebuild from current git/config state.
	// A caller-supplied review prompt cannot be regenerated from the checkout.
	// Restore its prebuilt flag from source because sync does not carry the flag.
	// Stored-prompt jobs (task, compact, fix, insights, goal_review) keep their prompt
	// since the worker needs it and cannot regenerate it from git.
	//
	// The local machine owns this new attempt, including an imported job, so
	// its prompt and dependent reviews/comments can be uploaded.
	// synced_at is cleared because this attempt's cost metadata is cleared: if
	// the rerun completes unpriced in the same RFC3339 second as the prior
	// sync, the second-precise updated_at vs synced_at comparison would compare
	// equal and never re-push, leaving stale spend in PostgreSQL. A NULL
	// synced_at always re-selects the row (see SaveJobTokenUsage, which clears
	// it on the symmetric cost-write path). The other attempt resets (RetryJob,
	// FailoverJob, ResetStaleJobs, PromoteClassifyToDesignReview) clear it for
	// the same reason.
	result, err := conn.ExecContext(ctx, `
		UPDATE review_jobs
		SET status = 'queued', budget_routing_locked = 0, enqueued_at = ?, source_machine_id = ?, worker_id = NULL, started_at = NULL, finished_at = NULL, error = NULL, retry_count = 0, session_id = NULL, session_resumed = 0, resume_source_job_uuid = NULL, token_usage = NULL, command_line = NULL, `+resetAgentInvocationSQL+`, rubric_sha256 = NULL, synced_at = NULL,
		    agent = CASE WHEN ? THEN ? WHEN budget_original_agent != '' THEN budget_original_agent ELSE agent END,
		    model = ?, provider = ?,
		    reasoning = CASE WHEN ? THEN ? ELSE reasoning END,
		    review_type = CASE WHEN ? THEN ? ELSE review_type END,
		    min_severity = CASE WHEN ? THEN ? ELSE min_severity END,
		    backup_agent = CASE WHEN ? THEN ? WHEN budget_original_agent != '' THEN budget_original_backup_agent ELSE backup_agent END,
		    backup_model = CASE WHEN ? THEN ? WHEN budget_original_agent != '' THEN budget_original_backup_model ELSE backup_model END,
		    budget_original_agent = '', budget_original_backup_agent = '', budget_original_backup_model = '',
		    prompt_prebuilt = CASE WHEN source = ? THEN 1 ELSE 0 END,
		    skip_reason = NULL,
		    updated_at = ?
		WHERE id = ?
		  AND (
		    status IN ('done', 'failed', 'skipped')
		    OR (status = 'canceled' AND worker_id IS NULL)
		  )
	`, enqueuedAt, machineID,
		opts.RestorePlan || opts.Agent != "", opts.Agent,
		nullString(opts.Model), nullString(opts.Provider),
		opts.RestorePlan, opts.Reasoning,
		opts.RestorePlan, opts.ReviewType,
		opts.RestorePlan, normalizeMinSeverityForWrite(opts.MinSeverity),
		opts.RestorePlan, opts.BackupAgent,
		opts.RestorePlan, opts.BackupModel,
		JobSourceReviewPrompt,
		updatedAt, jobID)
	if err != nil {
		return 0, false, err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return 0, false, err
	}
	if rows == 0 {
		return 0, false, sql.ErrNoRows
	}
	if opts.ScheduleRetry != nil {
		var repoID int64
		if err := conn.QueryRowContext(ctx, `SELECT repo_id FROM review_jobs WHERE id = ?`, jobID).Scan(&repoID); err != nil {
			return 0, false, err
		}
		entries, err := analysisScheduleRetry(ctx, conn, repoID)
		if err != nil {
			return 0, false, err
		}
		found := false
		for _, entry := range entries {
			if entry.Job == jobID {
				found = true
				break
			}
		}
		if !found {
			entries = append(entries, *opts.ScheduleRetry)
			if err := setAnalysisScheduleRetry(ctx, conn, repoID, entries); err != nil {
				return 0, false, err
			}
		}
	}
	if _, err := conn.ExecContext(ctx, `
		UPDATE job_content
		SET patch = NULL,
		    prompt = CASE WHEN (SELECT job_type FROM review_jobs WHERE id = job_content.job_id)
		                  IN ('task', 'compact', 'fix', 'insights', 'goal_review')
		                  OR (SELECT source FROM review_jobs WHERE id = job_content.job_id) = ?
		             THEN prompt ELSE NULL END
		WHERE job_id = ?`, JobSourceReviewPrompt, jobID); err != nil {
		return 0, false, fmt.Errorf("reset job %d content: %w", jobID, err)
	}
	if requestID != uuid.Nil() {
		if err := recordRerunRequest(ctx, conn, requestID, jobID, jobID, nil); err != nil {
			return 0, false, err
		}
	}

	_, err = conn.ExecContext(ctx, "COMMIT")
	if err != nil {
		return 0, false, err
	}
	committed = true
	return jobID, false, nil
}

// ReleaseCanceledJob clears ownership only after the canceled worker has
// finished unwinding. ReenqueueJobWithRequest requires this release so an old
// attempt cannot overlap a new attempt that reuses the same job row.
func (db *DB) ReleaseCanceledJob(jobID int64, workerID string) (bool, error) {
	result, err := db.Exec(`
		UPDATE review_jobs
		SET worker_id = NULL, updated_at = ?
		WHERE id = ? AND status = 'canceled' AND worker_id = ?
	`, time.Now().Format(time.RFC3339), jobID, workerID)
	if err != nil {
		return false, err
	}
	rows, err := result.RowsAffected()
	return rows > 0, err
}

type RerunRequestResult struct {
	JobID        int64
	PanelRunUUID *uuid.UUID
}

// GetRerunRequest returns the stable result of a previously accepted rerun.
func (db *DB) GetRerunRequest(requestID uuid.UUID, sourceJobID int64) (RerunRequestResult, bool, error) {
	return lookupRerunRequest(context.Background(), db, requestID, sourceJobID)
}

func lookupRerunRequest(
	ctx context.Context, q interface {
		QueryRowContext(context.Context, string, ...any) *sql.Row
	}, requestID uuid.UUID, sourceJobID int64,
) (RerunRequestResult, bool, error) {
	var result RerunRequestResult
	var storedSourceID int64
	err := q.QueryRowContext(ctx, `
		SELECT source_job_id, result_job_id, NULLIF(panel_run_uuid, '')
		FROM rerun_requests WHERE request_id = ?
	`, requestID).Scan(&storedSourceID, &result.JobID, &result.PanelRunUUID)
	if errors.Is(err, sql.ErrNoRows) {
		return RerunRequestResult{}, false, nil
	}
	if err != nil {
		return RerunRequestResult{}, false, err
	}
	if storedSourceID != sourceJobID {
		return RerunRequestResult{}, false, fmt.Errorf(
			"rerun request %q belongs to job %d", requestID, storedSourceID,
		)
	}
	return result, true, nil
}

func lookupPanelRerunBySource(
	ctx context.Context, q interface {
		QueryRowContext(context.Context, string, ...any) *sql.Row
	}, sourceJobID int64,
) (RerunRequestResult, bool, error) {
	var result RerunRequestResult
	err := q.QueryRowContext(ctx, `
		SELECT rr.result_job_id, NULLIF(rr.panel_run_uuid, '')
		FROM rerun_requests rr
		WHERE rr.source_job_id = ?
		  AND COALESCE(rr.panel_run_uuid, '') != ''
		  AND (EXISTS (
			SELECT 1
			FROM review_jobs j
			WHERE j.panel_run_uuid = rr.panel_run_uuid
			  AND (
				j.status IN ('queued', 'running')
				OR (j.status = 'canceled' AND COALESCE(j.worker_id, '') != '')
			  )
		  ) OR EXISTS (
			SELECT 1 FROM ci_pr_panels p
			WHERE p.panel_run_uuid = rr.panel_run_uuid
			  AND p.posted_at IS NULL AND p.retired_at IS NULL
		  ))
		ORDER BY rr.created_at DESC, rr.result_job_id DESC
		LIMIT 1
	`, sourceJobID).Scan(&result.JobID, &result.PanelRunUUID)
	if errors.Is(err, sql.ErrNoRows) {
		return RerunRequestResult{}, false, nil
	}
	if err != nil {
		return RerunRequestResult{}, false, err
	}
	return result, true, nil
}

func recordRerunRequest(
	ctx context.Context, exec execer, requestID uuid.UUID, sourceJobID, resultJobID int64, panelRunUUID *uuid.UUID,
) error {
	_, err := exec.ExecContext(ctx, `
		INSERT INTO rerun_requests (request_id, source_job_id, result_job_id, panel_run_uuid)
		VALUES (?, ?, ?, ?)
	`, requestID, sourceJobID, resultJobID, panelRunUUID)
	return err
}

// getJobByIDTx reads a job on the transaction's connection. It is used only to
// return an existing idempotent panel-rerun result.
func (db *DB) getJobByIDTx(
	ctx context.Context,
	q interface {
		QueryRowContext(context.Context, string, ...any) *sql.Row
	},
	jobID int64,
) (*ReviewJob, error) {
	var job ReviewJob
	err := q.QueryRowContext(ctx, `SELECT id, panel_run_uuid FROM review_jobs WHERE id = ?`, jobID).
		Scan(&job.ID, &job.PanelRunUUID)
	return &job, err
}

// RetryJob requeues a running job for retry if retry_count < maxRetries.
// When workerID is non-empty the update is scoped to the owning worker,
// preventing a stale/zombie worker from requeuing a reclaimed job.
// Pass empty workerID to skip the ownership check (for admin/test callers).
//
// retryBackoff, when > 0, defers the requeued job from being claimed until
// now + retryBackoff. This avoids rapid concurrent agent startups racing on
// shared agent state (notably opencode's sqlite WAL).
func (db *DB) RetryJob(jobID int64, workerID string, maxRetries int, retryBackoff time.Duration) (bool, error) {
	var notBefore any
	if retryBackoff > 0 {
		notBefore = preciseTimestampAt(time.Now().Add(retryBackoff))
	}

	var result sql.Result
	var err error
	if workerID != "" {
		result, err = db.Exec(`
			UPDATE review_jobs
			SET status = 'queued', worker_id = NULL, started_at = NULL, finished_at = NULL, error = NULL, retry_count = retry_count + 1, session_id = NULL, session_resumed = 0, resume_source_job_uuid = NULL, token_usage = NULL, command_line = NULL, `+resetAgentInvocationSQL+`, rubric_sha256 = `+preservePrebuiltRubricSQL+`, synced_at = NULL, retry_not_before = ?
			WHERE id = ? AND retry_count < ? AND status = 'running' AND worker_id = ?
		`, notBefore, jobID, maxRetries, workerID)
	} else {
		result, err = db.Exec(`
			UPDATE review_jobs
			SET status = 'queued', worker_id = NULL, started_at = NULL, finished_at = NULL, error = NULL, retry_count = retry_count + 1, session_id = NULL, session_resumed = 0, resume_source_job_uuid = NULL, token_usage = NULL, command_line = NULL, `+resetAgentInvocationSQL+`, rubric_sha256 = `+preservePrebuiltRubricSQL+`, synced_at = NULL, retry_not_before = ?
			WHERE id = ? AND retry_count < ? AND status = 'running'
		`, notBefore, jobID, maxRetries)
	}
	if err != nil {
		return false, err
	}

	rows, err := result.RowsAffected()
	if err != nil {
		return false, err
	}

	return rows > 0, nil
}

// FailoverJobToTarget stores panel progress in the same update that transfers
// the job. Only an explicit panel target may switch models on the same agent.
func (db *DB) FailoverJobToTarget(ctx context.Context, jobID int64, workerID, backupAgent, backupModel, provider, snapshot string) (bool, error) {
	if backupAgent == "" {
		return false, nil
	}
	result, err := db.ExecContext(ctx, `
		UPDATE review_jobs
		SET agent = ?, budget_routing_locked = 1,
		    model = ?,
		    provider = CASE WHEN ? THEN ? ELSE provider END,
		    panel_member_config_json = COALESCE(?, panel_member_config_json),
		    retry_count = 0,
		    status = 'queued',
		    worker_id = NULL,
		    started_at = NULL,
		    finished_at = NULL,
		    error = NULL,
		    session_id = NULL,
		    session_resumed = 0,
		    resume_source_job_uuid = NULL,
		    token_usage = NULL,
		    command_line = NULL,
		    `+resetAgentInvocationSQL+`, rubric_sha256 = `+preservePrebuiltRubricSQL+`,
		    synced_at = NULL,
		    retry_not_before = NULL
		WHERE id = ?
		  AND status = 'running'
		  AND worker_id = ?
		  AND (? OR agent != ?)
	`, backupAgent, nullString(backupModel), snapshot != "", nullString(provider), nullString(snapshot), jobID, workerID, snapshot != "", backupAgent)
	if err != nil {
		return false, err
	}
	rows, err := result.RowsAffected()
	return rows > 0, err
}

// GetJobRetryCount returns the retry count for a job
func (db *DB) GetJobRetryCount(jobID int64) (int, error) {
	var count int
	err := db.QueryRow(`SELECT retry_count FROM review_jobs WHERE id = ?`, jobID).Scan(&count)
	return count, err
}

// ListJobsOption configures optional filters for ListJobs.
type ListJobsOption func(*listJobsOptions)

// emptyBranchCondition matches branchless jobs. Requires review_jobs aliased as "j".
const emptyBranchCondition = "(j.branch = '' OR j.branch IS NULL OR j.branch = '(none)')"

type listJobsOptions struct {
	gitRef             string
	rangeFallback      bool
	gitRefsOrRanges    bool
	activeOrJobIDs     []int64
	activeOrJobIDsSet  bool
	gitRefs            []string
	search             string
	branch             string
	branchEmpty        bool
	branchIncludeEmpty bool
	closed             *bool
	closedJobColumn    bool
	includeTotals      bool
	openFailedReviews  bool
	jobType            string
	excludeJobType     string
	analysisType       string
	analysisFiles      []string
	hideClassifyJobs   bool
	repoPrefix         string
	repoPaths          []string
	repoIDs            []int64
	repoIDsSet         bool
	historyCheckout    int64
	beforeCursor       *int64
	sort               JobSort
	sortAfter          *JobSortPosition
	panelRun           uuid.UUID
	excludePanelRole   string
	omitPrompt         bool
	omitActivePrompt   bool
	includeFindings    bool
	failedReviewsSince *time.Time
	failedReviewsAsOf  time.Time
}

// selective reports whether a filter can seek jobs through its own index
// instead of walking every closed job in enqueue order.
func (o listJobsOptions) selective(statusFilter, repoFilter string) bool {
	// Repository sets, prefixes, and branch disjunctions cannot read one index
	// range in enqueue order, so closed pages need the closed-position index.
	// Done status does not narrow closed reviews, which belong to done jobs.
	return (statusFilter != "" && statusFilter != string(JobStatusDone)) || repoFilter != "" || len(o.repoPaths) == 1 || len(o.repoIDs) == 1 ||
		(o.branch != "" && !o.branchEmpty && !o.branchIncludeEmpty) || o.gitRef != "" || o.panelRun != uuid.Nil()
}

// WithFailedReviewsInWindow selects completed review, range, dirty, or
// synthesis jobs with a failed verdict, finished between since and asOf
// inclusive at millisecond resolution. Done jobs without a finish time are
// excluded.
func WithFailedReviewsInWindow(since, asOf time.Time) ListJobsOption {
	return func(o *listJobsOptions) {
		o.failedReviewsSince = &since
		o.failedReviewsAsOf = asOf
	}
}

// WithRangeFallback includes ranges ending at a commit without an exact review.
func WithRangeFallback() ListJobsOption {
	return func(o *listJobsOptions) { o.rangeFallback = true }
}

// WithGitRef filters jobs by git ref.
func WithGitRef(ref string) ListJobsOption {
	return func(o *listJobsOptions) { o.gitRef = ref }
}

// WithActiveOrJobIDs selects active jobs, previously observed jobs, and the
// newest code review of each requested ref or range, so a review canceled or
// failed before the caller first looked still shows.
func WithActiveOrJobIDs(ids []int64) ListJobsOption {
	return func(o *listJobsOptions) {
		o.activeOrJobIDsSet = true
		o.activeOrJobIDs = ids
	}
}

// WithGitRefsOrRanges selects jobs whose git ref is one of refs or a range
// ref (a..b or a...b), in any status. Empty refs are skipped; with no refs it
// matches range refs only.
func WithGitRefsOrRanges(refs ...string) ListJobsOption {
	return func(o *listJobsOptions) {
		o.gitRefsOrRanges = true
		for _, ref := range refs {
			if ref != "" {
				o.gitRefs = append(o.gitRefs, ref)
			}
		}
	}
}

// WithSearch matches jobs whose git ref, or the head of a range ref, starts
// with query, or whose branch contains it. A number, optionally written as
// "#123" or "PR 123", also matches CI reviews of that pull request.
func WithSearch(query string) ListJobsOption {
	return func(o *listJobsOptions) { o.search = strings.TrimSpace(query) }
}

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

// WithAnalysisType filters jobs by the recorded analysis type.
func WithAnalysisType(analysisType string) ListJobsOption {
	return func(o *listJobsOptions) { o.analysisType = analysisType }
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

// WithAnalysisFile filters jobs by exact membership in the recorded file list.
func WithAnalysisFile(file string) ListJobsOption {
	return func(o *listJobsOptions) {
		if file != "" {
			o.analysisFiles = append(o.analysisFiles, file)
		}
	}
}

// WithBranch filters jobs by exact branch name.
func WithBranch(branch string) ListJobsOption {
	return func(o *listJobsOptions) { o.branch = branch }
}

// WithEmptyBranch filters jobs whose branch is empty, unset, or the "(none)" backfill sentinel.
func WithEmptyBranch() ListJobsOption {
	return func(o *listJobsOptions) { o.branchEmpty = true }
}

// WithBranchOrEmpty filters jobs by branch name, also including jobs
// with no branch set (empty string or NULL).
func WithBranchOrEmpty(branch string) ListJobsOption {
	return func(o *listJobsOptions) {
		o.branch = branch
		o.branchIncludeEmpty = true
	}
}

// WithClosed filters jobs by closed state (true/false).
func WithClosed(closed bool) ListJobsOption {
	return func(o *listJobsOptions) { o.closed = &closed }
}

// WithOpenFailedReviews selects jobs with an open review and a stored failed verdict.
func WithOpenFailedReviews() ListJobsOption {
	return func(o *listJobsOptions) { o.openFailedReviews = true }
}

// WithoutPrompt selects an empty string in place of the prompt column for
// terminal jobs so metadata-only listings never read their stored prompts.
// Prompts embed full diffs, so on repos with a long review history hydrating
// them costs tens of megabytes of SQLite reads and string allocations per
// listing. Queued/running jobs keep their prompt: the active set is small and
// the TUI prompt view renders it straight from list rows.
func WithoutPrompt() ListJobsOption {
	return func(o *listJobsOptions) { o.omitPrompt = true }
}

// WithoutAnyPrompt is WithoutPrompt for callers that never render prompts, so
// queued and running jobs skip the prompt column too.
func WithoutAnyPrompt() ListJobsOption {
	return func(o *listJobsOptions) { o.omitPrompt, o.omitActivePrompt = true, true }
}

// WithJobTotals includes total jobs and distinct repositories in aggregate stats.
func WithJobTotals() ListJobsOption {
	return func(o *listJobsOptions) { o.includeTotals = true }
}

// WithFindingCounts requests the nullable finding-count projection for listed jobs.
func WithFindingCounts() ListJobsOption {
	return func(o *listJobsOptions) { o.includeFindings = true }
}

// WithJobType filters jobs by job_type (e.g. "fix", "review").
func WithJobType(jobType string) ListJobsOption {
	return func(o *listJobsOptions) { o.jobType = jobType }
}

// WithExcludeJobType excludes jobs of the given type.
func WithExcludeJobType(jobType string) ListJobsOption {
	return func(o *listJobsOptions) { o.excludeJobType = jobType }
}

// WithHideClassifyJobs excludes auto-design-router byproducts: rows
// with job_type='classify' (the routing decision itself) and rows
// with status='skipped' (the terminal state for skipped design
// reviews). Both clauses are scoped to source='auto_design' so a
// future pipeline that creates classify jobs or skipped jobs for a
// different reason is not silently swallowed by this filter.
func WithHideClassifyJobs() ListJobsOption {
	return func(o *listJobsOptions) { o.hideClassifyJobs = true }
}

// WithBeforeCursor resumes after the enqueue-time position of the cursor job.
// Unknown cursor IDs retain the legacy numeric-ID fallback.
func WithBeforeCursor(id int64) ListJobsOption {
	return func(o *listJobsOptions) { o.beforeCursor = &id }
}

// WithRepoPrefix filters jobs to repos whose root_path starts with the given prefix.
func WithRepoPrefix(prefix string) ListJobsOption {
	return func(o *listJobsOptions) {
		// Trim trailing slash so LIKE "prefix/%"  doesn't become "prefix//%".
		// Root prefix "/" trims to "" which disables the filter (all repos match).
		o.repoPrefix = escapeLike(normalizeRepoPathPrefix(prefix))
	}
}

// WithRepoIDs intersects every query filter with stable repository identities.
// An explicitly empty set denies all rows, including aggregate counts.
func WithRepoIDs(ids []int64) ListJobsOption {
	return func(o *listJobsOptions) {
		o.repoIDs = append([]int64(nil), ids...)
		o.repoIDsSet = true
	}
}

// WithHistoryCheckout keeps checkout-specific jobs such as dirty reviews
// and fixes local while including committed reviews from sibling checkouts.
func WithHistoryCheckout(id int64) ListJobsOption {
	return func(o *listJobsOptions) { o.historyCheckout = id }
}

// WithRepoPaths filters jobs to the given set of repo root paths via an
// IN clause. Used for display names that map to multiple repos, so the
// daemon scopes the query server-side instead of returning every job for
// the client to filter. An empty slice disables the filter.
func WithRepoPaths(paths []string) ListJobsOption {
	return func(o *listJobsOptions) { o.repoPaths = paths }
}

// WithPanelRun filters jobs to a single panel run (member + synthesis rows).
func WithPanelRun(id uuid.UUID) ListJobsOption {
	return func(o *listJobsOptions) { o.panelRun = id }
}

// WithExcludePanelRole excludes jobs with the given panel_role (e.g. "member"),
// so the default listing and SHA-resolution path stay parent-only — the same
// caller-driven exclusion mechanism fix jobs use via WithExcludeJobType.
func WithExcludePanelRole(role string) ListJobsOption {
	return func(o *listJobsOptions) { o.excludePanelRole = role }
}

// foldedColumn is column in the form LIKE compares with folded text. LIKE
// already ignores ASCII case, so roborev_fold, which is slow over many rows,
// runs only on text with more bytes than characters.
func foldedColumn(column string) string {
	return fmt.Sprintf("CASE WHEN octet_length(%[1]s) > length(%[1]s) THEN roborev_fold(%[1]s) ELSE %[1]s END", column)
}

// escapeLike escapes SQL LIKE wildcards (% and _) in a literal string.
// Uses '!' as the ESCAPE character to avoid conflicts with backslashes
// in Windows paths stored in root_path.
func escapeLike(s string) string {
	s = strings.ReplaceAll(s, "!", "!!")
	s = strings.ReplaceAll(s, "%", "!%")
	s = strings.ReplaceAll(s, "_", "!_")
	return s
}

func collectListJobsOptions(opts ...ListJobsOption) listJobsOptions {
	var o listJobsOptions
	for _, opt := range opts {
		opt(&o)
	}
	return o
}

// Typed rows identify their review kind, so finding counts only need diff_content for legacy rows.
func findingCountsDiffContentExpr(includeFindings bool) string {
	if !includeFindings {
		return "NULL"
	}
	return `CASE WHEN COALESCE(j.job_type, '') = ''
			AND (j.commit_id IS NOT NULL OR j.git_ref = 'dirty'
				OR jc.diff_content IS NOT NULL OR instr(j.git_ref, '..') > 0)
			THEN ` + jobDiffExpr + ` ELSE NULL END`
}

// logicalCodeReviewJobSQL is shared by finding outcomes and insights excerpts.
// The legacy diff check reads presence without loading the diff payload.
const logicalCodeReviewJobSQL = `(j.job_type IN ('review','range','dirty','synthesis')
 OR (COALESCE(j.job_type,'')='' AND (j.commit_id IS NOT NULL OR j.git_ref='dirty' OR instr(j.git_ref,'..')>0
 OR EXISTS (SELECT 1 FROM job_content legacy_content WHERE legacy_content.job_id=j.id AND legacy_content.diff_content IS NOT NULL))))`

func (o listJobsOptions) appendHistoryFilter(conditions []string, args []any) ([]string, []any) {
	if o.repoIDsSet {
		clause, values := repoIDFilter(o.repoIDs)
		conditions = append(conditions, clause)
		args = append(args, values...)
	}
	if o.historyCheckout != 0 {
		// A ref lookup must select the same job as ReviewByRef, even when
		// a newer fix or classifier has inherited the same ref.
		if o.gitRef != "" && !o.rangeFallback {
			conditions = append(conditions, latestRefReviewSQL)
		}
		conditions = append(conditions, `(j.repo_id = ? OR j.job_type = 'compact' OR
			(j.git_ref NOT IN ('','dirty') AND j.job_type IN ('review','range','synthesis')))`)
		args = append(args, o.historyCheckout)
	}
	return conditions, args
}

func buildJobFilterClause(statusFilter, repoFilter string, o listJobsOptions, enqueueOrder bool) (string, []any) {
	var args []any
	var conditions []string
	if o.openFailedReviews {
		conditions = append(conditions, `j.id IN (
			SELECT job_id FROM reviews INDEXED BY idx_reviews_open_failed
			WHERE closed = 0 AND verdict_bool = 0)`)
	}

	if statusFilter != "" {
		statusColumn := "j.status"
		if statusFilter == string(JobStatusDone) && enqueueOrder {
			// Done usually matches most jobs. Disqualify the status index so
			// SQLite can walk enqueue positions and stop when the page is full.
			statusColumn = "+j.status"
		}
		conditions = append(conditions, statusColumn+" = ?")
		args = append(args, statusFilter)
	}
	if o.failedReviewsSince != nil {
		// The indexed probe lets SQLite skip non-failing reviews before the full verdict check.
		conditions = append(conditions,
			"j.finished_at IS NOT NULL",
			"datetime(j.finished_at) BETWEEN datetime(?) AND datetime(?)",
			"julianday(j.finished_at) BETWEEN julianday(?) AND julianday(?)",
			"rv.verdict_bool = 0",
			"COALESCE(j.error, '') = ''",
			logicalCodeReviewJobSQL)
		since := o.failedReviewsSince.UTC().Format(time.RFC3339Nano)
		asOf := o.failedReviewsAsOf.UTC().Format(time.RFC3339Nano)
		args = append(args, since, asOf, since, asOf)
	}

	// Repo scoping precedence: a single positional repoFilter wins, then a
	// multi-repo IN set (display names spanning repos), then a path prefix.
	// At most one applies so the clauses never compound into an empty result.
	switch {
	case repoFilter != "":
		conditions = append(conditions, "r.root_path = ?")
		args = append(args, repoFilter)
	case len(o.repoPaths) > 0:
		placeholders := make([]string, len(o.repoPaths))
		for i, p := range o.repoPaths {
			placeholders[i] = "?"
			args = append(args, p)
		}
		conditions = append(conditions, "r.root_path IN ("+strings.Join(placeholders, ",")+")")
	case o.repoPrefix != "":
		conditions = append(conditions, "r.root_path LIKE ? || '/%' ESCAPE '!'")
		args = append(args, o.repoPrefix)
	}
	conditions, args = o.appendHistoryFilter(conditions, args)

	if o.gitRef != "" && o.rangeFallback {
		target, values := reviewTargetSQL(o.gitRef, o.repoIDs, true)
		conditions = append(conditions, target)
		args = append(args, values...)
	} else if o.gitRef != "" {
		conditions = append(conditions, "j.git_ref = ?")
		args = append(args, o.gitRef)
	}
	if o.activeOrJobIDsSet {
		clause := "j.status IN ('queued', 'running')"
		refs := "j.git_ref LIKE '%..%'"
		if len(o.gitRefs) > 0 {
			placeholders := make([]string, len(o.gitRefs))
			for i, ref := range o.gitRefs {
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
		if len(o.activeOrJobIDs) > 0 {
			placeholders := make([]string, len(o.activeOrJobIDs))
			for i, id := range o.activeOrJobIDs {
				placeholders[i] = "?"
				args = append(args, id)
			}
			clause += " OR j.id IN (" + strings.Join(placeholders, ",") + ")"
		}
		conditions = append(conditions, "("+clause+")")
	}
	if o.gitRefsOrRanges {
		clause := "j.git_ref LIKE '%..%'"
		if len(o.gitRefs) > 0 {
			placeholders := make([]string, len(o.gitRefs))
			for i, ref := range o.gitRefs {
				placeholders[i] = "?"
				args = append(args, ref)
			}
			clause = "j.git_ref IN (" + strings.Join(placeholders, ",") + ") OR " + clause
		}
		conditions = append(conditions, "("+clause+")")
	}
	if o.search != "" {
		folded := textmatch.Fold(o.search)
		escaped := escapeLike(folded)
		ref, branch := foldedColumn("j.git_ref"), foldedColumn("j.branch")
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
	if o.analysisType != "" {
		conditions = append(conditions, "j.analysis_type = ?")
		args = append(args, o.analysisType)
	}
	for _, analysisFile := range o.analysisFiles {
		conditions = append(conditions, analysisFileCondition)
		args = append(args, analysisFile, base64.StdEncoding.EncodeToString([]byte(analysisFile)))
	}
	if o.branchEmpty {
		conditions = append(conditions, emptyBranchCondition)
	} else if o.branch != "" {
		if o.branchIncludeEmpty {
			conditions = append(conditions, "(j.branch = ? OR j.branch = '' OR j.branch IS NULL)")
		} else {
			conditions = append(conditions, "j.branch = ?")
		}
		args = append(args, o.branch)
	}
	if o.closed != nil {
		if *o.closed {
			if o.closedJobColumn {
				conditions = append(conditions, "j.review_closed = 1")
			} else {
				conditions = append(conditions, "rv.closed = 1")
			}
		} else {
			if o.closedJobColumn {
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
				args = append(args, JobStatusFailed, JobStatusCanceled, JobStatusSkipped)
			}
		}
	}
	if o.jobType != "" {
		conditions = append(conditions, "j.job_type = ?")
		args = append(args, o.jobType)
	}
	if o.excludeJobType != "" {
		conditions = append(conditions, "j.job_type != ?")
		args = append(args, o.excludeJobType)
	}
	if o.hideClassifyJobs {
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
			JobTypeClassify, string(JobStatusSkipped))
	}
	if o.panelRun != uuid.Nil() {
		conditions = append(conditions, "j.panel_run_uuid = ?")
		args = append(args, o.panelRun)
	}
	if o.excludePanelRole != "" {
		// panel_role is nullable, so guard with COALESCE — a NULL role
		// (non-panel job) must NOT be excluded.
		conditions = append(conditions, "COALESCE(j.panel_role, '') != ?")
		args = append(args, o.excludePanelRole)
	}
	if o.beforeCursor != nil {
		conditions = append(conditions, "("+
			"(EXISTS (SELECT 1 FROM review_jobs cursor WHERE cursor.id = ?) AND ("+
			sqliteNormalizedTimestampExpr("j.enqueued_at")+", j.id) < (SELECT "+
			sqliteNormalizedTimestampExpr("cursor.enqueued_at")+", cursor.id "+
			"FROM review_jobs cursor WHERE cursor.id = ?)) OR "+
			"(NOT EXISTS (SELECT 1 FROM review_jobs cursor WHERE cursor.id = ?) AND j.id < ?))")
		args = append(args, *o.beforeCursor, *o.beforeCursor, *o.beforeCursor, *o.beforeCursor)
	}

	if len(conditions) == 0 {
		return "", args
	}
	return " WHERE " + strings.Join(conditions, " AND "), args
}

// listJobsQuery builds the ListJobs query. It returns the query, its
// arguments, and how many sort key columns follow the job columns.
func listJobsQuery(statusFilter, repoFilter string, limit, offset int, options listJobsOptions) (string, []any, int, error) {
	// Without a limit there are no bounded candidate pages to merge, so calculate elapsed for the full listing.
	if options.sort.Column != JobSortElapsed || limit <= 0 {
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
	if options.sort.Ascending {
		direction = " ASC"
	}
	query := "SELECT * FROM (" + first + ") UNION ALL SELECT * FROM (" + second + ") ORDER BY sort_key_0" + direction + ", id" + direction + " LIMIT ? OFFSET ?"
	args := append(firstArgs, secondArgs...)
	args = append(args, limit, offset)
	return query, args, count, nil
}

func listJobsQueryArm(statusFilter, repoFilter string, limit, offset int, options listJobsOptions, elapsedArm int) (string, []any, int, error) {
	// Metadata-only listings skip the prompt column for terminal jobs; the
	// scan still binds the same positional field, it just never touches the
	// large TEXT payload. Queued/running rows keep their prompt: the active
	// set is small and the TUI prompt view reads it straight from list rows.
	promptExpr := jobPromptExpr
	if options.omitActivePrompt {
		promptExpr = "''"
	} else if options.omitPrompt {
		promptExpr = "CASE WHEN j.status IN ('queued', 'running') THEN " + jobPromptExpr + " ELSE '' END"
	}
	structuredOutputExpr := "''"
	diffContentExpr := findingCountsDiffContentExpr(options.includeFindings)
	if options.includeFindings {
		structuredOutputExpr = "rv.structured_output"
	}
	// Each row also selects its sort keys, so the caller can resume after the
	// last row from the values this query ordered by.
	sortKeys, sortKeyArgs := jobSortKeys(options.sort, options.includeFindings)
	if elapsedArm == 1 {
		sortKeys, sortKeyArgs = []string{"j.sort_elapsed"}, nil
	}
	if options.sortAfter != nil && len(options.sortAfter.Keys) != len(sortKeys) {
		return "", nil, 0, fmt.Errorf("%w: %s sort takes %d keys, got %d",
			ErrInvalidSortPosition, options.sort.Column, len(sortKeys), len(options.sortAfter.Keys))
	}
	var sortKeyColumns strings.Builder
	for i, expr := range sortKeys {
		fmt.Fprintf(&sortKeyColumns, ",\n\t\t       %s AS sort_key_%d", expr, i)
	}
	enqueueOrder := options.sort.Column == "" || options.sort.Column == JobSortEnqueuedAt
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
		filterArgs = append(filterArgs, preciseTimestampAt(options.sort.AsOf))
	}
	jobsTable := "review_jobs j"
	if options.closed != nil && *options.closed && (options.sort.Column == "" || options.sort.Column == JobSortEnqueuedAt) &&
		!options.selective(statusFilter, repoFilter) {
		// Closed-position pages skip open history. Selectively filtered pages keep
		// their own repo, branch, ref, panel, status, or finished-time index.
		jobsTable += " INDEXED BY idx_review_jobs_closed_position"
		queryFilters += " AND j.review_closed = 1"
	} else if options.openFailedReviews {
		// Without statistics, SQLite otherwise scans the repo's job index.
		// NOT INDEXED keeps rowid lookups driven by the failed-review IN list.
		jobsTable += " NOT INDEXED"
	} else if options.failedReviewsSince != nil {
		// Like analyticsRowsQuery, seek the finished window through the covering
		// analytics index instead of scanning the repo in enqueue order.
		jobsTable += " INDEXED BY idx_review_jobs_analytics"
	}
	// Stored verdicts avoid loading a result body in queue listings. Review
	// verdicts come from JSON at write time; only free-form job types may
	// still need their output here. Keep the large text expressions lazy.
	query := `
		SELECT ` + jobWithReviewSelectColumns(
		resultJobSelectColumns(jobTextColumns{Prompt: promptExpr, Diff: diffContentExpr, Patch: "NULL"}), structuredOutputExpr,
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
	if options.sort.Ascending {
		direction, after = " ASC", ">"
	}
	if position := options.sortAfter; position != nil {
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
func (db *DB) ListJobs(statusFilter string, repoFilter string, limit, offset int, opts ...ListJobsOption) ([]ReviewJob, error) {
	options := collectListJobsOptions(opts...)
	query, args, sortKeyCount, err := listJobsQuery(statusFilter, repoFilter, limit, offset, options)
	if err != nil {
		return nil, err
	}
	// ListJobs has no context parameter; use a background context at this boundary.
	ctx := context.Background()
	var q querier = db.DB
	var tx *sql.Tx
	cached := options.sort.Column == JobSortClosed || options.sort.Column == JobSortCost ||
		options.sort.Column == JobSortFindings || (options.sort.Column == JobSortVerdict && options.includeFindings) ||
		(options.sort.Column == JobSortElapsed && limit > 0)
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
		filterOptions.beforeCursor = nil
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

	var jobs []ReviewJob
	for rows.Next() {
		var j ReviewJob
		var fields reviewJobScanFields
		var review jobReviewScanFields
		j.SortKey = make([]any, sortKeyCount)
		destinations := jobWithReviewScanDestinations(&j, &fields, &review)
		for i := range j.SortKey {
			destinations = append(destinations, &j.SortKey[i])
		}
		if err := rows.Scan(destinations...); err != nil {
			return nil, err
		}
		applyJobWithReviewScan(&j, fields, review, options.includeFindings)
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
	if err := db.attachExperimentAssignmentsToJobs(jobs); err != nil {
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
func (db *DB) CountJobStats(statusFilter, repoFilter string, opts ...ListJobsOption) (JobStats, error) {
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

func jobStatsQuery(statusFilter, repoFilter string, opts ...ListJobsOption) (string, []any) {
	o := collectListJobsOptions(opts...)
	o.closedJobColumn = true
	totals := "NULL, NULL,"
	if o.includeTotals {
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
	if repoFilter != "" || len(o.repoPaths) > 0 || o.repoPrefix != "" {
		query += " JOIN repos r ON r.id = j.repo_id"
	}
	queryFilters, args := buildJobFilterClause(statusFilter, repoFilter, o, false)
	return query + queryFilters, args
}

// CompletedJobModel records the agent and model fields for a successful job.
// For synthesis, Agent is the executed agent and the other agent fields retain
// the configured primary and backup needed to resolve its model.
type CompletedJobModel struct {
	Agent, Model                              string
	ConfiguredAgent, BackupAgent, BackupModel string
}

// ListCompletedJobModels excludes synthesis results produced without an agent.
func (db *DB) ListCompletedJobModels(ctx context.Context) ([]CompletedJobModel, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT agent, model, '', '', '' FROM review_jobs
		WHERE status IN ('done', 'applied', 'rebased') AND model <> ''
		  AND job_type <> ?
		UNION
		SELECT r.agent, COALESCE(j.model, ''), j.agent, j.backup_agent, j.backup_model
		FROM review_jobs j JOIN reviews r ON r.job_id = j.id
		WHERE j.status = 'done' AND j.job_type = ? AND j.agent_invoked = 1
		  AND (j.model <> '' OR j.backup_model <> '')
	`, JobTypeSynthesis, JobTypeSynthesis)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var models []CompletedJobModel
	for rows.Next() {
		var model CompletedJobModel
		if err := rows.Scan(&model.Agent, &model.Model, &model.ConfiguredAgent, &model.BackupAgent, &model.BackupModel); err != nil {
			return nil, err
		}
		models = append(models, model)
	}
	return models, rows.Err()
}

func (db *DB) GetJobByID(id int64) (*ReviewJob, error) {
	return db.GetJobByIDContext(context.Background(), id)
}

func (db *DB) GetJobByIDContext(ctx context.Context, id int64) (*ReviewJob, error) {
	job, err := db.readJobByID(ctx, id, jobTextAll)
	if err != nil {
		return nil, err
	}
	if err := db.attachExperimentAssignmentsContext(ctx, job); err != nil {
		return nil, err
	}
	return job, nil
}

// GetJobMetadataContext reads a job without its text or experiment assignments.
func (db *DB) GetJobMetadataContext(ctx context.Context, id int64) (*ReviewJob, error) {
	return db.readJobByID(ctx, id, jobTextNone)
}

func (db *DB) readJobByID(ctx context.Context, id int64, text jobTextColumns) (*ReviewJob, error) {
	var j ReviewJob
	var fields reviewJobScanFields
	err := db.QueryRowContext(ctx, `
		SELECT `+jobSelectColumns(text)+`
		FROM review_jobs j
		JOIN repos r ON r.id = j.repo_id
		LEFT JOIN commits c ON c.id = j.commit_id
		LEFT JOIN job_content jc ON jc.job_id = j.id
		WHERE j.id = ?
	`, id).Scan(jobScanDestinations(&j, &fields)...)
	if err != nil {
		return nil, err
	}
	applyReviewJobScan(&j, fields)
	return &j, nil
}

// GetJobDiffContent returns the stored dirty-diff blob for a job (empty string
// when the job has none). Only ClaimJob hydrates DiffContent on the full job;
// this targeted getter lets callers that loaded a job through a lighter query
// (GetPanelMembers, GetJobByID) recover the frozen diff without claiming.
func (db *DB) GetJobDiffContent(jobID int64) (string, error) {
	var diff string
	err := db.QueryRow(
		`SELECT COALESCE(zstd_decompress(jc.diff_content), '')
		 FROM review_jobs j LEFT JOIN job_content jc ON jc.job_id = j.id WHERE j.id = ?`,
		jobID,
	).Scan(&diff)
	if err != nil {
		return "", fmt.Errorf("get job diff content: %w", err)
	}
	return diff, nil
}

// GetJobDirtyFiles returns the stored unfiltered dirty file names for a job.
func (db *DB) GetJobDirtyFiles(jobID int64) ([]string, error) {
	var files sql.NullString
	err := db.QueryRow(
		"SELECT dirty_files FROM review_jobs WHERE id = ?",
		jobID,
	).Scan(&files)
	if err != nil {
		return nil, fmt.Errorf("get job dirty files: %w", err)
	}
	if !files.Valid {
		return nil, nil
	}
	return decodeDirtyFiles(files.String), nil
}

// GetJobCounts returns counts of jobs by status
func (db *DB) GetJobCounts() (queued, running, done, failed, canceled, applied, rebased, skipped int, err error) {
	rows, err := db.Query(`SELECT status, COUNT(*) FROM review_jobs GROUP BY status`)
	if err != nil {
		return queued, running, done, failed, canceled, applied, rebased, skipped, err
	}
	defer rows.Close()

	for rows.Next() {
		var status string
		var count int
		if err = rows.Scan(&status, &count); err != nil {
			return queued, running, done, failed, canceled, applied, rebased, skipped, err
		}
		switch JobStatus(status) {
		case JobStatusQueued:
			queued = count
		case JobStatusRunning:
			running = count
		case JobStatusDone:
			done = count
		case JobStatusFailed:
			failed = count
		case JobStatusCanceled:
			canceled = count
		case JobStatusApplied:
			applied = count
		case JobStatusRebased:
			rebased = count
		case JobStatusSkipped:
			skipped = count
		}
	}
	err = rows.Err()
	return queued, running, done, failed, canceled, applied, rebased, skipped, err
}

// UpdateJobBranch sets the branch field for a job that doesn't have one.
// This is used to backfill the branch when it's derived from git.
// Only updates if the current branch is NULL or empty.
// Returns the number of rows affected (0 if branch was already set or job not found, 1 if updated).
func (db *DB) UpdateJobBranch(jobID int64, branch string) (int64, error) {
	result, err := db.Exec(`UPDATE review_jobs SET branch = ? WHERE id = ? AND (branch IS NULL OR branch = '')`, branch, jobID)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

// RemapJobGitRef updates git_ref and commit_id for jobs matching
// oldSHA in a repo, used after rebases to preserve review history.
// If a job has a stored patch_id that differs from the provided one,
// that job is skipped (the commit's content changed).
// Supplied-prompt reviews keep their original revision even for identical patches.
// Returns the number of rows updated.
func (db *DB) RemapJobGitRef(
	repoID int64, oldSHA, newSHA, patchID string, newCommitID int64,
) (int, error) {
	now := time.Now().Format(time.RFC3339)
	result, err := db.Exec(`
		UPDATE review_jobs
		SET git_ref = ?, commit_id = ?, patch_id = ?, updated_at = ?
		WHERE git_ref = ? AND repo_id = ?
		AND status != 'running'
		AND COALESCE(source, '') != ?
		AND (patch_id IS NULL OR patch_id = '' OR patch_id = ?)
	`, newSHA, newCommitID, nullString(patchID), now, oldSHA, repoID, JobSourceReviewPrompt, patchID)
	if err != nil {
		return 0, fmt.Errorf("remap job git_ref: %w", err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return 0, err
	}
	return int(n), nil
}

// RemapJob atomically checks for matching jobs, creates the commit
// row, and updates git_ref — all in a single transaction to prevent
// orphan commit rows or races between concurrent remaps.
// Supplied-prompt reviews keep their original revision even for identical patches.
// Running jobs keep oldSHA, which their prompt names. running holds their IDs,
// so the caller can move each with RemapEndedJob later.
func (db *DB) RemapJob(
	repoID int64, oldSHA, newSHA, patchID string,
	author, subject string, timestamp time.Time,
) (remapped int, running []int64, err error) {
	return db.remapJobs(0, repoID, oldSHA, newSHA, patchID, author, subject, timestamp)
}

// RemapEndedJob is RemapJob for one job that was running when its commit was
// rebased. Other jobs of oldSHA stay: they may have been requested since.
func (db *DB) RemapEndedJob(
	jobID, repoID int64, oldSHA, newSHA, patchID string,
	author, subject string, timestamp time.Time,
) (remapped int, running []int64, err error) {
	return db.remapJobs(jobID, repoID, oldSHA, newSHA, patchID, author, subject, timestamp)
}

// remapJobs remaps the matching jobs, or only jobID when it is not zero.
func (db *DB) remapJobs(
	jobID, repoID int64, oldSHA, newSHA, patchID string,
	author, subject string, timestamp time.Time,
) (remapped int, running []int64, err error) {
	tx, err := db.Begin()
	if err != nil {
		return 0, nil, fmt.Errorf("begin remap tx: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	rows, err := tx.Query(`
		SELECT id, status = 'running' FROM review_jobs
		WHERE git_ref = ? AND repo_id = ? AND (? = 0 OR id = ?)
		AND COALESCE(source, '') != ?
		AND (patch_id IS NULL OR patch_id = '' OR patch_id = ?)
	`, oldSHA, repoID, jobID, jobID, JobSourceReviewPrompt, patchID)
	if err != nil {
		return 0, nil, fmt.Errorf("find matching jobs: %w", err)
	}
	matched := false
	for rows.Next() {
		var id int64
		var isRunning bool
		if err := rows.Scan(&id, &isRunning); err != nil {
			_ = rows.Close()
			return 0, nil, fmt.Errorf("scan matching job: %w", err)
		}
		if isRunning {
			running = append(running, id)
		} else {
			matched = true
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return 0, nil, fmt.Errorf("find matching jobs: %w", err)
	}
	if !matched {
		return 0, running, nil
	}

	// Create or find commit row for the new SHA
	var commitID int64
	err = tx.QueryRow(
		`SELECT id FROM commits WHERE repo_id = ? AND sha = ?`,
		repoID, newSHA,
	).Scan(&commitID)
	if errors.Is(err, sql.ErrNoRows) {
		result, insertErr := tx.Exec(`
			INSERT INTO commits (repo_id, sha, author, subject, timestamp)
			VALUES (?, ?, ?, ?, ?)
		`, repoID, newSHA, author, subject,
			timestamp.Format(time.RFC3339))
		if insertErr != nil {
			return 0, nil, fmt.Errorf("create commit: %w", insertErr)
		}
		commitID, _ = result.LastInsertId()
	} else if err != nil {
		return 0, nil, fmt.Errorf("find commit: %w", err)
	}

	now := time.Now().Format(time.RFC3339)
	result, err := tx.Exec(`
		UPDATE review_jobs
		SET git_ref = ?, commit_id = ?, patch_id = ?, updated_at = ?
		WHERE git_ref = ? AND repo_id = ? AND (? = 0 OR id = ?)
		AND status != 'running'
		AND COALESCE(source, '') != ?
		AND (patch_id IS NULL OR patch_id = '' OR patch_id = ?)
	`, newSHA, commitID, nullString(patchID), now,
		oldSHA, repoID, jobID, jobID, JobSourceReviewPrompt, patchID)
	if err != nil {
		return 0, nil, fmt.Errorf("remap job git_ref: %w", err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return 0, nil, err
	}

	if err := tx.Commit(); err != nil {
		return 0, nil, fmt.Errorf("commit remap tx: %w", err)
	}
	return int(n), running, nil
}

// InsertSkippedDesignJobParams describes a row inserted by InsertSkippedDesignJob.
type InsertSkippedDesignJobParams struct {
	RepoID       int64
	CommitID     int64 // 0 means no commit (range/dirty); binds as NULL
	GitRef       string
	Branch       string
	SkipReason   string
	DiffContent  string
	DirtyFiles   []string
	WorktreePath string
}

// nullableCommitID binds a zero CommitID as SQL NULL.
func nullableCommitID(id int64) any {
	if id <= 0 {
		return nil
	}
	return id
}

// AutoDesignAgentSentinel is the agent name used for auto-design rows
// where no specific agent has been bound yet (skipped rows, queued
// follow-up reviews/classify jobs). The Postgres schema requires
// agent NOT NULL; downstream resolvers replace this with the real
// classify_agent / design_agent at execution time.
const AutoDesignAgentSentinel = "auto-design"

// skipReasonMaxLen caps skip_reason. The reason flows into PR comments
// and TUI cells; capping length + stripping control characters
// prevents terminal-escape injection or markdown abuse via failure
// messages built from raw stderr / model output.
const skipReasonMaxLen = 200

// sanitizeSkipReason strips control characters (folding newlines/tabs
// to spaces) and caps length. Applied at every storage entry point
// that writes to skip_reason so the column is always safe to render.
func sanitizeSkipReason(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch {
		case r == '\n' || r == '\r' || r == '\t':
			b.WriteRune(' ')
		case unicode.IsControl(r):
			// Drop other control characters entirely.
		default:
			b.WriteRune(r)
		}
	}
	return textcut.PrefixRunes(strings.TrimSpace(b.String()), skipReasonMaxLen)
}

// autoDesignSlotAvailable keeps local producers from creating duplicate jobs.
const autoDesignSlotAvailable = `NOT EXISTS (
	SELECT 1 FROM review_jobs WHERE repo_id = ? AND review_type = ? AND source = 'auto_design'
	AND commit_id = ? AND git_ref <> 'dirty'
) AND NOT EXISTS (
	SELECT 1 FROM review_jobs WHERE repo_id = ? AND review_type = ? AND source = 'auto_design'
	AND git_ref = ?
)`

const designJobTypeSQL = `CASE WHEN git_ref = 'dirty' THEN 'dirty' WHEN instr(git_ref, '..') > 0 THEN 'range' ELSE 'review' END`

// InsertSkippedDesignJob records a skipped automatic design review if its slot is free.
func (db *DB) InsertSkippedDesignJob(p InsertSkippedDesignJobParams) error {
	_, err := db.insertAutoDesignJob(context.Background(), EnqueueOpts{
		RepoID: p.RepoID, CommitID: p.CommitID, GitRef: p.GitRef, Branch: p.Branch, ReviewType: "design",
		DiffContent: p.DiffContent, DirtyFiles: p.DirtyFiles, WorktreePath: p.WorktreePath,
	}, JobStatusSkipped, sanitizeSkipReason(p.SkipReason))
	return err
}

// EnqueueAutoDesignJob creates a job tagged source='auto_design' (either a
// design review or a classify job). Returns the new row's id, or 0 if
// another producer won the race (no-op). The caller is expected to
// resolve the real execution agent/model before calling — the sentinel
// is only used when Agent is empty.
func (db *DB) EnqueueAutoDesignJob(p EnqueueOpts) (int64, error) {
	return db.insertAutoDesignJob(context.Background(), p, JobStatusQueued, "")
}

func (db *DB) insertAutoDesignJob(ctx context.Context, p EnqueueOpts, status JobStatus, reason string) (int64, error) {
	files, err := encodeDirtyFiles(p.DirtyFiles)
	if err != nil {
		return 0, err
	}
	agentName := p.Agent
	if agentName == "" {
		agentName = AutoDesignAgentSentinel
	}
	machineID, err := db.GetMachineID()
	if err != nil {
		return 0, fmt.Errorf("get machine ID: %w", err)
	}
	now := time.Now().Format(time.RFC3339)
	var finished any
	if status == JobStatusSkipped {
		finished = now
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	var id int64
	err = tx.QueryRowContext(ctx, `
		INSERT INTO review_jobs
		  (repo_id, commit_id, git_ref, branch, agent, model, status, job_type,
		   review_type, source, uuid, source_machine_id, enqueued_at, updated_at,
		   finished_at, skip_reason, dirty_files, worktree_path)
		SELECT ?, ?, git_ref, ?, ?, ?, ?, COALESCE(?, `+designJobTypeSQL+`),
		       ?, 'auto_design', ?, ?, ?, ?, ?, ?, ?, ?
		FROM (SELECT ? AS git_ref)
		WHERE git_ref = 'dirty' OR `+autoDesignSlotAvailable+` RETURNING id`,
		p.RepoID, nullableCommitID(p.CommitID), p.Branch, agentName, nullString(p.Model), status, nullString(p.JobType),
		p.ReviewType, uuid.New(), machineID, now, now, finished, nullString(reason), files, nullString(p.WorktreePath), p.GitRef,
		p.RepoID, p.ReviewType, nullableCommitID(p.CommitID), p.RepoID, p.ReviewType, p.GitRef).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if p.DiffContent != "" {
		if err := setJobContent(ctx, tx, id, jobContentDiff, p.DiffContent); err != nil {
			return 0, err
		}
	}
	return id, tx.Commit()
}

// PromoteClassifyToDesignReview converts a classify row into a queued
// design review via UPDATE (not INSERT), retaining the classify row's slot.
//
// agent and model must resolve to a real registered agent at the moment
// of promotion: the row was inserted with the AutoDesignAgentSentinel,
// and the worker that picks it up next looks up agent.Get(job.Agent),
// which would fail on the sentinel. The caller is expected to resolve
// the design-workflow agent/model via config before calling.
//
// The WHERE clause pins this to the active execution attempt
// (status='running' AND worker_id=?). A stale worker whose job was canceled,
// reclaimed, or retried will affect zero rows and receive sql.ErrNoRows.
func (db *DB) PromoteClassifyToDesignReview(classifyJobID int64, workerID, agent, model string) error {
	ctx := context.Background()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx, `
		UPDATE review_jobs
		SET job_type = `+designJobTypeSQL+`,
		    status = 'queued',
		    agent = ?,
		    model = ?,
		    worker_id = NULL,
		    started_at = NULL,
		    finished_at = NULL,
		    session_id = NULL,
		    session_resumed = 0,
		    resume_source_job_uuid = NULL,
		    token_usage = NULL,
		    command_line = NULL,
		    `+resetAgentInvocationSQL+`, rubric_sha256 = NULL,
		    synced_at = NULL,
		    prompt_prebuilt = 0,
		    error = NULL,
		    updated_at = ?
		WHERE id = ?
		  AND job_type = 'classify'
		  AND source = 'auto_design'
		  AND status = 'running'
		  AND worker_id = ?
	`, agent, nullString(model), time.Now().Format(time.RFC3339), classifyJobID, workerID)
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
	if err := clearJobContent(ctx, tx, classifyJobID, jobContentPrompt); err != nil {
		return err
	}
	return tx.Commit()
}

// MarkClassifyAsSkippedDesign converts a classify row into a terminal
// skipped design row via UPDATE (not INSERT). Same active-attempt guard as
// PromoteClassifyToDesignReview.
//
// reason is the public-facing skip_reason (rendered in PR comments, so
// must be redacted at the caller). errorDetail is the full internal error
// text persisted to the error column for operator debugging when the
// skip is caused by a classifier failure — pass "" on the clean "no
// design review needed" path.
func (db *DB) MarkClassifyAsSkippedDesign(classifyJobID int64, workerID, reason, errorDetail string) error {
	finished := time.Now()
	now := finished.Format(time.RFC3339)
	res, err := db.ExecContext(context.Background(), `
		UPDATE review_jobs
		SET job_type = `+designJobTypeSQL+`,
		    status = 'skipped',
		    skip_reason = ?,
		    error = ?,
		    finished_at = ?,
		    updated_at = ?
		WHERE id = ?
		  AND job_type = 'classify'
		  AND source = 'auto_design'
		  AND status = 'running'
		  AND worker_id = ?
	`, sanitizeSkipReason(reason), nullString(errorDetail), preciseTimestampAt(finished), now, classifyJobID, workerID)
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

// ListJobsByStatus returns review jobs with the given status for a repo.
// Fields populated: ID, RepoID, CommitID, GitRef, Branch, Status, JobType,
// ReviewType, SkipReason, Source, EnqueuedAt.
func (db *DB) ListJobsByStatus(repoID int64, status JobStatus) ([]ReviewJob, error) {
	rows, err := db.Query(`
		SELECT id, repo_id, COALESCE(commit_id, 0), git_ref, COALESCE(branch, ''),
		       status, COALESCE(job_type, 'review'), COALESCE(review_type, ''),
		       COALESCE(skip_reason, ''), COALESCE(source, ''), enqueued_at
		FROM review_jobs
		WHERE repo_id = ? AND status = ?
		ORDER BY `+sqliteNormalizedTimestampExpr("enqueued_at")+` DESC
	`, repoID, string(status))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ReviewJob
	for rows.Next() {
		var j ReviewJob
		var commitID int64
		var enq string
		if err := rows.Scan(&j.ID, &j.RepoID, &commitID, &j.GitRef, &j.Branch,
			&j.Status, &j.JobType, &j.ReviewType, &j.SkipReason, &j.Source, &enq); err != nil {
			return nil, err
		}
		if commitID != 0 {
			id := commitID
			j.CommitID = &id
		}
		j.EnqueuedAt = parseSQLiteTime(enq)
		out = append(out, j)
	}
	return out, rows.Err()
}

// MaybeReleasePanelSynthesis clears claim_blocked on a panel run's synthesis
// job once every voting member is terminal, unless the caller held synthesis.
// Terminal = done/failed/canceled/
// skipped/applied/rebased. Completion is derived from member rows, not from
// maintained counters, so it cannot drift.
//
// The UPDATE is idempotent and race-safe: concurrent member completions
// either still see a non-terminal member (no-op) or all-terminal (one
// UPDATE flips the flag, the rest are no-ops). It releases even when every
// member failed or was canceled, so the synthesis job always runs and lands
// a durable review. A held panel instead requires StartPanelSynthesis.
func (db *DB) MaybeReleasePanelSynthesis(panelRunUUID uuid.UUID) error {
	return db.MaybeReleasePanelSynthesisContext(context.Background(), panelRunUUID)
}

func (db *DB) MaybeReleasePanelSynthesisContext(ctx context.Context, panelRunUUID uuid.UUID) error {
	if panelRunUUID == uuid.Nil() {
		return nil
	}
	now := time.Now().Format(time.RFC3339)
	_, err := db.ExecContext(ctx, `
		UPDATE review_jobs
		   SET claim_blocked = 0, updated_at = ?
		 WHERE panel_run_uuid = ?
		   AND panel_role = 'synthesis'
		   AND claim_blocked = 1
		   AND status = 'queued'
		   AND `+panelSynthesisHeld+` = 0
		   AND `+panelVotingMembersTerminal+`
	`, now, panelRunUUID)
	if err != nil {
		return fmt.Errorf("release panel synthesis %q: %w", panelRunUUID, err)
	}
	return nil
}

// ListStuckPanelRunsContext returns the panel_run_uuid of every run whose
// synthesis job is still claim_blocked even though all its voting members are
// terminal, excluding panels held for an explicit synthesis request.
// These are the runs the safety sweep must release. Reuses the same
// member-terminal predicate as MaybeReleasePanelSynthesis.
func (db *DB) ListStuckPanelRunsContext(ctx context.Context) ([]uuid.UUID, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT panel_run_uuid FROM review_jobs
		WHERE panel_role = 'synthesis'
		  AND claim_blocked = 1
		  AND status = 'queued'
		  AND `+panelSynthesisHeld+` = 0
		  AND `+panelVotingMembersTerminal+`
	`)
	if err != nil {
		return nil, fmt.Errorf("query stuck panel runs: %w", err)
	}
	defer rows.Close()

	var uuids []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan stuck panel run: %w", err)
		}
		uuids = append(uuids, id)
	}
	return uuids, rows.Err()
}

// GetPanelMembers returns the member jobs of a panel run ordered by
// panel_member_index. The synthesis row is excluded. Each job carries the
// full joined/hydrated fields (verdict applied) so callers can render member
// verdicts without a second fetch.
func (db *DB) GetPanelMembers(panelRunUUID uuid.UUID) ([]ReviewJob, error) {
	if panelRunUUID == uuid.Nil() {
		return nil, nil
	}
	rows, err := db.Query(`
		SELECT `+jobWithReviewSelectColumns(jobSelectColumns(jobTextPrompt), "''")+`
		FROM review_jobs j
		JOIN repos r ON r.id = j.repo_id
		LEFT JOIN commits c ON c.id = j.commit_id
		LEFT JOIN job_content jc ON jc.job_id = j.id
		LEFT JOIN reviews rv ON rv.job_id = j.id
		WHERE j.panel_run_uuid = ? AND j.panel_role = 'member'
		ORDER BY j.panel_member_index, j.id
	`, panelRunUUID)
	if err != nil {
		return nil, fmt.Errorf("query panel members: %w", err)
	}
	defer rows.Close()

	var jobs []ReviewJob
	for rows.Next() {
		var j ReviewJob
		var fields reviewJobScanFields
		var review jobReviewScanFields
		if err := rows.Scan(jobWithReviewScanDestinations(&j, &fields, &review)...); err != nil {
			return nil, fmt.Errorf("scan panel member: %w", err)
		}
		applyJobWithReviewScan(&j, fields, review, false)
		jobs = append(jobs, j)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := db.attachExperimentAssignmentsToJobs(jobs); err != nil {
		return nil, err
	}
	return jobs, nil
}

// GetSynthesisJob returns the synthesis (parent) job for a panel run, or
// (nil, nil) when panelRunUUID is empty or no synthesis row exists. The job
// carries the full joined/hydrated fields (verdict applied), mirroring
// GetPanelMembers.
func (db *DB) GetSynthesisJob(panelRunUUID uuid.UUID) (*ReviewJob, error) {
	if panelRunUUID == uuid.Nil() {
		return nil, nil
	}
	var j ReviewJob
	var fields reviewJobScanFields
	var review jobReviewScanFields
	err := db.QueryRow(`
		SELECT `+jobWithReviewSelectColumns(jobSelectColumns(jobTextPrompt), "''")+`
		FROM review_jobs j
		JOIN repos r ON r.id = j.repo_id
		LEFT JOIN commits c ON c.id = j.commit_id
		LEFT JOIN job_content jc ON jc.job_id = j.id
		LEFT JOIN reviews rv ON rv.job_id = j.id
		WHERE j.panel_run_uuid = ? AND j.panel_role = 'synthesis'
		LIMIT 1
	`, panelRunUUID).Scan(jobWithReviewScanDestinations(&j, &fields, &review)...)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("query panel synthesis: %w", err)
	}
	applyJobWithReviewScan(&j, fields, review, false)
	if err := db.attachExperimentAssignments(&j); err != nil {
		return nil, err
	}
	return &j, nil
}

// GetPanelMemberReviews returns one BatchReviewResult per voting member of a
// panel run, joined to its review output, ordered by panel_member_index. The
// synthesis row and non-voting members are excluded, so synthesis, the PR
// comment, and the commit status never see a non-voting review.
func (db *DB) GetPanelMemberReviews(panelRunUUID uuid.UUID) ([]BatchReviewResult, error) {
	return getPanelMemberReviews(db, panelRunUUID)
}

func getPanelMemberReviews(q querier, panelRunUUID uuid.UUID) ([]BatchReviewResult, error) {
	if panelRunUUID == uuid.Nil() {
		return nil, nil
	}
	rows, err := q.Query(`
		SELECT j.id, j.agent, j.review_type, COALESCE(j.panel_member_name, ''), '', rv.verdict_bool, rv.structured_output, COALESCE(j.min_severity, ''), j.status, COALESCE(j.error, ''), COALESCE(j.skip_reason, ''),
		       COALESCE(j.panel_member_config_json, ''),
		       COALESCE(j.started_at, ''), COALESCE(j.finished_at, ''), COALESCE(j.token_usage, '')
		FROM review_jobs j
		LEFT JOIN reviews rv ON rv.job_id = j.id
		WHERE j.panel_run_uuid = ? AND j.panel_role = 'member' AND COALESCE(j.non_voting, 0) = 0
		ORDER BY j.panel_member_index, j.id`, panelRunUUID)
	if err != nil {
		return nil, fmt.Errorf("query panel member reviews: %w", err)
	}
	defer rows.Close()

	var results []BatchReviewResult
	for rows.Next() {
		var r BatchReviewResult
		var structuredOutput sql.NullString
		if err := rows.Scan(&r.JobID, &r.Agent, &r.ReviewType, &r.PanelMemberName, &r.Output, &r.VerdictBool, &structuredOutput, &r.MinSeverity, &r.Status, &r.Error, &r.SkipReason, &r.PanelMemberConfigJSON, &r.StartedAt, &r.FinishedAt, &r.TokenUsage); err != nil {
			return nil, fmt.Errorf("scan panel member review: %w", err)
		}
		if structuredOutput.Valid {
			r.StructuredOutput = jsontext.Value(structuredOutput.String)
			doc, err := structuredreview.Decode(r.StructuredOutput)
			if err != nil {
				return nil, err
			}
			r.Output = doc.Markdown(r.MinSeverity)
		}
		results = append(results, r)
	}
	return results, rows.Err()
}

// PanelSummary is the per-run member breakdown rendered on a collapsed panel
// parent row. members_terminal counts the release terminal set
// (done/applied/rebased/failed/canceled/skipped); members_succeeded counts
// rows with a usable review (done/applied/rebased). A single "done" count is
// ambiguous — an all-failed panel is finished but has zero done members — so
// the terminal set is broken out explicitly.
type PanelSummary struct {
	PanelRunUUID        uuid.UUID  `json:"panel_run_uuid"`
	MembersTotal        int        `json:"members_total"`
	MembersTerminal     int        `json:"members_terminal"`
	MembersSucceeded    int        `json:"members_succeeded"`
	MembersFailed       int        `json:"members_failed"`
	MembersCanceled     int        `json:"members_canceled"`
	MembersSkipped      int        `json:"members_skipped"`
	MembersWithCost     int        `json:"members_with_cost,omitempty"`
	MembersCostUSD      float64    `json:"members_cost_usd,omitempty"`
	MembersCostKnown    bool       `json:"members_cost_known,omitempty"`
	MembersCostComplete bool       `json:"members_cost_complete,omitempty"`
	FirstStartedAt      *time.Time `json:"first_started_at,omitempty"`
}

// memberHasCost is the priced-row predicate for panel members: the unaliased
// counterpart of hasCost in cost.go, and subject to the same rule that a
// has_cost flag with no cost_usd carries no dollars and is not priced.
const memberHasCost = "json_valid(token_usage) AND json_extract(token_usage, '$.has_cost') " +
	"AND json_extract(token_usage, '$.cost_usd') IS NOT NULL"

// GetPanelSummaries computes the member breakdown for each given panel run in
// one GROUP BY aggregate (no per-row N+1). Runs with no member rows are
// absent from the returned map.
func (db *DB) GetPanelSummaries(runUUIDs []uuid.UUID) (map[uuid.UUID]PanelSummary, error) {
	if len(runUUIDs) == 0 {
		return nil, nil
	}
	placeholders := make([]string, len(runUUIDs))
	args := make([]any, len(runUUIDs))
	for i, u := range runUUIDs {
		placeholders[i] = "?"
		args[i] = u
	}
	query := fmt.Sprintf(`
		SELECT panel_run_uuid,
		       COUNT(*),
		       COALESCE(SUM(CASE WHEN status IN ('done','applied','rebased','failed','canceled','skipped') THEN 1 ELSE 0 END), 0),
		       COALESCE(SUM(CASE WHEN status IN ('done','applied','rebased') THEN 1 ELSE 0 END), 0),
		       COALESCE(SUM(CASE WHEN status = 'failed' THEN 1 ELSE 0 END), 0),
		       COALESCE(SUM(CASE WHEN status = 'canceled' THEN 1 ELSE 0 END), 0),
		       COALESCE(SUM(CASE WHEN status = 'skipped' THEN 1 ELSE 0 END), 0),
		       COALESCE(SUM(CASE WHEN `+memberHasCost+` AND COALESCE(json_extract(token_usage, '$.expected_provider_sessions'), 0) <= COALESCE(json_array_length(token_usage, '$.provider_session_ids'), 0) THEN 1 ELSE 0 END), 0),
		       COALESCE(SUM(CASE WHEN `+memberHasCost+` THEN json_extract(token_usage, '$.cost_usd') ELSE 0 END), 0),
		       MAX(CASE WHEN `+memberHasCost+` THEN 1 ELSE 0 END),
		       MIN(started_at)
		FROM review_jobs
		WHERE panel_role = 'member' AND panel_run_uuid IN (%s)
		GROUP BY panel_run_uuid
	`, strings.Join(placeholders, ","))

	rows, err := db.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("query panel summaries: %w", err)
	}
	defer rows.Close()

	out := make(map[uuid.UUID]PanelSummary)
	for rows.Next() {
		var s PanelSummary
		var membersWithCost int
		var firstStartedAt sql.NullString
		if err := rows.Scan(&s.PanelRunUUID, &s.MembersTotal, &s.MembersTerminal,
			&s.MembersSucceeded, &s.MembersFailed, &s.MembersCanceled, &s.MembersSkipped,
			&membersWithCost, &s.MembersCostUSD, &s.MembersCostKnown, &firstStartedAt); err != nil {
			return nil, fmt.Errorf("scan panel summary: %w", err)
		}
		s.MembersWithCost = membersWithCost
		s.MembersCostComplete = s.MembersTotal > 0 && membersWithCost == s.MembersTotal
		if firstStartedAt.Valid {
			t := parseSQLiteTime(firstStartedAt.String)
			s.FirstStartedAt = &t
		}
		out[s.PanelRunUUID] = s
	}
	return out, rows.Err()
}

// HasAutoDesignSlotForCommit reports whether the auto-design dedup slot is
// already occupied for (repo_id, commit_sha). Returns true when any row
// exists with review_type='design' and source='auto_design' — covering
// queued classify jobs, queued/running/done design reviews, and skipped
// design rows.
//
// Commitless rows also occupy the slot when their git_ref matches the SHA.
// The insert statements check the slot again when creating a job.
func (db *DB) HasAutoDesignSlotForCommit(repoID int64, sha string) (bool, error) {
	var n int
	err := db.QueryRow(`
		SELECT COUNT(*) FROM review_jobs rj
		LEFT JOIN commits c ON rj.commit_id = c.id
		WHERE rj.repo_id = ?
		  AND rj.review_type = 'design'
		  AND rj.source = 'auto_design'
		  AND rj.git_ref <> 'dirty' AND (c.sha = ? OR (rj.commit_id IS NULL AND rj.git_ref = ?))
	`, repoID, sha, sha).Scan(&n)
	if err != nil {
		return false, fmt.Errorf("query auto-design slot: %w", err)
	}
	return n > 0, nil
}

func encodeDirtyFiles(files []string) (string, error) {
	return encodeFileList(files)
}

func encodeFileList(files []string) (string, error) {
	if len(files) == 0 {
		return "", nil
	}
	data, err := json.Marshal(files)
	if err != nil {
		return "", fmt.Errorf("encode file list: %w", err)
	}
	return string(data), nil
}

func decodeDirtyFiles(data string) []string {
	return decodeFileList(data)
}

// rawFileEntry stores a path that is not valid UTF-8, which JSON strings
// cannot carry. Valid paths stay plain strings so older rows keep their format.
type rawFileEntry struct {
	Bytes string `json:"bytes"`
}

func encodeAnalysisFiles(files []string) (string, error) {
	entries := make([]any, len(files))
	for i, file := range files {
		entries[i] = file
		if !utf8.ValidString(file) {
			entries[i] = rawFileEntry{Bytes: base64.StdEncoding.EncodeToString([]byte(file))}
		}
	}
	if len(entries) == 0 {
		return "", nil
	}
	data, err := json.Marshal(entries)
	if err != nil {
		return "", fmt.Errorf("encode analysis files: %w", err)
	}
	return string(data), nil
}

// decodeFileEntry rejects null, which would otherwise decode as an empty path.
func decodeFileEntry(value stdjson.RawMessage, out *string) bool {
	var file *string
	if stdjson.Unmarshal(value, &file) == nil && file != nil {
		*out = *file
		return true
	}
	var raw rawFileEntry
	if stdjson.Unmarshal(value, &raw) != nil || raw.Bytes == "" {
		return false
	}
	decoded, err := base64.StdEncoding.DecodeString(raw.Bytes)
	*out = string(decoded)
	return err == nil
}

func decodeFileList(data string) []string {
	if data == "" {
		return nil
	}
	var values []stdjson.RawMessage
	if err := stdjson.Unmarshal([]byte(data), &values); err != nil || values == nil {
		return nil
	}
	files := make([]string, len(values))
	for i, value := range values {
		if !decodeFileEntry(value, &files[i]) {
			return nil
		}
	}
	return files
}
