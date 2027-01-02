// Package cistore stores the reviews of pull requests: panels, what was posted for them, and
// attempts to retry.
package cistore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"time"
	"uuid"

	"go.kenn.io/roborev/internal/storage"
)

// ErrCIPanelActive means another run or posting lease still owns this PR HEAD.
var ErrCIPanelActive = errors.New("CI panel is still active or posting")

// ErrCIPanelTargetMissing prevents a CI rerun from silently becoming local work.
var ErrCIPanelTargetMissing = errors.New("CI panel delivery target is missing")

// PanelPostingStaleWindow allows recovery of a crashed GitHub publisher's claim.
const PanelPostingStaleWindow = 5 * time.Minute

// Panel retirement reasons describe the first decision to discard an unposted
// run. Historical rows and posted history retired only to release ownership
// keep a NULL reason.
const (
	PanelRetireReasonClosedPR      = "closed_pr"
	PanelRetireReasonSuperseded    = "superseded"
	PanelRetireReasonStaleHead     = "stale_head"
	PanelRetireReasonDeferredRetry = "deferred_retry"
	PanelRetireReasonRepoMismatch  = "repo_mismatch"
	PanelRetireReasonCanceled      = "canceled"
)

// Panel terminal outcomes, persisted once at finalization. A NULL outcome
// means the row was finalized before outcome persistence existed; exports
// surface it as PanelOutcomeUnknown.
const (
	PanelOutcomeReviewPosted     = "review_posted"
	PanelOutcomeReviewSuppressed = "review_suppressed"
	PanelOutcomeNoReviewPosted   = "no_review_posted"
	PanelOutcomeGiveupPosted     = "giveup_posted"
	PanelOutcomeAbandoned        = "abandoned"
	PanelOutcomeUnknown          = "unknown"

	// PanelOutcomeLegacyReview marks rows exported from the frozen pre-panel
	// ci_pr_reviews table (ExportCIMetricsOptions.Legacy). It is never
	// persisted to ci_pr_panels; ExportCIMetrics stamps it onto legacy rows
	// at export time.
	PanelOutcomeLegacyReview = "legacy_review"
)

// CIPanel maps a PR HEAD (github_repo, pr_number, head_sha) to the subagent
// panel run that reviews it and to that run's synthesis job. It is the
// panel-based successor to CIPRBatch: instead of tracking a matrix of jobs
// with completion counters, a panel run owns its own synthesis gating, so the
// CI mapping only needs to remember which run covers which HEAD and when its
// PR comment was claimed/posted.
type CIPanel struct {
	ID               int64      `json:"id"`
	GithubRepo       string     `json:"github_repo"`
	PRNumber         int        `json:"pr_number"`
	HeadSHA          string     `json:"head_sha"`
	PanelRunUUID     uuid.UUID  `json:"panel_run_uuid"`
	SynthesisJobID   *int64     `json:"synthesis_job_id,omitempty"`
	CreatedAt        time.Time  `json:"created_at"`
	PostingClaimedAt *time.Time `json:"posting_claimed_at,omitempty"`
	PostedAt         *time.Time `json:"posted_at,omitempty"`
	RetiredAt        *time.Time `json:"retired_at,omitempty"`
	Outcome          *string    `json:"outcome,omitempty"`
	FirstAttemptAt   *time.Time `json:"first_attempt_at,omitempty"`
	AttemptCount     *int64     `json:"attempt_count,omitempty"`
	SynthesisAgent   *string    `json:"synthesis_agent,omitempty"`
	SynthesisModel   *string    `json:"synthesis_model,omitempty"`

	// AllowStalePost permits the panel's review to post even after the PR
	// HEAD advances past the reviewed HEAD. Set by quiet-hours-only
	// deferrals, which retain the in-flight panel as an interval snapshot
	// instead of superseding it.
	AllowStalePost bool   `json:"allow_stale_post,omitempty"`
	RetireReason   string `json:"retire_reason,omitempty"`
}

const ciPanelSelectColumns = storage.CiPanelColumns + `, retire_reason`

// scanCIPanel hydrates a CIPanel from a row selecting ciPanelSelectColumns.
// Nullable columns are scanned through sql.Null* and the timestamps parsed with
// ParseSQLiteTime, mirroring how review_jobs nullable timestamps are hydrated
// in ApplyReviewJobScan.
func scanCIPanel(row storage.SqlScanner) (*CIPanel, error) {
	var p CIPanel
	var synthesisJobID sql.NullInt64
	var createdAt sql.NullString
	var postingClaimedAt sql.NullString
	var postedAt sql.NullString
	var retiredAt sql.NullString
	var outcome sql.NullString
	var firstAttemptAt sql.NullString
	var attemptCount sql.NullInt64
	var synthesisAgent sql.NullString
	var synthesisModel sql.NullString
	var retireReason sql.NullString
	if err := row.Scan(
		&p.ID, &p.GithubRepo, &p.PRNumber, &p.HeadSHA, &p.PanelRunUUID,
		&synthesisJobID, &createdAt, &postingClaimedAt, &postedAt, &retiredAt,
		&outcome, &firstAttemptAt, &attemptCount, &synthesisAgent, &synthesisModel,
		&p.AllowStalePost, &retireReason,
	); err != nil {
		return nil, err
	}
	if synthesisJobID.Valid {
		p.SynthesisJobID = &synthesisJobID.Int64
	}
	if createdAt.Valid {
		p.CreatedAt = storage.ParseSQLiteTime(createdAt.String)
	}
	if postingClaimedAt.Valid {
		t := storage.ParseSQLiteTime(postingClaimedAt.String)
		p.PostingClaimedAt = &t
	}
	if postedAt.Valid {
		t := storage.ParseSQLiteTime(postedAt.String)
		p.PostedAt = &t
	}
	if retiredAt.Valid {
		t := storage.ParseSQLiteTime(retiredAt.String)
		p.RetiredAt = &t
	}
	if outcome.Valid {
		p.Outcome = &outcome.String
	}
	if firstAttemptAt.Valid {
		t := storage.ParseSQLiteTime(firstAttemptAt.String)
		p.FirstAttemptAt = &t
	}
	if attemptCount.Valid {
		p.AttemptCount = &attemptCount.Int64
	}
	if synthesisAgent.Valid {
		p.SynthesisAgent = &synthesisAgent.String
	}
	if synthesisModel.Valid {
		p.SynthesisModel = &synthesisModel.String
	}
	if retireReason.Valid {
		p.RetireReason = retireReason.String
	}
	return &p, nil
}

