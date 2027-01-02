package pgsync

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"slices"
	"strconv"
	"strings"
	"time"
	"uuid"

	"go.kenn.io/roborev/internal/storage"
)

// RecoveryConflictKind classifies a local unsynced edit that backup recovery
// will overwrite with PostgreSQL's record.
type RecoveryConflictKind string

const (
	RecoveryConflictClose  RecoveryConflictKind = "close"
	RecoveryConflictReopen RecoveryConflictKind = "reopen"
	RecoveryConflictRerun  RecoveryConflictKind = "rerun"
)

// RecoveryConflict describes one local close, reopen, or rerun that backup
// recovery will overwrite when pulling from PostgreSQL.
type RecoveryConflict struct {
	Kind             RecoveryConflictKind
	JobID            int64
	JobUUID          uuid.UUID
	ReviewUUID       *uuid.UUID
	RepoName         string
	GitRef           string
	LocalClosed      *bool
	ServerClosed     *bool
	LocalStatus      string
	ServerStatus     string
	LocalEnqueuedAt  *time.Time
	ServerEnqueuedAt *time.Time
}

// RecoveryPreview summarizes the target database and exact local conflicts
// that a confirmed backup recovery is authorized to overwrite.
type RecoveryPreview struct {
	TargetDatabaseID uuid.UUID
	PreviewDigest    string
	Conflicts        []RecoveryConflict
}

// RecoverOptions binds a confirmed backup recovery run to the exact PostgreSQL
// database and conflict preview shown to the user.
type RecoverOptions struct {
	TargetDatabaseID uuid.UUID
	PreviewDigest    string
	// OnVerified runs after hold, target database ID, and preview digest have
	// been verified under syncMu and right before pulling from PostgreSQL.
	OnVerified func()
}

// ErrRecoveryPreviewStale reports that the PostgreSQL database ID or the set
// of conflicting local edits changed since the preview was prepared.
var ErrRecoveryPreviewStale = errors.New("recovery preview is stale")

// ErrRecoveryHoldNotActive reports that backup recovery was invoked without
// an active sync_recovery_hold.
var ErrRecoveryHoldNotActive = errors.New("sync recovery hold is not active")

type pgRecoveryJobState struct {
	EnqueuedAt      time.Time
	SourceMachineID uuid.UUID
	Status          string
}

const recoveryLookupChunkSize = 500

