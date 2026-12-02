package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
	"uuid"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/git"
	"go.kenn.io/roborev/internal/version"
	"go.kenn.io/roborev/pkg/structuredreview"
)

// Sync state keys
const (
	SyncStateMachineID                      = "machine_id"
	SyncStateLastJobCursor                  = "last_job_cursor" // ID of last synced job
	SyncStateLastExperimentAssignmentCursor = "last_experiment_assignment_cursor"
	SyncStateLastReviewCursor               = "last_review_cursor" // Composite cursor for reviews (updated_at,id)
	SyncStateLastResponseID                 = "last_response_id"   // inserted_at/id cursor of last synced response
	SyncStateSyncTargetID                   = "sync_target_id"     // Database ID of last synced Postgres
	SyncStateDatabaseID                     = "database_id"        // Stable identity of this local SQLite database
	SyncStateHistoricalReviewsMigrated      = "historical_reviews_migrated"
	SyncStateSetupFinished                  = "telemetry.setup_finished"
)

// GetSyncState retrieves a value from the sync_state table.
// Returns empty string if key doesn't exist.
func (db *DB) GetSyncState(key string) (string, error) {
	return getSyncState(context.Background(), db, key)
}

func getSyncState(ctx context.Context, store experimentStore, key string) (string, error) {
	var value string
	err := store.QueryRowContext(ctx, `SELECT value FROM sync_state WHERE key = ?`, key).Scan(&value)
	if err == sql.ErrNoRows {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("get sync state %s: %w", key, err)
	}
	return value, nil
}

// SetSyncState sets a value in the sync_state table (upsert).
func (db *DB) SetSyncState(key, value string) error {
	return setSyncState(context.Background(), db, key, value)
}

func setSyncState(ctx context.Context, store experimentStore, key, value string) error {
	_, err := store.ExecContext(ctx, `
		INSERT INTO sync_state (key, value) VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value
	`, key, value)
	if err != nil {
		return fmt.Errorf("set sync state %s: %w", key, err)
	}
	return nil
}

// HeldSyncItem describes an item PostgreSQL rejected during sync.
type HeldSyncItem struct {
	Attempts  int       `json:"attempts"`
	Exhausted bool      `json:"exhausted"`
	Kind      string    `json:"kind" doc:"Kind of item held during PostgreSQL sync"`
	ID        int64     `json:"id"`
	Label     string    `json:"label"`
	Reason    string    `json:"reason"`
	Since     time.Time `json:"since"`
}

// maxJobSyncRefusals limits attempts to upload one refused item.
const maxJobSyncRefusals = 3

const holdConflict = ` ON CONFLICT(key) DO UPDATE SET value = (CAST(substr(sync_state.value, 1, 1) AS INTEGER) + 1) || substr(sync_state.value, 2, instr(substr(sync_state.value, 3), ' ') + 1) || substr(excluded.value, instr(substr(excluded.value, 3), ' ') + 3)`

// HoldJob records a PostgreSQL refusal for the uploaded snapshot.
func (db *DB) HoldJob(ctx context.Context, mark JobSyncMark, reason string) error {
	args := append([]any{"1 " + time.Now().UTC().Format(time.RFC3339Nano) + " " + reason}, mark.args()...)
	_, err := db.ExecContext(ctx, `INSERT INTO sync_state (key, value)
		SELECT 'held:job:' || uuid, ? FROM review_jobs WHERE `+jobSyncGuard+holdConflict, args...)
	return err
}

// HoldComment records a PostgreSQL refusal for a comment.
func (db *DB) HoldComment(ctx context.Context, id int64, reason string) error {
	_, err := db.ExecContext(ctx, `INSERT INTO sync_state (key, value)
		SELECT 'held:comment:' || uuid, ? FROM responses WHERE id = ?`+holdConflict,
		"1 "+time.Now().UTC().Format(time.RFC3339Nano)+" "+reason, id)
	return err
}

const experimentHoldPrefix = "held:experiment:"
const reviewHoldPrefix = "held:review:"

type heldReviewState struct {
	ReviewUUID    uuid.UUID `json:"review_uuid"`
	Since         time.Time `json:"since"`
	ReaderVersion string    `json:"reader_version"`
	Reason        string    `json:"reason"`
}

type heldReview struct {
	JobUUID uuid.UUID
	State   heldReviewState
}

func reviewHoldKey(jobUUID uuid.UUID) string { return reviewHoldPrefix + jobUUID.String() }

func parseHeldReviewState(value string) (heldReviewState, error) {
	var state heldReviewState
	if err := json.Unmarshal([]byte(value), &state); err != nil {
		return heldReviewState{}, err
	}
	if state.ReviewUUID == uuid.Nil() || state.Since.IsZero() ||
		state.ReaderVersion == "" || state.Reason == "" {
		return heldReviewState{}, errors.New("held review state is incomplete")
	}
	return state, nil
}

func readHeldReview(ctx context.Context, store experimentStore, jobUUID uuid.UUID) (heldReviewState, bool, bool, error) {
	var value string
	err := store.QueryRowContext(ctx, `SELECT value FROM sync_state WHERE key = ?`,
		reviewHoldKey(jobUUID)).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return heldReviewState{}, false, false, nil
	}
	if err != nil {
		return heldReviewState{}, false, false, err
	}
	state, err := parseHeldReviewState(value)
	if err != nil {
		return heldReviewState{}, true, true, nil
	}
	return state, true, false, nil
}

func clearHeldReview(ctx context.Context, store execer, jobUUID uuid.UUID) error {
	_, err := store.ExecContext(ctx, `DELETE FROM sync_state WHERE key = ?`, reviewHoldKey(jobUUID))
	return err
}

func recordHeldReview(ctx context.Context, store experimentStore, jobUUID, reviewUUID uuid.UUID, reason string) (bool, error) {
	old, found, malformed, err := readHeldReview(ctx, store, jobUUID)
	if err != nil {
		return false, err
	}
	if malformed {
		return false, nil
	}
	since := time.Now().UTC()
	if found && old.ReviewUUID == reviewUUID {
		since = old.Since
	}
	state := heldReviewState{
		ReviewUUID: reviewUUID, Since: since, ReaderVersion: version.Version, Reason: reason,
	}
	value, err := json.Marshal(state)
	if err != nil {
		return false, err
	}
	serialized := string(value)
	if found {
		var current string
		if err := store.QueryRowContext(ctx, `SELECT value FROM sync_state WHERE key = ?`,
			reviewHoldKey(jobUUID)).Scan(&current); err != nil {
			return false, err
		}
		if current == serialized {
			return false, nil
		}
	}
	_, err = store.ExecContext(ctx, `INSERT INTO sync_state (key, value) VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`, reviewHoldKey(jobUUID), serialized)
	return err == nil, err
}