const getCIPanelByPRSHAQuery = `SELECT ` + ciPanelSelectColumns + `
		FROM ci_pr_panels
		WHERE github_repo = ? AND pr_number = ? AND head_sha = ? ORDER BY id DESC LIMIT 1`

// GetCIPanelByPRSHA returns the latest panel mapping for a PR at a specific HEAD SHA.
// Returns sql.ErrNoRows when no mapping exists.
func GetCIPanelByPRSHA(db *storage.DB, githubRepo string, prNumber int, headSHA string) (*CIPanel, error) {
	row := db.QueryRow(getCIPanelByPRSHAQuery,
		githubRepo, prNumber, headSHA)
	return scanCIPanel(row)
}

// GetActiveCIPanelByPRSHA returns the non-retired panel mapping for a PR at a
// specific HEAD SHA. Posted rows are still active for this lookup: a posted
// same-HEAD mapping means the head was already reviewed and must not be
// throttled back to pending.
func GetActiveCIPanelByPRSHA(db *storage.DB, githubRepo string, prNumber int, headSHA string) (*CIPanel, error) {
	return getActiveCIPanelByPRSHA(db, githubRepo, prNumber, headSHA)
}

func getActiveCIPanelByPRSHA(q storage.Querier, githubRepo string, prNumber int, headSHA string) (*CIPanel, error) {
	row := q.QueryRow(`SELECT `+ciPanelSelectColumns+`
		FROM ci_pr_panels
		WHERE github_repo = ? AND pr_number = ? AND head_sha = ? AND retired_at IS NULL`,
		githubRepo, prNumber, headSHA)
	return scanCIPanel(row)
}

const hasPostedCIReviewQuery = `SELECT EXISTS (SELECT 1 FROM ci_pr_panels
		WHERE github_repo = ? AND pr_number = ? AND head_sha = ?
		  AND posted_at IS NOT NULL AND outcome IN (?, ?))`

// HasPostedCIReview includes retired history so canceling a rerun cannot make
// the normal poll forget a review already delivered or intentionally suppressed
// for this commit.
func HasPostedCIReview(db *storage.DB, githubRepo string, prNumber int, headSHA string) (bool, error) {
	var posted bool
	err := db.QueryRow(hasPostedCIReviewQuery,
		githubRepo, prNumber, headSHA, PanelOutcomeReviewPosted, PanelOutcomeReviewSuppressed).Scan(&posted)
	return posted, err
}

// HasFinalizedOrActiveCIPanelForSHA reports whether any pull request in
// githubRepo already has a finalized (posted_at IS NOT NULL, regardless of
// outcome) or active (retired_at IS NULL) panel run for headSHA. Used before
// writing a canceled commit status so cancellation never overwrites a real
// review outcome, a prior giveup/error status, or another PR's active run on
// the same commit.
func HasFinalizedOrActiveCIPanelForSHA(db *storage.DB, githubRepo, headSHA string) (bool, error) {
	var exists bool
	err := db.QueryRow(`SELECT EXISTS (
		SELECT 1 FROM ci_pr_panels
		WHERE github_repo = ? AND head_sha = ?
		  AND (posted_at IS NOT NULL OR retired_at IS NULL)
	)`, githubRepo, headSHA).Scan(&exists)
	return exists, err
}

// GetCIPanelBySynthesisJobID returns the panel mapping whose run is finalized
// by the given synthesis job. Returns sql.ErrNoRows when no mapping exists.
func GetCIPanelBySynthesisJobID(db *storage.DB, jobID int64) (*CIPanel, error) {
	row := db.QueryRow(`SELECT `+ciPanelSelectColumns+`
		FROM ci_pr_panels
		WHERE synthesis_job_id = ?`, jobID)
	return scanCIPanel(row)
}

// GetCIPanelByRunUUID returns the CI panel mapping for a panel run UUID.
// Returns sql.ErrNoRows when the panel run is not CI-owned.
func GetCIPanelByRunUUID(db *storage.DB, panelRunUUID uuid.UUID) (*CIPanel, error) {
	row := db.QueryRow(`SELECT `+ciPanelSelectColumns+`
		FROM ci_pr_panels
		WHERE panel_run_uuid = ?`, panelRunUUID)
	return scanCIPanel(row)
}

