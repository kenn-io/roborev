package storage

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json/v2"
	"fmt"
	"time"
	"uuid"

	"modernc.org/sqlite"

	"go.kenn.io/roborev/internal/config"
)

const namedSyncMode = "named"

// EnableSyncTargets runs once before any producers start. Only repository
// lists enter SQLite. A later single-URL worker must confirm a full upload.
func (db *DB) EnableSyncTargets(ctx context.Context, cfg config.SyncConfig) error {
	if err := cfg.ValidateTargets(); err != nil {
		return err
	}
	targets, err := json.Marshal(cfg.Targets)
	if err != nil {
		return err
	}
	if err := setSyncState(ctx, db, SyncStateSyncTargetID, namedSyncMode); err != nil {
		return err
	}
	db.syncTargets = string(targets)
	return nil
}

// Resolve inside the INSERT so a concurrent identity change can never
// separate the binding from the repository snapshot at enqueue.
const enqueueTargetSQL = `(SELECT roborev_sync_target(?, identity, identity_source) FROM repos WHERE id = ?)`

func sqlSyncTarget(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
	rules, _ := args[0].(string)
	identity, _ := args[1].(string)
	if rules == "" || identity == "" {
		return nil, nil
	}
	var cfg config.SyncConfig
	if err := json.Unmarshal([]byte(rules), &cfg.Targets); err != nil {
		return nil, err
	}
	return nullString(cfg.TargetFor(identity, fmt.Sprint(args[2]))), nil
}

// The shared legacy and named attempt revision includes same-second changes.
// Prompt retention must never invalidate a job acknowledgment.
const jobRevisionSQL = `json_array(
 j.updated_at, j.token_usage, j.status, j.session_id, j.agent_invoked,
 j.agent, j.model, j.provider, j.error, j.started_at, j.finished_at,
 j.enqueued_at, j.source_machine_id, j.rubric_sha256)`

const reviewRevisionSQL = `json_array(
 r.updated_at, r.closed, r.updated_by_machine_id, j.enqueued_at, j.source_machine_id)`

// Responses are immutable. Their UUID alone identifies the revision.
const responseRevisionSQL = `r.uuid`

const jobAckSQL = `SELECT 1 FROM sync_target_acks a WHERE a.target = j.sync_target
	AND a.record_type = 'job' AND a.record_uuid = j.uuid`

const jobAcknowledgedSQL = `EXISTS (` + jobAckSQL + ` AND a.revision = ` + jobRevisionSQL + `)`

// A database previously used by this target must receive its own latest
// revision. A new database inherits the any-database baseline, avoiding backfill.
const currentJobAcknowledgedSQL = `EXISTS (` + jobAckSQL + ` AND a.revision = ` + jobRevisionSQL + `
 AND (a.database_id = ?4 OR NOT EXISTS (` + jobAckSQL + ` AND a.database_id = ?4)))`

const currentReviewAcknowledgedSQL = `EXISTS (SELECT 1 FROM sync_target_acks a
 WHERE a.target = j.sync_target AND a.record_type = 'review' AND a.record_uuid = r.uuid
 AND a.revision = ` + reviewRevisionSQL + ` AND (a.database_id = ?4 OR NOT EXISTS
 (SELECT 1 FROM sync_target_acks prior WHERE prior.target = j.sync_target
 AND prior.database_id = ?4 AND prior.record_type = 'review' AND prior.record_uuid = r.uuid)))`

const eligibleReviewSQL = `r.uuid IS NOT NULL AND (r.structured_output IS NOT NULL
	OR j.job_type NOT IN ('review','range','dirty','synthesis','compact','goal_review'))`

const pendingResponseSQL = `r.uuid IS NOT NULL AND r.source_machine_id = ?3
	AND NOT EXISTS (SELECT 1 FROM sync_target_acks a WHERE a.target = j.sync_target
	AND a.record_type = 'response' AND a.record_uuid = r.uuid)`

// Resolve each current repo once per query, before LIMIT and before sending
// any metadata. A missing or reassigned route leaves the binding dormant.
const targetRoutesSQL = `WITH routes AS MATERIALIZED (
	SELECT id, roborev_sync_target(?1, identity, identity_source) AS target FROM repos
 WHERE id IN (SELECT DISTINCT repo_id FROM review_jobs
 WHERE sync_target IS NOT NULL AND (?2 = '' OR sync_target = ?2))
)`

const (
	activeRouteSQL  = `j.sync_target = ?2 AND j.repo_id IN (SELECT id FROM routes WHERE target = ?2)`
	dormantRouteSQL = `j.sync_target IS NOT NULL AND j.sync_target IS NOT
	(SELECT target FROM routes WHERE id = j.repo_id)`
)