func (db *DB) heldReviewsToRetry(ctx context.Context) ([]heldReview, error) {
	rows, err := db.QueryContext(ctx, `SELECT substr(key, 13), value FROM sync_state
		WHERE key >= 'held:review:' AND key < 'held:review;'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var held []heldReview
	for rows.Next() {
		var rawUUID, value string
		if err := rows.Scan(&rawUUID, &value); err != nil {
			return nil, err
		}
		jobUUID, err := uuid.Parse(rawUUID) //nolint:forbidigo // sync_state TEXT value boundary.
		if err != nil {
			continue
		}
		state, err := parseHeldReviewState(value)
		if err != nil || state.ReaderVersion == version.Version {
			continue
		}
		held = append(held, heldReview{JobUUID: jobUUID, State: state})
	}
	return held, rows.Err()
}

func (s *pullSession) clearHeldReview(ctx context.Context, jobUUID uuid.UUID) error {
	_, found, malformed, err := readHeldReview(ctx, s, jobUUID)
	if err != nil || !found || malformed {
		return err
	}
	result, err := s.exec(ctx, `DELETE FROM sync_state WHERE key = ?`, reviewHoldKey(jobUUID))
	if err != nil {
		return err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return err
	}
	s.changed = s.changed || rows > 0
	return nil
}

func (s *pullSession) holdUnreadableReview(ctx context.Context, jobUUID, reviewUUID uuid.UUID, reason string) error {
	changed, err := recordHeldReview(ctx, s, jobUUID, reviewUUID, reason)
	if err != nil {
		return err
	}
	s.changed = s.changed || changed
	return nil
}

func experimentHoldKey(id string) string { return experimentHoldPrefix + id }

// HoldExperiment records a permanent definition conflict for the current sync target.
func (db *DB) HoldExperiment(ctx context.Context, id, reason string) error {
	_, err := db.ExecContext(ctx, `INSERT INTO sync_state (key, value) VALUES (?, ?)
		ON CONFLICT(key) DO NOTHING`, experimentHoldKey(id),
		"0 "+time.Now().UTC().Format(time.RFC3339Nano)+" "+reason)
	return err
}

const heldSyncItemsQuery = `SELECT 'job', j.id, COALESCE(c.sha, ''), s.value
 FROM sync_state s CROSS JOIN review_jobs j ON j.uuid = substr(s.key, 10)
 LEFT JOIN commits c ON c.id = j.commit_id
 WHERE s.key >= 'held:job:' AND s.key < 'held:job;' AND j.source_machine_id = ?
 UNION ALL
 SELECT 'comment', r.id, COALESCE(c.sha, ''), s.value
 FROM sync_state s CROSS JOIN responses r ON r.uuid = substr(s.key, 14)
 JOIN review_jobs j ON j.id = r.job_id LEFT JOIN commits c ON c.id = j.commit_id
 WHERE s.key >= 'held:comment:' AND s.key < 'held:comment;' AND r.source_machine_id = ?
	UNION ALL
	SELECT 'experiment', 0, substr(s.key, 17), s.value
	FROM sync_state s
	WHERE substr(s.key, 1, 16) = ?
	UNION ALL
	SELECT 'review', j.id, COALESCE(c.sha, ''), s.value
	FROM sync_state s JOIN review_jobs j ON j.uuid = substr(s.key, 13)
	LEFT JOIN commits c ON c.id = j.commit_id
	WHERE s.key >= 'held:review:' AND s.key < 'held:review;'
 ORDER BY 2`

// ResetExhaustedHolds lets a manual sync retry items without losing their failure history.
func (db *DB) ResetExhaustedHolds(ctx context.Context) error {
	_, err := db.ExecContext(ctx, `UPDATE sync_state SET value = '0' || substr(value, 2)
		WHERE ((key >= 'held:job:' AND key < 'held:job;')
		    OR (key >= 'held:comment:' AND key < 'held:comment;'))
		AND CAST(substr(value, 1, 1) AS INTEGER) >= ?`, maxJobSyncRefusals)
	return err
}

// HeldSyncItems returns items refused by PostgreSQL for this machine.
func (db *DB) HeldSyncItems(ctx context.Context, machineID uuid.UUID) ([]HeldSyncItem, error) {
	rows, err := db.QueryContext(ctx, heldSyncItemsQuery,
		machineID, machineID, experimentHoldPrefix)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []HeldSyncItem{}
	for rows.Next() {
		var item HeldSyncItem
		var sha, value string
		if err := rows.Scan(&item.Kind, &item.ID, &sha, &value); err != nil {
			return nil, err
		}
		if item.Kind == "review" {
			state, err := parseHeldReviewState(value)
			if err != nil {
				item.Reason = "held review state is invalid"
			} else {
				item.Since = state.Since
				item.Reason = state.Reason
			}
			if sha != "" {
				item.Label = "commit " + git.ShortSHA(sha)
			}
			items = append(items, item)
			continue
		}
		attempt, rest, _ := strings.Cut(value, " ")
		item.Attempts, err = strconv.Atoi(attempt)
		if err != nil {
			return nil, err
		}
		item.Exhausted = item.Attempts >= maxJobSyncRefusals
		stamp, reason, _ := strings.Cut(rest, " ")
		item.Since, err = time.Parse(time.RFC3339Nano, stamp)
		if err != nil {
			return nil, err
		}
		item.Reason = reason
		if item.Kind == "experiment" {
			item.Label = sha
		} else if sha != "" {
			item.Label = "commit " + git.ShortSHA(sha)
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, db.appendHeldExperimentAssignments(ctx, items, machineID)
}

func (db *DB) appendHeldExperimentAssignments(
	ctx context.Context, items []HeldSyncItem, machineID uuid.UUID,
) error {
	if !slices.ContainsFunc(items, func(item HeldSyncItem) bool { return item.Kind == "experiment" }) {
		return nil
	}
	rows, err := db.QueryContext(ctx, `
		SELECT a.experiment_id, a.review_unit_kind,
		       CASE WHEN a.review_unit_kind = 'job' AND j.id IS NOT NULL
		            THEN CAST(j.id AS TEXT) ELSE a.review_unit_uuid END
		FROM experiment_assignments a
		JOIN sync_state s ON s.key = ? || a.experiment_id
		LEFT JOIN review_jobs j ON a.review_unit_kind = 'job' AND j.uuid = a.review_unit_uuid
		WHERE a.source_machine_id = ? AND a.synced_at IS NULL
		ORDER BY a.experiment_id, a.review_unit_kind, a.review_unit_uuid`,
		experimentHoldPrefix, machineID)
	if err != nil {
		return err
	}
	defer rows.Close()
	assignments := make(map[string][]string)
	for rows.Next() {
		var experimentID, kind, unitUUID string
		if err := rows.Scan(&experimentID, &kind, &unitUUID); err != nil {
			return err
		}
		assignments[experimentID] = append(assignments[experimentID], kind+" "+unitUUID)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for i := range items {
		if items[i].Kind != "experiment" {
			continue
		}
		if local := assignments[items[i].Label]; len(local) > 0 {
			items[i].Reason += "; local pending assignments: " + strings.Join(local, ", ")
		}
	}
	return nil
}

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
func (db *DB) ClaimSetupFinished(ctx context.Context) (SetupFinishedClaim, error) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return SetupFinishedIneligible, err
	}
	defer func() { _ = conn.Close() }()
	marker, err := getSyncState(ctx, conn, SyncStateSetupFinished)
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
			`+searchFeedEligibility+`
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
	restore, err := limitSQLiteBusyTimeout(writeCtx, conn)
	if err != nil {
		return SetupFinishedIneligible, err
	}
	defer restore()
	if err := beginImmediate(writeCtx, conn); err != nil {
		if errors.Is(writeCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
			err = errors.Join(errSQLiteBusyAttemptTimeout, err)
		}
		return SetupFinishedIneligible, fmt.Errorf("claim setup finished: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = rollbackConn(conn)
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

// GetOrCreateSyncStateValue returns a durable key/value entry, creating it when absent.
// Empty stored values are treated as missing and replaced.
func (db *DB) GetOrCreateSyncStateValue(key string, create func() (string, error)) (string, error) {
	return db.GetOrCreateSyncStateValueWith(key, create, nil)
}

// GetOrCreateSyncStateValueWith returns key's value, creating it when absent
// or empty. Only the caller that creates the value also writes extra, in the
// same transaction, so a crash or a concurrent caller never leaves the value
// without its extra entries or overwrites them later.
func (db *DB) GetOrCreateSyncStateValueWith(key string, create func() (string, error), extra map[string]string) (string, error) {
	key = strings.TrimSpace(key)
	if key == "" {
		return "", errors.New("sync state key is required")
	}
	if create == nil {
		return "", errors.New("sync state create func is required")
	}

	value, err := db.GetSyncState(key)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(value) != "" {
		return value, nil
	}

	created, err := create()
	if err != nil {
		return "", err
	}
	created = strings.TrimSpace(created)
	if created == "" {
		return "", errors.New("created sync state value is required")
	}

	tx, err := db.Begin()
	if err != nil {
		return "", fmt.Errorf("begin sync state %s: %w", key, err)
	}
	defer func() { _ = tx.Rollback() }()

	// The write comes first so the transaction takes SQLite's write lock up
	// front instead of upgrading from a read. A blank row is replaced only if
	// it still holds the blank value read above, so a concurrent creation wins.
	result, err := tx.Exec(`
		INSERT INTO sync_state (key, value) VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value
		WHERE sync_state.value = ?
	`, key, created, value)
	if err != nil {
		return "", fmt.Errorf("create sync state %s: %w", key, err)
	}
	inserted, err := result.RowsAffected()
	if err != nil {
		return "", fmt.Errorf("create sync state %s: %w", key, err)
	}
	if inserted == 1 {
		for extraKey, extraValue := range extra {
			if _, err := tx.Exec(`
				INSERT INTO sync_state (key, value) VALUES (?, ?)
				ON CONFLICT(key) DO UPDATE SET value = excluded.value
			`, extraKey, extraValue); err != nil {
				return "", fmt.Errorf("set sync state %s: %w", extraKey, err)
			}
		}
	}

	if err := tx.QueryRow(`SELECT value FROM sync_state WHERE key = ?`, key).Scan(&value); err != nil {
		return "", fmt.Errorf("get sync state %s: %w", key, err)
	}
	if err := tx.Commit(); err != nil {
		return "", fmt.Errorf("commit sync state %s: %w", key, err)
	}
	return value, nil
}

// GetMachineID returns this machine's unique identifier, creating one if it doesn't exist.
// Caches the first successful read and regenerates empty stored values.
func (db *DB) GetMachineID() (uuid.UUID, error) {
	db.machineIDMu.Lock()
	defer db.machineIDMu.Unlock()
	if db.machineID != uuid.Nil() {
		return db.machineID, nil
	}

	// Try to insert a new ID, ignoring if one already exists
	newID := uuid.New()
	_, err := db.Exec(`
		INSERT OR IGNORE INTO sync_state (key, value) VALUES (?, ?)
	`, SyncStateMachineID, newID)
	if err != nil {
		return uuid.Nil(), fmt.Errorf("insert machine ID: %w", err)
	}

	// Always select the stored value (either ours or a concurrent caller's)
	var id string
	err = db.QueryRow(`SELECT value FROM sync_state WHERE key = ?`, SyncStateMachineID).Scan(&id)
	if err != nil {
		return uuid.Nil(), fmt.Errorf("get machine ID: %w", err)
	}

	// Treat empty value as missing (could happen from manual edits or past bugs)
	if id == "" {
		_, err = db.Exec(`UPDATE sync_state SET value = ? WHERE key = ?`, newID, SyncStateMachineID)
		if err != nil {
			return uuid.Nil(), fmt.Errorf("update empty machine ID: %w", err)
		}
		db.machineID = newID
		return db.machineID, nil
	}
	parsed, err := uuid.Parse(id) //nolint:forbidigo // sync_state TEXT value boundary.
	if err != nil {
		return uuid.Nil(), fmt.Errorf("parse machine ID: %w", err)
	}
	db.machineID = parsed
	return db.machineID, nil
}

// GetDatabaseID returns this local database's unique identifier, creating one
// if it doesn't exist. It changes only when the SQLite database is recreated.
func (db *DB) GetDatabaseID() (uuid.UUID, error) {
	id, err := db.GetOrCreateSyncStateValue(SyncStateDatabaseID, func() (string, error) {
		return uuid.New().String(), nil //nolint:forbidigo // sync_state TEXT value boundary.
	})
	if err != nil {
		return uuid.Nil(), fmt.Errorf("get database ID: %w", err)
	}
	parsed, err := uuid.Parse(id) //nolint:forbidigo // sync_state TEXT value boundary.
	if err != nil {
		return uuid.Nil(), fmt.Errorf("parse database ID: %w", err)
	}
	return parsed, nil
}

// BackfillSourceMachineID sets source_machine_id on existing rows that don't have one.
// This should be called when sync is first enabled.
func (db *DB) BackfillSourceMachineID() error {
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

// ClearAllSyncedAt clears sync timestamps and holds when changing PostgreSQL
// databases so all data is re-synced against the new target.
func (db *DB) ClearAllSyncedAt() error {
	// Clear synced_at on review_jobs
	if _, err := db.Exec(`UPDATE review_jobs SET synced_at = NULL`); err != nil {
		return fmt.Errorf("clear review_jobs synced_at: %w", err)
	}
	// Clear synced_at on reviews
	if _, err := db.Exec(`UPDATE reviews SET synced_at = NULL`); err != nil {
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
	if _, err := db.Exec(`DELETE FROM sync_state WHERE key GLOB 'held:*'`); err != nil {
		return fmt.Errorf("clear held sync items: %w", err)
	}
	return nil
}

// BackfillRepoIdentities computes and sets identity for repos that don't have one.
// Uses config.ResolveRepoIdentity to ensure consistency with new repo creation.
// Returns the number of repos backfilled.
func (db *DB) BackfillRepoIdentities() (int, error) {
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
		identity := config.ResolveRepoIdentity(r.path, nil)
		if identity == "" {
			// Shouldn't happen since ResolveRepoIdentity always returns something,
			// but skip if it does
			continue
		}

		if _, err := db.GetOrCreateRepo(r.path, identity); err != nil {
			// May fail due to duplicate identity - skip
			continue
		}
		backfilled++
	}

	return backfilled, nil
}

// SetRepoIdentity sets the identity for a repo.
func (db *DB) SetRepoIdentity(repoID int64, identity string) error {
	_, err := db.Exec(`UPDATE repos SET identity = ? WHERE id = ?`, identity, repoID)
	if err != nil {
		return fmt.Errorf("set repo identity: %w", err)
	}
	return nil
}

// GetRepoByIdentity finds a repo by its identity.
// Returns nil if not found, error if duplicates exist.
func (db *DB) GetRepoByIdentity(identity string) (*Repo, error) {
	rows, err := db.Query(`
		SELECT id, root_path, name, created_at, identity
		FROM repos WHERE identity = ?
	`, identity)
	if err != nil {
		return nil, fmt.Errorf("query repo by identity: %w", err)
	}
	defer rows.Close()

	var r Repo
	var count int
	for rows.Next() {
		count++
		if count > 1 {
			return nil, fmt.Errorf("multiple repos found with identity %q", identity)
		}
		var createdAt string
		var identityVal sql.NullString
		if err := rows.Scan(&r.ID, &r.RootPath, &r.Name, &createdAt, &identityVal); err != nil {
			return nil, fmt.Errorf("scan repo: %w", err)
		}
		r.CreatedAt = parseSQLiteTime(createdAt)
		if identityVal.Valid {
			r.Identity = identityVal.String
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("get repo by identity: %w", err)
	}
	if count == 0 {
		return nil, nil
	}
	return &r, nil
}

// GetRepoByIdentityCaseInsensitive is like GetRepoByIdentity but uses
// case-insensitive comparison. Used by the CI poller since GitHub
// owner/repo names are case-insensitive.
// Excludes sync placeholders (root_path == identity) which don't have
// a real local checkout.
func (db *DB) GetRepoByIdentityCaseInsensitive(identity string) (*Repo, error) {
	rows, err := db.Query(`
		SELECT id, root_path, name, created_at, identity
		FROM repos WHERE LOWER(identity) = LOWER(?) AND root_path != identity
	`, identity)
	if err != nil {
		return nil, fmt.Errorf("query repo by identity (ci): %w", err)
	}
	defer rows.Close()

	var matches []Repo
	for rows.Next() {
		var r Repo
		var createdAt string
		var identityVal sql.NullString
		if err := rows.Scan(&r.ID, &r.RootPath, &r.Name, &createdAt, &identityVal); err != nil {
			return nil, fmt.Errorf("scan repo: %w", err)
		}
		r.CreatedAt = parseSQLiteTime(createdAt)
		if identityVal.Valid {
			r.Identity = identityVal.String
		}
		matches = append(matches, r)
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
// Sync placeholders (root_path == identity) are skipped defensively.
func PreferAutoClone(repos []Repo) *Repo {
	// Filter out sync placeholders that don't have a real checkout.
	filtered := repos[:0:0]
	for _, r := range repos {
		if r.RootPath != r.Identity {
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
	PatchID               string
	Status                string
	Agentic               bool
	AgentInvoked          bool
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

// idx_review_jobs_sync_pending covers the candidates; scheduled jobs stay local.
var jobsToSyncQuery = `
		SELECT
			j.id, j.uuid, j.repo_id, COALESCE(r.identity, ''),
			j.commit_id, COALESCE(c.sha, ''), COALESCE(c.author, ''), COALESCE(c.subject, ''), COALESCE(c.timestamp, ''),
			j.git_ref, COALESCE(j.branch, ''), COALESCE(j.session_id, ''), COALESCE(j.session_cli, ''), NULLIF(j.resume_source_job_uuid, ''), j.agent, COALESCE(j.model, ''), COALESCE(j.provider, ''), COALESCE(j.requested_model, ''), COALESCE(j.requested_provider, ''), COALESCE(j.reasoning, ''), COALESCE(j.job_type, 'review'), COALESCE(j.review_type, ''), COALESCE(j.patch_id, ''), j.status, j.agentic, j.agent_invoked,
			j.enqueued_at, COALESCE(j.started_at, ''), COALESCE(j.finished_at, ''),
			COALESCE(zstd_decompress(jc.prompt), ''), zstd_decompress(jc.diff_content), j.dirty_files, COALESCE(j.error, ''), COALESCE(j.token_usage, ''),
			COALESCE(j.worktree_path, ''), COALESCE(j.source, ''), COALESCE(j.min_severity, ''), COALESCE(j.backup_agent, ''), COALESCE(j.backup_model, ''),
			NULLIF(j.panel_run_uuid, ''), COALESCE(j.panel_role, ''), COALESCE(j.panel_name, ''), COALESCE(j.panel_member_name, ''), COALESCE(j.panel_member_index, 0), COALESCE(j.panel_member_config_json, ''), COALESCE(j.non_voting, 0),
			j.source_machine_id, j.updated_at
		FROM review_jobs j
		JOIN repos r ON j.repo_id = r.id
		LEFT JOIN commits c ON j.commit_id = c.id
		LEFT JOIN job_content jc ON jc.job_id = j.id
		WHERE j.status IN ('done', 'failed', 'canceled', 'skipped', 'applied', 'rebased')
		AND j.source_machine_id = ?
		AND j.id > ?
		AND j.uuid IS NOT NULL
		AND COALESCE(j.source, '') != '` + JobSourceScheduled + `'
		AND (j.synced_at IS NULL OR ` + sqliteNormalizedTimestampExpr("j.updated_at") + ` > ` + sqliteNormalizedTimestampExpr("j.synced_at") + `)
		ORDER BY j.id
		LIMIT ?
	`

// GetJobsToSync returns terminal jobs that need to be pushed to PostgreSQL.
// These are attempts owned locally that have not been synced or were updated since last sync.
func (db *DB) GetJobsToSync(machineID uuid.UUID, limit int) ([]SyncableJob, error) {
	return db.jobsToSync(machineID, 0, limit)
}

func (db *DB) jobsToSync(machineID uuid.UUID, afterID int64, limit int) ([]SyncableJob, error) {
	return db.queryJobsToSync(machineID, afterID, limit, jobsToSyncQuery)
}

func (db *DB) uploadableJobs(machineID uuid.UUID, afterID int64, limit int) ([]SyncableJob, error) {
	query := strings.Replace(jobsToSyncQuery, "ORDER BY j.id", `AND NOT EXISTS (SELECT 1 FROM sync_state s WHERE s.key = 'held:job:' || j.uuid AND CAST(substr(s.value, 1, 1) AS INTEGER) >= `+strconv.Itoa(maxJobSyncRefusals)+`) ORDER BY j.id`, 1)
	return db.queryJobsToSync(machineID, afterID, limit, query)
}

func (db *DB) queryJobsToSync(machineID uuid.UUID, afterID int64, limit int, query string) ([]SyncableJob, error) {
	rows, err := db.Query(query, machineID, afterID, limit)
	if err != nil {
		return nil, fmt.Errorf("query jobs to sync: %w", err)
	}
	defer rows.Close()

	var jobs []SyncableJob
	for rows.Next() {
		var j SyncableJob
		var enqueuedAt, startedAt, finishedAt, commitTimestamp, updatedAt string
		var commitID sql.NullInt64
		var diffContent sql.NullString
		var dirtyFiles sql.NullString

		err := rows.Scan(
			&j.ID, &j.UUID, &j.RepoID, &j.RepoIdentity,
			&commitID, &j.CommitSHA, &j.CommitAuthor, &j.CommitSubject, &commitTimestamp,
			&j.GitRef, &j.Branch, &j.SessionID, &j.SessionCLI, &j.ResumeSourceJobUUID, &j.Agent, &j.Model, &j.Provider, &j.RequestedModel, &j.RequestedProvider, &j.Reasoning, &j.JobType, &j.ReviewType, &j.PatchID, &j.Status, &j.Agentic, &j.AgentInvoked,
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
			j.DirtyFiles = decodeDirtyFiles(dirtyFiles.String)
		}
		j.EnqueuedAt = parseSQLiteTime(enqueuedAt)
		j.EnqueuedAtRaw = enqueuedAt
		if startedAt != "" {
			t := parseSQLiteTime(startedAt)
			if !t.IsZero() {
				j.StartedAt = &t
			}
		}
		j.StartedAtRaw = startedAt
		if finishedAt != "" {
			t := parseSQLiteTime(finishedAt)
			if !t.IsZero() {
				j.FinishedAt = &t
			}
		}
		j.FinishedAtRaw = finishedAt
		if commitTimestamp != "" {
			j.CommitTimestamp = parseSQLiteTime(commitTimestamp)
		}
		j.UpdatedAt = parseSQLiteTime(updatedAt)
		j.UpdatedAtRaw = updatedAt

		jobs = append(jobs, j)
	}
	return jobs, rows.Err()
}

// MarkJobSynced updates the synced_at timestamp for a job
func (db *DB) MarkJobSynced(jobID int64) error {
	now := preciseTimestampAt(time.Now())
	_, err := db.Exec(`UPDATE review_jobs SET synced_at = ? WHERE id = ?`, now, jobID)
	return err
}

// JobSyncMark identifies a pushed job by the snapshot fields that distinguish
// the exact terminal attempt that was pushed. MarkJobsSynced restores synced_at
// only when the row still matches all of them.
type JobSyncMark struct {
	EnqueuedAtRaw   string
	SourceMachineID uuid.UUID
	ID              int64
	UpdatedAt       string // raw updated_at string from the pushed snapshot
	TokenUsage      string // token_usage from the pushed snapshot ("" when NULL)
	Status          string // status from the pushed snapshot (always terminal)
	SessionID       string // session_id from the pushed snapshot ("" when NULL)
	AgentInvoked    bool   // agent_invoked from the pushed snapshot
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
		EnqueuedAtRaw:   j.EnqueuedAtRaw,
		SourceMachineID: j.SourceMachineID,
		ID:              j.ID,
		UpdatedAt:       j.UpdatedAtRaw,
		TokenUsage:      j.TokenUsage,
		Status:          j.Status,
		SessionID:       j.SessionID,
		AgentInvoked:    j.AgentInvoked,
		Agent:           j.Agent,
		Model:           j.Model,
		Provider:        j.Provider,
		Error:           j.Error,
		StartedAtRaw:    j.StartedAtRaw,
		FinishedAtRaw:   j.FinishedAtRaw,
	}
}

const jobSyncGuard = `id = ? AND updated_at = ? AND COALESCE(token_usage, '') = ?
 AND status = ? AND COALESCE(session_id, '') = ? AND agent_invoked = ?
 AND agent = ? AND COALESCE(model, '') = ? AND COALESCE(provider, '') = ?
 AND COALESCE(error, '') = ? AND COALESCE(started_at, '') = ?
 AND COALESCE(finished_at, '') = ? AND enqueued_at = ? AND source_machine_id = ?`

func (m JobSyncMark) args() []any {
	return []any{
		m.ID, m.UpdatedAt, m.TokenUsage, m.Status, m.SessionID, m.AgentInvoked,
		m.Agent, m.Model, m.Provider, m.Error, m.StartedAtRaw, m.FinishedAtRaw, m.EnqueuedAtRaw, m.SourceMachineID,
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
//   - agent, model, provider, error, started_at, finished_at: for sessionless,
//     unpriced attempts, the fields above can all match again after a reset plus
//     same-second terminal re-completion. These attempt metadata fields keep a
//     stale pushed snapshot from marking the new terminal attempt synced.
//
// All compared fields are stable on a terminal row that was not reset, so the
// tighter guard never wrongly skips an unchanged row.
func (db *DB) MarkJobsSynced(marks []JobSyncMark) error {
	if len(marks) == 0 {
		return nil
	}
	now := preciseTimestampAt(time.Now())
	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("begin mark jobs synced: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	stmt, err := tx.Prepare(`UPDATE review_jobs SET synced_at = ? WHERE ` + jobSyncGuard)
	if err != nil {
		return fmt.Errorf("prepare mark jobs synced: %w", err)
	}
	defer stmt.Close()

	for _, m := range marks {
		result, err := stmt.Exec(append([]any{now}, m.args()...)...)
		if err != nil {
			return fmt.Errorf("mark job %d synced: %w", m.ID, err)
		}
		count, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("check job %d synced: %w", m.ID, err)
		}
		if count > 0 {
			if _, err := tx.Exec(`DELETE FROM sync_state WHERE key = (SELECT 'held:job:' || uuid FROM review_jobs WHERE id = ?)`, m.ID); err != nil {
				return fmt.Errorf("release held job %d: %w", m.ID, err)
			}
		}
	}
	return tx.Commit()
}

// SyncableReview contains review data needed for sync
type SyncableReview struct {
	// MetadataOnly republishes an already-synced review after its parent upload.
	// It repairs attempt identity without overwriting edits made by a peer.
	MetadataOnly          bool
	PreserveRemoteContent bool
	JobEnqueuedAt         time.Time
	JobSourceMachineID    uuid.UUID
	JobEnqueuedAtRaw      string
	UpdatedAtRaw          string
	ID                    int64
	UUID                  uuid.UUID
	JobID                 int64
	JobUUID               uuid.UUID
	Agent                 string
	Output                string
	Closed                bool
	VerdictBool           *bool
	StructuredOutput      jsontext.Value
	ReviewedFileCount     *int
	ExcludedFileCount     *int
	UpdatedByMachineID    uuid.UUID
	CreatedAt             time.Time
	UpdatedAt             time.Time
}

const reviewsToSyncQuery = `
		SELECT
			r.id, r.uuid, r.job_id, j.uuid, j.enqueued_at, COALESCE(j.source_machine_id, '00000000-0000-0000-0000-000000000000'),
			r.agent, r.output, r.closed,
			r.verdict_bool, r.structured_output, r.reviewed_file_count, r.excluded_file_count,
			r.updated_by_machine_id, r.created_at, r.updated_at,
			NOT (r.updated_by_machine_id = ? AND r.synced_at IS NULL),
			r.updated_by_machine_id = ? AND r.synced_at IS NULL AND EXISTS (
				SELECT 1 FROM sync_state s WHERE s.key = 'held:review:' || j.uuid
				AND CASE WHEN json_valid(s.value) THEN json_extract(s.value, '$.review_uuid') ELSE '' END = r.uuid
			)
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

// GetReviewsToSync returns local edits and completed parent uploads whose
// review attempt needs to follow them. Previously synced content is sent as a
// metadata-only repair so a cached copy cannot overwrite a peer edit.
// Local edits clear synced_at. Do not compare a pulled PostgreSQL timestamp
// with a local acknowledgment: the server's clock can be ahead. Parent and
// review acknowledgments both use the local clock; keep their full precision.
// job_synced_at tracks local parent acknowledgments after the review is synced.
func (db *DB) GetReviewsToSync(machineID uuid.UUID, limit int) ([]SyncableReview, error) {
	return db.reviewsToSync(machineID, 0, math.MaxInt64, limit)
}

func (db *DB) reviewsToSync(machineID uuid.UUID, afterJobID, throughJobID int64, limit int) ([]SyncableReview, error) {
	rows, err := db.Query(reviewsToSyncQuery, machineID, machineID, afterJobID, throughJobID, machineID, machineID, limit)
	if err != nil {
		return nil, fmt.Errorf("query reviews to sync: %w", err)
	}
	defer rows.Close()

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
			&r.PreserveRemoteContent,
		)
		if err != nil {
			return nil, fmt.Errorf("scan review: %w", err)
		}

		r.JobEnqueuedAt = parseSQLiteTime(enqueuedAt)
		r.JobEnqueuedAtRaw = enqueuedAt
		r.UpdatedAtRaw = updatedAt
		r.CreatedAt = parseSQLiteTime(createdAt)
		r.UpdatedAt = parseSQLiteTime(updatedAt)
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

// MarkReviewSynced updates the synced_at timestamp for a review
func (db *DB) MarkReviewSynced(reviewID int64) error {
	now := preciseTimestampAt(time.Now())
	_, err := db.Exec(`UPDATE reviews SET synced_at = ? WHERE id = ?`, now, reviewID)
	return err
}

// MarkReviewsSynced acknowledges only the review snapshots actually pushed.
// Numeric IDs can be reused after a rerun deletes a review. UUID and edit-state
// checks prevent an old upload from acknowledging its replacement or a new edit.
func (db *DB) MarkReviewsSynced(reviews []SyncableReview) error {
	if len(reviews) == 0 {
		return nil
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	now := preciseTimestampAt(time.Now())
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

const commentsToSyncSelect = `
		SELECT
			r.id, r.uuid, r.job_id, j.uuid,
			r.responder, r.response, r.source, r.source_machine_id, r.created_at
		FROM %s
		JOIN review_jobs j ON r.job_id = j.id
		WHERE r.source_machine_id = ?
		AND r.uuid IS NOT NULL
		AND j.uuid IS NOT NULL
		AND r.synced_at IS NULL
		AND j.synced_at IS NOT NULL`

var commentsToSyncQuery = fmt.Sprintf(commentsToSyncSelect, "responses r") + `
		ORDER BY r.id
		LIMIT ?`

var uploadableCommentsQuery = fmt.Sprintf(commentsToSyncSelect, "responses r INDEXED BY idx_responses_sync") + `
		AND r.id > ?
		AND NOT EXISTS (SELECT 1 FROM sync_state s WHERE s.key = 'held:comment:' || r.uuid AND CAST(substr(s.value, 1, 1) AS INTEGER) >= ?)
		ORDER BY r.id
		LIMIT ?`

// GetCommentsToSync returns locally created comments whose parent job has synced.
func (db *DB) GetCommentsToSync(machineID uuid.UUID, limit int) ([]SyncableResponse, error) {
	return db.commentsToSync(commentsToSyncQuery, machineID, limit)
}

func (db *DB) uploadableComments(machineID uuid.UUID, afterCommentID int64, limit int) ([]SyncableResponse, error) {
	return db.commentsToSync(uploadableCommentsQuery, machineID, afterCommentID, maxJobSyncRefusals, limit)
}

func (db *DB) commentsToSync(query string, args ...any) ([]SyncableResponse, error) {
	rows, err := db.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("query responses to sync: %w", err)
	}
	defer rows.Close()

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
		r.CreatedAt = parseSQLiteTime(createdAt)
		responses = append(responses, r)
	}
	return responses, rows.Err()
}

// MarkCommentSynced updates the synced_at timestamp for a comment
func (db *DB) MarkCommentSynced(responseID int64) error {
	now := time.Now().UTC().Format(time.RFC3339)
	_, err := db.Exec(`UPDATE responses SET synced_at = ? WHERE id = ?`, now, responseID)
	return err
}

// MarkCommentsSynced updates the synced_at timestamp for multiple comments
func (db *DB) MarkCommentsSynced(responseIDs []int64) error {
	if len(responseIDs) == 0 {
		return nil
	}
	now := time.Now().UTC().Format(time.RFC3339)
	placeholders := make([]string, len(responseIDs))
	args := make([]any, len(responseIDs)+1)
	args[0] = now
	for i, id := range responseIDs {
		placeholders[i] = "?"
		args[i+1] = id
	}
	query := fmt.Sprintf(`UPDATE responses SET synced_at = ? WHERE id IN (%s)`,
		strings.Join(placeholders, ","))
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(query, args...); err != nil {
		return err
	}
	deleteHolds := `DELETE FROM sync_state WHERE key IN (
		SELECT 'held:comment:' || uuid FROM responses WHERE id IN (` + strings.Join(placeholders, ",") + `)
	)`
	if _, err := tx.Exec(deleteHolds, args[1:]...); err != nil {
		return err
	}
	return tx.Commit()
}

// UpsertPulledJob inserts or updates a job from PostgreSQL into SQLite.
// Sets synced_at to prevent re-pushing. Requires repo to exist.
func (db *DB) UpsertPulledJob(j PulledJob, repoID int64, commitID *int64) error {
	_, err := db.upsertPulledJob(j, repoID, commitID)
	return err
}

// upsertPulledJob reports whether the canonical job row changed. Pull workers
// use this to avoid waking derived-data reconcilers for cursor lookback
// replays and rejected stale records while preserving the public API above.
func (db *DB) upsertPulledJob(j PulledJob, repoID int64, commitID *int64) (bool, error) {
	return pullOne(db, true, func(ctx context.Context, s *pullSession) (bool, error) {
		return s.upsertPulledJob(ctx, j, repoID, commitID)
	})
}

func (s *pullSession) upsertPulledJob(ctx context.Context, j PulledJob, repoID int64, commitID *int64) (bool, error) {
	now := preciseTimestampAt(time.Now())
	dirtyFilesJSON, err := encodeDirtyFiles(j.DirtyFiles)
	if err != nil {
		return false, err
	}
	var enqueuedAt string
	var localID int64
	var sourceMachineID uuid.UUID
	var localReviewUUID sql.NullString
	var pendingReview bool
	err = s.queryRow(ctx, `SELECT j.id, j.enqueued_at, COALESCE(j.source_machine_id, '00000000-0000-0000-0000-000000000000'), rv.uuid,
		COALESCE(rv.synced_at IS NULL AND rv.updated_by_machine_id = (SELECT value FROM sync_state WHERE key = 'machine_id'), 0)
		FROM review_jobs j LEFT JOIN reviews rv ON rv.job_id = j.id WHERE j.uuid = ?`, j.UUID).
		Scan(&localID, &enqueuedAt, &sourceMachineID, &localReviewUUID, &pendingReview)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, fmt.Errorf("find pulled job attempt: %w", err)
	}
	attemptOrder := compareJobAttempts(parseSQLiteTime(enqueuedAt), sourceMachineID, j.EnqueuedAt, j.SourceMachineID)
	if err == nil && attemptOrder > 0 {
		return false, nil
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
	result, err := s.exec(ctx, `
		INSERT INTO review_jobs (
			uuid, repo_id, commit_id, git_ref, branch, session_id, session_cli, resume_source_job_uuid, agent, model, provider, requested_model, requested_provider, reasoning, job_type, review_type, patch_id, status, agentic, agent_invoked,
			enqueued_at, started_at, finished_at, dirty_files, error, token_usage,
			worktree_path, source, min_severity, backup_agent, backup_model,
			panel_run_uuid, panel_role, panel_name, panel_member_name, panel_member_index, panel_member_config_json, non_voting,
			source_machine_id, updated_at, synced_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(uuid) DO UPDATE SET
			status = excluded.status,
			worker_id = CASE WHEN ? THEN review_jobs.worker_id ELSE NULL END,
			agent = excluded.agent,
			started_at = excluded.started_at,
			reasoning = excluded.reasoning,
			review_type = excluded.review_type,
			enqueued_at = excluded.enqueued_at,
			source_machine_id = excluded.source_machine_id,
			finished_at = excluded.finished_at,
			error = excluded.error,
			model = excluded.model,
			provider = excluded.provider,
			requested_model = excluded.requested_model,
			requested_provider = excluded.requested_provider,
			git_ref = excluded.git_ref,
			branch = excluded.branch,
			session_id = CASE WHEN excluded.status IN ('done', 'failed', 'canceled', 'skipped', 'applied', 'rebased') THEN excluded.session_id ELSE COALESCE(excluded.session_id, review_jobs.session_id) END,
			session_cli = CASE WHEN excluded.status IN ('done', 'failed', 'canceled', 'skipped', 'applied', 'rebased') THEN excluded.session_cli ELSE COALESCE(excluded.session_cli, review_jobs.session_cli) END,
			resume_source_job_uuid = CASE WHEN excluded.status IN ('done', 'failed', 'canceled', 'skipped', 'applied', 'rebased') THEN excluded.resume_source_job_uuid ELSE COALESCE(excluded.resume_source_job_uuid, review_jobs.resume_source_job_uuid) END,
			commit_id = excluded.commit_id,
			patch_id = excluded.patch_id,
			dirty_files = COALESCE(excluded.dirty_files, review_jobs.dirty_files),
			token_usage = CASE WHEN excluded.status IN ('done', 'failed', 'canceled', 'skipped', 'applied', 'rebased') THEN excluded.token_usage ELSE COALESCE(excluded.token_usage, review_jobs.token_usage) END,
			agent_invoked = CASE WHEN excluded.status IN ('done', 'failed', 'canceled', 'skipped', 'applied', 'rebased') THEN excluded.agent_invoked ELSE (review_jobs.agent_invoked OR excluded.agent_invoked) END,
			worktree_path = COALESCE(excluded.worktree_path, review_jobs.worktree_path),
			source = COALESCE(excluded.source, review_jobs.source),
			min_severity = excluded.min_severity,
			backup_agent = excluded.backup_agent,
			backup_model = excluded.backup_model,
			panel_run_uuid = excluded.panel_run_uuid,
			panel_role = excluded.panel_role,
			panel_name = excluded.panel_name,
			panel_member_name = excluded.panel_member_name,
			panel_member_index = excluded.panel_member_index,
			panel_member_config_json = excluded.panel_member_config_json,
			non_voting = excluded.non_voting,
			updated_at = excluded.updated_at,
			synced_at = ?
			WHERE (? OR review_jobs.status NOT IN ('applied', 'rebased')
				OR `+sqliteNormalizedTimestampExpr("review_jobs.updated_at")+` < `+sqliteNormalizedTimestampExpr("excluded.updated_at")+`)
			AND NOT (
				review_jobs.status IS excluded.status
				AND review_jobs.agent IS excluded.agent
				AND review_jobs.started_at IS excluded.started_at
				AND review_jobs.reasoning IS excluded.reasoning
				AND review_jobs.review_type IS excluded.review_type
				AND review_jobs.enqueued_at IS excluded.enqueued_at
				AND review_jobs.source_machine_id IS excluded.source_machine_id
				AND review_jobs.finished_at IS excluded.finished_at
				AND review_jobs.error IS excluded.error
				AND review_jobs.model IS excluded.model
				AND review_jobs.provider IS excluded.provider
				AND review_jobs.requested_model IS excluded.requested_model
				AND review_jobs.requested_provider IS excluded.requested_provider
				AND review_jobs.git_ref IS excluded.git_ref
				AND review_jobs.branch IS excluded.branch
				AND review_jobs.session_id IS CASE WHEN excluded.status IN ('done', 'failed', 'canceled', 'skipped', 'applied', 'rebased') THEN excluded.session_id ELSE COALESCE(excluded.session_id, review_jobs.session_id) END
				AND review_jobs.session_cli IS CASE WHEN excluded.status IN ('done', 'failed', 'canceled', 'skipped', 'applied', 'rebased') THEN excluded.session_cli ELSE COALESCE(excluded.session_cli, review_jobs.session_cli) END
				AND review_jobs.resume_source_job_uuid IS CASE WHEN excluded.status IN ('done', 'failed', 'canceled', 'skipped', 'applied', 'rebased') THEN excluded.resume_source_job_uuid ELSE COALESCE(excluded.resume_source_job_uuid, review_jobs.resume_source_job_uuid) END
				AND review_jobs.commit_id IS excluded.commit_id
				AND review_jobs.patch_id IS excluded.patch_id
				AND review_jobs.dirty_files IS COALESCE(excluded.dirty_files, review_jobs.dirty_files)
				AND review_jobs.token_usage IS CASE WHEN excluded.status IN ('done', 'failed', 'canceled', 'skipped', 'applied', 'rebased') THEN excluded.token_usage ELSE COALESCE(excluded.token_usage, review_jobs.token_usage) END
				AND review_jobs.agent_invoked IS CASE WHEN excluded.status IN ('done', 'failed', 'canceled', 'skipped', 'applied', 'rebased') THEN excluded.agent_invoked ELSE (review_jobs.agent_invoked OR excluded.agent_invoked) END
				AND review_jobs.worktree_path IS COALESCE(excluded.worktree_path, review_jobs.worktree_path)
				AND review_jobs.source IS COALESCE(excluded.source, review_jobs.source)
				AND review_jobs.min_severity IS excluded.min_severity
				AND review_jobs.backup_agent IS excluded.backup_agent
				AND review_jobs.backup_model IS excluded.backup_model
				AND review_jobs.panel_run_uuid IS excluded.panel_run_uuid
				AND review_jobs.panel_role IS excluded.panel_role
				AND review_jobs.panel_name IS excluded.panel_name
				AND review_jobs.panel_member_name IS excluded.panel_member_name
				AND review_jobs.panel_member_index IS excluded.panel_member_index
				AND review_jobs.panel_member_config_json IS excluded.panel_member_config_json
				AND review_jobs.non_voting IS excluded.non_voting
				AND review_jobs.updated_at IS excluded.updated_at
			)
	`, j.UUID, repoID, commitID, j.GitRef, nullStr(j.Branch), nullStr(j.SessionID), nullStr(j.SessionCLI), j.ResumeSourceJobUUID, j.Agent, nullStr(j.Model), nullStr(j.Provider), nullStr(j.RequestedModel), nullStr(j.RequestedProvider), j.Reasoning, j.JobType,
		j.ReviewType, nullStr(j.PatchID), j.Status, j.Agentic, j.AgentInvoked, j.EnqueuedAt.Format(time.RFC3339Nano),
		nullTimeStr(j.StartedAt), nullTimeStr(j.FinishedAt),
		nullStr(dirtyFilesJSON), nullStr(j.Error), nullStr(j.TokenUsage),
		nullStr(j.WorktreePath), nullStr(j.Source), normalizeMinSeverityForWrite(j.MinSeverity), j.BackupAgent, j.BackupModel,
		j.PanelRunUUID, nullStr(j.PanelRole), nullStr(j.PanelName), nullStr(j.PanelMemberName), j.PanelMemberIndex, nullStr(j.PanelMemberConfigJSON), j.NonVoting,
		j.SourceMachineID, j.UpdatedAt.Format(time.RFC3339Nano), now, s.db.attempts.active[localID] != nil, now, attemptOrder < 0)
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
			if err := s.clearHeldReview(ctx, j.UUID); err != nil {
				return false, fmt.Errorf("clear previous attempt review hold: %w", err)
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
		if active := s.db.attempts.active[localID]; active != nil {
			s.cancels = append(s.cancels, active.cancel)
		}
	}
	return rows > 0, nil
}

// UpsertPulledReview inserts or updates a review from PostgreSQL into SQLite.
func (db *DB) UpsertPulledReview(r PulledReview) error {
	_, err := db.upsertPulledReview(r)
	return err
}

// upsertPulledReview reports whether the canonical review row committed a
// change. A skipped orphan or stale timestamp is a successful no-op.
func (db *DB) upsertPulledReview(r PulledReview) (bool, error) {
	return pullOne(db, false, func(ctx context.Context, s *pullSession) (bool, error) {
		return s.upsertPulledReview(ctx, r)
	})
}

func (s *pullSession) upsertPulledReview(ctx context.Context, r PulledReview) (bool, error) {
	// First, find the job_id by uuid
	var jobID int64
	var jobType, threshold, enqueuedAt, status, reviewCreatedAt, reviewUpdatedAt string
	var locallyOwned, hasReview, sameReview, pendingReview bool
	var sourceMachineID uuid.UUID
	err := s.queryRow(ctx, `SELECT j.id, j.job_type, COALESCE(j.min_severity, ''), j.enqueued_at, j.status,
		COALESCE(j.source_machine_id = (SELECT value FROM sync_state WHERE key = 'machine_id'), 0),
		rv.id IS NOT NULL, COALESCE(rv.uuid = ?, 0), COALESCE(rv.created_at, ''), COALESCE(rv.updated_at, ''), COALESCE(j.source_machine_id, '00000000-0000-0000-0000-000000000000'),
		COALESCE(rv.synced_at IS NULL AND rv.updated_by_machine_id = (SELECT value FROM sync_state WHERE key = 'machine_id'), 0)
		FROM review_jobs j LEFT JOIN reviews rv ON rv.job_id = j.id WHERE j.uuid = ?`,
		r.UUID, r.JobUUID).Scan(&jobID, &jobType, &threshold, &enqueuedAt, &status,
		&locallyOwned, &hasReview, &sameReview, &reviewCreatedAt, &reviewUpdatedAt, &sourceMachineID, &pendingReview)
	if errors.Is(err, sql.ErrNoRows) {
		// Job doesn't exist locally - skip this review (orphaned)
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("find job for review: %w", err)
	}
	hold, hasHold, malformedHold, err := readHeldReview(ctx, s, r.JobUUID)
	if err != nil {
		return false, fmt.Errorf("read held review state: %w", err)
	}
	if malformedHold {
		return false, nil
	}
	attemptOrder := compareJobAttempts(parseSQLiteTime(enqueuedAt), sourceMachineID, r.JobEnqueuedAt, r.JobSourceMachineID)
	if attemptOrder > 0 {
		if hasHold {
			if err := s.clearHeldReview(ctx, r.JobUUID); err != nil {
				return false, err
			}
		}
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
		if hasHold {
			if err := s.clearHeldReview(ctx, r.JobUUID); err != nil {
				return false, err
			}
		}
		return false, nil
	}
	heldThisReview := hasHold && hold.ReviewUUID == r.UUID
	if hasHold && !heldThisReview {
		if err := s.clearHeldReview(ctx, r.JobUUID); err != nil {
			return false, err
		}
	}
	if sameReview && pendingReview {
		// A user can edit after the push phase or while parents are pulling.
		// Keep that edit queued instead of replacing it with a server snapshot.
		return false, nil
	}
	if heldThisReview && hold.ReaderVersion == version.Version {
		// The cursor lookback can return this row again before the reader changes.
		// Keep it held without decoding the same unsupported document again.
		return false, nil
	}
	// SQLite datetime() discards subsecond precision. Compare the stored
	// timestamp directly so edits uploaded in the same second still arrive.
	if sameReview && !parseSQLiteTime(reviewUpdatedAt).Before(r.UpdatedAt) && !heldThisReview {
		return false, nil
	}
	if hasReview && !sameReview {
		if parseSQLiteTime(reviewCreatedAt).After(r.CreatedAt) {
			if heldThisReview {
				if err := s.clearHeldReview(ctx, r.JobUUID); err != nil {
					return false, err
				}
			}
			return false, nil
		}
	}

	legacyDocument := false
	if requiresReviewDocument(jobType) {
		doc, err := structuredreview.Decode(r.StructuredOutput)
		if err == nil && jobType == JobTypeSynthesis {
			err = doc.RequireSources(len(doc.SourceLabels))
		}
		if err != nil {
			// Older clients cannot write Markdown review records.
			if len(r.StructuredOutput) == 0 {
				if heldThisReview {
					if err := s.clearHeldReview(ctx, r.JobUUID); err != nil {
						return false, err
					}
				}
				return false, nil
			}
			if errors.Is(err, structuredreview.ErrUnknownMember) ||
				errors.Is(err, structuredreview.ErrNewerSchemaVersion) {
				if err := s.holdUnreadableReview(ctx, r.JobUUID, r.UUID, err.Error()); err != nil {
					return false, fmt.Errorf("hold unreadable review: %w", err)
				}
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
	if sameReview && !parseSQLiteTime(reviewUpdatedAt).Before(r.UpdatedAt) {
		if heldThisReview {
			if err := s.clearHeldReview(ctx, r.JobUUID); err != nil {
				return false, err
			}
		}
		return false, nil
	}

	if hasReview && !sameReview {
		// Validate before deleting: an ignored Markdown-only row must leave
		// the existing review intact even when other rows share this transaction.
		if _, err := s.exec(ctx, `DELETE FROM reviews WHERE job_id = ?`, jobID); err != nil {
			return false, fmt.Errorf("replace pulled review attempt: %w", err)
		}
	}

	now := preciseTimestampAt(time.Now())
	// A remote machine on an older release may have stored a verdict for
	// output that never reviewed the code (an unreadable diff). Do not
	// re-import that verdict; the row stays unrated here as it would locally.
	// A NULL verdict normally keeps the local value on conflict, so an older
	// sender that never sends verdict_bool cannot wipe a locally computed
	// one. Two cases are the exception and must end unrated even if a legacy
	// verdict was stored before: output that is not a review, and free-form
	// task or insights output, which never carries a verdict locally either.
	var verdictBool any
	noVerdict := isFreeFormJobType(jobType) || (!requiresReviewDocument(jobType) && ClassifyOutput(r.Output) != OutputReviewed)
	if r.VerdictBool != nil && !noVerdict {
		verdictBool = 0
		if *r.VerdictBool {
			verdictBool = 1
		}
	} else if r.VerdictBool == nil && !noVerdict {
		verdictBool = verdictBoolFromOutput(r.Output)
	}
	verdictOnConflict := "COALESCE(excluded.verdict_bool, reviews.verdict_bool)"
	if legacyDocument {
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
		verdictBool, nullStr(string(r.StructuredOutput)), r.ReviewedFileCount, r.ExcludedFileCount,
		r.UpdatedByMachineID, r.CreatedAt.Format(time.RFC3339), r.UpdatedAt.Format(time.RFC3339Nano), now, now)
	if err != nil {
		return false, err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("read pulled review rows affected: %w", err)
	}
	if rows > 0 && heldThisReview {
		if err := s.clearHeldReview(ctx, r.JobUUID); err != nil {
			return false, err
		}
	}
	if legacyDocument {
		if _, err := s.exec(ctx, `INSERT INTO legacy_reviews (`+legacyReviewColumns+`, migration_error)
 SELECT id, job_id, agent, json_extract(structured_output, '$.legacy.markdown'), created_at, closed,
 reviewed_file_count, excluded_file_count, verdict_bool, structured_output, uuid, updated_by_machine_id, updated_at, synced_at,
 'Unstructured historical review' FROM reviews WHERE uuid = ? AND json_extract(structured_output, '$.legacy') IS NOT NULL
 ON CONFLICT(uuid) DO NOTHING`, r.UUID); err != nil {
			return false, err
		}
	}
	if requiresReviewDocument(jobType) && !legacyDocument {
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
			r.JobPrompt, jobID, SyncStateMachineID); err != nil {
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
func (db *DB) UpsertPulledResponse(r PulledResponse) error {
	_, err := db.upsertPulledResponse(r)
	return err
}

// upsertPulledResponse reports whether the append-only response was inserted.
func (db *DB) upsertPulledResponse(r PulledResponse) (bool, error) {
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
	`, r.UUID, jobID, r.Responder, r.Response, normalizeResponseSource(r.Source), r.SourceMachineID, r.CreatedAt.Format(time.RFC3339), now)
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
func (db *DB) GetKnownJobUUIDs() (map[uuid.UUID]struct{}, error) {
	rows, err := db.Query(`SELECT uuid FROM review_jobs WHERE uuid IS NOT NULL`)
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

// GetOrCreateRepoByIdentity finds or creates a repo for syncing by identity.
// The logic is:
//  1. If exactly one local repo has this identity, use it (always preferred)
//  2. If a placeholder repo exists (root_path == identity), use it
//  3. If 0 or 2+ local repos have this identity, create a placeholder
//
// This ensures synced jobs attach to the right repo:
//   - Single clone: jobs attach directly to the local repo
//   - Multiple clones: jobs attach to a neutral placeholder
//   - No local clone: placeholder serves as a sync-only repo
//
// Note: Single local repos are always preferred, even if a placeholder exists
// from a previous sync (e.g., when there were 0 or 2+ clones before).
func (db *DB) GetOrCreateRepoByIdentity(identity string) (int64, error) {
	return pullOne(db, false, func(ctx context.Context, s *pullSession) (int64, error) {
		id, _, err := s.getOrCreateRepoByIdentity(ctx, identity)
		return id, err
	})
}

func (s *pullSession) getOrCreateRepoByIdentity(ctx context.Context, identity string) (int64, bool, error) {
	// First, check for local repos with this identity
	// (excluding placeholders where root_path == identity)
	rows, err := s.query(ctx, `SELECT id FROM repos WHERE identity = ? AND root_path != ?`, identity, identity)
	if err != nil {
		return 0, false, fmt.Errorf("find repos by identity: %w", err)
	}
	defer rows.Close()

	var repoIDs []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return 0, false, fmt.Errorf("scan repo id: %w", err)
		}
		repoIDs = append(repoIDs, id)
	}
	if err := rows.Err(); err != nil {
		return 0, false, fmt.Errorf("iterate repos: %w", err)
	}

	// If exactly one local repo exists, always use it (even if placeholder exists)
	if len(repoIDs) == 1 {
		return repoIDs[0], false, nil
	}

	// 0 or 2+ local repos - look for existing placeholder
	var placeholderID int64
	err = s.queryRow(ctx, `SELECT id FROM repos WHERE root_path = ? AND identity = ?`, identity, identity).Scan(&placeholderID)
	if err == nil {
		return placeholderID, false, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return 0, false, fmt.Errorf("find placeholder repo: %w", err)
	}

	// No placeholder exists - create one
	// Use extracted repo name for display, but root_path stays as identity to mark it as a placeholder
	displayName := ExtractRepoNameFromIdentity(identity)
	result, err := s.exec(ctx, `
		INSERT INTO repos (root_path, name, identity)
		VALUES (?, ?, ?)
	`, identity, displayName, identity)
	if err != nil {
		return 0, false, fmt.Errorf("create placeholder repo: %w", err)
	}
	id, err := result.LastInsertId()
	if err != nil {
		return 0, false, fmt.Errorf("read placeholder repo ID: %w", err)
	}
	return id, true, nil
}

// ExtractRepoNameFromIdentity extracts a human-readable name from a git identity.
// Examples:
//   - "git@github.com:org/repo.git" -> "repo"
//   - "https://github.com/org/my-project.git" -> "my-project"
//   - "https://github.com/org/repo" -> "repo"
//   - "" -> "unknown"
func ExtractRepoNameFromIdentity(identity string) string {
	// Handle empty identity
	if identity == "" {
		return "unknown"
	}

	name := identity
	if strings.HasPrefix(name, "local://") {
		name = strings.TrimRight(strings.ReplaceAll(name, `\`, "/"), "/")
	}
	// Remove trailing .git if present
	name = strings.TrimSuffix(name, ".git")

	// Find the last path component
	// Handle both SSH (git@host:path) and HTTPS (https://host/path) formats
	if idx := strings.LastIndex(name, "/"); idx >= 0 {
		name = name[idx+1:]
	} else if idx := strings.LastIndex(name, ":"); idx >= 0 {
		// SSH format like git@github.com:org/repo - get part after last /
		afterColon := name[idx+1:]
		if _, after, ok := strings.CutLast(afterColon, "/"); ok {
			name = after
		} else {
			name = afterColon
		}
	}

	// If we ended up with empty string, use the identity as-is
	if name == "" {
		return identity
	}
	return name
}

// GetOrCreateCommitByRepoAndSHA finds or creates a commit.
func (db *DB) GetOrCreateCommitByRepoAndSHA(repoID int64, sha, author, subject string, timestamp time.Time) (int64, error) {
	return pullOne(db, false, func(ctx context.Context, s *pullSession) (int64, error) {
		id, _, err := s.getOrCreateCommitByRepoAndSHA(ctx, repoID, sha, author, subject, timestamp)
		return id, err
	})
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

// nullStr returns nil if s is empty, otherwise returns s
func nullStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// nullTimeStr formats a time pointer or returns nil
func nullTimeStr(t *time.Time) any {
	if t == nil {
		return nil
	}
	return t.Format(time.RFC3339Nano)
}