// CreateCIPanelRun atomically reserves the ci_pr_panels row, inserts the run's
// member + synthesis jobs (sharing one generated panel_run_uuid), and backfills
// synthesis_job_id — all in one BEGIN IMMEDIATE transaction. Returns
// created=false (and rolls back) when another caller already owns this
// (repo, pr, sha). F2, F9.
func CreateCIPanelRun(db *storage.DB, githubRepo string, prNumber int, headSHA string,
	members []storage.EnqueueOpts, synthesis storage.EnqueueOpts,
) (bool, []*storage.ReviewJob, *storage.ReviewJob, error) {
	machineID, _ := db.GetMachineID() // WRITES on a pooled conn — must precede BEGIN
	now := time.Now()

	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		return false, nil, nil, err
	}
	defer conn.Close()
	if err := storage.BeginImmediate(ctx, conn); err != nil {
		return false, nil, nil, err
	}
	committed := false
	defer func() {
		if !committed {
			if err := storage.RollbackConn(conn); err != nil {
				log.Printf("CreateCIPanelRun: rollback failed: %v", err)
			}
		}
	}()

	created, mems, syn, err := createCIPanelRunTx(ctx, db, conn, githubRepo, prNumber, headSHA, members, synthesis, machineID, now)
	if err != nil {
		return false, nil, nil, err // deferred rollback fires
	}
	if !created {
		return false, nil, nil, nil // loser: deferred rollback fires, zero jobs
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return false, nil, nil, err
	}
	committed = true
	if err := db.AttachPanelExperimentAssignments(mems, syn); err != nil {
		return false, nil, nil, err
	}
	return true, mems, syn, nil
}

// createCIPanelRunTx reserves the mapping, inserts the run's jobs, and backfills
// synthesis_job_id via exec. The caller owns the transaction (BEGIN/COMMIT/
// ROLLBACK) exactly like EnqueuePanelRunTx. Returns created=false (no rows
// inserted) when the INSERT OR IGNORE reservation loses to a concurrent caller.
func createCIPanelRunTx(ctx context.Context, db *storage.DB, exec storage.Execer, githubRepo string, prNumber int, headSHA string,
	members []storage.EnqueueOpts, synthesis storage.EnqueueOpts, machineID uuid.UUID, now time.Time,
) (bool, []*storage.ReviewJob, *storage.ReviewJob, error) {
	runUUID := uuid.New()

	res, err := exec.ExecContext(ctx,
		`INSERT OR IGNORE INTO ci_pr_panels (github_repo, pr_number, head_sha, panel_run_uuid, created_at)
		 VALUES (?, ?, ?, ?, ?)`,
		githubRepo, prNumber, headSHA, runUUID, now.Format(time.RFC3339))
	if err != nil {
		return false, nil, nil, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, nil, nil, err
	}
	if n == 0 {
		return false, nil, nil, nil // another poller owns this PR/HEAD; roll back, create nothing
	}

	// Reserve the retry-attempt row in the SAME transaction so the durable
	// review state and the panel run are created atomically: a winning panel
	// reservation always yields exactly one attempt row, and a concurrent loser
	// (n==0 above) never reaches here. The INSERT is idempotent
	// (ON CONFLICT DO NOTHING) so the retry sweep's re-enqueue of an
	// already-claimed (pending) attempt is a harmless no-op rather than a clobber.
	if err := reserveReviewAttemptTx(ctx, exec, githubRepo, prNumber, headSHA, now); err != nil {
		return false, nil, nil, err
	}

	// F9: stamp the run uuid onto every job before EnqueuePanelRunTx, which
	// enforces role/gate but NOT the run uuid.
	for i := range members {
		members[i].PanelRunUUID = &runUUID
		members[i].Source = storage.JobSourceCI
	}
	synthesis.PanelRunUUID = &runUUID
	synthesis.Source = storage.JobSourceCI

	mems, syn, err := db.EnqueuePanelRunTx(ctx, exec, members, synthesis, machineID, now)
	if err != nil {
		return false, nil, nil, err
	}
	if _, err := exec.ExecContext(ctx,
		`UPDATE ci_pr_panels SET synthesis_job_id = ? WHERE panel_run_uuid = ?`, syn.ID, runUUID); err != nil {
		return false, nil, nil, err
	}
	return true, mems, syn, nil
}

