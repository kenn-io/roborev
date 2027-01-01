package storage

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"
	"uuid"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/git"
)

// SQLite schema changes are numbered migrations recorded in
// schema_migrations. Rules:
//
//   - Append a new migration with the next version. Never edit, renumber,
//     or remove a migration that has reached main; fix mistakes with a new
//     migration.
//   - A migration is recorded only after it finishes, so an interrupted
//     migration runs again on the next start. Write it to be safe to rerun.
//   - A migration may manage its own transactions, for example to work in
//     batches or to run VACUUM, which SQLite does not allow in a transaction.
//
// The steps Open runs after the migrations are not numbered:
// the data steps. Job and repository ID preservation run on every
// start. Historical review conversion, restoration, and verdict backfill run
// on each start until they complete once.

// schemaMigration is one numbered step of the SQLite schema.
type schemaMigration struct {
	version int
	name    string
	apply   func(ctx context.Context, db *DB) error
}

// SchemaMigrations lists every SQLite schema migration in version order.
var SchemaMigrations = []schemaMigration{
	{1, "baseline", migrateBaseline},
	{2, "compress job content", migrateJobContent},
	{3, "CI panel retirement reasons", migrateCIPanelRetireReason},
	{4, "CI panel PR head index", migrateCIPanelPRHeadIndex},
	{5, "token cost started-at index", migrateTokenCostStartedIndex},
	{6, "summary repo window index", migrateSummaryRepoWindowIndex},
	{7, "review export completion index", migrateReviewExportCompletedIndex},
	{8, "search change log", migrateSearchChanges},
	{9, "cost aggregate index", migrateCostAggregateIndex},
	{10, "open failed reviews index", migrateOpenFailedReviewsIndex},
	{11, "CI panel run index", migrateCIPanelRunIndex},
	{12, "queue list position indexes", migrateQueueListPositionIndexes},
	{13, "queue stats closed state", migrateQueueStatsClosedState},
	{14, "sync pending indexes", migrateSyncPendingIndexes},
	{15, "local review invocation reports", migrateReviewInvocations},
	{16, "token cost lookup state", migrateTokenCostLookups},
	{17, "supplied panel enqueue receipts", migratePanelEnqueueRequests},
	{18, "session CLI provenance", migrateSessionCLI},
	{19, "CI default-branch commit reviews", migrateCIBranchReviews},
	{20, "CI checker log label", migrateCheckLogLabel},
	{21, "normalize unknown synced job origins", migrateUnknownSyncedJobOrigins},
	{22, "allow pulled automatic design jobs", migrateAutoDesignLookupIndexes},
	{23, "repository identity source", migrateRepoIdentitySource},
	{24, "resume token cost lookups", migrateResumeTokenCostLookups},
	{25, "rubric digest", migrateRubricDigest},
	{26, "job sort keys", MigrateJobSortKeys},
	{27, "local kata publication state", migrateKataPublication},
	{28, "pending experiment assignments index", migratePendingExperimentAssignmentsIndex},
	{29, "CI metrics export posted index", migrateCIPanelPostedIndex},
	{30, "dropped attempt cost coverage", migrateDroppedAttemptCost},
	{31, "restore missing lookup indexes", migrateMissingLookupIndexes},
	{32, "review close timestamps", migrateReviewCloseTimestamps},
	{33, "cross-machine sync push indexes", migrateCrossMachineSyncPushIndexes},
	{34, "local rebase sync preservation", migrateLocalRebaseMarker},
}

func migrateLocalRebaseMarker(ctx context.Context, db *DB) error {
	exists, err := hasColumn(ctx, db, "review_jobs", "remapped_locally")
	if err != nil {
		return err
	}
	if !exists {
		if _, err := db.ExecContext(ctx, "ALTER TABLE review_jobs ADD COLUMN remapped_locally INTEGER NOT NULL DEFAULT 0"); err != nil {
			return err
		}
	}
	return nil
}

func migrateCrossMachineSyncPushIndexes(ctx context.Context, db *DB) error {
	_, err := db.ExecContext(ctx, `
		DROP INDEX IF EXISTS idx_review_jobs_sync_pending;
		CREATE INDEX idx_review_jobs_sync_pending ON review_jobs(id)
		WHERE status IN ('done', 'failed', 'canceled', 'skipped', 'applied', 'rebased')
		  AND uuid IS NOT NULL
		  AND source_machine_id IS NOT NULL
		  AND (synced_at IS NULL OR `+SqliteNormalizedTimestampExpr("updated_at")+` > `+SqliteNormalizedTimestampExpr("synced_at")+`);
		CREATE INDEX IF NOT EXISTS idx_responses_sync_pending ON responses(id)
		WHERE uuid IS NOT NULL
		  AND source_machine_id IS NOT NULL
		  AND synced_at IS NULL;
		DROP INDEX IF EXISTS idx_experiment_assignments_sync_pending;
		CREATE INDEX idx_experiment_assignments_sync_pending
		ON experiment_assignments(assigned_at, review_unit_kind, review_unit_uuid, experiment_id)
		WHERE synced_at IS NULL;
		CREATE INDEX IF NOT EXISTS idx_experiment_definitions_sync_pending
		ON experiment_definitions(experiment_id)
		WHERE synced_at IS NULL;
	`)
	return err
}

