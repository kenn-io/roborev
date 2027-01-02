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
	Kind                  RecoveryConflictKind
	JobID                 int64
	JobUUID               uuid.UUID
	ReviewUUID            *uuid.UUID
	ServerReviewUUID      *uuid.UUID
	ServerSourceMachineID uuid.UUID
	RepoName              string
	GitRef                string
	LocalClosed           *bool
	ServerClosed          *bool
	LocalStatus           string
	ServerStatus          string
	LocalEnqueuedAt       *time.Time
	ServerEnqueuedAt      *time.Time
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
	// been verified inside the recovery snapshot transaction and right before
	// pulling from that same snapshot.
	OnVerified func()
	// BeforeClearHold runs after pull and all push batches complete, while
	// sync_recovery_hold is still active in SQLite.
	BeforeClearHold func()
}

// ErrRecoveryPreviewStale reports that the PostgreSQL database ID or the set
// of conflicting local edits changed since the preview was prepared.
var ErrRecoveryPreviewStale = errors.New("recovery preview is stale")

// RecoveryPreviewStaleError carries the updated preview from the snapshot that
// rejected confirmation so callers can display the new conflict set without
// proceeding.
type RecoveryPreviewStaleError struct {
	Preview *RecoveryPreview
}

func (e *RecoveryPreviewStaleError) Error() string {
	return ErrRecoveryPreviewStale.Error()
}

func (e *RecoveryPreviewStaleError) Unwrap() error {
	return ErrRecoveryPreviewStale
}

// ErrRecoveryHoldNotActive reports that backup recovery was invoked without
// an active sync_recovery_hold.
var ErrRecoveryHoldNotActive = errors.New("sync recovery hold is not active")

type pgRecoveryJobState struct {
	EnqueuedAt          time.Time
	SourceMachineID     uuid.UUID
	Status              string
	CurrentReviewUUID   *uuid.UUID
	CurrentReviewClosed *bool
}

const recoveryLookupChunkSize = 500