const targetResumeSQL = `(SELECT parent.uuid FROM review_jobs parent
	JOIN routes ON routes.id = parent.repo_id AND routes.target = parent.sync_target
	WHERE parent.uuid = j.resume_source_job_uuid AND parent.sync_target = j.sync_target
	AND parent.source_machine_id = j.source_machine_id AND COALESCE(parent.source, '') != '` + JobSourceScheduled + `')`

// A replacement receives only pending revisions. Select a previously sent
// parent in the same batch scan only if a pending child needs it for its FK.
const targetJobPendingSQL = `(NOT ` + currentJobAcknowledgedSQL + ` OR (
	NOT EXISTS (` + jobAckSQL + ` AND a.database_id = ?4)
	AND (EXISTS (SELECT 1 FROM reviews r WHERE r.job_id = j.id AND ` + eligibleReviewSQL + `
		AND NOT ` + currentReviewAcknowledgedSQL + `)
	OR EXISTS (SELECT 1 FROM responses r WHERE r.job_id = j.id AND ` + pendingResponseSQL + `))))`

// Repair attempt metadata only for reviews already sent to this database.
// A parent required by a new comment must not replay an unchanged review.
const targetReviewPendingSQL = eligibleReviewSQL + ` AND (NOT ` + currentReviewAcknowledgedSQL + `
	OR EXISTS (SELECT 1 FROM sync_target_acks ja JOIN sync_target_acks ra
		ON ra.target = ja.target AND ra.database_id = ja.database_id
		WHERE ja.target = j.sync_target AND ja.database_id = ?4
		AND ja.record_type = 'job' AND ja.record_uuid = j.uuid
		AND ra.record_type = 'review' AND ra.record_uuid = r.uuid AND ja.acked_at > ra.acked_at))`

const targetChildSQL = ` JOIN review_jobs j ON r.job_id = j.id
	WHERE j.source_machine_id = ?3 AND j.uuid IS NOT NULL AND ` + activeRouteSQL + `
	AND EXISTS (` + jobAckSQL + ` AND a.database_id = ?4 AND a.revision = ` + jobRevisionSQL + `)`

func (db *DB) syncJobs(ctx context.Context, target, databaseID string, machineID uuid.UUID, after int64, limit int) ([]SyncableJob, error) {
	if target == "" {
		return db.jobsToSync(machineID, after, limit)
	}
	return scanSyncJobs(db.QueryContext(ctx, targetRoutesSQL+syncJobColumns(targetResumeSQL)+", "+
		jobRevisionSQL+syncJobFrom+`
		AND j.source_machine_id = ?3 AND `+activeRouteSQL+`
		AND j.id > ?5 AND `+targetJobPendingSQL+`
		ORDER BY j.id LIMIT ?6`, db.syncTargets, target, machineID, databaseID, after, limit))
}

func (db *DB) syncReviews(ctx context.Context, target, databaseID string, machineID uuid.UUID, after, through int64, limit int) ([]SyncableReview, error) {
	if target == "" {
		return db.reviewsToSync(machineID, after, through, limit)
	}
	return scanSyncReviews(db.QueryContext(ctx, targetRoutesSQL+syncReviewColumns+currentReviewAcknowledgedSQL+", "+
		reviewRevisionSQL+" FROM reviews r"+targetChildSQL+`
		AND r.job_id > ?5 AND r.job_id <= ?6 AND `+targetReviewPendingSQL+`
		ORDER BY r.job_id LIMIT ?7`, db.syncTargets, target, machineID, databaseID, after, through, limit))
}

func (db *DB) syncResponses(ctx context.Context, target, databaseID string, machineID uuid.UUID, after int64, limit int) ([]SyncableResponse, error) {
	if target == "" {
		return db.commentsToSync(machineID, after, limit)
	}
	return scanSyncResponses(db.QueryContext(ctx, targetRoutesSQL+syncResponseColumns+", "+
		responseRevisionSQL+" FROM responses r"+targetChildSQL+`
		AND r.id > ?5 AND `+pendingResponseSQL+`
		ORDER BY r.id LIMIT ?6`, db.syncTargets, target, machineID, databaseID, after, limit))
}

type targetAck struct {
	id       uuid.UUID
	revision string
}