func migrateReviewCloseTimestamps(ctx context.Context, db *DB) error {
	for _, col := range []string{"closed_updated_at", "closed_updated_by_machine_id"} {
		exists, err := hasColumn(ctx, db, "reviews", col)
		if err != nil {
			return err
		}
		if !exists {
			if _, err := db.ExecContext(ctx, "ALTER TABLE reviews ADD COLUMN "+col+" TEXT"); err != nil {
				return err
			}
		}
	}
	var hasLegacyReviews bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = 'legacy_reviews')`).Scan(&hasLegacyReviews); err != nil {
		return err
	}
	if hasLegacyReviews {
		for _, col := range []string{"closed_updated_at", "closed_updated_by_machine_id"} {
			exists, err := hasColumn(ctx, db, "legacy_reviews", col)
			if err != nil {
				return err
			}
			if !exists {
				if _, err := db.ExecContext(ctx, "ALTER TABLE legacy_reviews ADD COLUMN "+col+" TEXT"); err != nil {
					return err
				}
			}
		}
	}
	// Backfill every pre-upgrade review so pre-upgrade reopens (including
	// already-synced owner reopens) retain their causal timestamp against older
	// cached closes. For reviews whose latest update was a resolved legacy
	// conversion (including automatic conversions where UPDATE ran up to 1s
	// after INSERT into legacy_reviews) and whose closed flag did not change,
	// restore the pre-conversion close timestamp and writer instead of letting
	// the conversion timestamp beat a real offline edit.
	closeAtExpr := `COALESCE(updated_at, created_at)`
	closeByExpr := `updated_by_machine_id`
	if hasLegacyReviews {
		hasArchiveClosed, err := hasColumn(ctx, db, "legacy_reviews", "closed")
		if err != nil {
			return err
		}
		convWindow := SqliteNormalizedTimestampExpr("reviews.updated_at") + ` <= datetime(` + SqliteZonedTimestampExpr("l.resolved_at") + `, '+1 second')`
		if hasArchiveClosed {
			closeAtExpr = `COALESCE(
				(SELECT CASE
				          WHEN reviews.closed != 0 THEN COALESCE(l.updated_at, reviews.created_at)
				          ELSE reviews.created_at
				        END
				 FROM legacy_reviews l
				 WHERE l.uuid = reviews.uuid
				   AND l.resolved_at IS NOT NULL
				   AND reviews.closed = l.closed
				   AND ` + convWindow + `
				 ORDER BY l.archive_id DESC
				 LIMIT 1),
				COALESCE(updated_at, created_at)
			)`
			closeByExpr = `COALESCE(
				(SELECT COALESCE(l.updated_by_machine_id, reviews.updated_by_machine_id)
				 FROM legacy_reviews l
				 WHERE l.uuid = reviews.uuid
				   AND l.resolved_at IS NOT NULL
				   AND reviews.closed = l.closed
				   AND ` + convWindow + `
				 ORDER BY l.archive_id DESC
				 LIMIT 1),
				updated_by_machine_id
			)`
		} else {
			closeAtExpr = `CASE
				WHEN closed = 0 AND EXISTS (
					SELECT 1 FROM legacy_reviews l
					WHERE l.uuid = reviews.uuid
					  AND l.resolved_at IS NOT NULL
					  AND ` + convWindow + `
				)
				THEN created_at
				ELSE COALESCE(updated_at, created_at)
			END`
		}
	}
	_, err := db.ExecContext(ctx, `
		UPDATE reviews
		SET closed_updated_at = `+closeAtExpr+`,
		    closed_updated_by_machine_id = `+closeByExpr+`
		WHERE closed_updated_at IS NULL
	`)
	return err
}

func migrateMissingLookupIndexes(ctx context.Context, db *DB) error {
	// Interrupted setup or a table rebuild could leave these columns unindexed.
	_, err := db.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS idx_responses_job_id ON responses(job_id);
		CREATE INDEX IF NOT EXISTS idx_review_jobs_patch_id ON review_jobs(patch_id);
		CREATE INDEX IF NOT EXISTS idx_reviews_verdict_bool ON reviews(verdict_bool)`)
	return err
}