// lookupJobsForRecoveryPreview fetches the current attempt identity, status,
// and canonical review UUID/closed state for the given job UUIDs from one
// PostgreSQL snapshot reader.
func (r pgReader) lookupJobsForRecoveryPreview(ctx context.Context, uuids []uuid.UUID) (map[uuid.UUID]pgRecoveryJobState, error) {
	result := make(map[uuid.UUID]pgRecoveryJobState, len(uuids))
	for start := 0; start < len(uuids); start += recoveryLookupChunkSize {
		end := min(start+recoveryLookupChunkSize, len(uuids))
		chunk := make([]string, end-start)
		for i, id := range uuids[start:end] {
			chunk[i] = id.String() //nolint:forbidigo // pgx text[] cast to uuid[]
		}
		rows, err := r.q.Query(ctx, `
			SELECT
				j.uuid, j.enqueued_at, j.source_machine_id, j.status,
				rv.uuid, rv.closed
			FROM review_jobs j
			LEFT JOIN LATERAL (
				SELECT rev.uuid, rev.closed
				FROM reviews rev
				WHERE rev.job_uuid = j.uuid
				  AND rev.job_enqueued_at = j.enqueued_at
				  AND rev.job_source_machine_id = j.source_machine_id
				ORDER BY rev.created_at DESC, rev.id DESC
				LIMIT 1
			) rv ON TRUE
			WHERE j.uuid = ANY($1::uuid[])
		`, chunk)
		if err != nil {
			return nil, fmt.Errorf("lookup server jobs for recovery preview: %w", err)
		}
		for rows.Next() {
			var id, sourceMachineID uuid.UUID
			var enqueuedAt time.Time
			var status string
			var reviewUUID *uuid.UUID
			var reviewClosed *bool
			if err := rows.Scan(&id, &enqueuedAt, &sourceMachineID, &status, &reviewUUID, &reviewClosed); err != nil {
				rows.Close()
				return nil, fmt.Errorf("scan server job for recovery preview: %w", err)
			}
			result[id] = pgRecoveryJobState{
				EnqueuedAt:          enqueuedAt.UTC(),
				SourceMachineID:     sourceMachineID,
				Status:              status,
				CurrentReviewUUID:   reviewUUID,
				CurrentReviewClosed: reviewClosed,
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
	writeField("v2")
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
		if c.ServerReviewUUID != nil {
			writeField(c.ServerReviewUUID.String()) //nolint:forbidigo // canonical UUID digest input
		} else {
			writeField("")
		}
		if c.ServerSourceMachineID != uuid.Nil() {
			writeField(c.ServerSourceMachineID.String()) //nolint:forbidigo // canonical UUID digest input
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
// against one REPEATABLE READ PostgreSQL snapshot and returns every local edit
// that backup recovery will replace (including older unpublished attempts).
// Comments and local-only rows survive recovery and are excluded.
func PreviewRecoveryConflicts(ctx context.Context, db *storage.DB, pool *PgPool) (*RecoveryPreview, error) {
	if db == nil {
		return nil, fmt.Errorf("sync database not initialized")
	}
	if pool == nil {
		return nil, fmt.Errorf("not connected to PostgreSQL")
	}
	tx, reader, err := pool.beginRecoverySnapshot(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	return previewRecoveryConflictsWithReader(ctx, db, reader)
}

func previewRecoveryConflictsWithReader(ctx context.Context, db *storage.DB, reader pgReader) (*RecoveryPreview, error) {
	targetDBID, err := reader.readDatabaseID(ctx)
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

	allJobUUIDs := make([]uuid.UUID, 0, len(jobCandidates)+len(reviewCandidates))
	seenJobUUIDs := make(map[uuid.UUID]struct{}, len(jobCandidates)+len(reviewCandidates))
	for _, c := range jobCandidates {
		if _, ok := seenJobUUIDs[c.JobUUID]; !ok {
			seenJobUUIDs[c.JobUUID] = struct{}{}
			allJobUUIDs = append(allJobUUIDs, c.JobUUID)
		}
	}
	for _, c := range reviewCandidates {
		if _, ok := seenJobUUIDs[c.JobUUID]; !ok {
			seenJobUUIDs[c.JobUUID] = struct{}{}
			allJobUUIDs = append(allJobUUIDs, c.JobUUID)
		}
	}

	var pgJobs map[uuid.UUID]pgRecoveryJobState
	if len(allJobUUIDs) > 0 {
		pgJobs, err = reader.lookupJobsForRecoveryPreview(ctx, allJobUUIDs)
		if err != nil {
			return nil, err
		}
	}

	conflicts := make([]RecoveryConflict, 0)
	rerunJobs := make(map[uuid.UUID]struct{})

	for _, c := range jobCandidates {
		pgJob, ok := pgJobs[c.JobUUID]
		if !ok {
			// Local-only job: survives recovery and is pushed afterward.
			continue
		}
		// Any different attempt (whether newer than the server or an older
		// unpublished rerun superseded by another machine's later rerun) will
		// be replaced by recovery pull.
		if compareJobAttempts(c.EnqueuedAt, c.SourceMachineID, pgJob.EnqueuedAt, pgJob.SourceMachineID) != 0 {
			localAt := c.EnqueuedAt
			serverAt := pgJob.EnqueuedAt
			conflicts = append(conflicts, RecoveryConflict{
				Kind:                  RecoveryConflictRerun,
				JobID:                 c.JobID,
				JobUUID:               c.JobUUID,
				ServerSourceMachineID: pgJob.SourceMachineID,
				RepoName:              c.RepoName,
				GitRef:                c.GitRef,
				LocalStatus:           c.Status,
				ServerStatus:          pgJob.Status,
				LocalEnqueuedAt:       &localAt,
				ServerEnqueuedAt:      &serverAt,
			})
			rerunJobs[c.JobUUID] = struct{}{}
		}
	}

	for _, c := range reviewCandidates {
		if _, isRerun := rerunJobs[c.JobUUID]; isRerun {
			continue
		}
		pgJob, ok := pgJobs[c.JobUUID]
		if !ok {
			// Local-only job/review: survives recovery and is pushed afterward.
			continue
		}
		sameReview := pgJob.CurrentReviewUUID != nil && *pgJob.CurrentReviewUUID == c.ReviewUUID
		if sameReview && pgJob.CurrentReviewClosed != nil && c.Closed == *pgJob.CurrentReviewClosed {
			continue
		}
		kind := RecoveryConflictReopen
		if c.Closed {
			kind = RecoveryConflictClose
		}
		revUUID := c.ReviewUUID
		localClosed := c.Closed
		var serverClosed *bool
		if pgJob.CurrentReviewClosed != nil {
			v := *pgJob.CurrentReviewClosed
			serverClosed = &v
		}
		var serverRevUUID *uuid.UUID
		if pgJob.CurrentReviewUUID != nil {
			v := *pgJob.CurrentReviewUUID
			serverRevUUID = &v
		}
		conflicts = append(conflicts, RecoveryConflict{
			Kind:                  kind,
			JobID:                 c.JobID,
			JobUUID:               c.JobUUID,
			ReviewUUID:            &revUUID,
			ServerReviewUUID:      serverRevUUID,
			ServerSourceMachineID: pgJob.SourceMachineID,
			RepoName:              c.RepoName,
			GitRef:                c.GitRef,
			LocalClosed:           &localClosed,
			ServerClosed:          serverClosed,
		})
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
// the bound conflict preview from one PostgreSQL snapshot.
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
// the target PostgreSQL database ID and conflict preview digest still match
// inside one REPEATABLE READ READ ONLY PostgreSQL snapshot, pulls all history
// (including this machine's own records) from that exact same snapshot, then
// pushes every remaining local-only batch. The hold is cleared only after both
// the pull and all local-only push batches finish cleanly.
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

	// Use one REPEATABLE READ READ ONLY snapshot for both preview verification
	// and the entire recovery pull so concurrent peer writes after verification
	// cannot silently overwrite unpreviewed local edits.
	tx, reader, err := pool.beginRecoverySnapshot(ctx)
	if err != nil {
		return nil, err
	}
	txOpen := true
	closeSnapshot := func() {
		if txOpen {
			txOpen = false
			_ = tx.Rollback(context.WithoutCancel(ctx))
		}
	}
	defer closeSnapshot()

	current, err := previewRecoveryConflictsWithReader(ctx, w.db, reader)
	if err != nil {
		return nil, fmt.Errorf("verify recovery preview: %w", err)
	}
	if current.TargetDatabaseID != opts.TargetDatabaseID || current.PreviewDigest != opts.PreviewDigest {
		return nil, &RecoveryPreviewStaleError{Preview: current}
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

	// Pull everything from PostgreSQL using the same verified snapshot so
	// authoritative server records win over stale backup rows without pulling
	// changes committed after verification.
	pulled, err := w.pullChangesWithReader(ctx, reader, true)
	closeSnapshot()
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

	// Push every remaining local-only batch (uncapped) before clearing the hold.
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
	if stats.UploadsRemaining {
		return nil, fmt.Errorf("local changes remain unuploaded; retry 'roborev sync recover' (recovery hold remains active)")
	}

	// Recovery pull and all local-only push batches completed cleanly; run any
	// pre-release cleanup (such as resetting startup stale jobs) while the hold
	// is still active, then release the durable hold so sync and claiming resume.
	if opts.BeforeClearHold != nil {
		opts.BeforeClearHold()
	}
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