// LookupJobsForRecoveryPreview fetches the current attempt identity and status
// for the given job UUIDs from PostgreSQL.
func (p *PgPool) LookupJobsForRecoveryPreview(ctx context.Context, uuids []uuid.UUID) (map[uuid.UUID]pgRecoveryJobState, error) {
	result := make(map[uuid.UUID]pgRecoveryJobState, len(uuids))
	for start := 0; start < len(uuids); start += recoveryLookupChunkSize {
		end := min(start+recoveryLookupChunkSize, len(uuids))
		chunk := make([]string, end-start)
		for i, id := range uuids[start:end] {
			chunk[i] = id.String() //nolint:forbidigo // pgx text[] cast to uuid[]
		}
		rows, err := p.pool.Query(ctx, `
			SELECT uuid, enqueued_at, source_machine_id, status
			FROM review_jobs
			WHERE uuid = ANY($1::uuid[])
		`, chunk)
		if err != nil {
			return nil, fmt.Errorf("lookup server jobs for recovery preview: %w", err)
		}
		for rows.Next() {
			var id, sourceMachineID uuid.UUID
			var enqueuedAt time.Time
			var status string
			if err := rows.Scan(&id, &enqueuedAt, &sourceMachineID, &status); err != nil {
				rows.Close()
				return nil, fmt.Errorf("scan server job for recovery preview: %w", err)
			}
			result[id] = pgRecoveryJobState{
				EnqueuedAt:      enqueuedAt.UTC(),
				SourceMachineID: sourceMachineID,
				Status:          status,
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, fmt.Errorf("iterate server jobs for recovery preview: %w", err)
		}
		rows.Close()
	}
	return result, nil
}

// LookupReviewsForRecoveryPreview fetches the current closed flag for the
// given review UUIDs from PostgreSQL.
func (p *PgPool) LookupReviewsForRecoveryPreview(ctx context.Context, uuids []uuid.UUID) (map[uuid.UUID]bool, error) {
	result := make(map[uuid.UUID]bool, len(uuids))
	for start := 0; start < len(uuids); start += recoveryLookupChunkSize {
		end := min(start+recoveryLookupChunkSize, len(uuids))
		chunk := make([]string, end-start)
		for i, id := range uuids[start:end] {
			chunk[i] = id.String() //nolint:forbidigo // pgx text[] cast to uuid[]
		}
		rows, err := p.pool.Query(ctx, `
			SELECT uuid, closed
			FROM reviews
			WHERE uuid = ANY($1::uuid[])
		`, chunk)
		if err != nil {
			return nil, fmt.Errorf("lookup server reviews for recovery preview: %w", err)
		}
		for rows.Next() {
			var id uuid.UUID
			var closed bool
			if err := rows.Scan(&id, &closed); err != nil {
				rows.Close()
				return nil, fmt.Errorf("scan server review for recovery preview: %w", err)
			}
			result[id] = closed
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, fmt.Errorf("iterate server reviews for recovery preview: %w", err)
		}
		rows.Close()
	}
	return result, nil
}

// ComputeRecoveryPreviewDigest returns a deterministic SHA-256 hex digest over
// the target database ID and the sorted conflict set so a recovery confirmation
// only applies to the exact database and conflicts shown to the user.
func ComputeRecoveryPreviewDigest(targetDBID uuid.UUID, conflicts []RecoveryConflict) string {
	sorted := slices.Clone(conflicts)
	sortRecoveryConflicts(sorted)

	h := sha256.New()
	writeField := func(s string) {
		h.Write([]byte(strconv.Itoa(len(s))))
		h.Write([]byte{':'})
		h.Write([]byte(s))
		h.Write([]byte{';'})
	}
	writeField("v1")
	writeField(targetDBID.String()) //nolint:forbidigo // canonical UUID digest input
	writeField(strconv.Itoa(len(sorted)))
	for _, c := range sorted {
		writeField(string(c.Kind))
		writeField(c.JobUUID.String()) //nolint:forbidigo // canonical UUID digest input
		if c.ReviewUUID != nil {
			writeField(c.ReviewUUID.String()) //nolint:forbidigo // canonical UUID digest input
		} else {
			writeField("")
		}
		if c.LocalClosed != nil {
			writeField(strconv.FormatBool(*c.LocalClosed))
		} else {
			writeField("")
		}
		if c.ServerClosed != nil {
			writeField(strconv.FormatBool(*c.ServerClosed))
		} else {
			writeField("")
		}
		writeField(c.LocalStatus)
		writeField(c.ServerStatus)
		if c.LocalEnqueuedAt != nil {
			writeField(c.LocalEnqueuedAt.UTC().Format(time.RFC3339Nano))
		} else {
			writeField("")
		}
		if c.ServerEnqueuedAt != nil {
			writeField(c.ServerEnqueuedAt.UTC().Format(time.RFC3339Nano))
		} else {
			writeField("")
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

func sortRecoveryConflicts(conflicts []RecoveryConflict) {
	slices.SortFunc(conflicts, func(a, b RecoveryConflict) int {
		if a.JobID != b.JobID {
			if a.JobID < b.JobID {
				return -1
			}
			return 1
		}
		if c := strings.Compare(string(a.Kind), string(b.Kind)); c != 0 {
			return c
		}
		if c := strings.Compare(a.JobUUID.String(), b.JobUUID.String()); c != 0 { //nolint:forbidigo // deterministic sort key
			return c
		}
		var ra, rb string
		if a.ReviewUUID != nil {
			ra = a.ReviewUUID.String() //nolint:forbidigo // deterministic sort key
		}
		if b.ReviewUUID != nil {
			rb = b.ReviewUUID.String() //nolint:forbidigo // deterministic sort key
		}
		return strings.Compare(ra, rb)
	})
}

type localRerunCandidate struct {
	JobID           int64
	JobUUID         uuid.UUID
	RepoName        string
	GitRef          string
	Status          string
	EnqueuedAt      time.Time
	SourceMachineID uuid.UUID
}

type localReviewCloseCandidate struct {
	JobID      int64
	JobUUID    uuid.UUID
	ReviewUUID uuid.UUID
	RepoName   string
	GitRef     string
	Closed     bool
}

// queryLocalRerunCandidates returns local unsynced jobs owned by machineID
// whose UUID could exist on PostgreSQL. Uses indexed branches (terminal rows
// via idx_review_jobs_sync_pending and active queued/running rows via the
// status index) so growing review_jobs tables avoid a full table scan.
func queryLocalRerunCandidates(ctx context.Context, db *storage.DB, machineID uuid.UUID) ([]localRerunCandidate, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT j.id, j.uuid, COALESCE(rp.name, ''), COALESCE(j.git_ref, ''), j.status, j.enqueued_at, j.source_machine_id
		FROM review_jobs j
		LEFT JOIN repos rp ON rp.id = j.repo_id
		WHERE j.id IN (
			SELECT id FROM review_jobs
			WHERE source_machine_id = ?
			  AND status IN ('done', 'failed', 'canceled', 'skipped', 'applied', 'rebased')
			  AND uuid IS NOT NULL
			  AND (synced_at IS NULL OR `+storage.SqliteNormalizedTimestampExpr("updated_at")+` > `+storage.SqliteNormalizedTimestampExpr("synced_at")+`)
			UNION
			SELECT id FROM review_jobs
			WHERE status = 'queued'
			  AND +source_machine_id = ?
			  AND uuid IS NOT NULL
			  AND synced_at IS NULL
			UNION
			SELECT id FROM review_jobs
			WHERE status = 'running'
			  AND +source_machine_id = ?
			  AND uuid IS NOT NULL
			  AND synced_at IS NULL
		)
		ORDER BY j.id
	`, machineID, machineID, machineID)
	if err != nil {
		return nil, fmt.Errorf("query local rerun candidates: %w", err)
	}
	defer rows.Close()

	var candidates []localRerunCandidate
	for rows.Next() {
		var c localRerunCandidate
		var enqueuedRaw string
		if err := rows.Scan(&c.JobID, &c.JobUUID, &c.RepoName, &c.GitRef, &c.Status, &enqueuedRaw, &c.SourceMachineID); err != nil {
			return nil, fmt.Errorf("scan local rerun candidate: %w", err)
		}
		c.EnqueuedAt = storage.ParseSQLiteTime(enqueuedRaw).UTC()
		candidates = append(candidates, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate local rerun candidates: %w", err)
	}
	return candidates, nil
}

// queryLocalReviewCloseCandidates returns local unsynced reviews last updated
// by machineID, using idx_reviews_sync_pending.
func queryLocalReviewCloseCandidates(ctx context.Context, db *storage.DB, machineID uuid.UUID) ([]localReviewCloseCandidate, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT j.id, j.uuid, r.uuid, COALESCE(rp.name, ''), COALESCE(j.git_ref, ''), r.closed
		FROM reviews r
		JOIN review_jobs j ON j.id = r.job_id
		LEFT JOIN repos rp ON rp.id = j.repo_id
		WHERE r.uuid IS NOT NULL
		  AND (r.synced_at IS NULL OR replace(rtrim(r.job_synced_at, 'Z'), ' ', 'T') > replace(rtrim(r.synced_at, 'Z'), ' ', 'T'))
		  AND r.synced_at IS NULL
		  AND r.updated_by_machine_id = ?
		  AND j.uuid IS NOT NULL
		ORDER BY r.job_id
	`, machineID)
	if err != nil {
		return nil, fmt.Errorf("query local review close candidates: %w", err)
	}
	defer rows.Close()

	var candidates []localReviewCloseCandidate
	for rows.Next() {
		var c localReviewCloseCandidate
		var closed int
		if err := rows.Scan(&c.JobID, &c.JobUUID, &c.ReviewUUID, &c.RepoName, &c.GitRef, &closed); err != nil {
			return nil, fmt.Errorf("scan local review close candidate: %w", err)
		}
		c.Closed = closed != 0
		candidates = append(candidates, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate local review close candidates: %w", err)
	}
	return candidates, nil
}

// PreviewRecoveryConflicts compares local unsynced closes, reopens, and reruns
// against PostgreSQL and returns only changes that backup recovery will lose.
// Comments and local-only rows survive recovery and are excluded.
func PreviewRecoveryConflicts(ctx context.Context, db *storage.DB, pool *PgPool) (*RecoveryPreview, error) {
	if db == nil {
		return nil, fmt.Errorf("sync database not initialized")
	}
	if pool == nil {
		return nil, fmt.Errorf("not connected to PostgreSQL")
	}
	targetDBID, err := pool.GetDatabaseID(ctx)
	if err != nil {
		return nil, fmt.Errorf("get PostgreSQL database ID: %w", err)
	}
	machineID, err := db.GetMachineID()
	if err != nil {
		return nil, fmt.Errorf("get machine ID: %w", err)
	}

	jobCandidates, err := queryLocalRerunCandidates(ctx, db, machineID)
	if err != nil {
		return nil, err
	}
	reviewCandidates, err := queryLocalReviewCloseCandidates(ctx, db, machineID)
	if err != nil {
		return nil, err
	}

	conflicts := make([]RecoveryConflict, 0)
	rerunJobs := make(map[uuid.UUID]struct{})

	if len(jobCandidates) > 0 {
		uuids := make([]uuid.UUID, len(jobCandidates))
		for i, c := range jobCandidates {
			uuids[i] = c.JobUUID
		}
		pgJobs, err := pool.LookupJobsForRecoveryPreview(ctx, uuids)
		if err != nil {
			return nil, err
		}
		for _, c := range jobCandidates {
			pgJob, ok := pgJobs[c.JobUUID]
			if !ok {
				// Local-only job: survives recovery and is pushed afterward.
				continue
			}
			// Only a strictly newer local attempt is a local rerun that recovery
			// will lose; an older or equal attempt is stale backup state catching up.
			if compareJobAttempts(c.EnqueuedAt, c.SourceMachineID, pgJob.EnqueuedAt, pgJob.SourceMachineID) > 0 {
				localAt := c.EnqueuedAt
				serverAt := pgJob.EnqueuedAt
				conflicts = append(conflicts, RecoveryConflict{
					Kind:             RecoveryConflictRerun,
					JobID:            c.JobID,
					JobUUID:          c.JobUUID,
					RepoName:         c.RepoName,
					GitRef:           c.GitRef,
					LocalStatus:      c.Status,
					ServerStatus:     pgJob.Status,
					LocalEnqueuedAt:  &localAt,
					ServerEnqueuedAt: &serverAt,
				})
				rerunJobs[c.JobUUID] = struct{}{}
			}
		}
	}

	if len(reviewCandidates) > 0 {
		uuids := make([]uuid.UUID, 0, len(reviewCandidates))
		for _, c := range reviewCandidates {
			if _, isRerun := rerunJobs[c.JobUUID]; isRerun {
				continue
			}
			uuids = append(uuids, c.ReviewUUID)
		}
		if len(uuids) > 0 {
			pgReviews, err := pool.LookupReviewsForRecoveryPreview(ctx, uuids)
			if err != nil {
				return nil, err
			}
			for _, c := range reviewCandidates {
				if _, isRerun := rerunJobs[c.JobUUID]; isRerun {
					continue
				}
				pgClosed, ok := pgReviews[c.ReviewUUID]
				if !ok {
					// Local-only review: survives recovery and is pushed afterward.
					continue
				}
				if c.Closed == pgClosed {
					continue
				}
				kind := RecoveryConflictReopen
				if c.Closed {
					kind = RecoveryConflictClose
				}
				revUUID := c.ReviewUUID
				localClosed := c.Closed
				serverClosed := pgClosed
				conflicts = append(conflicts, RecoveryConflict{
					Kind:         kind,
					JobID:        c.JobID,
					JobUUID:      c.JobUUID,
					ReviewUUID:   &revUUID,
					RepoName:     c.RepoName,
					GitRef:       c.GitRef,
					LocalClosed:  &localClosed,
					ServerClosed: &serverClosed,
				})
			}
		}
	}

	sortRecoveryConflicts(conflicts)
	return &RecoveryPreview{
		TargetDatabaseID: targetDBID,
		PreviewDigest:    ComputeRecoveryPreviewDigest(targetDBID, conflicts),
		Conflicts:        conflicts,
	}, nil
}

// PrepareRecovery waits for any in-flight sync pass to finish, ensures
// PostgreSQL is connected, verifies sync_recovery_hold is active, and computes
// the bound conflict preview.
func (w *SyncWorker) PrepareRecovery(parent context.Context) (*RecoveryPreview, error) {
	w.mu.Lock()
	if !w.running {
		w.mu.Unlock()
		return nil, fmt.Errorf("sync worker not running")
	}
	w.mu.Unlock()
	if w.db == nil {
		return nil, fmt.Errorf("sync database not initialized")
	}

	pool, err := w.ensureConnectedForManualSync(parent, "sync recover prepare")
	if err != nil {
		return nil, err
	}

	if err := w.syncMu.Acquire(parent, 1); err != nil {
		return nil, err
	}
	defer w.syncMu.Release(1)

	if held, err := w.isRecoveryHold(); err != nil {
		return nil, fmt.Errorf("check recovery hold: %w", err)
	} else if !held {
		return nil, ErrRecoveryHoldNotActive
	}

	ctx, cancel := context.WithTimeout(parent, 1*time.Minute)
	defer cancel()

	return PreviewRecoveryConflicts(ctx, w.db, pool)
}

// RecoverNowWithOptions verifies that sync_recovery_hold is active and that
// the target PostgreSQL database ID and conflict preview digest still match,
// then pulls all history (including this machine's own records) so PostgreSQL
// overwrites stale backup rows before pushing remaining local-only changes.
// The hold is cleared only after both the pull and local-only push finish
// completely without error or interruption.
func (w *SyncWorker) RecoverNowWithOptions(
	parent context.Context,
	opts RecoverOptions,
	progressFn func(SyncProgress) bool,
) (*SyncStats, error) {
	w.mu.Lock()
	if !w.running {
		w.mu.Unlock()
		return nil, fmt.Errorf("sync worker not running")
	}
	w.mu.Unlock()

	if w.db == nil {
		return nil, fmt.Errorf("sync database not initialized")
	}
	if opts.TargetDatabaseID == uuid.Nil() || strings.TrimSpace(opts.PreviewDigest) == "" {
		return nil, fmt.Errorf("recovery requires target_database_id and preview_digest from prepare")
	}

	pool, err := w.ensureConnectedForManualSync(parent, "sync recover")
	if err != nil {
		return nil, err
	}

	if err := w.syncMu.Acquire(parent, 1); err != nil {
		return nil, err
	}
	w.pullWrote = false
	defer w.finishSync()

	if held, err := w.isRecoveryHold(); err != nil {
		return nil, fmt.Errorf("check recovery hold: %w", err)
	} else if !held {
		return nil, ErrRecoveryHoldNotActive
	}

	ctx, cancel := context.WithTimeout(parent, 5*time.Minute)
	defer cancel()

	// Re-verify the target database ID and conflict digest under syncMu right
	// before pulling so a confirmation only applies to what was shown.
	current, err := PreviewRecoveryConflicts(ctx, w.db, pool)
	if err != nil {
		return nil, fmt.Errorf("verify recovery preview: %w", err)
	}
	if current.TargetDatabaseID != opts.TargetDatabaseID || current.PreviewDigest != opts.PreviewDigest {
		return nil, ErrRecoveryPreviewStale
	}
	if opts.OnVerified != nil {
		opts.OnVerified()
	}

	w.passError = nil
	stats := &SyncStats{}

	if err := w.touchMachineInstance(ctx, pool); err != nil {
		if parent.Err() != nil {
			return nil, parent.Err()
		}
		log.Printf("Sync: warning: failed to update machine instance: %v", err)
	}

	// Pull everything from PostgreSQL first (including this machine's own rows)
	// so authoritative server records win over stale backup rows.
	pulled, err := w.pullChangesWithOptions(ctx, pool, true)
	if parent.Err() != nil {
		return nil, parent.Err()
	}
	if err != nil {
		w.observeFailure(err)
		return nil, fmt.Errorf("pull: %w", err)
	}
	stats.PulledJobs = pulled.Jobs
	stats.PulledReviews = pulled.Reviews
	stats.PulledResponses = pulled.Responses

	if progressFn != nil && (pulled.Jobs > 0 || pulled.Reviews > 0 || pulled.Responses > 0) {
		if !progressFn(SyncProgress{
			Phase:      "pull",
			TotalJobs:  pulled.Jobs,
			TotalRevs:  pulled.Reviews,
			TotalResps: pulled.Responses,
		}) {
			// Interrupted before push completed: keep sync_recovery_hold active.
			return stats, context.Canceled
		}
	}

	// Push any genuinely local-only unsynced changes that never reached PostgreSQL.
	keepGoing, err := w.runManualPushBatches(ctx, pool, parent, stats, progressFn, true)
	if err != nil {
		return nil, err
	}
	if !keepGoing {
		// Interrupted during push: keep sync_recovery_hold active.
		return stats, context.Canceled
	}
	if reportableSyncError(w.passError) {
		return nil, fmt.Errorf("%s; some work wasn't uploaded (recovery hold remains active)", uploadFailureMessage(w.passError))
	}

	// Recovery pull and local-only push both completed cleanly; release the
	// durable hold so background sync and daemon job claiming resume.
	if err := w.db.SetSyncRecoveryHold(context.WithoutCancel(ctx), false); err != nil {
		return nil, fmt.Errorf("clear recovery hold: %w", err)
	}
	w.observePass()

	if stats.PushedJobs > 0 || stats.PushedReviews > 0 || stats.PushedResponses > 0 ||
		stats.PulledJobs > 0 || stats.PulledReviews > 0 || stats.PulledResponses > 0 {
		log.Printf("Sync: recovery complete - pulled %d/%d/%d, pushed %d/%d/%d",
			stats.PulledJobs, stats.PulledReviews, stats.PulledResponses,
			stats.PushedJobs, stats.PushedReviews, stats.PushedResponses)
	}

	return stats, nil
}