func migratePendingExperimentAssignmentsIndex(ctx context.Context, db *DB) error {
	// The columns after source_machine_id match the push query's ORDER BY.
	_, err := db.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS idx_experiment_assignments_sync_pending
		ON experiment_assignments(source_machine_id, assigned_at, review_unit_kind, review_unit_uuid, experiment_id)
		WHERE synced_at IS NULL`)
	return err
}

func migrateDroppedAttemptCost(ctx context.Context, db *DB) error {
	exists, err := hasColumn(ctx, db, "review_jobs", "attempt_dropped")
	if err != nil {
		return err
	}
	if !exists {
		if _, err := db.ExecContext(ctx, "ALTER TABLE review_jobs ADD COLUMN attempt_dropped INTEGER NOT NULL DEFAULT 0"); err != nil {
			return err
		}
	}
	_, err = db.ExecContext(ctx, `DROP INDEX IF EXISTS idx_review_jobs_cost;
		CREATE INDEX idx_review_jobs_cost
		ON review_jobs(repo_id, branch, CASE WHEN attempt_dropped = 1 OR started_at IS NOT NULL AND finished_at IS NOT NULL AND status IN ('done','applied','rebased','failed','canceled','skipped') AND (agent_invoked = 1 OR (json_valid(token_usage) AND (json_extract(token_usage, '$.has_cost') OR json_extract(token_usage, '$.total_output_tokens') > 0 OR json_extract(token_usage, '$.peak_context_tokens') > 0 OR json_extract(token_usage, '$.cache_creation_tokens') > 0 OR json_extract(token_usage, '$.cost_usd') > 0))) THEN 1 ELSE 0 END,
			CASE WHEN started_at IS NOT NULL AND finished_at IS NOT NULL AND status IN ('done','applied','rebased','failed','canceled','skipped') AND (agent_invoked = 1 OR (json_valid(token_usage) AND (json_extract(token_usage, '$.has_cost') OR json_extract(token_usage, '$.total_output_tokens') > 0 OR json_extract(token_usage, '$.peak_context_tokens') > 0 OR json_extract(token_usage, '$.cache_creation_tokens') > 0 OR json_extract(token_usage, '$.cost_usd') > 0))) AND attempt_dropped = 0 AND json_valid(token_usage) AND COALESCE(json_extract(token_usage, '$.has_cost'), 0) AND json_extract(token_usage, '$.cost_usd') IS NOT NULL AND COALESCE(json_extract(token_usage, '$.expected_provider_sessions'), 0) <= COALESCE(json_array_length(token_usage, '$.provider_session_ids'), 0) THEN 1 ELSE 0 END,
			CASE WHEN started_at IS NOT NULL AND finished_at IS NOT NULL AND status IN ('done','applied','rebased','failed','canceled','skipped') AND (agent_invoked = 1 OR (json_valid(token_usage) AND (json_extract(token_usage, '$.has_cost') OR json_extract(token_usage, '$.total_output_tokens') > 0 OR json_extract(token_usage, '$.peak_context_tokens') > 0 OR json_extract(token_usage, '$.cache_creation_tokens') > 0 OR json_extract(token_usage, '$.cost_usd') > 0))) AND json_valid(token_usage) AND COALESCE(json_extract(token_usage, '$.has_cost'), 0) AND json_extract(token_usage, '$.cost_usd') IS NOT NULL THEN json_extract(token_usage, '$.cost_usd') ELSE 0 END, git_ref, job_type
		)`)
	return err
}

func migrateResumeTokenCostLookups(ctx context.Context, db *DB) error {
	_, err := db.ExecContext(ctx, `UPDATE token_cost_lookups SET next_check_at = ?`, FormatSQLiteTimestamp(time.Now()))
	return err
}

func migrateRepoIdentitySource(ctx context.Context, db *DB) error {
	exists, err := hasColumn(ctx, db, "repos", "identity_source")
	if err != nil {
		return err
	}
	if !exists {
		if _, err := db.ExecContext(ctx, `ALTER TABLE repos ADD COLUMN identity_source TEXT NOT NULL DEFAULT ''`); err != nil {
			return err
		}
	}
	rows, err := db.QueryContext(ctx, `SELECT root_path, identity FROM repos WHERE identity_source = '' AND identity != ''`)
	if err != nil {
		return err
	}
	var repos []struct{ path, identity string }
	for rows.Next() {
		var repo struct{ path, identity string }
		if err := rows.Scan(&repo.path, &repo.identity); err != nil {
			_ = rows.Close()
			return err
		}
		repos = append(repos, repo)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, repo := range repos {
		identity, source := config.ResolveRepoIdentitySource(repo.path, func(path, name string) string {
			return git.GetRemoteURLCtx(ctx, path, name)
		})
		if err := ctx.Err(); err != nil {
			return err
		}
		if source != "" && (identity == repo.identity || (source == "remote" && config.TrackedIdentityMatches(repo.identity, identity))) {
			if _, err := db.ExecContext(ctx, `UPDATE repos SET identity_source = ? WHERE root_path = ? AND identity = ? AND identity_source = ''`, source, repo.path, repo.identity); err != nil {
				return err
			}
		}
	}
	return nil
}

func migrateAutoDesignLookupIndexes(ctx context.Context, db *DB) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	_, err = tx.ExecContext(ctx, `DROP INDEX IF EXISTS idx_review_jobs_auto_design_dedup;
		DROP INDEX IF EXISTS idx_review_jobs_auto_design_dedup_ref;
		CREATE INDEX idx_review_jobs_auto_design_dedup ON review_jobs(repo_id, commit_id, review_type) WHERE source = 'auto_design';
		CREATE INDEX idx_review_jobs_auto_design_dedup_ref ON review_jobs(repo_id, git_ref, review_type) WHERE source = 'auto_design'`)
	if err != nil {
		return err
	}
	return tx.Commit()
}

// preserveUnknownSyncedJobOrigins runs before the frozen baseline, which
// stamps every NULL origin with the local machine. Synced jobs with a NULL
// origin came from a machine this database cannot name, so mark them with the
// empty string, which the baseline's session-history seed also skips.
// Migration 21 converts the marker to the nil UUID.
func preserveUnknownSyncedJobOrigins(ctx context.Context, db *DB) error {
	for _, column := range []string{"source_machine_id", "synced_at"} {
		exists, err := hasColumn(ctx, db, "review_jobs", column)
		if err != nil || !exists {
			return err
		}
	}
	_, err := db.ExecContext(ctx, `UPDATE review_jobs SET source_machine_id = '' WHERE source_machine_id IS NULL AND synced_at IS NOT NULL`)
	return err
}

// migrateUnknownSyncedJobOrigins stores the empty marker on synced jobs as the
// nil UUID that pulled jobs and review uploads already use. Unsynced empty
// origins belong to this machine. It leaves reviews.updated_at alone because
// sync orders review edits by it. Jobs an older baseline stamped with the
// local machine cannot be told apart from local jobs.
func migrateUnknownSyncedJobOrigins(ctx context.Context, db *DB) error {
	machineID, err := db.GetMachineID()
	if err != nil {
		return err
	}
	if _, err := db.ExecContext(ctx, `UPDATE review_jobs SET source_machine_id = ?
		WHERE source_machine_id = '' AND synced_at IS NULL`, machineID); err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, `UPDATE review_jobs SET source_machine_id = ?
		WHERE source_machine_id = '' AND synced_at IS NOT NULL`, uuid.Nil().String())
	return err
}

func migrateCheckLogLabel(ctx context.Context, db *DB) error {
	exists, err := hasColumn(ctx, db, "review_jobs", "check_log_label")
	if err != nil || exists {
		return err
	}
	_, err = db.ExecContext(ctx, `ALTER TABLE review_jobs ADD COLUMN check_log_label TEXT`)
	return err
}

func migrateSessionCLI(ctx context.Context, db *DB) error {
	exists, err := hasColumn(ctx, db, "review_jobs", "session_cli")
	if err != nil || exists {
		return err
	}
	_, err = db.ExecContext(ctx, `ALTER TABLE review_jobs ADD COLUMN session_cli TEXT`)
	return err
}

func migrateSyncPendingIndexes(ctx context.Context, db *DB) error {
	exists, err := hasColumn(ctx, db, "reviews", "job_synced_at")
	if err != nil {
		return err
	}
	if !exists {
		if _, err := db.ExecContext(ctx, `ALTER TABLE reviews ADD COLUMN job_synced_at TEXT`); err != nil {
			return err
		}
	}
	// Unsynced reviews are already pending; mirroring their jobs would add
	// review writes to the first push. Remote jobs stay out after repeated pulls.
	_, err = db.ExecContext(ctx, `
		UPDATE reviews SET job_synced_at = (SELECT synced_at FROM review_jobs
			WHERE id = reviews.job_id AND source_machine_id = (SELECT value FROM sync_state WHERE key = 'machine_id'))
			WHERE synced_at IS NOT NULL;
		CREATE TRIGGER IF NOT EXISTS review_job_synced_update AFTER UPDATE OF synced_at ON review_jobs BEGIN
			UPDATE reviews SET job_synced_at = CASE WHEN NEW.source_machine_id = (SELECT value FROM sync_state WHERE key = 'machine_id')
				THEN NEW.synced_at END WHERE job_id = NEW.id AND synced_at IS NOT NULL;
		END;
		CREATE INDEX IF NOT EXISTS idx_review_jobs_sync_pending ON review_jobs(source_machine_id, id) WHERE status IN ('done', 'failed', 'canceled', 'skipped', 'applied', 'rebased') AND uuid IS NOT NULL
		AND (synced_at IS NULL OR `+SqliteNormalizedTimestampExpr("updated_at")+` > `+SqliteNormalizedTimestampExpr("synced_at")+`);
		CREATE INDEX IF NOT EXISTS idx_reviews_sync_pending ON reviews(job_id) WHERE uuid IS NOT NULL
		AND (synced_at IS NULL OR replace(rtrim(job_synced_at, 'Z'), ' ', 'T') > replace(rtrim(synced_at, 'Z'), ' ', 'T'));
	`)
	return err
}

func migrateQueueStatsClosedState(ctx context.Context, db *DB) error {
	_, err := db.ExecContext(ctx, `DROP INDEX IF EXISTS idx_review_jobs_queue_stats;
		CREATE INDEX idx_review_jobs_queue_stats ON review_jobs(status, repo_id, job_type, source, panel_role, review_closed)`)
	return err
}

// migrateQueueListPositionIndexes's triggers keep review_jobs.review_closed equal to the job's reviews.closed.
func migrateQueueListPositionIndexes(ctx context.Context, db *DB) error {
	if _, err := db.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS idx_review_jobs_branch_position
		ON review_jobs(branch, `+SqliteNormalizedTimestampExpr("enqueued_at")+` DESC, id DESC)`); err != nil {
		return err
	}
	exists, err := hasColumn(ctx, db, "review_jobs", "review_closed")
	if err != nil {
		return err
	}
	if !exists {
		if _, err := db.ExecContext(ctx, `ALTER TABLE review_jobs ADD COLUMN review_closed INTEGER NOT NULL DEFAULT 0`); err != nil {
			return err
		}
	}
	_, err = db.ExecContext(ctx, `
		UPDATE review_jobs SET review_closed = 1 WHERE id IN (SELECT job_id FROM reviews WHERE closed = 1);
		CREATE TRIGGER IF NOT EXISTS review_closed_insert AFTER INSERT ON reviews BEGIN
			UPDATE review_jobs SET review_closed = NEW.closed WHERE id = NEW.job_id AND review_closed <> NEW.closed;
		END;
		CREATE TRIGGER IF NOT EXISTS review_closed_update AFTER UPDATE OF closed ON reviews BEGIN
			UPDATE review_jobs SET review_closed = NEW.closed WHERE id = NEW.job_id AND review_closed <> NEW.closed;
		END;
		CREATE TRIGGER IF NOT EXISTS review_closed_delete AFTER DELETE ON reviews BEGIN
			UPDATE review_jobs SET review_closed = 0 WHERE id = OLD.job_id AND review_closed <> 0;
		END;
		CREATE INDEX IF NOT EXISTS idx_review_jobs_closed_position
		ON review_jobs(`+SqliteNormalizedTimestampExpr("enqueued_at")+` DESC, id DESC) WHERE review_closed = 1;
	`)
	return err
}