func (db *DB) acknowledgeTarget(ctx context.Context, target, databaseID, kind string, records []targetAck) error {
	if len(records) == 0 {
		return nil
	}
	var from, id, revision string
	switch kind {
	case "job":
		from, id, revision = "review_jobs j", "j.uuid", jobRevisionSQL
	case "review":
		from, id, revision = "reviews r JOIN review_jobs j ON j.id=r.job_id", "r.uuid", reviewRevisionSQL
	case "response":
		from, id, revision = "responses r JOIN review_jobs j ON j.id=r.job_id", "r.uuid", responseRevisionSQL
	default:
		return fmt.Errorf("unknown sync record type %q", kind)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	stmt, err := tx.PrepareContext(ctx, `INSERT INTO sync_target_acks
		(target, database_id, record_type, record_uuid, revision, acked_at)
		SELECT ?1, ?2, ?3, ?4, ?5, ?6 FROM `+from+`
		WHERE j.sync_target = ?1 AND `+id+` = ?4 AND `+revision+` = ?5
		ON CONFLICT(target, database_id, record_type, record_uuid) DO UPDATE
		SET revision = excluded.revision, acked_at = excluded.acked_at`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	now := preciseTimestampAt(time.Now())
	for _, record := range records {
		if _, err := stmt.ExecContext(ctx, target, databaseID, kind, record.id, record.revision, now); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// deleteTargetAcks drops the acks of records about to be deleted for good: the
// reviews of the jobs matching jobWhere (a condition on review_jobs j that may
// use ?1), and with wholeJobs the jobs, their archived reviews and their
// comments too. Archiving alone keeps a review's acks: restoring it reuses its
// UUID. Acks have no
// foreign key. An ack's target is always its job's sync_target, which never
// changes, so each lookup uses the ack's primary key.
func deleteTargetAcks(ctx context.Context, exec func(context.Context, string, ...any) (sql.Result, error), jobWhere string, wholeJobs bool, args ...any) error {
	records := []string{`SELECT j.sync_target, 'review', r.uuid FROM reviews r JOIN review_jobs j ON j.id = r.job_id`}
	if wholeJobs {
		records = append(records, `SELECT j.sync_target, 'job', j.uuid FROM review_jobs j`,
			`SELECT j.sync_target, 'review', r.uuid FROM legacy_reviews r JOIN review_jobs j ON j.id = r.job_id`,
			`SELECT j.sync_target, 'response', r.uuid FROM responses r JOIN review_jobs j ON j.id = r.job_id`)
	}
	for _, from := range records {
		if _, err := exec(ctx, `DELETE FROM sync_target_acks WHERE (target, record_type, record_uuid) IN (`+from+` WHERE `+jobWhere+`)`, args...); err != nil {
			return err
		}
	}
	return nil
}

// PendingSync counts eligible records without reading or decompressing prompts.
// An empty target counts dormant records across removed or reassigned routes.
func (db *DB) PendingSync(ctx context.Context, machineID uuid.UUID, target string, limit int) (jobs, reviews, comments int, err error) {
	route := activeRouteSQL
	if target == "" {
		route = dormantRouteSQL
	}
	// Child counts include work waiting for a replacement to receive its parent.
	base := " AND j.source_machine_id = ?3 AND " + route
	child := " JOIN review_jobs j ON r.job_id = j.id WHERE j.uuid IS NOT NULL AND COALESCE(j.source, '') != '" + JobSourceScheduled + "'" + base + " AND "
	query := targetRoutesSQL + ` SELECT
		(SELECT count(*) FROM (SELECT 1 ` + syncJobFrom + base + ` AND NOT ` + currentJobAcknowledgedSQL + ` LIMIT ?5)),
		(SELECT count(*) FROM (SELECT 1 FROM reviews r` + child + targetReviewPendingSQL + ` LIMIT ?5)),
		(SELECT count(*) FROM (SELECT 1 FROM responses r` + child + pendingResponseSQL + ` LIMIT ?5))`
	id, err := getSyncState(ctx, db, targetStateKey(target))
	if err != nil {
		return 0, 0, 0, err
	}
	err = db.QueryRowContext(ctx, query, db.syncTargets, target, machineID, id, limit).Scan(&jobs, &reviews, &comments)
	return
}

// DormantSyncCount also covers a daemon started with the last target removed.
func (db *DB) DormantSyncCount(ctx context.Context) (int, error) {
	mode, err := getSyncState(ctx, db, SyncStateSyncTargetID)
	if err != nil || mode != namedSyncMode {
		return 0, err
	}
	machineID, err := db.GetMachineID()
	if err != nil {
		return 0, err
	}
	jobs, reviews, comments, err := db.PendingSync(ctx, machineID, "", -1)
	return jobs + reviews + comments, err
}

func targetStateKey(name string) string {
	if name == "" {
		return SyncStateSyncTargetID
	}
	return "sync_target." + name + ".database_id"
}
