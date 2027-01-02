package pgsync

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
	"uuid"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/pkg/structuredreview"
)

// Sync state keys
const (
	SyncStateLastJobCursor                  = "last_job_cursor" // ID of last synced job
	SyncStateLastExperimentAssignmentCursor = "last_experiment_assignment_cursor"
	SyncStateLastReviewCursor               = "last_review_cursor" // Composite cursor for reviews (updated_at,id)
	SyncStateLastResponseID                 = "last_response_id"   // inserted_at/id cursor of last synced response
	SyncStateSyncTargetID                   = "sync_target_id"     // Database ID of last synced Postgres
	SyncStateSetupFinished                  = "telemetry.setup_finished"
)

// SetupFinishedClaim distinguishes a new claim from a saved marker or an
// install that still has no readable review.
type SetupFinishedClaim uint8

const (
	SetupFinishedIneligible SetupFinishedClaim = iota
	SetupFinishedExisting
	SetupFinishedNewClaim
)

// ClaimSetupFinished claims the install's first readable review before
// best-effort telemetry delivery. Reads and write admission honor cancellation.
func ClaimSetupFinished(ctx context.Context, db *storage.DB) (SetupFinishedClaim, error) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return SetupFinishedIneligible, err
	}
	defer func() { _ = conn.Close() }()
	marker, err := storage.GetSyncState(ctx, conn, SyncStateSetupFinished)
	if err != nil {
		return SetupFinishedIneligible, err
	}
	if marker != "" {
		return SetupFinishedExisting, nil
	}
	var eligible bool
	if err := conn.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM reviews rv JOIN review_jobs j ON j.id = rv.job_id
			LEFT JOIN job_content jc ON jc.job_id = j.id
			WHERE 1 = 1
			`+storage.SearchFeedEligibility+`
		)
	`).Scan(&eligible); err != nil {
		return SetupFinishedIneligible, fmt.Errorf("check setup eligibility: %w", err)
	}
	if !eligible {
		return SetupFinishedIneligible, nil
	}
	// Bound queue admission and SQLite contention together. The caller retries
	// busy errors with backoff, so a short wait loses no claim.
	writeCtx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	restore, err := storage.LimitSQLiteBusyTimeout(writeCtx, conn)
	if err != nil {
		return SetupFinishedIneligible, err
	}
	defer restore()
	if err := storage.BeginImmediate(writeCtx, conn); err != nil {
		if errors.Is(writeCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
			err = errors.Join(storage.ErrSQLiteBusyAttemptTimeout, err)
		}
		return SetupFinishedIneligible, fmt.Errorf("claim setup finished: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = storage.RollbackConn(conn)
		}
	}()
	// Once admitted, finish the marker write and commit despite cancellation
	// so a committed claim always reaches its caller.
	commitCtx := context.WithoutCancel(ctx)
	result, err := conn.ExecContext(commitCtx, `
		INSERT INTO sync_state (key, value)
		VALUES (?, '1')
		ON CONFLICT(key) DO NOTHING
	`, SyncStateSetupFinished)
	if err != nil {
		return SetupFinishedIneligible, fmt.Errorf("claim setup finished: %w", err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return SetupFinishedIneligible, fmt.Errorf("claim setup finished: %w", err)
	}
	if _, err := conn.ExecContext(commitCtx, "COMMIT"); err != nil {
		return SetupFinishedIneligible, fmt.Errorf("claim setup finished: %w", err)
	}
	committed = true
	if rows == 1 {
		return SetupFinishedNewClaim, nil
	}
	return SetupFinishedExisting, nil
}

// BackfillSourceMachineID sets source_machine_id on existing rows that don't have one.
// This should be called when sync is first enabled.
func BackfillSourceMachineID(db *storage.DB) error {
	machineID, err := db.GetMachineID()
	if err != nil {
		return err
	}

	// Backfill review_jobs
	_, err = db.Exec(`UPDATE review_jobs SET source_machine_id = ? WHERE source_machine_id IS NULL AND synced_at IS NULL`, machineID)
	if err != nil {
		return fmt.Errorf("backfill review_jobs source_machine_id: %w", err)
	}

	// Backfill reviews (updated_by_machine_id)
	_, err = db.Exec(`UPDATE reviews SET updated_by_machine_id = ? WHERE updated_by_machine_id IS NULL`, machineID)
	if err != nil {
		return fmt.Errorf("backfill reviews updated_by_machine_id: %w", err)
	}

	// Backfill responses
	_, err = db.Exec(`UPDATE responses SET source_machine_id = ? WHERE source_machine_id IS NULL`, machineID)
	if err != nil {
		return fmt.Errorf("backfill responses source_machine_id: %w", err)
	}

	return nil
}

// ClearAllSyncedAt clears all synced_at timestamps in the database.
// This is used when syncing to a new Postgres database to ensure
// all data gets re-synced.
func ClearAllSyncedAt(db *storage.DB) error {
	// Clear synced_at on review_jobs
	if _, err := db.Exec(`UPDATE review_jobs SET synced_at = NULL`); err != nil {
		return fmt.Errorf("clear review_jobs synced_at: %w", err)
	}
	// Clear synced_at and job_synced_at on reviews so re-pushes send full rows
	// without triggering stale metadata-only repairs.
	if _, err := db.Exec(`UPDATE reviews SET synced_at = NULL, job_synced_at = NULL`); err != nil {
		return fmt.Errorf("clear reviews synced_at: %w", err)
	}
	// Clear synced_at on responses
	if _, err := db.Exec(`UPDATE responses SET synced_at = NULL`); err != nil {
		return fmt.Errorf("clear responses synced_at: %w", err)
	}
	if _, err := db.Exec(`UPDATE experiment_definitions SET synced_at = NULL`); err != nil {
		return fmt.Errorf("clear experiment definitions synced_at: %w", err)
	}
	if _, err := db.Exec(`UPDATE experiment_assignments SET synced_at = NULL`); err != nil {
		return fmt.Errorf("clear experiment assignments synced_at: %w", err)
	}
	return nil
}

// BackfillRepoIdentities computes and sets identity for repos that don't have one.
// Uses config.ResolveRepoIdentitySource to ensure consistency with new repo creation.
// Returns the number of repos backfilled.
func BackfillRepoIdentities(db *storage.DB) (int, error) {
	// Get repos without identity
	rows, err := db.Query(`SELECT id, root_path FROM repos WHERE identity IS NULL OR identity = ''`)
	if err != nil {
		return 0, fmt.Errorf("query repos without identity: %w", err)
	}
	defer rows.Close()

	type repoInfo struct {
		id   int64
		path string
	}
	var repos []repoInfo
	for rows.Next() {
		var r repoInfo
		if err := rows.Scan(&r.id, &r.path); err != nil {
			return 0, fmt.Errorf("scan repo: %w", err)
		}
		repos = append(repos, r)
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}

	backfilled := 0
	for _, r := range repos {
		// Use the same resolver as new repo creation to ensure consistency
		identity, source := config.ResolveRepoIdentitySource(r.path, nil)
		if identity == "" {
			// Shouldn't happen since ResolveRepoIdentity always returns something,
			// but skip if it does
			continue
		}

		if _, err := db.GetOrCreateRepo(r.path, identity, source); err != nil {
			// May fail due to duplicate identity - skip
			continue
		}
		backfilled++
	}

	return backfilled, nil
}

// SetRepoIdentity sets the identity for a repo.
func SetRepoIdentity(db *storage.DB, repoID int64, identity string) error {
	_, err := db.Exec(`UPDATE repos SET identity_source = CASE WHEN identity = ? THEN identity_source ELSE '' END, identity = ? WHERE id = ?`, identity, identity, repoID)
	if err != nil {
		return fmt.Errorf("set repo identity: %w", err)
	}
	return nil
}

// GetRepoByIdentity finds a repo by its identity.
// Returns nil if not found, error if duplicates exist.
func GetRepoByIdentity(db *storage.DB, identity string) (*storage.Repo, error) {
	rows, err := db.Query(`
		SELECT `+storage.RepoColumns+`
		FROM repos WHERE identity = ?
	`, identity)
	if err != nil {
		return nil, fmt.Errorf("query repo by identity: %w", err)
	}
	defer rows.Close()

	var found *storage.Repo
	for rows.Next() {
		if found != nil {
			return nil, fmt.Errorf("multiple repos found with identity %q", identity)
		}
		found, err = storage.ScanRepo(rows)
		if err != nil {
			return nil, fmt.Errorf("scan repo: %w", err)
		}
	}
	return found, rows.Err()
}

// Sync-only owners historically used the identity as their unique root.
// If that root is taken, use a synthetic root outside the absolute paths
// used by checkouts. Ownership is determined by identity and source.
const (
	placeholderSQL = "(root_path = identity OR root_path GLOB '" + storage.SyncRootPrefix + "*')"
)

// GetRepoByIdentityCaseInsensitive is like GetRepoByIdentity but uses
// case-insensitive comparison. Used by the CI poller since GitHub
// owner/repo names are case-insensitive.
// Excludes sync placeholders without a real local checkout.
func GetRepoByIdentityCaseInsensitive(db *storage.DB, identity string) (*storage.Repo, error) {
	rows, err := db.Query(`
		SELECT `+storage.RepoColumns+`
		FROM repos WHERE LOWER(identity) = LOWER(?) AND NOT `+placeholderSQL, identity)
	if err != nil {
		return nil, fmt.Errorf("query repo by identity (ci): %w", err)
	}
	defer rows.Close()

	var matches []storage.Repo
	for rows.Next() {
		r, err := storage.ScanRepo(rows)
		if err != nil {
			return nil, fmt.Errorf("scan repo: %w", err)
		}
		matches = append(matches, *r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("get repo by identity (ci): %w", err)
	}
	if len(matches) == 0 {
		return nil, nil
	}
	if len(matches) == 1 {
		return &matches[0], nil
	}
	return PreferAutoClone(matches), nil
}

// PreferAutoClone picks the best repo from multiple matches.
// It prefers auto-clones (root_path under {DataDir}/clones/) since CI
// manages those and they won't have dirty working tree state.
// If no auto-clone is found, it returns the most recently created repo.
// Sync placeholders are skipped defensively.
func PreferAutoClone(repos []storage.Repo) *storage.Repo {
	// Filter out sync placeholders that don't have a real checkout.
	filtered := repos[:0:0]
	for _, r := range repos {
		if !r.IsSyncPlaceholder() {
			filtered = append(filtered, r)
		}
	}
	if len(filtered) == 0 {
		// All entries are placeholders — return first original match
		// so callers can handle it (findLocalRepo skips placeholders).
		return &repos[0]
	}
	repos = filtered

	if len(repos) == 1 {
		return &repos[0]
	}

	clonesPrefix := config.DataDir() + "/clones/"
	for i := range repos {
		if strings.HasPrefix(repos[i].RootPath, clonesPrefix) {
			return &repos[i]
		}
	}
	// No auto-clone found — return most recently created.
	best := &repos[0]
	for i := 1; i < len(repos); i++ {
		if repos[i].CreatedAt.After(best.CreatedAt) {
			best = &repos[i]
		}
	}
	return best
}

// SyncableJob contains job data needed for sync
type SyncableJob struct {
	ID                    int64
	UUID                  uuid.UUID
	RepoID                int64
	RepoIdentity          string
	RepoIdentitySource    string
	CommitID              *int64
	CommitSHA             string
	CommitAuthor          string
	CommitSubject         string
	CommitTimestamp       time.Time
	GitRef                string
	Branch                string
	SessionID             string
	SessionCLI            string
	ResumeSourceJobUUID   *uuid.UUID
	Agent                 string
	Model                 string
	Provider              string
	RequestedModel        string
	RequestedProvider     string
	Reasoning             string
	JobType               string
	ReviewType            string
	RubricSHA256          *string
	PatchID               string
	Status                string
	Agentic               bool
	AgentInvoked          bool
	AttemptDropped        bool
	EnqueuedAt            time.Time
	EnqueuedAtRaw         string
	StartedAt             *time.Time
	FinishedAt            *time.Time
	Prompt                string
	DiffContent           *string
	DirtyFiles            []string
	Error                 string
	TokenUsage            string
	WorktreePath          string
	Source                string
	MinSeverity           string
	BackupAgent           string
	BackupModel           string
	PanelRunUUID          *uuid.UUID
	PanelRole             string
	PanelName             string
	PanelMemberName       string
	PanelMemberIndex      int
	PanelMemberConfigJSON string
	NonVoting             bool
	SourceMachineID       uuid.UUID
	UpdatedAt             time.Time
	UpdatedAtRaw          string
	StartedAtRaw          string
	FinishedAtRaw         string
}

// CrossMachinePushPreview summarizes unsynced cached history authored by other
// machines that an explicit cross-machine push would upload.
type CrossMachinePushPreview struct {
	TargetDatabaseID      string
	OtherMachines         int
	Jobs                  int
	Reviews               int
	Comments              int
	ExperimentDefinitions int
	ExperimentAssignments int
}

// TotalRows returns the total number of cached rows from other machines.
func (p CrossMachinePushPreview) TotalRows() int {
	return p.Jobs + p.Reviews + p.Comments + p.ExperimentDefinitions + p.ExperimentAssignments
}

// GetCrossMachinePushPreview counts unsynced rows from other machines eligible
// for an explicit cross-machine push.
func GetCrossMachinePushPreview(ctx context.Context, db *storage.DB, machineID uuid.UUID) (*CrossMachinePushPreview, error) {
	p := &CrossMachinePushPreview{}
	if err := db.QueryRowContext(ctx, `
		SELECT COUNT(*)
		FROM review_jobs
		WHERE status IN ('done', 'failed', 'canceled', 'skipped', 'applied', 'rebased')
		  AND source_machine_id IS NOT NULL
		  AND source_machine_id != ?
		  AND uuid IS NOT NULL
		  AND COALESCE(source, '') != '`+storage.JobSourceScheduled+`'
		  AND synced_at IS NULL`, machineID).Scan(&p.Jobs); err != nil {
		return nil, fmt.Errorf("count cross-machine jobs: %w", err)
	}
	if err := db.QueryRowContext(ctx, `
		SELECT COUNT(*)
		FROM reviews r
		JOIN review_jobs j ON r.job_id = j.id
		WHERE r.uuid IS NOT NULL
		  AND r.synced_at IS NULL
		  AND j.uuid IS NOT NULL
		  AND j.status IN ('done', 'applied', 'rebased')
		  AND COALESCE(j.source, '') != '`+storage.JobSourceScheduled+`'
		  AND (r.structured_output IS NOT NULL OR j.job_type NOT IN ('review','range','dirty','synthesis','compact','goal_review'))
		  AND (
		      (j.source_machine_id IS NOT NULL AND j.source_machine_id != ?)
		      OR (r.updated_by_machine_id IS NOT NULL AND r.updated_by_machine_id != ?)
		  )`,
		machineID, machineID).Scan(&p.Reviews); err != nil {
		return nil, fmt.Errorf("count cross-machine reviews: %w", err)
	}
	if err := db.QueryRowContext(ctx, `
		SELECT COUNT(*)
		FROM responses r
		JOIN review_jobs j ON r.job_id = j.id
		WHERE r.uuid IS NOT NULL
		  AND r.synced_at IS NULL
		  AND j.uuid IS NOT NULL
		  AND j.status IN ('done', 'failed', 'canceled', 'skipped', 'applied', 'rebased')
		  AND COALESCE(j.source, '') != '`+storage.JobSourceScheduled+`'
		  AND (
		      (j.source_machine_id IS NOT NULL AND j.source_machine_id != ?)
		      OR (r.source_machine_id IS NOT NULL AND r.source_machine_id != ?)
		  )`,
		machineID, machineID).Scan(&p.Comments); err != nil {
		return nil, fmt.Errorf("count cross-machine comments: %w", err)
	}
	if err := db.QueryRowContext(ctx, `
		SELECT COUNT(*)
		FROM experiment_definitions
		WHERE synced_at IS NULL
		  AND source_machine_id != ?`, machineID).Scan(&p.ExperimentDefinitions); err != nil {
		return nil, fmt.Errorf("count cross-machine experiment definitions: %w", err)
	}
	if err := db.QueryRowContext(ctx, `
		SELECT COUNT(*)
		FROM experiment_assignments
		WHERE synced_at IS NULL
		  AND source_machine_id != ?`, machineID).Scan(&p.ExperimentAssignments); err != nil {
		return nil, fmt.Errorf("count cross-machine experiment assignments: %w", err)
	}
	if err := db.QueryRowContext(ctx, `
		SELECT COUNT(DISTINCT machine_id) FROM (
			SELECT source_machine_id AS machine_id
			FROM review_jobs
			WHERE status IN ('done', 'failed', 'canceled', 'skipped', 'applied', 'rebased')
			  AND source_machine_id IS NOT NULL
			  AND source_machine_id != ?
			  AND uuid IS NOT NULL
			  AND COALESCE(source, '') != '`+storage.JobSourceScheduled+`'
			  AND synced_at IS NULL
			UNION
			SELECT CASE
				WHEN j.source_machine_id IS NOT NULL AND j.source_machine_id != ? THEN j.source_machine_id
				ELSE r.updated_by_machine_id
			END AS machine_id
			FROM reviews r
			JOIN review_jobs j ON r.job_id = j.id
			WHERE r.uuid IS NOT NULL
			  AND r.synced_at IS NULL
			  AND j.uuid IS NOT NULL
			  AND j.status IN ('done', 'applied', 'rebased')
			  AND COALESCE(j.source, '') != '`+storage.JobSourceScheduled+`'
			  AND (r.structured_output IS NOT NULL OR j.job_type NOT IN ('review','range','dirty','synthesis','compact','goal_review'))
			  AND (
			      (j.source_machine_id IS NOT NULL AND j.source_machine_id != ?)
			      OR (r.updated_by_machine_id IS NOT NULL AND r.updated_by_machine_id != ?)
			  )
			UNION
			SELECT CASE
				WHEN j.source_machine_id IS NOT NULL AND j.source_machine_id != ? THEN j.source_machine_id
				ELSE r.source_machine_id
			END AS machine_id
			FROM responses r
			JOIN review_jobs j ON r.job_id = j.id
			WHERE r.uuid IS NOT NULL
			  AND r.synced_at IS NULL
			  AND j.uuid IS NOT NULL
			  AND j.status IN ('done', 'failed', 'canceled', 'skipped', 'applied', 'rebased')
			  AND COALESCE(j.source, '') != '`+storage.JobSourceScheduled+`'
			  AND (
			      (j.source_machine_id IS NOT NULL AND j.source_machine_id != ?)
			      OR (r.source_machine_id IS NOT NULL AND r.source_machine_id != ?)
			  )
			UNION
			SELECT source_machine_id AS machine_id
			FROM experiment_definitions
			WHERE synced_at IS NULL
			  AND source_machine_id != ?
			UNION
			SELECT source_machine_id AS machine_id
			FROM experiment_assignments
			WHERE synced_at IS NULL
			  AND source_machine_id != ?
		)`, machineID, machineID, machineID, machineID, machineID, machineID, machineID, machineID, machineID).Scan(&p.OtherMachines); err != nil {
		return nil, fmt.Errorf("count cross-machine sources: %w", err)
	}
	return p, nil
}

// idx_review_jobs_sync_pending covers the candidates; scheduled jobs stay local.
// When owner_git_ref is set, it holds the owner's commit mapping separately from
// a machine-local peer rebase override in git_ref/commit_id. Both normal sync
// and explicit cross-machine push-all read the owner's commit mapping so a peer's
// local rebase is never published under the owner's identity.
const jobsToSyncSelect = `
		SELECT
			j.id, j.uuid, j.repo_id, COALESCE(r.identity, ''), COALESCE(r.identity_source, ''),
			CASE WHEN j.owner_git_ref IS NOT NULL THEN j.owner_commit_id ELSE j.commit_id END,
			COALESCE(c.sha, ''), COALESCE(c.author, ''), COALESCE(c.subject, ''), COALESCE(c.timestamp, ''),
			COALESCE(j.owner_git_ref, j.git_ref), COALESCE(j.branch, ''), COALESCE(j.session_id, ''), COALESCE(j.session_cli, ''), NULLIF(j.resume_source_job_uuid, ''), j.agent, COALESCE(j.model, ''), COALESCE(j.provider, ''), COALESCE(j.requested_model, ''), COALESCE(j.requested_provider, ''), COALESCE(j.reasoning, ''), COALESCE(j.job_type, 'review'), COALESCE(j.review_type, ''), j.rubric_sha256, COALESCE(j.patch_id, ''), j.status, j.agentic, j.agent_invoked, j.attempt_dropped,
			j.enqueued_at, COALESCE(j.started_at, ''), COALESCE(j.finished_at, ''),
			COALESCE(zstd_decompress(jc.prompt), ''), zstd_decompress(jc.diff_content), j.dirty_files, COALESCE(j.error, ''), COALESCE(j.token_usage, ''),
			COALESCE(j.worktree_path, ''), COALESCE(j.source, ''), COALESCE(j.min_severity, ''), COALESCE(j.backup_agent, ''), COALESCE(j.backup_model, ''),
			NULLIF(j.panel_run_uuid, ''), COALESCE(j.panel_role, ''), COALESCE(j.panel_name, ''), COALESCE(j.panel_member_name, ''), COALESCE(j.panel_member_index, 0), COALESCE(j.panel_member_config_json, ''), COALESCE(j.non_voting, 0),
			j.source_machine_id, j.updated_at
		FROM review_jobs j
		JOIN repos r ON j.repo_id = r.id
		LEFT JOIN commits c ON c.id = CASE WHEN j.owner_git_ref IS NOT NULL THEN j.owner_commit_id ELSE j.commit_id END
		LEFT JOIN job_content jc ON jc.job_id = j.id`

var jobsToSyncQuery = jobsToSyncSelect + `
		WHERE j.status IN ('done', 'failed', 'canceled', 'skipped', 'applied', 'rebased')
		AND j.source_machine_id = ?
		AND j.id > ?
		AND j.uuid IS NOT NULL
		AND COALESCE(j.source, '') != '` + storage.JobSourceScheduled + `'
		AND (j.synced_at IS NULL OR ` + storage.SqliteNormalizedTimestampExpr("j.updated_at") + ` > ` + storage.SqliteNormalizedTimestampExpr("j.synced_at") + `)
		ORDER BY j.id
		LIMIT ?
	`

var jobsToSyncAllMachinesQuery = jobsToSyncSelect + `
		WHERE j.status IN ('done', 'failed', 'canceled', 'skipped', 'applied', 'rebased')
		AND j.source_machine_id IS NOT NULL
		AND j.id > ?
		AND j.uuid IS NOT NULL
		AND COALESCE(j.source, '') != '` + storage.JobSourceScheduled + `'
		AND (j.synced_at IS NULL OR (j.source_machine_id = ? AND ` + storage.SqliteNormalizedTimestampExpr("j.updated_at") + ` > ` + storage.SqliteNormalizedTimestampExpr("j.synced_at") + `))
		ORDER BY j.id
		LIMIT ?
	`

// GetJobsToSync returns terminal jobs that need to be pushed to PostgreSQL.
// These are attempts owned locally that have not been synced or were updated since last sync.
func GetJobsToSync(db *storage.DB, machineID uuid.UUID, limit int) ([]SyncableJob, error) {
	return jobsToSync(db, machineID, 0, limit)
}

func jobsToSync(db *storage.DB, machineID uuid.UUID, afterID int64, limit int) ([]SyncableJob, error) {
	rows, err := db.Query(jobsToSyncQuery, machineID, afterID, limit)
	if err != nil {
		return nil, fmt.Errorf("query jobs to sync: %w", err)
	}
	defer rows.Close()
	return scanSyncableJobs(rows)
}

func jobsToSyncAllMachines(db *storage.DB, machineID uuid.UUID, afterID int64, limit int) ([]SyncableJob, error) {
	rows, err := db.Query(jobsToSyncAllMachinesQuery, afterID, machineID, limit)
	if err != nil {
		return nil, fmt.Errorf("query all-machine jobs to sync: %w", err)
	}
	defer rows.Close()
	return scanSyncableJobs(rows)
}

func scanSyncableJobs(rows *sql.Rows) ([]SyncableJob, error) {
	var jobs []SyncableJob
	for rows.Next() {
		var j SyncableJob
		var enqueuedAt, startedAt, finishedAt, commitTimestamp, updatedAt string
		var commitID sql.NullInt64
		var diffContent sql.NullString
		var dirtyFiles sql.NullString

		err := rows.Scan(
			&j.ID, &j.UUID, &j.RepoID, &j.RepoIdentity, &j.RepoIdentitySource,
			&commitID, &j.CommitSHA, &j.CommitAuthor, &j.CommitSubject, &commitTimestamp,
			&j.GitRef, &j.Branch, &j.SessionID, &j.SessionCLI, &j.ResumeSourceJobUUID, &j.Agent, &j.Model, &j.Provider, &j.RequestedModel, &j.RequestedProvider, &j.Reasoning, &j.JobType, &j.ReviewType, &j.RubricSHA256, &j.PatchID, &j.Status, &j.Agentic, &j.AgentInvoked, &j.AttemptDropped,
			&enqueuedAt, &startedAt, &finishedAt,
			&j.Prompt, &diffContent, &dirtyFiles, &j.Error, &j.TokenUsage,
			&j.WorktreePath, &j.Source, &j.MinSeverity, &j.BackupAgent, &j.BackupModel,
			&j.PanelRunUUID, &j.PanelRole, &j.PanelName, &j.PanelMemberName, &j.PanelMemberIndex, &j.PanelMemberConfigJSON, &j.NonVoting,
			&j.SourceMachineID, &updatedAt,
		)
		if err != nil {
			return nil, fmt.Errorf("scan job: %w", err)
		}

		if commitID.Valid {
			j.CommitID = &commitID.Int64
		}
		if diffContent.Valid {
			j.DiffContent = &diffContent.String
		}
		if dirtyFiles.Valid {
			j.DirtyFiles = storage.DecodeDirtyFiles(dirtyFiles.String)
		}
		j.EnqueuedAt = storage.ParseSQLiteTime(enqueuedAt)
		j.EnqueuedAtRaw = enqueuedAt
		if startedAt != "" {
			t := storage.ParseSQLiteTime(startedAt)
			if !t.IsZero() {
				j.StartedAt = &t
			}
		}
		j.StartedAtRaw = startedAt
		if finishedAt != "" {
			t := storage.ParseSQLiteTime(finishedAt)
			if !t.IsZero() {
				j.FinishedAt = &t
			}
		}
		j.FinishedAtRaw = finishedAt
		if commitTimestamp != "" {
			j.CommitTimestamp = storage.ParseSQLiteTime(commitTimestamp)
		}
		j.UpdatedAt = storage.ParseSQLiteTime(updatedAt)
		j.UpdatedAtRaw = updatedAt

		jobs = append(jobs, j)
	}
	return jobs, rows.Err()
}

// MarkJobSynced updates the synced_at timestamp for a job
func MarkJobSynced(db *storage.DB, jobID int64) error {
	now := storage.PreciseTimestampAt(time.Now())
	_, err := db.Exec(`UPDATE review_jobs SET synced_at = ? WHERE id = ?`, now, jobID)
	return err
}

// JobSyncMark identifies a pushed job by the snapshot fields that distinguish
// the exact terminal attempt that was pushed. MarkJobsSynced restores synced_at
// only when the row still matches all of them.
type JobSyncMark struct {
	RubricSHA256    *string
	EnqueuedAtRaw   string
	SourceMachineID uuid.UUID
	ID              int64
	GitRef          string // git_ref from the pushed snapshot
	Branch          string // branch from the pushed snapshot ("" when NULL)
	UpdatedAt       string // raw updated_at string from the pushed snapshot
	TokenUsage      string // token_usage from the pushed snapshot ("" when NULL)
	Status          string // status from the pushed snapshot (always terminal)
	SessionID       string // session_id from the pushed snapshot ("" when NULL)
	AgentInvoked    bool   // agent_invoked from the pushed snapshot
	AttemptDropped  bool
	Agent           string // agent from the pushed snapshot
	Model           string // model from the pushed snapshot ("" when NULL)
	Provider        string // provider from the pushed snapshot ("" when NULL)
	Error           string // error from the pushed snapshot ("" when NULL)
	StartedAtRaw    string // raw started_at string from the pushed snapshot ("" when NULL)
	FinishedAtRaw   string // raw finished_at string from the pushed snapshot ("" when NULL)
}

// NewJobSyncMark captures the snapshot fields MarkJobsSynced compares to confirm
// a row still matches what was pushed. Keeping the field set in one place keeps
// the push loop and the WHERE clause in agreement.
func NewJobSyncMark(j SyncableJob) JobSyncMark {
	return JobSyncMark{
		RubricSHA256:    j.RubricSHA256,
		EnqueuedAtRaw:   j.EnqueuedAtRaw,
		SourceMachineID: j.SourceMachineID,
		ID:              j.ID,
		GitRef:          j.GitRef,
		Branch:          j.Branch,
		UpdatedAt:       j.UpdatedAtRaw,
		TokenUsage:      j.TokenUsage,
		Status:          j.Status,
		SessionID:       j.SessionID,
		AgentInvoked:    j.AgentInvoked,
		AttemptDropped:  j.AttemptDropped,
		Agent:           j.Agent,
		Model:           j.Model,
		Provider:        j.Provider,
		Error:           j.Error,
		StartedAtRaw:    j.StartedAtRaw,
		FinishedAtRaw:   j.FinishedAtRaw,
	}
}

// MarkJobsSynced advances synced_at only for jobs whose pushed snapshot still
// matches the current row. Any change since the snapshot leaves the row eligible
// for the next push instead of stranding it behind an advanced cursor; a missed
// match only costs a redundant re-push next cycle, which is safe.
//
// The guard compares fields that distinguish the pushed terminal attempt:
//
//   - updated_at and token_usage: a job is marked terminal before its token usage
//     is captured, and both writes use second precision, so a capture in the same
//     second leaves updated_at byte-identical while token_usage changes from NULL
//     to the cost. A capture that lands after this mark is handled at the source:
//     SaveJobTokenUsage clears synced_at so the row re-selects regardless.
//   - status, session_id, agent_invoked: an attempt reset (ReenqueueJob, RetryJob,
//     FailoverJob, ResetStaleJobs, PromoteClassifyToDesignReview) clears cost
//     metadata and synced_at in the same second. updated_at and token_usage alone
//     can still match the snapshot (e.g. an unpriced row re-enqueued in the same
//     second leaves both unchanged), so without these the stale mark would
//     overwrite the reset's synced_at = NULL and strand the cleared-cost state.
//     status moves off the terminal push set on every reset; session_id and
//     agent_invoked further pin the attempt against a same-second re-completion.
//   - rubric_sha256: a same-second digest write must invalidate a stale mark.
//   - git_ref: a review can move to a rebased commit in the second it finishes.
//   - agent, model, provider, error, started_at, finished_at: for sessionless,
//     unpriced attempts, the fields above can all match again after a reset plus
//     same-second terminal re-completion. These attempt metadata fields keep a
//     stale pushed snapshot from marking the new terminal attempt synced.
//
// All compared fields are stable on a terminal row that was not reset, so the
// tighter guard never wrongly skips an unchanged row.
func MarkJobsSynced(db *storage.DB, marks []JobSyncMark) error {
	if len(marks) == 0 {
		return nil
	}
	now := storage.PreciseTimestampAt(time.Now())
	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("begin mark jobs synced: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	stmt, err := tx.Prepare(
		`UPDATE review_jobs SET synced_at = ?
		 WHERE id = ? AND updated_at = ? AND COALESCE(token_usage, '') = ?
		   AND status = ? AND COALESCE(session_id, '') = ? AND agent_invoked = ? AND attempt_dropped = ?
		   AND agent = ? AND COALESCE(model, '') = ? AND COALESCE(provider, '') = ?
		   AND COALESCE(error, '') = ? AND COALESCE(started_at, '') = ?
		   AND COALESCE(finished_at, '') = ? AND enqueued_at = ? AND source_machine_id = ?
		   AND rubric_sha256 IS ? AND COALESCE(owner_git_ref, git_ref) = ? AND COALESCE(branch, '') = ?`)
	if err != nil {
		return fmt.Errorf("prepare mark jobs synced: %w", err)
	}
	defer stmt.Close()

	for _, m := range marks {
		invoked := 0
		if m.AgentInvoked {
			invoked = 1
		}
		if _, err := stmt.Exec(
			now, m.ID, m.UpdatedAt, m.TokenUsage, m.Status, m.SessionID, invoked, m.AttemptDropped,
			m.Agent, m.Model, m.Provider, m.Error, m.StartedAtRaw, m.FinishedAtRaw, m.EnqueuedAtRaw, m.SourceMachineID, m.RubricSHA256, m.GitRef, m.Branch,
		); err != nil {
			return fmt.Errorf("mark job %d synced: %w", m.ID, err)
		}
	}
	return tx.Commit()
}

// SyncableReview contains review data needed for sync
type SyncableReview struct {
	// MetadataOnly republishes an already-synced review after its parent upload.
	// It repairs attempt identity without overwriting edits made by a peer.
	MetadataOnly       bool
	JobEnqueuedAt      time.Time
	JobSourceMachineID uuid.UUID
	JobEnqueuedAtRaw   string
	UpdatedAtRaw       string
	ID                 int64
	UUID               uuid.UUID
	JobID              int64
	JobUUID            uuid.UUID
	Agent              string
	Output             string
	Closed             bool
	VerdictBool        *bool
	StructuredOutput   jsontext.Value
	ReviewedFileCount  *int
	ExcludedFileCount  *int
	UpdatedByMachineID uuid.UUID
	CreatedAt          time.Time
	UpdatedAt          time.Time
}

const reviewsToSyncQuery = `
		SELECT
			r.id, r.uuid, r.job_id, j.uuid, j.enqueued_at, COALESCE(j.source_machine_id, '00000000-0000-0000-0000-000000000000'),
			r.agent, r.output, r.closed,
			r.verdict_bool, r.structured_output, r.reviewed_file_count, r.excluded_file_count,
			r.updated_by_machine_id, r.created_at, r.updated_at,
			NOT (r.updated_by_machine_id = ? AND r.synced_at IS NULL)
		FROM reviews r
		JOIN review_jobs j ON r.job_id = j.id
		WHERE r.uuid IS NOT NULL
		AND r.job_id > ?
		AND r.job_id <= ?
		AND j.uuid IS NOT NULL
		AND j.synced_at IS NOT NULL
		AND (r.structured_output IS NOT NULL OR j.job_type NOT IN ('review','range','dirty','synthesis','compact','goal_review'))
		AND (r.synced_at IS NULL OR replace(rtrim(r.job_synced_at, 'Z'), ' ', 'T') > replace(rtrim(r.synced_at, 'Z'), ' ', 'T'))
		AND ((r.updated_by_machine_id = ? AND r.synced_at IS NULL) OR j.source_machine_id = ?)
		ORDER BY r.job_id
		LIMIT ?
	`

const reviewsToSyncAllMachinesQuery = `
		SELECT
			r.id, r.uuid, r.job_id, j.uuid, j.enqueued_at, COALESCE(j.source_machine_id, '00000000-0000-0000-0000-000000000000'),
			r.agent, r.output, r.closed,
			r.verdict_bool, r.structured_output, r.reviewed_file_count, r.excluded_file_count,
			r.updated_by_machine_id, r.created_at, r.updated_at,
			r.synced_at IS NOT NULL
		FROM reviews r
		JOIN review_jobs j ON r.job_id = j.id
		WHERE r.uuid IS NOT NULL
		AND r.job_id > ?
		AND r.job_id <= ?
		AND j.uuid IS NOT NULL
		AND j.status IN ('done', 'failed', 'canceled', 'skipped', 'applied', 'rebased')
		AND COALESCE(j.source, '') != '` + storage.JobSourceScheduled + `'
		AND (r.structured_output IS NOT NULL OR j.job_type NOT IN ('review','range','dirty','synthesis','compact','goal_review'))
		AND (r.synced_at IS NULL OR (j.source_machine_id = ? AND replace(rtrim(r.job_synced_at, 'Z'), ' ', 'T') > replace(rtrim(r.synced_at, 'Z'), ' ', 'T')))
		ORDER BY r.job_id
		LIMIT ?
	`

// GetReviewsToSync returns local edits and completed parent uploads whose
// review attempt needs to follow them. Previously synced content is sent as a
// metadata-only repair so a cached copy cannot overwrite a peer edit.
// Local edits clear synced_at. Do not compare a pulled PostgreSQL timestamp
// with a local acknowledgment: the server's clock can be ahead. Parent and
// review acknowledgments both use the local clock; keep their full precision.
// job_synced_at tracks local parent acknowledgments after the review is synced.
func GetReviewsToSync(db *storage.DB, machineID uuid.UUID, limit int) ([]SyncableReview, error) {
	return reviewsToSync(db, machineID, 0, math.MaxInt64, limit)
}

func reviewsToSync(db *storage.DB, machineID uuid.UUID, afterJobID, throughJobID int64, limit int) ([]SyncableReview, error) {
	rows, err := db.Query(reviewsToSyncQuery, machineID, afterJobID, throughJobID, machineID, machineID, limit)
	if err != nil {
		return nil, fmt.Errorf("query reviews to sync: %w", err)
	}
	defer rows.Close()
	return scanSyncableReviews(rows)
}

func reviewsToSyncAllMachines(db *storage.DB, machineID uuid.UUID, afterJobID, throughJobID int64, limit int) ([]SyncableReview, error) {
	rows, err := db.Query(reviewsToSyncAllMachinesQuery, afterJobID, throughJobID, machineID, limit)
	if err != nil {
		return nil, fmt.Errorf("query all-machine reviews to sync: %w", err)
	}
	defer rows.Close()
	return scanSyncableReviews(rows)
}

func scanSyncableReviews(rows *sql.Rows) ([]SyncableReview, error) {
	var reviews []SyncableReview
	for rows.Next() {
		var r SyncableReview
		var createdAt, updatedAt, enqueuedAt string
		var verdictBool sql.NullBool
		var structuredOutput sql.NullString
		var reviewedFileCount, excludedFileCount sql.NullInt64

		err := rows.Scan(
			&r.ID, &r.UUID, &r.JobID, &r.JobUUID, &enqueuedAt, &r.JobSourceMachineID,
			&r.Agent, &r.Output, &r.Closed,
			&verdictBool, &structuredOutput, &reviewedFileCount, &excludedFileCount,
			&r.UpdatedByMachineID, &createdAt, &updatedAt, &r.MetadataOnly,
		)
		if err != nil {
			return nil, fmt.Errorf("scan review: %w", err)
		}

		r.JobEnqueuedAt = storage.ParseSQLiteTime(enqueuedAt)
		r.JobEnqueuedAtRaw = enqueuedAt
		r.UpdatedAtRaw = updatedAt
		r.CreatedAt = storage.ParseSQLiteTime(createdAt)
		r.UpdatedAt = storage.ParseSQLiteTime(updatedAt)
		if verdictBool.Valid {
			r.VerdictBool = new(verdictBool.Bool)
		}
		if structuredOutput.Valid {
			r.StructuredOutput = jsontext.Value(structuredOutput.String)
		}
		if reviewedFileCount.Valid {
			r.ReviewedFileCount = new(int)
			*r.ReviewedFileCount = int(reviewedFileCount.Int64)
		}
		if excludedFileCount.Valid {
			r.ExcludedFileCount = new(int)
			*r.ExcludedFileCount = int(excludedFileCount.Int64)
		}
		reviews = append(reviews, r)
	}
	return reviews, rows.Err()
}

// MarkReviewsSynced acknowledges only the review snapshots actually pushed.
// Numeric IDs can be reused after a rerun deletes a review. UUID and edit-state
// checks prevent an old upload from acknowledging its replacement or a new edit.
func MarkReviewsSynced(db *storage.DB, reviews []SyncableReview) error {
	if len(reviews) == 0 {
		return nil
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	now := storage.PreciseTimestampAt(time.Now())
	for _, r := range reviews {
		if _, err := tx.Exec(`UPDATE reviews SET synced_at = ?
		WHERE id = ? AND uuid = ? AND updated_at = ? AND closed = ? AND updated_by_machine_id = ?
		AND EXISTS (SELECT 1 FROM review_jobs j WHERE j.id = reviews.job_id
		AND j.enqueued_at = ? AND j.source_machine_id = ?)`,
			now, r.ID, r.UUID, r.UpdatedAtRaw, r.Closed, r.UpdatedByMachineID, r.JobEnqueuedAtRaw, r.JobSourceMachineID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// SyncableResponse contains response data needed for sync
type SyncableResponse struct {
	ID              int64
	UUID            uuid.UUID
	JobID           int64
	JobUUID         uuid.UUID
	Responder       string
	Response        string
	Source          string
	SourceMachineID uuid.UUID
	CreatedAt       time.Time
}

// GetCommentsToSync returns comments created locally that need to be pushed.
// Only returns comments whose parent job has already been synced.
func GetCommentsToSync(db *storage.DB, machineID uuid.UUID, limit int) ([]SyncableResponse, error) {
	return commentsToSync(db, machineID, 0, limit)
}

func commentsToSync(db *storage.DB, machineID uuid.UUID, afterID int64, limit int) ([]SyncableResponse, error) {
	rows, err := db.Query(`
		SELECT
			r.id, r.uuid, r.job_id, j.uuid,
			r.responder, r.response, r.source, r.source_machine_id, r.created_at
		FROM responses r
		JOIN review_jobs j ON r.job_id = j.id
		WHERE r.source_machine_id = ?
		AND r.uuid IS NOT NULL
		AND j.uuid IS NOT NULL
		AND r.synced_at IS NULL
		AND j.synced_at IS NOT NULL
		AND r.id > ?
		ORDER BY r.id
		LIMIT ?
	`, machineID, afterID, limit)
	if err != nil {
		return nil, fmt.Errorf("query responses to sync: %w", err)
	}
	defer rows.Close()
	return scanSyncableResponses(rows)
}

func commentsToSyncAllMachines(db *storage.DB, afterID int64, limit int) ([]SyncableResponse, error) {
	rows, err := db.Query(`
		SELECT
			r.id, r.uuid, r.job_id, j.uuid,
			r.responder, r.response, r.source, r.source_machine_id, r.created_at
		FROM responses r
		JOIN review_jobs j ON r.job_id = j.id
		WHERE r.uuid IS NOT NULL
		AND j.uuid IS NOT NULL
		AND r.synced_at IS NULL
		AND j.status IN ('done', 'failed', 'canceled', 'skipped', 'applied', 'rebased')
		AND COALESCE(j.source, '') != '`+storage.JobSourceScheduled+`'
		AND r.id > ?
		ORDER BY r.id
		LIMIT ?
	`, afterID, limit)
	if err != nil {
		return nil, fmt.Errorf("query all-machine responses to sync: %w", err)
	}
	defer rows.Close()
	return scanSyncableResponses(rows)
}

func scanSyncableResponses(rows *sql.Rows) ([]SyncableResponse, error) {
	var responses []SyncableResponse
	for rows.Next() {
		var r SyncableResponse
		var createdAt string
		var jobID sql.NullInt64

		err := rows.Scan(
			&r.ID, &r.UUID, &jobID, &r.JobUUID,
			&r.Responder, &r.Response, &r.Source, &r.SourceMachineID, &createdAt,
		)
		if err != nil {
			return nil, fmt.Errorf("scan response: %w", err)
		}

		if jobID.Valid {
			r.JobID = jobID.Int64
		}
		r.CreatedAt = storage.ParseSQLiteTime(createdAt)
		responses = append(responses, r)
	}
	return responses, rows.Err()
}

// MarkCommentsSynced acknowledges only the comments actually pushed. SQLite can
// give a deleted comment's numeric ID to a new comment while an upload runs, so
// the UUID must match too.
func MarkCommentsSynced(db *storage.DB, comments []SyncableResponse) error {
	if len(comments) == 0 {
		return nil
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	now := time.Now().UTC().Format(time.RFC3339)
	for _, c := range comments {
		if _, err := tx.Exec(`UPDATE responses SET synced_at = ? WHERE id = ? AND uuid = ?`, now, c.ID, c.UUID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// UpsertPulledJob inserts or updates a job from PostgreSQL into SQLite.
// Sets synced_at to prevent re-pushing. Requires repo to exist.
func UpsertPulledJob(db *storage.DB, j PulledJob, repoID int64, commitID *int64) error {
	_, err := upsertPulledJob(db, j, repoID, commitID)
	return err
}

// upsertPulledJob reports whether the canonical job row changed. Pull workers
// use this to avoid waking derived-data reconcilers for cursor lookback
// replays and rejected stale records while preserving the public API above.
func upsertPulledJob(db *storage.DB, j PulledJob, repoID int64, commitID *int64) (bool, error) {
	return pullOne(db, true, func(ctx context.Context, s *pullSession) (bool, error) {
		return s.upsertPulledJob(ctx, j, repoID, commitID)
	})
}

// pulledJobFinal matches a pulled status after which a job cannot change.
const pulledJobFinal = "excluded.status IN ('done', 'failed', 'canceled', 'skipped', 'applied', 'rebased')"

// pulledJobUpdates lists each column a pulled job overwrites and its new
// value. upsertPulledJobSQL assigns each value and also skips the update when
// every column already holds it, so an unchanged replay keeps synced_at.
var pulledJobUpdates = []struct{ col, expr string }{
	{"status", "excluded.status"},
	{"agent", "excluded.agent"},
	{"started_at", "excluded.started_at"},
	{"reasoning", "excluded.reasoning"},
	{"review_type", "excluded.review_type"},
	{"enqueued_at", "excluded.enqueued_at"},
	{"source_machine_id", "excluded.source_machine_id"},
	{"finished_at", "excluded.finished_at"},
	{"error", "excluded.error"},
	{"model", "excluded.model"},
	{"provider", "excluded.provider"},
	{"requested_model", "excluded.requested_model"},
	{"requested_provider", "excluded.requested_provider"},
	{"git_ref", "excluded.git_ref"},
	{"owner_git_ref", "excluded.owner_git_ref"},
	{"branch", "excluded.branch"},
	{"session_id", "CASE WHEN " + pulledJobFinal + " THEN excluded.session_id ELSE COALESCE(excluded.session_id, review_jobs.session_id) END"},
	{"session_cli", "CASE WHEN " + pulledJobFinal + " THEN excluded.session_cli ELSE COALESCE(excluded.session_cli, review_jobs.session_cli) END"},
	{"resume_source_job_uuid", "CASE WHEN " + pulledJobFinal + " THEN excluded.resume_source_job_uuid ELSE COALESCE(excluded.resume_source_job_uuid, review_jobs.resume_source_job_uuid) END"},
	{"commit_id", "excluded.commit_id"},
	{"owner_commit_id", "excluded.owner_commit_id"},
	{"patch_id", "excluded.patch_id"},
	{"dirty_files", "COALESCE(excluded.dirty_files, review_jobs.dirty_files)"},
	{"token_usage", "CASE WHEN " + pulledJobFinal + " THEN excluded.token_usage ELSE COALESCE(excluded.token_usage, review_jobs.token_usage) END"},
	{"attempt_dropped", "(review_jobs.attempt_dropped OR excluded.attempt_dropped)"},
	{"agent_invoked", "CASE WHEN " + pulledJobFinal + " THEN excluded.agent_invoked ELSE (review_jobs.agent_invoked OR excluded.agent_invoked) END"},
	{"worktree_path", "COALESCE(excluded.worktree_path, review_jobs.worktree_path)"},
	{"source", "COALESCE(excluded.source, review_jobs.source)"},
	{"min_severity", "excluded.min_severity"},
	{"backup_agent", "excluded.backup_agent"},
	{"backup_model", "excluded.backup_model"},
	{"panel_run_uuid", "excluded.panel_run_uuid"},
	{"panel_role", "excluded.panel_role"},
	{"panel_name", "excluded.panel_name"},
	{"panel_member_name", "excluded.panel_member_name"},
	{"panel_member_index", "excluded.panel_member_index"},
	{"panel_member_config_json", "excluded.panel_member_config_json"},
	{"non_voting", "excluded.non_voting"},
	{"rubric_sha256", "excluded.rubric_sha256"},
	{"updated_at", "excluded.updated_at"},
}

var upsertPulledJobSQL = func() string {
	set := make([]string, 0, len(pulledJobUpdates))
	unchanged := make([]string, 0, len(pulledJobUpdates))
	for _, u := range pulledJobUpdates {
		set = append(set, u.col+" = "+u.expr)
		unchanged = append(unchanged, "review_jobs."+u.col+" IS "+u.expr)
	}
	return `INSERT INTO review_jobs (
			uuid, repo_id, commit_id, git_ref, owner_commit_id, owner_git_ref, branch, session_id, session_cli, resume_source_job_uuid, agent, model, provider, requested_model, requested_provider, reasoning, job_type, review_type, patch_id, status, agentic, agent_invoked, attempt_dropped,
			enqueued_at, started_at, finished_at, dirty_files, error, token_usage,
			worktree_path, source, min_severity, backup_agent, backup_model,
			panel_run_uuid, panel_role, panel_name, panel_member_name, panel_member_index, panel_member_config_json, non_voting, rubric_sha256,
			source_machine_id, updated_at, synced_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(uuid) DO UPDATE SET
			` + strings.Join(set, ",\n\t\t\t") + `,
			worker_id = CASE WHEN ? THEN review_jobs.worker_id ELSE NULL END,
			synced_at = ?
		WHERE NOT (` + strings.Join(unchanged, "\n\t\t\tAND ") + `)`
}()

func shouldKeepLocalRemap(attemptOrder int, hasLocalOverride bool, localPatchID, incomingPatchID string) bool {
	if attemptOrder != 0 || !hasLocalOverride {
		return false
	}
	return localPatchID == "" || incomingPatchID == "" || localPatchID == incomingPatchID
}

func (s *pullSession) upsertPulledJob(ctx context.Context, j PulledJob, repoID int64, commitID *int64) (bool, error) {
	now := storage.PreciseTimestampAt(time.Now())
	dirtyFilesJSON, err := storage.EncodeDirtyFiles(j.DirtyFiles)
	if err != nil {
		return false, err
	}
	var enqueuedAt, localGitRef, localOwnerGitRef, localPatchID, localBranch, localStatus string
	var localID int64
	var localCommitID sql.NullInt64
	var sourceMachineID uuid.UUID
	var localReviewUUID sql.NullString
	var pendingReview bool
	err = s.queryRow(ctx, `SELECT j.id, j.enqueued_at, COALESCE(j.source_machine_id, '00000000-0000-0000-0000-000000000000'), rv.uuid,
		COALESCE(rv.synced_at IS NULL AND rv.updated_by_machine_id = (SELECT value FROM sync_state WHERE key = 'machine_id'), 0),
		COALESCE(j.git_ref, ''), j.commit_id, COALESCE(j.owner_git_ref, ''), COALESCE(j.patch_id, ''), COALESCE(j.branch, ''), COALESCE(j.status, '')
		FROM review_jobs j LEFT JOIN reviews rv ON rv.job_id = j.id WHERE j.uuid = ?`, j.UUID).
		Scan(&localID, &enqueuedAt, &sourceMachineID, &localReviewUUID, &pendingReview,
			&localGitRef, &localCommitID, &localOwnerGitRef, &localPatchID, &localBranch, &localStatus)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, fmt.Errorf("find pulled job attempt: %w", err)
	}
	attemptOrder := compareJobAttempts(storage.ParseSQLiteTime(enqueuedAt), sourceMachineID, j.EnqueuedAt, j.SourceMachineID)
	if err == nil && attemptOrder > 0 {
		return false, nil
	}
	effectiveGitRef := j.GitRef
	effectiveCommitID := commitID
	var effectiveOwnerGitRef string
	var effectiveOwnerCommitID *int64
	effectivePatchID := j.PatchID
	effectiveBranch := j.Branch
	effectiveStatus := j.Status
	if localID != 0 && attemptOrder == 0 {
		if effectiveBranch == "" && localBranch != "" {
			effectiveBranch = localBranch
		}
		// applied and rebased are local-only fix states; PostgreSQL stores done.
		// Preserve them across same-attempt metadata updates (such as branch or
		// token-usage backfills), while still allowing a newer attempt to replace them.
		if (localStatus == string(storage.JobStatusApplied) || localStatus == string(storage.JobStatusRebased)) &&
			j.Status == string(storage.JobStatusDone) {
			effectiveStatus = localStatus
		}
		// Keep a peer's local rebase override for the same attempt and patch while
		// updating owner_git_ref/owner_commit_id to the owner's latest commit.
		// If the owner moved onto the same commit as the local override, clear it.
		if shouldKeepLocalRemap(attemptOrder, localOwnerGitRef != "", localPatchID, j.PatchID) && j.GitRef != localGitRef {
			effectiveGitRef = localGitRef
			if localCommitID.Valid {
				cid := localCommitID.Int64
				effectiveCommitID = &cid
			} else {
				effectiveCommitID = nil
			}
			effectiveOwnerGitRef = j.GitRef
			effectiveOwnerCommitID = commitID
			if localPatchID != "" {
				effectivePatchID = localPatchID
			}
		}
	}
	keepReview := false
	if localID != 0 && attemptOrder < 0 && (j.Status == "done" || j.Status == "applied" || j.Status == "rebased") {
		// Upload limits and edits after the final push query can leave pending
		// work when pulling begins. Only the canonical UUID can distinguish a
		// historical association repair from a new attempt's different result.
		if pendingReview && j.CurrentReviewUUID == nil {
			return false, errReviewAttemptPending
		}
		keepReview = localReviewUUID.Valid && j.CurrentReviewUUID != nil && strings.EqualFold(localReviewUUID.String, j.CurrentReviewUUID.String())
	}
	result, err := s.exec(ctx, upsertPulledJobSQL, j.UUID, repoID, effectiveCommitID, effectiveGitRef, effectiveOwnerCommitID, storage.NullString(effectiveOwnerGitRef), storage.NullString(effectiveBranch), storage.NullString(j.SessionID), storage.NullString(j.SessionCLI), j.ResumeSourceJobUUID, j.Agent, storage.NullString(j.Model), storage.NullString(j.Provider), storage.NullString(j.RequestedModel), storage.NullString(j.RequestedProvider), j.Reasoning, j.JobType,
		j.ReviewType, storage.NullString(effectivePatchID), effectiveStatus, j.Agentic, j.AgentInvoked, j.AttemptDropped, j.EnqueuedAt.Format(time.RFC3339Nano),
		nullTimeStr(j.StartedAt), nullTimeStr(j.FinishedAt),
		storage.NullString(dirtyFilesJSON), storage.NullString(j.Error), storage.NullString(j.TokenUsage),
		storage.NullString(j.WorktreePath), storage.NullString(j.Source), storage.NormalizeMinSeverityForWrite(j.MinSeverity), j.BackupAgent, j.BackupModel,
		j.PanelRunUUID, storage.NullString(j.PanelRole), storage.NullString(j.PanelName), storage.NullString(j.PanelMemberName), j.PanelMemberIndex, storage.NullString(j.PanelMemberConfigJSON), j.NonVoting, j.RubricSHA256,
		j.SourceMachineID, j.UpdatedAt.Format(time.RFC3339Nano), now, s.db.Attempts.Active[localID] != nil, now)
	if err != nil {
		return false, err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("read pulled job rows affected: %w", err)
	}
	if rows > 0 && localID != 0 && attemptOrder < 0 {
		// Retire a different attempt, but retain the same canonical review
		// and its archive during historical association repair.
		if !keepReview {
			if _, err := s.exec(ctx, `DELETE FROM reviews WHERE job_id = (SELECT id FROM review_jobs WHERE uuid = ?)`, j.UUID); err != nil {
				return false, fmt.Errorf("clear previous attempt review: %w", err)
			}
			if _, err := s.exec(ctx, `UPDATE legacy_reviews SET resolved_at = ? WHERE job_id = (SELECT id FROM review_jobs WHERE uuid = ?) AND resolved_at IS NULL`, now, j.UUID); err != nil {
				return false, fmt.Errorf("retire previous attempt archive: %w", err)
			}
		}
		if _, err := s.exec(ctx, `UPDATE job_content SET prompt = NULL, patch = NULL WHERE job_id = (SELECT id FROM review_jobs WHERE uuid = ?)`, j.UUID); err != nil {
			return false, fmt.Errorf("clear previous attempt content: %w", err)
		}
	}
	// Content follows the job row: a pulled change, such as a rerun's new
	// prompt, replaces the local payload. A replay of an unchanged job writes
	// nothing, so a prompt removed by retention stays removed. If the job does
	// change, the next retention pass removes its prompt again when it is old.
	diff := ""
	if j.DiffContent != nil {
		diff = *j.DiffContent
	}
	if rows > 0 && (j.Prompt != "" || diff != "") {
		if _, err := s.exec(ctx, `
			INSERT INTO job_content (job_id, prompt, diff_content)
			SELECT id, zstd_compress(?), zstd_compress(?) FROM review_jobs WHERE uuid = ?
			ON CONFLICT(job_id) DO UPDATE SET
				prompt = COALESCE(excluded.prompt, job_content.prompt),
				diff_content = COALESCE(excluded.diff_content, job_content.diff_content)`,
			j.Prompt, diff, j.UUID); err != nil {
			return false, fmt.Errorf("store pulled job content: %w", err)
		}
	}
	if rows > 0 {
		if active := s.db.Attempts.Active[localID]; active != nil {
			s.cancels = append(s.cancels, active.Cancel)
		}
	}
	return rows > 0, nil
}

// UpsertPulledReview inserts or updates a review from PostgreSQL into SQLite.
func UpsertPulledReview(db *storage.DB, r PulledReview) error {
	_, err := upsertPulledReview(db, r)
	return err
}

// upsertPulledReview reports whether the canonical review row committed a
// change. A skipped orphan or stale timestamp is a successful no-op.
func upsertPulledReview(db *storage.DB, r PulledReview) (bool, error) {
	return pullOne(db, false, func(ctx context.Context, s *pullSession) (bool, error) {
		return s.upsertPulledReview(ctx, r)
	})
}

func (s *pullSession) upsertPulledReview(ctx context.Context, r PulledReview) (bool, error) {
	// First, find the job_id by uuid
	var jobID int64
	var jobType, threshold, enqueuedAt, status, reviewCreatedAt, reviewUpdatedAt, localStructured string
	var locallyOwned, hasReview, sameReview, pendingReview bool
	var sourceMachineID uuid.UUID
	err := s.queryRow(ctx, `SELECT j.id, j.job_type, COALESCE(j.min_severity, ''), j.enqueued_at, j.status,
		COALESCE(j.source_machine_id = (SELECT value FROM sync_state WHERE key = 'machine_id'), 0),
		rv.id IS NOT NULL, COALESCE(rv.uuid = ?, 0), COALESCE(rv.created_at, ''), COALESCE(rv.updated_at, ''), COALESCE(j.source_machine_id, '00000000-0000-0000-0000-000000000000'),
		COALESCE(rv.synced_at IS NULL AND rv.updated_by_machine_id = (SELECT value FROM sync_state WHERE key = 'machine_id'), 0),
		COALESCE(rv.structured_output, '')
		FROM review_jobs j LEFT JOIN reviews rv ON rv.job_id = j.id WHERE j.uuid = ?`,
		r.UUID, r.JobUUID).Scan(&jobID, &jobType, &threshold, &enqueuedAt, &status,
		&locallyOwned, &hasReview, &sameReview, &reviewCreatedAt, &reviewUpdatedAt, &sourceMachineID, &pendingReview, &localStructured)
	if errors.Is(err, sql.ErrNoRows) {
		// Job doesn't exist locally - skip this review (orphaned)
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("find job for review: %w", err)
	}
	attemptOrder := compareJobAttempts(storage.ParseSQLiteTime(enqueuedAt), sourceMachineID, r.JobEnqueuedAt, r.JobSourceMachineID)
	if attemptOrder > 0 {
		return false, nil
	}
	if attemptOrder < 0 {
		// Another machine can finish a rerun between the job and review pull
		// phases. Retain the review cursor until the next job pull catches up.
		return false, fmt.Errorf("review attempt is newer than local job; retry after pulling jobs")
	}
	// The executor owns the current result. A peer may edit that same review,
	// but cannot replace it with a previous attempt or resurrect a review for
	// an unfinished/failed local attempt after its job has been uploaded.
	if locallyOwned && !sameReview && (hasReview || status != "done") {
		return false, nil
	}
	if sameReview && pendingReview {
		// A user can edit after the push phase or while parents are pulling.
		// Keep that edit queued instead of replacing it with a server snapshot.
		return false, nil
	}
	if hasReview && !sameReview {
		if storage.ParseSQLiteTime(reviewCreatedAt).After(r.CreatedAt) {
			return false, nil
		}
	}

	legacyDocument := false
	if storage.RequiresReviewDocument(jobType) {
		doc, err := structuredreview.Decode(r.StructuredOutput)
		if err == nil && jobType == storage.JobTypeSynthesis {
			err = doc.RequireSources(len(doc.SourceLabels))
		}
		if err != nil {
			// Older clients cannot write Markdown review records.
			if len(r.StructuredOutput) == 0 {
				return false, nil
			}
			return false, fmt.Errorf("review JSON: %w", err)
		}
		r.Output = ""
		if doc.Legacy != nil {
			r.VerdictBool = doc.Legacy.RecordedVerdict
			legacyDocument = true
		} else if r.VerdictBool == nil && !doc.UnableToReview() {
			r.VerdictBool = new(doc.Passed(threshold))
		}
	}

	// SQLite datetime() discards subsecond precision. Compare the stored
	// timestamp directly so edits uploaded in the same second still arrive.
	// Also accept an authoritative converted document from PostgreSQL that
	// differs from our local copy (for example when a local non-owner
	// conversion was rejected by PostgreSQL while the local clock was ahead).
	if sameReview {
		convertedDiffers := len(r.StructuredOutput) > 0 && !legacyDocument && string(r.StructuredOutput) != localStructured
		if !convertedDiffers && !storage.ParseSQLiteTime(reviewUpdatedAt).Before(r.UpdatedAt) {
			return false, nil
		}
	}
	if hasReview && !sameReview {
		// Validate before deleting: an ignored Markdown-only row must leave
		// the existing review intact even when other rows share this transaction.
		if _, err := s.exec(ctx, `DELETE FROM reviews WHERE job_id = ?`, jobID); err != nil {
			return false, fmt.Errorf("replace pulled review attempt: %w", err)
		}
	}

	now := storage.PreciseTimestampAt(time.Now())
	// A remote machine on an older release may have stored a verdict for
	// output that never reviewed the code (an unreadable diff). Do not
	// re-import that verdict; the row stays unrated here as it would locally.
	// A NULL verdict normally keeps the local value on conflict, so an older
	// sender that never sends verdict_bool cannot wipe a locally computed
	// one. Two cases are the exception and must end unrated even if a legacy
	// verdict was stored before: output that is not a review, and free-form
	// task or insights output, which never carries a verdict locally either.
	var verdictBool any
	noVerdict := storage.IsFreeFormJobType(jobType) || (!storage.RequiresReviewDocument(jobType) && storage.ClassifyOutput(r.Output) != storage.OutputReviewed)
	if r.VerdictBool != nil && !noVerdict {
		verdictBool = 0
		if *r.VerdictBool {
			verdictBool = 1
		}
	} else if r.VerdictBool == nil && !noVerdict && len(r.StructuredOutput) == 0 {
		verdictBool = storage.VerdictBoolFromOutput(r.Output)
	}
	verdictOnConflict := "COALESCE(excluded.verdict_bool, reviews.verdict_bool)"
	if len(r.StructuredOutput) > 0 {
		verdictOnConflict = "excluded.verdict_bool"
	}
	if noVerdict {
		verdictOnConflict = "NULL"
	}
	result, err := s.exec(ctx, `
		INSERT INTO reviews (
			uuid, job_id, agent, output, closed,
			verdict_bool, structured_output, reviewed_file_count, excluded_file_count,
			updated_by_machine_id, created_at, updated_at, synced_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(uuid) DO UPDATE SET
			closed = excluded.closed,
 output = excluded.output,
			verdict_bool = `+verdictOnConflict+`,
			structured_output = COALESCE(excluded.structured_output, reviews.structured_output),
			reviewed_file_count = COALESCE(excluded.reviewed_file_count, reviews.reviewed_file_count),
			excluded_file_count = COALESCE(excluded.excluded_file_count, reviews.excluded_file_count),
			updated_by_machine_id = excluded.updated_by_machine_id,
			updated_at = excluded.updated_at,
			synced_at = ?
			WHERE (json_extract(excluded.structured_output, '$.legacy') IS NULL OR reviews.structured_output IS NULL OR json_extract(reviews.structured_output, '$.legacy') IS NOT NULL)
	`, r.UUID, jobID, r.Agent, r.Output, r.Closed,
		verdictBool, storage.NullString(string(r.StructuredOutput)), r.ReviewedFileCount, r.ExcludedFileCount,
		r.UpdatedByMachineID, r.CreatedAt.Format(time.RFC3339), r.UpdatedAt.Format(time.RFC3339Nano), now, now)
	if err != nil {
		return false, err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("read pulled review rows affected: %w", err)
	}
	if legacyDocument {
		if _, err := s.exec(ctx, `INSERT INTO legacy_reviews (`+storage.LegacyReviewColumns+`, migration_error)
 SELECT id, job_id, agent, json_extract(structured_output, '$.legacy.markdown'), created_at, closed,
 reviewed_file_count, excluded_file_count, verdict_bool, structured_output, uuid, updated_by_machine_id, updated_at, synced_at,
 'Unstructured historical review' FROM reviews WHERE uuid = ? AND json_extract(structured_output, '$.legacy') IS NOT NULL
 ON CONFLICT(uuid) DO NOTHING`, r.UUID); err != nil {
			return false, err
		}
	}
	if storage.RequiresReviewDocument(jobType) && !legacyDocument {
		if _, err := s.exec(ctx, `UPDATE legacy_reviews SET resolved_at = ? WHERE uuid = ? AND resolved_at IS NULL`, now, r.UUID); err != nil {
			return false, err
		}
	}
	// A review pushed after its job pull can change the prompt that job
	// stores. Refresh it for jobs from other machines; this machine's own
	// jobs already store their current prompt. As with job pulls, a replay of
	// an unchanged review writes nothing, so a prompt removed by retention
	// stays removed.
	if rows > 0 && r.JobPrompt != "" {
		if _, err := s.exec(ctx, `
			INSERT INTO job_content (job_id, prompt)
			SELECT id, zstd_compress(?) FROM review_jobs
			WHERE id = ? AND source_machine_id != (SELECT value FROM sync_state WHERE key = ?)
			ON CONFLICT(job_id) DO UPDATE SET prompt = excluded.prompt`,
			r.JobPrompt, jobID, storage.SyncStateMachineID); err != nil {
			return false, fmt.Errorf("store pulled review's job prompt: %w", err)
		}
	}
	return rows > 0, nil
}

// compareJobAttempts uses the same ordering as PostgreSQL's (timestamp, uuid)
// tuple at microsecond precision. The owner distinguishes concurrent reruns
// with the same clock value, even after a restart clears worker ownership.
func compareJobAttempts(local time.Time, localOwner uuid.UUID, incoming time.Time, incomingOwner uuid.UUID) int {
	if order := local.Truncate(time.Microsecond).Compare(incoming.Truncate(time.Microsecond)); order != 0 {
		return order
	}
	return localOwner.Compare(incomingOwner)
}

// UpsertPulledResponse inserts a response from PostgreSQL into SQLite.
func UpsertPulledResponse(db *storage.DB, r PulledResponse) error {
	_, err := upsertPulledResponse(db, r)
	return err
}

// upsertPulledResponse reports whether the append-only response was inserted.
func upsertPulledResponse(db *storage.DB, r PulledResponse) (bool, error) {
	return pullOne(db, false, func(ctx context.Context, s *pullSession) (bool, error) {
		return s.upsertPulledResponse(ctx, r)
	})
}

func (s *pullSession) upsertPulledResponse(ctx context.Context, r PulledResponse) (bool, error) {
	// First, find the job_id by uuid
	var jobID int64
	var jobType string
	err := s.queryRow(ctx, `SELECT id, job_type FROM review_jobs WHERE uuid = ?`, r.JobUUID).Scan(&jobID, &jobType)
	if errors.Is(err, sql.ErrNoRows) {
		// Job doesn't exist locally - skip this response (orphaned)
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("find job for response: %w", err)
	}

	now := time.Now().UTC().Format(time.RFC3339)
	result, err := s.exec(ctx, `
		INSERT INTO responses (
			uuid, job_id, responder, response, source, source_machine_id, created_at, synced_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(uuid) DO NOTHING
	`, r.UUID, jobID, r.Responder, r.Response, storage.NormalizeResponseSource(r.Source), r.SourceMachineID, r.CreatedAt.Format(time.RFC3339), now)
	if err != nil {
		return false, err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("read pulled response rows affected: %w", err)
	}
	return rows > 0, nil
}

// GetKnownJobUUIDs returns UUIDs of all jobs that have a UUID.
// Used to filter reviews when pulling from PostgreSQL.
func GetKnownJobUUIDs(ctx context.Context, db *storage.DB) (map[uuid.UUID]struct{}, error) {
	rows, err := db.QueryContext(ctx, `SELECT uuid FROM review_jobs WHERE uuid IS NOT NULL`)
	if err != nil {
		return nil, fmt.Errorf("query job UUIDs: %w", err)
	}
	defer rows.Close()

	uuids := make(map[uuid.UUID]struct{})
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan UUID: %w", err)
		}
		uuids[id] = struct{}{}
	}
	return uuids, rows.Err()
}

// GetOrCreateRepoByIdentity chooses the owner of a new synced job.
func GetOrCreateRepoByIdentity(db *storage.DB, identity, source string) (int64, error) {
	return pullOne(db, false, func(ctx context.Context, s *pullSession) (int64, error) {
		return s.resolvePulledRepo(ctx, storage.NewRepoIdentity(identity, source), 0)
	})
}

// A job keeps its original owner. Independently, every observation can supply
// missing identity evidence for a sync-only row, even on an unchanged replay.
func (s *pullSession) resolvePulledRepo(ctx context.Context, id storage.RepoIdentity, owner int64) (int64, error) {
	placeholder, err := s.observePlaceholder(ctx, id)
	if err != nil {
		return 0, err
	}
	if owner != 0 {
		return owner, nil
	}

	// Prefer one exact checkout, then one equivalent verified remote. Ties
	// keep the job on a neutral owner without splitting its review history.
	checkout, err := s.matchCheckout(ctx, id)
	if err != nil || checkout != 0 {
		return checkout, err
	}
	if placeholder != 0 {
		return placeholder, nil
	}

	var created int64
	err = s.queryRow(ctx, `INSERT INTO repos (root_path, name, identity, identity_source)
		VALUES (CASE WHEN EXISTS (SELECT 1 FROM repos WHERE root_path = ?) THEN ? ELSE ? END,
			?, ?, ?) RETURNING id`, id.Value, storage.SyncRootPrefix+uuid.New().String(), id.Value,
		storage.ExtractRepoNameFromIdentity(id.Value), id.Value, id.Source).Scan(&created)
	if err != nil {
		return 0, fmt.Errorf("create placeholder repo: %w", err)
	}
	s.changed = true
	return created, nil
}

func (s *pullSession) observePlaceholder(ctx context.Context, id storage.RepoIdentity) (int64, error) {
	var placeholder int64
	var source string
	err := s.queryRow(ctx, `SELECT id, identity_source FROM repos
		WHERE identity = ? AND `+placeholderSQL+`
		AND (identity_source = ? OR identity_source = '' OR ? = '')
		ORDER BY identity_source = ? DESC, id LIMIT 1`,
		id.Value, id.Source, id.Source, id.Source).Scan(&placeholder, &source)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("find placeholder repo: %w", err)
	}
	if placeholder != 0 && source == "" && id.Source != "" {
		if _, err := s.exec(ctx, `UPDATE repos SET identity_source = ? WHERE id = ?`, id.Source, placeholder); err != nil {
			return 0, fmt.Errorf("update placeholder identity: %w", err)
		}
		s.changed = true
	}
	return placeholder, nil
}

func (s *pullSession) matchCheckout(ctx context.Context, id storage.RepoIdentity) (int64, error) {
	// A verified job needs an owner that preserves its source. An unknown
	// checkout can still find the placeholder through its exact identity.
	var count int
	var checkout int64
	err := s.queryRow(ctx, `SELECT count(*), COALESCE(MIN(id), 0) FROM repos
		WHERE identity = ? AND NOT `+placeholderSQL+`
		AND (identity_source = ? OR ? = '')`, id.Value, id.Source, id.Source).Scan(&count, &checkout)
	if err != nil {
		return 0, fmt.Errorf("find repos by identity: %w", err)
	}
	if count == 1 {
		return checkout, nil
	}
	if count > 1 || id.Source != "remote" {
		return 0, nil
	}

	rows, err := s.query(ctx, `SELECT id, identity FROM repos WHERE identity_source = 'remote' AND NOT `+placeholderSQL)
	if err != nil {
		return 0, fmt.Errorf("find repos by remote: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var candidate int64
		var remote string
		if err := rows.Scan(&candidate, &remote); err != nil {
			return 0, err
		}
		if config.SameRemoteIdentity(remote, id.Value) {
			if checkout != 0 {
				return 0, nil
			}
			checkout = candidate
		}
	}
	return checkout, rows.Err()
}

func (s *pullSession) getOrCreateCommitByRepoAndSHA(ctx context.Context, repoID int64, sha, author, subject string, timestamp time.Time) (int64, bool, error) {
	// Try to find existing
	var id int64
	err := s.queryRow(ctx, `SELECT id FROM commits WHERE repo_id = ? AND sha = ?`, repoID, sha).Scan(&id)
	if err == nil {
		return id, false, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return 0, false, fmt.Errorf("find commit: %w", err)
	}

	// Create
	result, err := s.exec(ctx, `
		INSERT INTO commits (repo_id, sha, author, subject, timestamp)
		VALUES (?, ?, ?, ?, ?)
	`, repoID, sha, author, subject, timestamp.Format(time.RFC3339))
	if err != nil {
		return 0, false, fmt.Errorf("create commit: %w", err)
	}
	id, err = result.LastInsertId()
	if err != nil {
		return 0, false, fmt.Errorf("read commit ID: %w", err)
	}
	return id, true, nil
}

// nullTimeStr formats a time pointer or returns nil
func nullTimeStr(t *time.Time) any {
	if t == nil {
		return nil
	}
	return t.Format(time.RFC3339Nano)
}