func migrateCostAggregateIndex(ctx context.Context, db *DB) error {
	_, err := db.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS idx_review_jobs_cost
		ON review_jobs(repo_id, branch, CASE WHEN started_at IS NOT NULL AND finished_at IS NOT NULL AND status IN ('done','applied','rebased','failed','canceled','skipped') AND (agent_invoked = 1 OR (json_valid(token_usage) AND (json_extract(token_usage, '$.has_cost') OR json_extract(token_usage, '$.total_output_tokens') > 0 OR json_extract(token_usage, '$.peak_context_tokens') > 0 OR json_extract(token_usage, '$.cache_creation_tokens') > 0 OR json_extract(token_usage, '$.cost_usd') > 0))) THEN 1 ELSE 0 END,
			CASE WHEN started_at IS NOT NULL AND finished_at IS NOT NULL AND status IN ('done','applied','rebased','failed','canceled','skipped') AND (agent_invoked = 1 OR (json_valid(token_usage) AND (json_extract(token_usage, '$.has_cost') OR json_extract(token_usage, '$.total_output_tokens') > 0 OR json_extract(token_usage, '$.peak_context_tokens') > 0 OR json_extract(token_usage, '$.cache_creation_tokens') > 0 OR json_extract(token_usage, '$.cost_usd') > 0))) AND json_valid(token_usage) AND COALESCE(json_extract(token_usage, '$.has_cost'), 0) AND json_extract(token_usage, '$.cost_usd') IS NOT NULL AND COALESCE(json_extract(token_usage, '$.expected_provider_sessions'), 0) <= COALESCE(json_array_length(token_usage, '$.provider_session_ids'), 0) THEN 1 ELSE 0 END,
			CASE WHEN started_at IS NOT NULL AND finished_at IS NOT NULL AND status IN ('done','applied','rebased','failed','canceled','skipped') AND (agent_invoked = 1 OR (json_valid(token_usage) AND (json_extract(token_usage, '$.has_cost') OR json_extract(token_usage, '$.total_output_tokens') > 0 OR json_extract(token_usage, '$.peak_context_tokens') > 0 OR json_extract(token_usage, '$.cache_creation_tokens') > 0 OR json_extract(token_usage, '$.cost_usd') > 0))) AND json_valid(token_usage) AND COALESCE(json_extract(token_usage, '$.has_cost'), 0) AND json_extract(token_usage, '$.cost_usd') IS NOT NULL THEN json_extract(token_usage, '$.cost_usd') ELSE 0 END
		)`)
	return err
}

// ErrSchemaTooNew reports a database written by a newer roborev release.
var ErrSchemaTooNew = errors.New("database schema is newer than this roborev release")

// migrateBaseline brings a database that predates numbered migrations to the
// schema of the release that introduced them. A new database takes the same
// path. Its steps check the current schema before each change, so it also
// accepts every older layout. It is frozen: later schema changes are new
// migrations, not edits to schema, migrate(), or the helpers migrate() calls.
func migrateBaseline(_ context.Context, db *DB) error {
	if _, err := db.Exec(schema); err != nil {
		return fmt.Errorf("initialize schema: %w", err)
	}
	return db.migrate()
}

// RunSchemaMigrations applies every migration newer than the database's
// recorded version, in order.
func (db *DB) RunSchemaMigrations(ctx context.Context, migrations []schemaMigration) error {
	if _, err := db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version INTEGER PRIMARY KEY,
		name TEXT NOT NULL,
		applied_at TEXT NOT NULL
	)`); err != nil {
		return fmt.Errorf("create schema_migrations: %w", err)
	}
	var current int
	if err := db.QueryRowContext(ctx,
		`SELECT COALESCE(MAX(version), 0) FROM schema_migrations`).Scan(&current); err != nil {
		return fmt.Errorf("read schema version: %w", err)
	}
	latest := migrations[len(migrations)-1].version
	if current > latest {
		return fmt.Errorf("%w: the database is at schema version %d and this release supports up to %d; upgrade roborev",
			ErrSchemaTooNew, current, latest)
	}
	for _, m := range migrations {
		if m.version <= current {
			continue
		}
		if m.version == 1 {
			if err := preserveUnknownSyncedJobOrigins(ctx, db); err != nil {
				return fmt.Errorf("preserve unknown synced job origins: %w", err)
			}
		}
		log.Printf("Database migration %d: %s", m.version, m.name)
		if err := m.apply(ctx, db); err != nil {
			return fmt.Errorf("migration %d (%s): %w", m.version, m.name, err)
		}
		if _, err := db.ExecContext(ctx,
			`INSERT INTO schema_migrations (version, name, applied_at) VALUES (?, ?, ?)`,
			m.version, m.name, time.Now().UTC().Format(time.RFC3339)); err != nil {
			return fmt.Errorf("record migration %d: %w", m.version, err)
		}
	}
	return nil
}