// ClaimPanelForPosting atomically leases the row for posting. Returns true only
// to the single caller whose UPDATE matched: posted_at is NULL and the claim is
// either unset or older than staleWindow (a crashed poster's lease is reclaimable).
// F3 — guarantees one PR comment per run.
func ClaimPanelForPosting(db *storage.DB, id int64, staleWindow time.Duration) (bool, error) {
	staleArg := fmt.Sprintf("-%d seconds", int64(staleWindow.Seconds()))
	res, err := db.Exec(`
		UPDATE ci_pr_panels SET posting_claimed_at = datetime('now')
		 WHERE id = ? AND posted_at IS NULL
		   AND retired_at IS NULL
		   AND (posting_claimed_at IS NULL
		        OR datetime(posting_claimed_at) < datetime('now', ?))`, id, staleArg)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// ClaimPanelForSkip leases the latest mapping while its attempt still matches
// the skip decision. Skips also publish for retired retries and posted failures.
// A rerun changes last_panel_run_uuid, even if it finishes before this claim.
// A zero ID means no panel exists, so there is no historical CI run to rerun.
func ClaimPanelForSkip(db *storage.DB, repo string, pr int, sha string, expected *ReviewAttempt) (int64, error) {
	panel, err := GetCIPanelByPRSHA(db, repo, pr, sha)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	attemptMatch := `NOT EXISTS (SELECT 1 FROM ci_pr_review_attempts a
		WHERE a.github_repo = ci_pr_panels.github_repo AND a.pr_number = ci_pr_panels.pr_number
		  AND a.head_sha = ci_pr_panels.head_sha)`
	args := []any{panel.ID, fmt.Sprintf("-%d seconds", int64(PanelPostingStaleWindow.Seconds()))}
	if expected != nil {
		attemptMatch = `EXISTS (SELECT 1 FROM ci_pr_review_attempts a
			WHERE a.github_repo = ci_pr_panels.github_repo AND a.pr_number = ci_pr_panels.pr_number
			  AND a.head_sha = ci_pr_panels.head_sha AND a.id = ? AND a.state = ?
			  AND a.state IN ('deferred', 'done') AND a.last_panel_run_uuid = COALESCE(?, ''))`
		args = append(args, expected.ID, expected.State, expected.LastPanelRunUUID)
	}
	res, err := db.Exec(`UPDATE ci_pr_panels SET posting_claimed_at = datetime('now')
		WHERE id = ? AND (posted_at IS NOT NULL OR retired_at IS NOT NULL)
		  AND (posting_claimed_at IS NULL OR datetime(posting_claimed_at) < datetime('now', ?))
		  AND NOT EXISTS (SELECT 1 FROM ci_pr_panels newer
		    WHERE newer.github_repo = ci_pr_panels.github_repo AND newer.pr_number = ci_pr_panels.pr_number
		      AND newer.head_sha = ci_pr_panels.head_sha AND newer.id > ci_pr_panels.id)
		  AND `+attemptMatch, args...)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	if n != 1 {
		return 0, ErrCIPanelActive
	}
	return panel.ID, nil
}

// ReleasePanelPostClaim clears a publication lease, including a skip lease on
// a posted or retired row, after completion or a failed GitHub request.
func ReleasePanelPostClaim(db *storage.DB, id int64) error {
	_, err := db.Exec(`UPDATE ci_pr_panels SET posting_claimed_at = NULL WHERE id = ?`, id)
	return err
}

// MarkPanelPosted finalizes the run: in one atomic transaction it finalizes
// the panel row — permanently barring further comment posting and stamping the
// terminal outcome, a snapshot of first_attempt_at/attempt from the
// operational attempt row, and a snapshot of the synthesis job's agent/model —
// then marks the HEAD's review attempt terminal (state='done', mirroring
// MarkReviewAttemptDone). The panel UPDATE is guarded with
// posted_at IS NULL AND retired_at IS NULL and its RowsAffected is checked: a
// stale posting lease that races a previous MarkPanelPosted call (or a
// concurrent retire) must not double-finalize the row or overwrite an
// already-stamped outcome, so the whole transaction is rolled back and an
// error returned instead of also marking the attempt done. Both snapshots
// matter because closed-PR cleanup later deletes attempt rows and cascade
// repo deletion deletes review_jobs rows; the panel row is the durable record
// of terminal metrics. The final status is queued atomically with finalization;
// an empty status means no delivery is needed. The attempt row may already be
// gone (deleted by closed-PR cleanup); zero rows affected there is not an error.
func MarkPanelPosted(db *storage.DB, id int64, outcome, status, description string) error {
	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("mark panel posted: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.Exec(`
		UPDATE ci_pr_panels
		SET posted_at = datetime('now'), posting_claimed_at = NULL,
		    final_status_state = ?, final_status_description = ?,
		    outcome = ?,
		    first_attempt_at = (
		        SELECT a.first_attempt_at FROM ci_pr_review_attempts a
		        WHERE a.github_repo = ci_pr_panels.github_repo
		          AND a.pr_number = ci_pr_panels.pr_number
		          AND a.head_sha = ci_pr_panels.head_sha),
		    attempt_count = (
		        SELECT a.attempt FROM ci_pr_review_attempts a
		        WHERE a.github_repo = ci_pr_panels.github_repo
		          AND a.pr_number = ci_pr_panels.pr_number
		          AND a.head_sha = ci_pr_panels.head_sha),
		    synthesis_agent = (
		        SELECT j.agent FROM review_jobs j WHERE j.id = ci_pr_panels.synthesis_job_id),
		    synthesis_model = (
		        SELECT j.model FROM review_jobs j WHERE j.id = ci_pr_panels.synthesis_job_id)
		WHERE id = ? AND posted_at IS NULL AND retired_at IS NULL`, status, description, outcome, id)
	if err != nil {
		return fmt.Errorf("mark panel posted: finalize panel: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("mark panel posted: rows affected: %w", err)
	}
	if n != 1 {
		return fmt.Errorf("panel %d not finalizable: already posted, retired, or missing", id)
	}

	now := time.Now().Format(time.RFC3339)
	if _, err := tx.Exec(`
		UPDATE ci_pr_review_attempts
		SET state = 'done', next_attempt_at = NULL, updated_at = ?
		WHERE (github_repo, pr_number, head_sha) = (
		    SELECT github_repo, pr_number, head_sha FROM ci_pr_panels WHERE id = ?)`,
		now, id); err != nil {
		return fmt.Errorf("mark panel posted: mark attempt done: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("mark panel posted: commit: %w", err)
	}
	return nil
}

// CIPanelFinalStatus is an undelivered commit status for a finalized panel.
type CIPanelFinalStatus struct {
	PanelID     int64
	GithubRepo  string
	HeadSHA     string
	State       string
	Description string
}

// GetCIPanelFinalStatuses includes posted panels but excludes superseded runs.
func GetCIPanelFinalStatuses(db *storage.DB, githubRepo string) ([]CIPanelFinalStatus, error) {
	rows, err := db.Query(`SELECT id, github_repo, head_sha, final_status_state, final_status_description
		FROM ci_pr_panels WHERE github_repo = ? AND posted_at IS NOT NULL
		  AND retired_at IS NULL AND final_status_state != ''`, githubRepo)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var statuses []CIPanelFinalStatus
	for rows.Next() {
		var status CIPanelFinalStatus
		if err := rows.Scan(&status.PanelID, &status.GithubRepo, &status.HeadSHA, &status.State, &status.Description); err != nil {
			return nil, err
		}
		statuses = append(statuses, status)
	}
	return statuses, rows.Err()
}

// ClaimPanelFinalStatus orders final delivery against explicit reruns. A stale
// claim is recoverable after the prior publisher exits without acknowledging it.
func ClaimPanelFinalStatus(db *storage.DB, id int64, staleWindow time.Duration) (bool, error) {
	res, err := db.Exec(`UPDATE ci_pr_panels SET posting_claimed_at = datetime('now')
		WHERE id = ? AND posted_at IS NOT NULL AND retired_at IS NULL AND final_status_state != ''
		  AND (posting_claimed_at IS NULL OR datetime(posting_claimed_at) < datetime('now', ?))`,
		id, fmt.Sprintf("-%d seconds", int64(staleWindow.Seconds())))
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// MarkCIPanelFinalStatusSent acknowledges delivery while retaining the caller's
// publication lease. The caller releases it once, after finishing its cleanup.
func MarkCIPanelFinalStatusSent(db *storage.DB, id int64) error {
	_, err := db.Exec(`UPDATE ci_pr_panels
		SET final_status_state = '', final_status_description = ''
		WHERE id = ?`, id)
	return err
}

// RecordRetiredPanelFinalStatus records a pending terminal status (for example,
// a canceled status) on an unposted retired panel row so transient GitHub
// errors or daemon restarts retry delivery on subsequent polls.
func RecordRetiredPanelFinalStatus(db *storage.DB, id int64, state, description string) error {
	_, err := db.Exec(`UPDATE ci_pr_panels
		SET final_status_state = ?, final_status_description = ?
		WHERE id = ? AND posted_at IS NULL AND retired_at IS NOT NULL`,
		state, description, id)
	return err
}

// GetRetiredPanelFinalStatuses returns undelivered terminal statuses recorded
// on retired unposted panels (such as canceled runs whose GitHub status write
// failed or was interrupted).
func GetRetiredPanelFinalStatuses(db *storage.DB, githubRepo string) ([]CIPanelFinalStatus, error) {
	rows, err := db.Query(`SELECT id, github_repo, head_sha, final_status_state, final_status_description
		FROM ci_pr_panels WHERE github_repo = ? AND posted_at IS NULL
		  AND retired_at IS NOT NULL AND final_status_state != ''`, githubRepo)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var statuses []CIPanelFinalStatus
	for rows.Next() {
		var status CIPanelFinalStatus
		if err := rows.Scan(&status.PanelID, &status.GithubRepo, &status.HeadSHA, &status.State, &status.Description); err != nil {
			return nil, err
		}
		statuses = append(statuses, status)
	}
	return statuses, rows.Err()
}

// ClaimRetiredPanelFinalStatus leases an undelivered status on a retired
// unposted panel so concurrent polls do not publish duplicate statuses.
func ClaimRetiredPanelFinalStatus(db *storage.DB, id int64, staleWindow time.Duration) (bool, error) {
	res, err := db.Exec(`UPDATE ci_pr_panels SET posting_claimed_at = datetime('now')
		WHERE id = ? AND posted_at IS NULL AND retired_at IS NOT NULL AND final_status_state != ''
		  AND (posting_claimed_at IS NULL OR datetime(posting_claimed_at) < datetime('now', ?))`,
		id, fmt.Sprintf("-%d seconds", int64(staleWindow.Seconds())))
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// MarkPanelRetired makes an abandoned panel row non-postable while retaining its
// created_at timestamp for throttle calculations. The first retirement reason
// is recorded atomically; subsequent cleanup leaves it unchanged.
func MarkPanelRetired(db *storage.DB, id int64, reason string) error {
	_, err := db.Exec(`
		UPDATE ci_pr_panels
		SET retired_at = datetime('now'), retire_reason = ?, posting_claimed_at = NULL
		WHERE id = ? AND posted_at IS NULL AND retired_at IS NULL`, reason, id)
	return err
}

// RetirePanelAndDeleteAttempt removes a canceled or obsolete run's retry state
// only while that run still owns the HEAD. Historical cancellation events can
// arrive after a successor starts, so retirement and ownership-checked deletion
// must share a transaction with respect to rerun creation.
func RetirePanelAndDeleteAttempt(db *storage.DB, id int64, reason string) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(`UPDATE ci_pr_panels
		SET retired_at = datetime('now'), retire_reason = ?, posting_claimed_at = NULL
		WHERE id = ? AND posted_at IS NULL AND retired_at IS NULL`, reason, id); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM ci_pr_review_attempts
		WHERE (github_repo, pr_number, head_sha) = (
		  SELECT p.github_repo, p.pr_number, p.head_sha FROM ci_pr_panels p
		  WHERE p.id = ? AND p.posted_at IS NULL
		    AND NOT EXISTS (SELECT 1 FROM ci_pr_panels newer
		      WHERE newer.github_repo = p.github_repo AND newer.pr_number = p.pr_number
		        AND newer.head_sha = p.head_sha AND newer.id > p.id))`, id); err != nil {
		return err
	}
	return tx.Commit()
}

// MarkPanelRetiredIfStalePostDisallowed retires the panel only when
// allow_stale_post is still unset, as one atomic statement. This closes the
// posting-time race with MarkPanelsAllowStalePost: SQLite serializes the two
// writes, so either this retirement lands first (the marker's retired_at IS
// NULL predicate then skips the row) or the marking lands first (the
// allow_stale_post = 0 predicate here affects zero rows and the caller posts
// the retained snapshot). Returns whether the row was retired.
func MarkPanelRetiredIfStalePostDisallowed(db *storage.DB, id int64, reason string) (bool, error) {
	res, err := db.Exec(`
		UPDATE ci_pr_panels
		SET retired_at = datetime('now'), retire_reason = ?, posting_claimed_at = NULL
		WHERE id = ? AND posted_at IS NULL AND retired_at IS NULL
		  AND allow_stale_post = 0`, reason, id)
	if err != nil {
		return false, fmt.Errorf("retire panel if stale post disallowed: %w", err)
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// PanelPRRef identifies a (github_repo, pr_number) pair for panel PR lookups.
type PanelPRRef struct {
	GithubRepo string
	PRNumber   int
}

// MarkPanelsAllowStalePost flags every still-active panel run for a PR at a
// HEAD other than newHeadSHA so its review may post even after the PR HEAD
// advances. Quiet-hours-only deferrals use this to retain the in-flight
// panel as an interval snapshot instead of superseding it. Returns the
// number of rows flagged.
func MarkPanelsAllowStalePost(db *storage.DB, githubRepo string, prNumber int, newHeadSHA string) (int64, error) {
	res, err := db.Exec(`
		UPDATE ci_pr_panels
		SET allow_stale_post = 1
		WHERE github_repo = ? AND pr_number = ? AND head_sha != ?
		  AND posted_at IS NULL AND retired_at IS NULL
		  AND allow_stale_post = 0`,
		githubRepo, prNumber, newHeadSHA)
	if err != nil {
		return 0, fmt.Errorf("mark panels allow_stale_post: %w", err)
	}
	return res.RowsAffected()
}

// GetActivePanelsForPR returns the un-posted, non-retired panel runs for a
// (github_repo, pr_number), across HEAD SHAs.
func GetActivePanelsForPR(db *storage.DB, githubRepo string, prNumber int) ([]CIPanel, error) {
	rows, err := db.Query(`SELECT `+ciPanelSelectColumns+`
		FROM ci_pr_panels
		WHERE github_repo = ? AND pr_number = ? AND posted_at IS NULL AND retired_at IS NULL`,
		githubRepo, prNumber)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var panels []CIPanel
	for rows.Next() {
		panel, err := scanCIPanel(rows)
		if err != nil {
			return nil, err
		}
		panels = append(panels, *panel)
	}
	return panels, rows.Err()
}

const getUnpostedPanelsForPRQuery = `SELECT ` + ciPanelSelectColumns + `
		FROM ci_pr_panels
		WHERE github_repo = ? AND pr_number = ? AND posted_at IS NULL`

// GetUnpostedPanelsForPR includes retired runs so cleanup can retry failed
// cancellations after retirement.
func GetUnpostedPanelsForPR(db *storage.DB, githubRepo string, prNumber int) ([]CIPanel, error) {
	rows, err := db.Query(getUnpostedPanelsForPRQuery,
		githubRepo, prNumber)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var panels []CIPanel
	for rows.Next() {
		panel, err := scanCIPanel(rows)
		if err != nil {
			return nil, err
		}
		panels = append(panels, *panel)
	}
	return panels, rows.Err()
}

// GetTimedOutPanels returns the un-posted panel runs with at least one running
// member whose own started_at is older than maxAge — the timeout sweep's
// candidate set. The cutoff uses SQLite datetime arithmetic (datetime('now', ?))
// rather than a Go-formatted timestamp compared lexically: a 'T'-vs-space
// mismatch at offset 10 would otherwise make fresh timestamps sort as timed out.
// Panel created_at remains the immutable CI throttle clock, so restart recovery
// must not use it as runtime state.
func GetTimedOutPanels(db *storage.DB, githubRepo string, maxAge time.Duration) ([]CIPanel, error) {
	cutoff := fmt.Sprintf("-%d seconds", int64(maxAge.Seconds()))
	rows, err := db.Query(`SELECT `+ciPanelSelectColumns+`
		FROM ci_pr_panels
		WHERE github_repo = ? AND posted_at IS NULL
		  AND retired_at IS NULL
		  AND EXISTS (
		      SELECT 1 FROM review_jobs j
		      WHERE j.panel_run_uuid = ci_pr_panels.panel_run_uuid
		        AND j.panel_role = 'member'
		        AND j.status = 'running'
		        AND j.started_at IS NOT NULL
		        AND datetime(j.started_at) < datetime('now', ?)
		  )`,
		githubRepo, cutoff)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var panels []CIPanel
	for rows.Next() {
		panel, err := scanCIPanel(rows)
		if err != nil {
			return nil, err
		}
		panels = append(panels, *panel)
	}
	return panels, rows.Err()
}

// GetUnpostedTerminalPanels returns panel rows whose synthesis job is terminal
// (done or failed) but that were never posted — the dropped-event / crash
// recovery set for the spec §10 posting reconcile.
func GetUnpostedTerminalPanels(db *storage.DB, githubRepo string) ([]CIPanel, error) {
	rows, err := db.Query(`
		SELECT `+ciPanelSelectColumns+`
		FROM ci_pr_panels
		WHERE github_repo = ? AND posted_at IS NULL AND retired_at IS NULL
		  AND EXISTS (
		      SELECT 1 FROM review_jobs s
		      WHERE s.id = ci_pr_panels.synthesis_job_id
		        AND s.status IN ('done', 'failed'))`, githubRepo)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var panels []CIPanel
	for rows.Next() {
		panel, err := scanCIPanel(rows)
		if err != nil {
			return nil, err
		}
		panels = append(panels, *panel)
	}
	return panels, rows.Err()
}

// GetPendingPanelPRs returns the distinct (github_repo, pr_number) pairs that
// have an un-posted panel run, so the poll loop can check whether those PRs are
// still open (closed-PR cleanup). Retired runs remain candidates only while
// they have jobs to cancel; completed cleanup retains the delivery mapping.
func GetPendingPanelPRs(db *storage.DB, githubRepo string) ([]PanelPRRef, error) {
	rows, err := db.Query(`
		SELECT DISTINCT github_repo, pr_number
		FROM ci_pr_panels
		WHERE github_repo = ? AND posted_at IS NULL
		  AND (retired_at IS NULL OR EXISTS (
		    SELECT 1 FROM review_jobs j WHERE j.panel_run_uuid = ci_pr_panels.panel_run_uuid
		      AND j.status IN ('queued', 'running')))`, githubRepo)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var refs []PanelPRRef
	for rows.Next() {
		var ref PanelPRRef
		if err := rows.Scan(&ref.GithubRepo, &ref.PRNumber); err != nil {
			return nil, err
		}
		refs = append(refs, ref)
	}
	return refs, rows.Err()
}

// LatestPanelTimeForPR returns the created_at of the most recent panel run for
// a PR (any HEAD SHA), or the zero time when no run exists. It is the
// panel-based successor to LatestBatchTimeForPR, used by the CI poller's
// throttle check. Timestamps are parsed with ParseSQLiteTime, matching the
// other ci_pr_panels scanners.
func LatestPanelTimeForPR(db *storage.DB, githubRepo string, prNumber int) (time.Time, error) {
	var createdAt sql.NullString
	err := db.QueryRow(`SELECT created_at FROM ci_pr_panels
		WHERE github_repo = ? AND pr_number = ?
		ORDER BY datetime(created_at) DESC LIMIT 1`, githubRepo, prNumber).Scan(&createdAt)
	if err == sql.ErrNoRows {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, err
	}
	if !createdAt.Valid {
		return time.Time{}, nil
	}
	return storage.ParseSQLiteTime(createdAt.String), nil
}

// ErrPanelRunCanceled means a panel member was not split because its run was
// canceled or retired.
var ErrPanelRunCanceled = errors.New("panel run is canceled")

// SplitPanelMemberJob replaces a running panel member with one member job per
// prompt in parts, in one transaction: the member ends as skipped with reason,
// and each replacement reviews the same change with its agent, review settings,
// and panel slot, using its part as a prebuilt prompt. The replacements are
// queued before the member turns terminal, so the panel's synthesis stays
// blocked until they finish too. It returns false when the worker no longer
// owns the job, and ErrPanelRunCanceled when the run was canceled or retired.
func SplitPanelMemberJob(
	ctx context.Context, db *storage.DB, job *storage.ReviewJob, workerID string, parts []string, reason string,
) (bool, []*storage.ReviewJob, error) {
	if job.PanelRole != storage.PanelRoleMember || job.PanelRunUUID == nil {
		return false, nil, fmt.Errorf("job %d is not a panel member", job.ID)
	}
	machineID, _ := db.GetMachineID() // WRITES on a pooled conn — must precede BEGIN
	now := time.Now()

	conn, err := db.Conn(ctx)
	if err != nil {
		return false, nil, err
	}
	defer conn.Close()
	if err := storage.BeginImmediate(ctx, conn); err != nil {
		return false, nil, err
	}
	committed := false
	defer func() {
		if !committed {
			if err := storage.RollbackConn(conn); err != nil {
				log.Printf("SplitPanelMemberJob: rollback failed: %v", err)
			}
		}
	}()

	// Cancellation retires a CI run's mapping and cancels its synthesis
	// before it lists the members to cancel. A synthesis that already
	// finished stays done, so the retired mapping is what marks that run.
	// Checking both inside this write transaction means a canceled run gets
	// no new members, and a later cancellation lists them.
	var canceled bool
	if err := conn.QueryRowContext(ctx, `
		SELECT EXISTS (SELECT 1 FROM review_jobs
			WHERE panel_run_uuid = ? AND panel_role = 'synthesis' AND status = 'canceled')
		OR EXISTS (SELECT 1 FROM ci_pr_panels
			WHERE panel_run_uuid = ? AND retired_at IS NOT NULL)`,
		*job.PanelRunUUID, *job.PanelRunUUID).Scan(&canceled); err != nil {
		return false, nil, fmt.Errorf("check panel run of job %d: %w", job.ID, err)
	}
	if canceled {
		return false, nil, ErrPanelRunCanceled
	}

	result, err := conn.ExecContext(ctx, `
		UPDATE review_jobs
		SET status = 'skipped', skip_reason = ?, finished_at = ?, updated_at = ?
		WHERE id = ? AND status = 'running' AND worker_id = ?`,
		storage.SanitizeSkipReason(reason), storage.PreciseTimestampAt(now), now.Format(time.RFC3339), job.ID, workerID)
	if err != nil {
		return false, nil, fmt.Errorf("skip split panel member %d: %w", job.ID, err)
	}
	if n, err := result.RowsAffected(); err != nil || n == 0 {
		return false, nil, err
	}

	runUUID := *job.PanelRunUUID
	var commitID int64
	if job.CommitID != nil {
		commitID = *job.CommitID
	}
	jobs := make([]*storage.ReviewJob, 0, len(parts))
	for i, part := range parts {
		inserted, err := db.InsertJobTx(ctx, conn, storage.EnqueueOpts{
			RepoID:                job.RepoID,
			CommitID:              commitID,
			GitRef:                job.GitRef,
			Prompt:                part,
			PromptPrebuilt:        true,
			RubricSHA256:          job.RubricSHA256,
			Branch:                job.Branch,
			CIBaseBranch:          job.CIBaseBranch,
			Agent:                 job.Agent,
			Model:                 job.Model,
			Provider:              job.Provider,
			RequestedModel:        job.RequestedModel,
			RequestedProvider:     job.RequestedProvider,
			Reasoning:             job.Reasoning,
			ReviewType:            job.ReviewType,
			MinSeverity:           job.MinSeverity,
			BackupAgent:           job.BackupAgent,
			BackupModel:           job.BackupModel,
			JobType:               job.JobType,
			Source:                job.Source,
			PanelRunUUID:          &runUUID,
			PanelRole:             storage.PanelRoleMember,
			PanelName:             job.PanelName,
			PanelMemberName:       job.PanelMemberName,
			PanelMemberIndex:      job.PanelMemberIndex,
			PanelMemberConfigJSON: job.PanelMemberConfigJSON,
			NonVoting:             job.NonVoting,
		}, uuid.New(), machineID, now)
		if err != nil {
			return false, nil, fmt.Errorf("insert split panel member part %d: %w", i+1, err)
		}
		jobs = append(jobs, inserted)
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return false, nil, err
	}
	committed = true
	return true, jobs, nil
}

// EnqueuePanelRerun atomically creates one replacement for a source panel and
// records the result. Repeating a request ID always returns its original
// result. A different request returns an existing successor only while that
// panel is active; once it finishes, the source may be rerun again.
func EnqueuePanelRerun(
	db *storage.DB, members []storage.EnqueueOpts, synthesis storage.EnqueueOpts, requestID uuid.UUID, sourceJobID int64,
) ([]*storage.ReviewJob, *storage.ReviewJob, bool, error) {
	return db.EnqueuePanelRerunWith(members, synthesis, requestID, sourceJobID, rerunCIPanelTx)
}

// rerunCIPanelTx transfers CI ownership to an explicit rerun in the same
// transaction as its jobs and request ledger. The original PR HEAD stays frozen;
// the poster still verifies that target before publishing the new result.
func rerunCIPanelTx(ctx context.Context, conn *sql.Conn, sourceJobID int64, synth *storage.ReviewJob, now time.Time) error {
	source, err := scanCIPanel(conn.QueryRowContext(ctx, `SELECT `+ciPanelSelectColumns+`
		FROM ci_pr_panels WHERE synthesis_job_id = ?`, sourceJobID))
	if errors.Is(err, sql.ErrNoRows) {
		found, err := rerunCIBranchReviewTx(ctx, conn, sourceJobID, synth, now)
		if err != nil || found {
			return err
		}
		if synth.Source == storage.JobSourceCI || synth.Source == storage.JobSourceCIBranch {
			return ErrCIPanelTargetMissing
		}
		return nil // local panel, not a CI rerun
	}
	if err != nil {
		return err
	}
	// Skip publication can own a retired retry or a posted failure. Check the
	// latest mapping as well as the active one before transferring its HEAD.
	var claimedAt sql.NullString
	if err := conn.QueryRowContext(ctx, `SELECT posting_claimed_at FROM ci_pr_panels
		WHERE github_repo = ? AND pr_number = ? AND head_sha = ? ORDER BY id DESC LIMIT 1`,
		source.GithubRepo, source.PRNumber, source.HeadSHA).Scan(&claimedAt); err != nil {
		return err
	}
	if claimedAt.Valid && !storage.ParseSQLiteTime(claimedAt.String).Before(now.Add(-PanelPostingStaleWindow)) {
		return ErrCIPanelActive
	}
	active, err := scanCIPanel(conn.QueryRowContext(ctx, `SELECT `+ciPanelSelectColumns+`
		FROM ci_pr_panels WHERE github_repo = ? AND pr_number = ? AND head_sha = ? AND retired_at IS NULL`,
		source.GithubRepo, source.PRNumber, source.HeadSHA))
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if active != nil && active.PostedAt == nil &&
		(active.ID != source.ID || active.PostingClaimedAt != nil) {
		return ErrCIPanelActive
	}
	if _, err := conn.ExecContext(ctx, `UPDATE ci_pr_panels
		SET retired_at = ?, posting_claimed_at = NULL,
		    retire_reason = CASE WHEN posted_at IS NULL THEN ? ELSE retire_reason END
		WHERE github_repo = ? AND pr_number = ? AND head_sha = ? AND retired_at IS NULL`,
		now.Format(time.RFC3339), PanelRetireReasonSuperseded, source.GithubRepo, source.PRNumber, source.HeadSHA); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, `INSERT INTO ci_pr_panels
		(github_repo, pr_number, head_sha, panel_run_uuid, synthesis_job_id, created_at)
		VALUES (?, ?, ?, ?, ?, ?)`, source.GithubRepo, source.PRNumber, source.HeadSHA,
		synth.PanelRunUUID, synth.ID, now.Format(time.RFC3339)); err != nil {
		return err
	}
	if err := reserveReviewAttemptTx(ctx, conn, source.GithubRepo, source.PRNumber, source.HeadSHA, now); err != nil {
		return err
	}
	succeeded := active != nil && active.Outcome != nil && (*active.Outcome == PanelOutcomeReviewPosted || *active.Outcome == PanelOutcomeReviewSuppressed)
	unresolved := ""
	if active != nil && active.Outcome != nil {
		switch *active.Outcome {
		case PanelOutcomeNoReviewPosted, PanelOutcomeGiveupPosted, PanelOutcomeAbandoned:
			// Timeouts and permanent delivery failures may have no attempt error.
			// Keep their failure visible while the replacement review runs.
			unresolved = "Previous CI review did not deliver usable output"
		}
	}
	_, err = conn.ExecContext(ctx, `UPDATE ci_pr_review_attempts
		SET state = 'pending', attempt = 1, consecutive_genuine_attempts = 0,
		    first_attempt_at = ?, next_attempt_at = NULL, updated_at = ?,
		    last_panel_run_uuid = ?,
		    last_error_class = CASE WHEN ? THEN '' ELSE last_error_class END,
		    last_error_excerpt = CASE WHEN ? THEN ''
		      WHEN last_error_excerpt = '' THEN ? ELSE last_error_excerpt END
		WHERE github_repo = ? AND pr_number = ? AND head_sha = ?`,
		now.Format(time.RFC3339), now.Format(time.RFC3339), synth.PanelRunUUID, succeeded, succeeded, unresolved,
		source.GithubRepo, source.PRNumber, source.HeadSHA)
	return err
}