// migrateCIPanelRetireReason leaves historical retirement causes unspecified.
// CI panel state is local-only and is not replicated to PostgreSQL.
func migrateCIPanelRetireReason(ctx context.Context, db *DB) error {
	exists, err := hasColumn(ctx, db, "ci_pr_panels", "retire_reason")
	if err != nil || exists {
		return err
	}
	_, err = db.ExecContext(ctx, `ALTER TABLE ci_pr_panels ADD COLUMN retire_reason TEXT`)
	return err
}

func migrateOpenFailedReviewsIndex(ctx context.Context, db *DB) error {
	_, err := db.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS idx_reviews_open_failed
		ON reviews(job_id) WHERE closed = 0 AND verdict_bool = 0`)
	return err
}

func migrateCIPanelPRHeadIndex(ctx context.Context, db *DB) error {
	_, err := db.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS idx_ci_panels_pr_head
		ON ci_pr_panels(github_repo, pr_number, head_sha)`)
	return err
}

func migrateCIPanelRunIndex(ctx context.Context, db *DB) error {
	_, err := db.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS idx_ci_panels_panel_run
		ON ci_pr_panels(panel_run_uuid)`)
	return err
}

func migrateTokenCostStartedIndex(ctx context.Context, db *DB) error {
	// Token-cost queries must use the same normalized started-at expression.
	_, err := db.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS idx_review_jobs_source_started
		ON review_jobs(source_machine_id, `+SqliteNormalizedTimestampExpr("started_at")+`)`)
	return err
}

func migrateSummaryRepoWindowIndex(ctx context.Context, db *DB) error {
	_, err := db.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS idx_review_jobs_repo_enqueued
		ON review_jobs(repo_id, `+SqliteNormalizedTimestampExpr("enqueued_at")+`)`)
	return err
}

func migrateReviewExportCompletedIndex(ctx context.Context, db *DB) error {
	// Export's ORDER BY and cursor must use the same normalized expression.
	_, err := db.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS idx_reviews_export_completed
		ON reviews(`+SqliteNormalizedTimestampExpr("created_at")+`, uuid)`)
	return err
}

func migrateCIPanelPostedIndex(ctx context.Context, db *DB) error {
	// The CI metrics export's ORDER BY and cursor must use the same normalized
	// expression.
	_, err := db.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS idx_ci_panels_posted
		ON ci_pr_panels(`+SqliteNormalizedTimestampExpr("posted_at")+`, id) WHERE posted_at IS NOT NULL`)
	return err
}

// migrateSearchChanges records local search feed writes, including deletes.
func migrateSearchChanges(ctx context.Context, db *DB) error {
	_, err := db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS search_changes (
		seq INTEGER PRIMARY KEY AUTOINCREMENT, job_id INTEGER, repo_id INTEGER, commit_id INTEGER
	);
	CREATE INDEX IF NOT EXISTS idx_review_jobs_commit_id ON review_jobs(commit_id);
	CREATE TRIGGER IF NOT EXISTS search_reviews_insert AFTER INSERT ON reviews BEGIN
		INSERT INTO search_changes(job_id) VALUES (NEW.job_id);
	END;
	CREATE TRIGGER IF NOT EXISTS search_reviews_update AFTER UPDATE OF id, job_id, uuid, closed, output, structured_output, verdict_bool ON reviews BEGIN
		INSERT INTO search_changes(job_id) VALUES (NEW.job_id);
	END;
	CREATE TRIGGER IF NOT EXISTS search_reviews_delete AFTER DELETE ON reviews BEGIN
		INSERT INTO search_changes(job_id) VALUES (OLD.job_id);
	END;
	CREATE TRIGGER IF NOT EXISTS search_jobs_update AFTER UPDATE OF
		uuid, repo_id, branch, git_ref, commit_id, review_type, panel_role,
		panel_run_uuid, agent, finished_at, status, job_type ON review_jobs BEGIN
		INSERT INTO search_changes(job_id) VALUES (NEW.id);
	END;
	CREATE TRIGGER IF NOT EXISTS search_jobs_delete AFTER DELETE ON review_jobs BEGIN
		INSERT INTO search_changes(job_id) VALUES (OLD.id);
	END;
	CREATE TRIGGER IF NOT EXISTS search_repos_update AFTER UPDATE OF name ON repos BEGIN
		INSERT INTO search_changes(repo_id) VALUES (NEW.id);
	END;
	CREATE TRIGGER IF NOT EXISTS search_responses_insert AFTER INSERT ON responses BEGIN
		INSERT INTO search_changes(job_id) SELECT NEW.job_id WHERE NEW.job_id IS NOT NULL;
		INSERT INTO search_changes(commit_id) SELECT NEW.commit_id WHERE NEW.job_id IS NULL AND NEW.commit_id IS NOT NULL;
	END;
	CREATE TRIGGER IF NOT EXISTS search_responses_update AFTER UPDATE OF id, job_id, commit_id, responder, response, created_at, uuid ON responses BEGIN
		INSERT INTO search_changes(job_id) SELECT NEW.job_id WHERE NEW.job_id IS NOT NULL;
		INSERT INTO search_changes(commit_id) SELECT NEW.commit_id WHERE NEW.job_id IS NULL AND NEW.commit_id IS NOT NULL;
	END;
	CREATE TRIGGER IF NOT EXISTS search_responses_delete AFTER DELETE ON responses BEGIN
		INSERT INTO search_changes(job_id) SELECT OLD.job_id WHERE OLD.job_id IS NOT NULL;
		INSERT INTO search_changes(commit_id) SELECT OLD.commit_id WHERE OLD.job_id IS NULL AND OLD.commit_id IS NOT NULL;
	END;
	CREATE TRIGGER IF NOT EXISTS search_job_content_insert AFTER INSERT ON job_content BEGIN
		INSERT INTO search_changes(job_id) VALUES (NEW.job_id);
	END;
	CREATE TRIGGER IF NOT EXISTS search_job_content_update AFTER UPDATE OF diff_content ON job_content BEGIN
		INSERT INTO search_changes(job_id) VALUES (NEW.job_id);
	END;
	CREATE TRIGGER IF NOT EXISTS search_job_content_delete AFTER DELETE ON job_content BEGIN
		INSERT INTO search_changes(job_id) VALUES (OLD.job_id);
	END;
	`)
	return err
}

func migrateRubricDigest(ctx context.Context, db *DB) error {
	exists, err := hasColumn(ctx, db, "review_jobs", "rubric_sha256")
	if err != nil || exists {
		return err
	}
	_, err = db.ExecContext(ctx, `ALTER TABLE review_jobs ADD COLUMN rubric_sha256 TEXT`)
	return err
}

// MigrateJobSortKeys stores local listing keys and marks them stale on writes.
func MigrateJobSortKeys(ctx context.Context, db *DB) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, column := range []string{"sort_verdict TEXT NOT NULL DEFAULT ''", "sort_closed INTEGER NOT NULL DEFAULT -1", "sort_cost REAL NOT NULL DEFAULT -1", "sort_findings INTEGER NOT NULL DEFAULT -1", "sort_elapsed INTEGER NOT NULL DEFAULT -1", "sort_elapsed_from REAL", "sort_stale INTEGER NOT NULL DEFAULT 1"} {
		name, _, _ := strings.Cut(column, " ")
		exists, err := hasColumn(ctx, tx, "review_jobs", name)
		if err != nil {
			return err
		}
		if !exists {
			if _, err := tx.ExecContext(ctx, "ALTER TABLE review_jobs ADD COLUMN "+column); err != nil {
				return err
			}
		}
	}
	if _, err := tx.ExecContext(ctx, V26SortRefreshSQL("1")); err != nil {
		return err
	}
	for _, column := range []string{"verdict", "closed", "cost", "findings", "elapsed", "elapsed_from"} {
		if _, err := tx.ExecContext(ctx, "CREATE INDEX IF NOT EXISTS idx_review_jobs_sort_"+column+" ON review_jobs(sort_"+column+")"); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, "CREATE INDEX IF NOT EXISTS idx_review_jobs_sort_stale ON review_jobs(id) WHERE sort_stale = 1"); err != nil {
		return err
	}
	mark := func(where string) string {
		return "UPDATE review_jobs SET sort_stale = 1 WHERE sort_stale = 0 AND (" + where + ");"
	}
	parent := func(ref string) string {
		return "panel_role = 'synthesis' AND panel_run_uuid = " + ref + ".panel_run_uuid AND NULLIF(" + ref + ".panel_run_uuid, '') IS NOT NULL"
	}
	for _, trigger := range []struct{ name, event, body string }{
		{"jobs_insert_parent", "INSERT ON review_jobs WHEN NEW.panel_role = 'member' AND (NEW.token_usage IS NOT NULL OR NEW.started_at IS NOT NULL)", mark(parent("NEW"))},
		{"jobs_delete", "DELETE ON review_jobs WHEN OLD.panel_role = 'member'", mark(parent("OLD"))},
		{"jobs_update", "UPDATE OF status, error, job_type, commit_id, git_ref, token_usage, started_at, finished_at, panel_run_uuid, panel_role ON review_jobs", mark("id = NEW.id")},
		{"jobs_update_parent", "UPDATE OF token_usage, started_at, panel_run_uuid, panel_role ON review_jobs WHEN OLD.panel_role = 'member' OR NEW.panel_role = 'member'", mark("(" + parent("OLD") + " AND OLD.panel_role = 'member') OR (" + parent("NEW") + " AND NEW.panel_role = 'member')")},
		{"reviews_insert", "INSERT ON reviews", mark("id = NEW.job_id")},
		{"reviews_delete", "DELETE ON reviews", mark("id = OLD.job_id")},
		{"reviews_update", "UPDATE OF job_id, closed, verdict_bool, output, structured_output ON reviews", mark("id IN (OLD.job_id, NEW.job_id)")},
		{"content_insert", "INSERT ON job_content", mark("id = NEW.job_id")},
		{"content_delete", "DELETE ON job_content", mark("id = OLD.job_id")},
		{"content_update", "UPDATE OF job_id, diff_content ON job_content", mark("id IN (OLD.job_id, NEW.job_id)")},
	} {
		if _, err := tx.ExecContext(ctx, "CREATE TRIGGER IF NOT EXISTS job_sort_"+trigger.name+" AFTER "+trigger.event+" BEGIN "+trigger.body+" END"); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func migrateKataPublication(ctx context.Context, db *DB) error {
	for _, col := range []string{"kata_policy", "kata_issue_uid"} {
		exists, err := hasColumn(ctx, db, "reviews", col)
		if err != nil {
			return err
		}
		if exists {
			continue
		}
		if _, err := db.ExecContext(ctx, `ALTER TABLE reviews ADD COLUMN `+col+` TEXT`); err != nil {
			return err
		}
	}
	return nil
}

func migrateTokenCostLookups(ctx context.Context, db *DB) error {
	_, err := db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS token_cost_lookups (
  job_id INTEGER PRIMARY KEY REFERENCES review_jobs(id) ON DELETE CASCADE,
  started_at TEXT NOT NULL,
  session_id TEXT NOT NULL,
  misses INTEGER NOT NULL,
  no_usage_session_id TEXT NOT NULL,
  next_check_at TEXT
 )`)
	return err
}

func migrateCIBranchReviews(ctx context.Context, db *DB) error {
	for _, statement := range []string{
		`CREATE TABLE IF NOT EXISTS ci_branch_cursors (
  github_repo TEXT PRIMARY KEY,
  branch TEXT NOT NULL,
  head_sha TEXT NOT NULL,
  updated_at TEXT NOT NULL
)`,
		`CREATE TABLE IF NOT EXISTS ci_branch_reviews (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  github_repo TEXT NOT NULL,
  branch TEXT NOT NULL,
  sha TEXT NOT NULL,
  panel_run_uuid TEXT,
  synthesis_job_id INTEGER,
  final_state TEXT NOT NULL DEFAULT '',
  final_description TEXT NOT NULL DEFAULT '',
  status_claimed_at TEXT,
  status_sent_at TEXT,
  created_at TEXT NOT NULL,
  UNIQUE(github_repo, sha)
)`,
		`CREATE INDEX IF NOT EXISTS idx_ci_branch_reviews_synthesis ON ci_branch_reviews(synthesis_job_id)`,
		// Every synthesis job that ever reviewed a commit, so an explicit rerun
		// of an earlier run still finds its commit after a newer rerun.
		`CREATE TABLE IF NOT EXISTS ci_branch_review_runs (
  synthesis_job_id INTEGER PRIMARY KEY,
  review_id INTEGER NOT NULL REFERENCES ci_branch_reviews(id)
)`,
	} {
		if _, err := db.ExecContext(ctx, statement); err != nil {
			return err
		}
	}
	return nil
}
