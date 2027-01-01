// Package pgsync mirrors the local SQLite review history to PostgreSQL and pulls
// the history of other machines.
package pgsync

import (
	"bytes"
	"cmp"
	"context"
	_ "embed"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync/atomic"
	"time"
	"uuid"

	"github.com/cenkalti/backoff/v7"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"go.kenn.io/roborev/internal/storage"
)

// PostgreSQL schema version - increment when schema changes
const pgSchemaVersion = 30

type pgSchemaTooNewError struct{ current int }

func (e *pgSchemaTooNewError) Error() string {
	return fmt.Sprintf("database schema version %d is newer than supported version %d; upgrade RoboRev", e.current, pgSchemaVersion)
}

// pgSchemaName is the PostgreSQL schema used to isolate roborev tables
const pgSchemaName = "roborev"

//go:embed schemas/postgres_v30.sql
var pgSchemaSQL string

// pgSchemaStatements returns the individual DDL statements for schema creation.
// Parsed from the embedded SQL file.
func pgSchemaStatements() []string {
	var stmts []string
	for stmt := range strings.SplitSeq(pgSchemaSQL, ";") {
		stmt = strings.TrimSpace(stmt)
		if stmt == "" {
			continue
		}
		// Skip pure comment lines
		lines := strings.Split(stmt, "\n")
		hasCode := false
		for _, line := range lines {
			line = strings.TrimSpace(line)
			if line != "" && !strings.HasPrefix(line, "--") {
				hasCode = true
				break
			}
		}
		if hasCode {
			stmts = append(stmts, stmt)
		}
	}
	return stmts
}

// PgPool wraps a pgx connection pool with reconnection logic
type PgPool struct {
	legacyProgress atomic.Int64
	pool           *pgxpool.Pool
	connString     string
	config         PgPoolConfig
}

// PgPoolConfig configures the PostgreSQL connection pool
type PgPoolConfig struct {
	// ConnectTimeout is the timeout for initial connection (default: 5s)
	ConnectTimeout time.Duration
	// MaxConns is the maximum number of connections (default: 4)
	MaxConns int32
	// MinConns is the minimum number of connections (default: 0)
	MinConns int32
	// MaxConnLifetime is the maximum lifetime of a connection (default: 1h)
	MaxConnLifetime time.Duration
	// MaxConnIdleTime is the maximum idle time before closing (default: 30m)
	MaxConnIdleTime time.Duration
}

// DefaultPgPoolConfig returns sensible defaults for the connection pool
func DefaultPgPoolConfig() PgPoolConfig {
	return PgPoolConfig{
		ConnectTimeout:  5 * time.Second,
		MaxConns:        4,
		MinConns:        0,
		MaxConnLifetime: time.Hour,
		MaxConnIdleTime: 30 * time.Minute,
	}
}

// NewPgPool creates a new PostgreSQL connection pool.
// The connection string should be a PostgreSQL URL like:
// postgres://user:pass@host:port/dbname?sslmode=disable
func NewPgPool(ctx context.Context, connString string, cfg PgPoolConfig) (*PgPool, error) {
	poolCfg, err := pgxpool.ParseConfig(connString)
	if err != nil {
		return nil, fmt.Errorf("parse connection string: %w", err)
	}

	// Apply configuration
	poolCfg.MaxConns = cfg.MaxConns
	poolCfg.MinConns = cfg.MinConns
	poolCfg.MaxConnLifetime = cfg.MaxConnLifetime
	poolCfg.MaxConnIdleTime = cfg.MaxConnIdleTime

	// Set search_path to roborev schema on each connection.
	// Try setting search_path first; if schema doesn't exist, create it.
	// This avoids requiring CREATE privilege when schema already exists.
	poolCfg.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		_, err := conn.Exec(ctx, "SET search_path TO "+pgSchemaName)
		if err != nil {
			// Schema doesn't exist - create it and retry
			if _, createErr := conn.Exec(ctx, "CREATE SCHEMA IF NOT EXISTS "+pgSchemaName); createErr != nil {
				return createErr
			}
			_, err = conn.Exec(ctx, "SET search_path TO "+pgSchemaName)
		}
		return err
	}

	// Create context with timeout for initial connection
	connectCtx, cancel := context.WithTimeout(ctx, cfg.ConnectTimeout)
	defer cancel()

	pool, err := pgxpool.NewWithConfig(connectCtx, poolCfg)
	if err != nil {
		return nil, fmt.Errorf("connect to postgres: %w", err)
	}

	// Verify connection
	if err := pool.Ping(connectCtx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping postgres: %w", err)
	}

	return &PgPool{
		pool:       pool,
		connString: connString,
		config:     cfg,
	}, nil
}

// Close closes the connection pool
func (p *PgPool) Close() {
	if p.pool != nil {
		p.pool.Close()
	}
}

// Pool returns the underlying pgxpool.Pool for direct access
func (p *PgPool) Pool() *pgxpool.Pool {
	return p.pool
}

// EnsureSchema creates the schema if it doesn't exist and checks version.
// If legacy tables exist in the public schema, they are migrated to roborev.
func (p *PgPool) EnsureSchema(ctx context.Context) error {
	// Migrate legacy tables from public schema if they exist
	if err := p.migrateLegacyTables(ctx); err != nil {
		return fmt.Errorf("migrate legacy tables: %w", err)
	}

	// Execute each schema statement individually since pgx prepared
	// statement mode doesn't support multi-statement execution
	for _, stmt := range pgSchemaStatements() {
		if _, err := p.pool.Exec(ctx, stmt); err != nil {
			return fmt.Errorf("create schema: %w", err)
		}
	}

	// Check/insert schema version using ON CONFLICT to handle concurrent initializers
	var currentVersion int
	err := p.pool.QueryRow(ctx, `SELECT COALESCE(MAX(version), 0) FROM schema_version`).Scan(&currentVersion)
	if err != nil {
		return fmt.Errorf("check schema version: %w", err)
	}

	if currentVersion == 0 {
		// First time - insert version with ON CONFLICT to handle races
		_, err = p.pool.Exec(ctx, `INSERT INTO schema_version (version) VALUES ($1) ON CONFLICT (version) DO NOTHING`, 23)
		if err != nil {
			return fmt.Errorf("insert schema version: %w", err)
		}
	} else if currentVersion > pgSchemaVersion {
		return &pgSchemaTooNewError{current: currentVersion}
	} else if currentVersion < 23 {
		// Run migrations
		if currentVersion < 2 {
			// Migration 1->2: Add model column to review_jobs
			_, err = p.pool.Exec(ctx, `ALTER TABLE review_jobs ADD COLUMN IF NOT EXISTS model TEXT`)
			if err != nil {
				return fmt.Errorf("migrate to v2 (add model column): %w", err)
			}
		}
		if currentVersion < 3 {
			// Migration 2->3: Add branch column to review_jobs
			_, err = p.pool.Exec(ctx, `ALTER TABLE review_jobs ADD COLUMN IF NOT EXISTS branch TEXT`)
			if err != nil {
				return fmt.Errorf("migrate to v3 (add branch column): %w", err)
			}
			// Add index for branch filtering
			_, err = p.pool.Exec(ctx, `CREATE INDEX IF NOT EXISTS idx_review_jobs_branch ON review_jobs(branch)`)
			if err != nil {
				return fmt.Errorf("migrate to v3 (add branch index): %w", err)
			}
		}
		if currentVersion < 4 {
			// Migration 3->4: Add job_type column to review_jobs
			_, err = p.pool.Exec(ctx, `ALTER TABLE review_jobs ADD COLUMN IF NOT EXISTS job_type TEXT NOT NULL DEFAULT 'review'`)
			if err != nil {
				return fmt.Errorf("migrate to v4 (add job_type column): %w", err)
			}
			// Backfill job_type for existing rows
			_, err = p.pool.Exec(ctx, `UPDATE review_jobs SET job_type = 'dirty' WHERE (git_ref = 'dirty' OR diff_content IS NOT NULL) AND job_type = 'review'`)
			if err != nil {
				return fmt.Errorf("migrate to v4 (backfill dirty): %w", err)
			}
			_, err = p.pool.Exec(ctx, `UPDATE review_jobs SET job_type = 'range' WHERE git_ref LIKE '%..%' AND commit_id IS NULL AND job_type = 'review'`)
			if err != nil {
				return fmt.Errorf("migrate to v4 (backfill range): %w", err)
			}
			_, err = p.pool.Exec(ctx, `UPDATE review_jobs SET job_type = 'task' WHERE commit_id IS NULL AND diff_content IS NULL AND git_ref != 'dirty' AND git_ref NOT LIKE '%..%' AND git_ref != '' AND job_type = 'review'`)
			if err != nil {
				return fmt.Errorf("migrate to v4 (backfill task): %w", err)
			}
			// Add index for job_type filtering
			_, err = p.pool.Exec(ctx, `CREATE INDEX IF NOT EXISTS idx_review_jobs_job_type ON review_jobs(job_type)`)
			if err != nil {
				return fmt.Errorf("migrate to v4 (add job_type index): %w", err)
			}
			// Add review_type column
			_, err = p.pool.Exec(ctx, `ALTER TABLE review_jobs ADD COLUMN IF NOT EXISTS review_type TEXT NOT NULL DEFAULT ''`)
			if err != nil {
				return fmt.Errorf("migrate to v4 (add review_type column): %w", err)
			}
		}
		if currentVersion < 5 {
			// Migration 4->5: Add patch_id column to review_jobs
			_, err = p.pool.Exec(ctx, `ALTER TABLE review_jobs ADD COLUMN IF NOT EXISTS patch_id TEXT`)
			if err != nil {
				return fmt.Errorf("migrate to v5 (add patch_id column): %w", err)
			}
			_, err = p.pool.Exec(ctx, `CREATE INDEX IF NOT EXISTS idx_review_jobs_patch_id ON review_jobs(patch_id)`)
			if err != nil {
				return fmt.Errorf("migrate to v5 (add patch_id index): %w", err)
			}
		}
		if currentVersion < 6 {
			// Migration 5->6: Rename addressed to closed in reviews.
			// Idempotent: skip if addressed column doesn't exist
			// (fresh installs create the table with closed directly).
			_, err = p.pool.Exec(ctx, `
				DO $$ BEGIN
					IF EXISTS (
						SELECT 1 FROM information_schema.columns
						WHERE table_schema = 'roborev'
						AND table_name = 'reviews'
						AND column_name = 'addressed'
					) THEN
						ALTER TABLE reviews
							RENAME COLUMN addressed TO closed;
					END IF;
				END $$`)
			if err != nil {
				return fmt.Errorf("migrate to v6 (rename addressed to closed): %w", err)
			}
		}
		if currentVersion < 7 {
			_, err = p.pool.Exec(ctx, `ALTER TABLE review_jobs ADD COLUMN IF NOT EXISTS session_id TEXT`)
			if err != nil {
				return fmt.Errorf("migrate to v7 (add session_id column): %w", err)
			}
		}
		if currentVersion < 8 {
			_, err = p.pool.Exec(ctx, `ALTER TABLE review_jobs ADD COLUMN IF NOT EXISTS token_usage TEXT`)
			if err != nil {
				return fmt.Errorf("migrate to v8 (add token_usage column): %w", err)
			}
		}
		if currentVersion < 9 {
			_, err = p.pool.Exec(ctx, `ALTER TABLE review_jobs ADD COLUMN IF NOT EXISTS worktree_path TEXT`)
			if err != nil {
				return fmt.Errorf("migrate to v9 (add worktree_path column): %w", err)
			}
		}
		if currentVersion < 10 {
			_, err = p.pool.Exec(ctx, `ALTER TABLE review_jobs ADD COLUMN IF NOT EXISTS provider TEXT`)
			if err != nil {
				return fmt.Errorf("migrate to v10 (add provider column): %w", err)
			}
			_, err = p.pool.Exec(ctx, `ALTER TABLE review_jobs ADD COLUMN IF NOT EXISTS requested_model TEXT`)
			if err != nil {
				return fmt.Errorf("migrate to v10 (add requested_model column): %w", err)
			}
			_, err = p.pool.Exec(ctx, `ALTER TABLE review_jobs ADD COLUMN IF NOT EXISTS requested_provider TEXT`)
			if err != nil {
				return fmt.Errorf("migrate to v10 (add requested_provider column): %w", err)
			}
		}
		if currentVersion < 11 {
			_, err = p.pool.Exec(ctx, `ALTER TABLE review_jobs ADD COLUMN IF NOT EXISTS min_severity TEXT NOT NULL DEFAULT ''`)
			if err != nil {
				return fmt.Errorf("v11 migration (min_severity): %w", err)
			}
		}
		if currentVersion < 12 {
			// Auto design review support — skip_reason, source columns, and
			// dedup indexes. (job_type has no CHECK constraint; 'classify'
			// is accepted as-is.)
			if _, err = p.pool.Exec(ctx, `ALTER TABLE review_jobs ADD COLUMN IF NOT EXISTS skip_reason TEXT`); err != nil {
				return fmt.Errorf("v12 migration (add skip_reason): %w", err)
			}
			if _, err = p.pool.Exec(ctx, `ALTER TABLE review_jobs ADD COLUMN IF NOT EXISTS source TEXT`); err != nil {
				return fmt.Errorf("v12 migration (add source): %w", err)
			}
			if _, err = p.pool.Exec(ctx, `ALTER TABLE review_jobs DROP CONSTRAINT IF EXISTS review_jobs_status_check`); err != nil {
				return fmt.Errorf("v12 migration (drop status check): %w", err)
			}
			if _, err = p.pool.Exec(ctx, `ALTER TABLE review_jobs ADD CONSTRAINT review_jobs_status_check
				CHECK (status IN ('queued','running','done','failed','canceled','applied','rebased','skipped'))`); err != nil {
				return fmt.Errorf("v12 migration (add status check): %w", err)
			}
			if _, err = p.pool.Exec(ctx, `CREATE UNIQUE INDEX IF NOT EXISTS idx_review_jobs_auto_design_dedup
				ON review_jobs(repo_id, commit_id, review_type)
				WHERE source = 'auto_design'`); err != nil {
				return fmt.Errorf("v12 migration (add dedup index): %w", err)
			}
			if _, err = p.pool.Exec(ctx, `CREATE UNIQUE INDEX IF NOT EXISTS idx_review_jobs_auto_design_dedup_ref
				ON review_jobs(repo_id, git_ref, review_type)
				WHERE source = 'auto_design' AND commit_id IS NULL`); err != nil {
				return fmt.Errorf("v12 migration (add dedup ref index): %w", err)
			}
		}
		if currentVersion < 13 {
			if _, err = p.pool.Exec(ctx, `ALTER TABLE review_jobs ADD COLUMN IF NOT EXISTS retry_not_before TIMESTAMP WITH TIME ZONE`); err != nil {
				return fmt.Errorf("v13 migration (add retry_not_before): %w", err)
			}
		}
		if currentVersion < 14 {
			if _, err = p.pool.Exec(ctx, `ALTER TABLE responses ADD COLUMN IF NOT EXISTS inserted_at TIMESTAMP WITH TIME ZONE`); err != nil {
				return fmt.Errorf("v14 migration (add inserted_at): %w", err)
			}
			if _, err = p.pool.Exec(ctx, `UPDATE responses SET inserted_at = created_at WHERE inserted_at IS NULL`); err != nil {
				return fmt.Errorf("v14 migration (backfill inserted_at): %w", err)
			}
			if _, err = p.pool.Exec(ctx, `ALTER TABLE responses ALTER COLUMN inserted_at SET DEFAULT clock_timestamp()`); err != nil {
				return fmt.Errorf("v14 migration (set inserted_at default): %w", err)
			}
			if _, err = p.pool.Exec(ctx, `ALTER TABLE responses ALTER COLUMN inserted_at SET NOT NULL`); err != nil {
				return fmt.Errorf("v14 migration (set inserted_at not null): %w", err)
			}
			if _, err = p.pool.Exec(ctx, `CREATE INDEX IF NOT EXISTS idx_responses_inserted ON responses(inserted_at)`); err != nil {
				return fmt.Errorf("v14 migration (add inserted_at index): %w", err)
			}
		}
		if currentVersion < 15 {
			// Panel columns + job-level failover override (backup_agent,
			// backup_model): the branch's schema work as a single migration
			// on top of main's v14 (inserted_at).
			for _, stmt := range []string{
				`ALTER TABLE review_jobs ADD COLUMN IF NOT EXISTS panel_run_uuid TEXT`,
				`ALTER TABLE review_jobs ADD COLUMN IF NOT EXISTS panel_role TEXT`,
				`ALTER TABLE review_jobs ADD COLUMN IF NOT EXISTS panel_name TEXT`,
				`ALTER TABLE review_jobs ADD COLUMN IF NOT EXISTS panel_member_name TEXT`,
				`ALTER TABLE review_jobs ADD COLUMN IF NOT EXISTS panel_member_index INTEGER`,
				`ALTER TABLE review_jobs ADD COLUMN IF NOT EXISTS panel_member_config_json TEXT`,
				`CREATE INDEX IF NOT EXISTS idx_review_jobs_panel ON review_jobs(panel_run_uuid, panel_role, panel_member_index)`,
				`ALTER TABLE review_jobs ADD COLUMN IF NOT EXISTS backup_agent TEXT NOT NULL DEFAULT ''`,
				`ALTER TABLE review_jobs ADD COLUMN IF NOT EXISTS backup_model TEXT NOT NULL DEFAULT ''`,
			} {
				if _, err = p.pool.Exec(ctx, stmt); err != nil {
					return fmt.Errorf("v15 migration (panel + backup columns): %w", err)
				}
			}
		}
		if currentVersion < 16 {
			if _, err = p.pool.Exec(ctx, `ALTER TABLE review_jobs ADD COLUMN IF NOT EXISTS dirty_files TEXT`); err != nil {
				return fmt.Errorf("v16 migration (add dirty_files): %w", err)
			}
		}
		if currentVersion < 17 {
			// agent_invoked: authoritative, synced "an agent ran" signal for cost
			// eligibility. Rows that predate the column keep the default FALSE and
			// are not backfilled — a historical run that recorded token usage is
			// still counted via the token_usage fallback in CostEligible.
			if _, err = p.pool.Exec(ctx, `ALTER TABLE review_jobs ADD COLUMN IF NOT EXISTS agent_invoked BOOLEAN NOT NULL DEFAULT FALSE`); err != nil {
				return fmt.Errorf("v17 migration (add agent_invoked): %w", err)
			}
		}
		if currentVersion < 18 {
			if _, err = p.pool.Exec(ctx, `ALTER TABLE responses ADD COLUMN IF NOT EXISTS source TEXT NOT NULL DEFAULT 'local'`); err != nil {
				return fmt.Errorf("v18 migration (add response source): %w", err)
			}
		}
		if currentVersion < 19 {
			// Version 19 introduces review experiments and their frozen plans
			// together. There is no released version-19 intermediate schema.
			for _, stmt := range []string{
				`ALTER TABLE review_jobs ADD COLUMN IF NOT EXISTS resume_source_job_uuid TEXT`,
				`CREATE TABLE IF NOT EXISTS experiment_definitions (
					experiment_id TEXT PRIMARY KEY,
					definition_hash TEXT NOT NULL,
					definition_json TEXT NOT NULL,
					first_seen_at TIMESTAMP WITH TIME ZONE NOT NULL,
					source_machine_id UUID NOT NULL,
					synced_at TIMESTAMP WITH TIME ZONE
				)`,
				`CREATE TABLE IF NOT EXISTS experiment_assignments (
					id BIGSERIAL UNIQUE NOT NULL,
					review_unit_kind TEXT NOT NULL,
					review_unit_uuid TEXT NOT NULL,
					experiment_id TEXT NOT NULL REFERENCES experiment_definitions(experiment_id),
					arm TEXT NOT NULL,
					subject_hash TEXT NOT NULL,
					effective_config_hash TEXT NOT NULL,
					effective_config_json TEXT NOT NULL,
					assigned_at TIMESTAMP WITH TIME ZONE NOT NULL,
					inserted_at TIMESTAMP WITH TIME ZONE NOT NULL DEFAULT clock_timestamp(),
					source_machine_id UUID NOT NULL,
					synced_at TIMESTAMP WITH TIME ZONE,
					PRIMARY KEY (review_unit_kind, review_unit_uuid, experiment_id)
				)`,
				`CREATE INDEX IF NOT EXISTS idx_experiment_assignments_subject
					ON experiment_assignments(experiment_id, subject_hash)`,
				`CREATE INDEX IF NOT EXISTS idx_experiment_assignments_inserted
					ON experiment_assignments(inserted_at, id)`,
			} {
				if _, err = p.pool.Exec(ctx, stmt); err != nil {
					return fmt.Errorf("v19 migration (review experiments): %w", err)
				}
			}
		}
		if currentVersion < 20 {
			if _, err = p.pool.Exec(ctx, `ALTER TABLE reviews ADD COLUMN IF NOT EXISTS verdict_bool BOOLEAN`); err != nil {
				return fmt.Errorf("v20 migration (add review verdict): %w", err)
			}
			if _, err = p.pool.Exec(ctx, `ALTER TABLE reviews ADD COLUMN IF NOT EXISTS structured_output JSONB`); err != nil {
				return fmt.Errorf("v20 migration (add structured review output): %w", err)
			}
		}
		if currentVersion < 21 {
			if _, err = p.pool.Exec(ctx, `ALTER TABLE reviews ADD COLUMN IF NOT EXISTS reviewed_file_count INTEGER`); err != nil {
				return fmt.Errorf("v21 migration (add reviewed file count): %w", err)
			}
			if _, err = p.pool.Exec(ctx, `ALTER TABLE reviews ADD COLUMN IF NOT EXISTS excluded_file_count INTEGER`); err != nil {
				return fmt.Errorf("v21 migration (add excluded file count): %w", err)
			}
		}
		if currentVersion < 23 {
			// non_voting: advisory panel members sync like any other job column
			// so every machine can label the review and compose its banner.
			if _, err = p.pool.Exec(ctx, `ALTER TABLE review_jobs ADD COLUMN IF NOT EXISTS non_voting BOOLEAN NOT NULL DEFAULT FALSE`); err != nil {
				return fmt.Errorf("v23 migration (add non_voting): %w", err)
			}
		}
		// Update version
		_, err = p.pool.Exec(ctx, `INSERT INTO schema_version (version) VALUES ($1) ON CONFLICT (version) DO NOTHING`, 23)
		if err != nil {
			return fmt.Errorf("update schema version: %w", err)
		}
	}

	// First setup can stop after recording v23 but before creating these
	// indexes. Retry after older schemas have gained the indexed columns.
	if _, err := p.pool.Exec(ctx, `CREATE INDEX IF NOT EXISTS idx_review_jobs_branch ON review_jobs(branch)`); err != nil {
		return fmt.Errorf("create branch index: %w", err)
	}
	if _, err := p.pool.Exec(ctx, `CREATE INDEX IF NOT EXISTS idx_review_jobs_job_type ON review_jobs(job_type)`); err != nil {
		return fmt.Errorf("create job_type index: %w", err)
	}
	if _, err := p.pool.Exec(ctx, `CREATE INDEX IF NOT EXISTS idx_review_jobs_patch_id ON review_jobs(patch_id)`); err != nil {
		return fmt.Errorf("create patch_id index: %w", err)
	}
	if _, err := p.pool.Exec(ctx, `CREATE INDEX IF NOT EXISTS idx_review_jobs_panel ON review_jobs(panel_run_uuid, panel_role, panel_member_index)`); err != nil {
		return fmt.Errorf("create panel index: %w", err)
	}
	if _, err := p.pool.Exec(ctx, `CREATE INDEX IF NOT EXISTS idx_responses_inserted ON responses(inserted_at)`); err != nil {
		return fmt.Errorf("ensure response inserted_at index: %w", err)
	}

	// v24 needs the column during archive restoration, but records its version
	// only after restoration and the one-time attempt backfill both succeed.
	if currentVersion < 24 {
		if _, err := p.pool.Exec(ctx, `ALTER TABLE reviews ADD COLUMN IF NOT EXISTS job_enqueued_at TIMESTAMPTZ, ADD COLUMN IF NOT EXISTS job_source_machine_id UUID`); err != nil {
			return fmt.Errorf("v24 migration (add review attempt): %w", err)
		}
	}
	// v30 close-state columns are referenced by legacy review restoration
	// during v24 upgrades, so provision them before maintainLegacyReviews runs.
	if currentVersion < 30 {
		if _, err := p.pool.Exec(ctx, `ALTER TABLE reviews ADD COLUMN IF NOT EXISTS closed_updated_at TIMESTAMPTZ, ADD COLUMN IF NOT EXISTS closed_updated_by_machine_id UUID`); err != nil {
			return fmt.Errorf("v30 migration (add review close timestamps): %w", err)
		}
	}
	p.ensureSearchVectorsSchema(ctx)

	if currentVersion < 24 {
		if err := p.maintainLegacyReviews(ctx, false); err != nil {
			return err
		}
		if err := p.migrateReviewAttempts(ctx); err != nil {
			return err
		}
	}
	return p.migrateJobColumns(ctx, currentVersion)
}

func (p *PgPool) migrateJobColumns(ctx context.Context, currentVersion int) error {
	if currentVersion < 25 {
		if _, err := p.pool.Exec(ctx, `ALTER TABLE review_jobs ADD COLUMN IF NOT EXISTS session_cli TEXT`); err != nil {
			return fmt.Errorf("v25 migration (add session CLI): %w", err)
		}
		if _, err := p.pool.Exec(ctx, `INSERT INTO schema_version (version) VALUES (25) ON CONFLICT (version) DO NOTHING`); err != nil {
			return fmt.Errorf("record v25 migration: %w", err)
		}
	}
	if currentVersion < 26 {
		if _, err := p.pool.Exec(ctx, `ALTER TABLE review_jobs ADD COLUMN IF NOT EXISTS repo_identity_source TEXT`); err != nil {
			return fmt.Errorf("v26 migration (add repo identity source): %w", err)
		}
		if _, err := p.pool.Exec(ctx, `INSERT INTO schema_version (version) VALUES (26) ON CONFLICT (version) DO NOTHING`); err != nil {
			return fmt.Errorf("record v26 migration: %w", err)
		}
	}
	if currentVersion < 27 {
		if _, err := p.pool.Exec(ctx, `ALTER TABLE review_jobs ADD COLUMN IF NOT EXISTS rubric_sha256 TEXT`); err != nil {
			return fmt.Errorf("v27 migration (rubric digest): %w", err)
		}
		if _, err := p.pool.Exec(ctx, `INSERT INTO schema_version (version) VALUES (27) ON CONFLICT (version) DO NOTHING`); err != nil {
			return fmt.Errorf("v27 schema version: %w", err)
		}
	}
	if currentVersion < 28 {
		if _, err := p.pool.Exec(ctx, `ALTER TABLE review_jobs ADD COLUMN IF NOT EXISTS attempt_dropped BOOLEAN NOT NULL DEFAULT FALSE`); err != nil {
			return fmt.Errorf("v28 migration (dropped attempts): %w", err)
		}
		if _, err := p.pool.Exec(ctx, `INSERT INTO schema_version (version) VALUES (28) ON CONFLICT (version) DO NOTHING`); err != nil {
			return fmt.Errorf("v28 schema version: %w", err)
		}
	}
	if currentVersion < 29 {
		// Each machine deduplicates its own jobs. Sync keeps distinct UUIDs
		// even when two machines reviewed the same commit or range.
		tx, err := p.pool.Begin(ctx)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if _, err = tx.Exec(ctx, `DROP INDEX IF EXISTS idx_review_jobs_auto_design_dedup_ref, idx_review_jobs_auto_design_dedup`); err != nil {
			return fmt.Errorf("drop auto-design indexes: %w", err)
		}
		if _, err = tx.Exec(ctx, `INSERT INTO schema_version (version) VALUES (29) ON CONFLICT (version) DO NOTHING`); err != nil {
			return fmt.Errorf("v29 schema version: %w", err)
		}
		if err = tx.Commit(ctx); err != nil {
			return fmt.Errorf("commit auto-design indexes: %w", err)
		}
	}
	if currentVersion < 30 {
		tx, err := p.pool.Begin(ctx)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback(ctx) }()
		for _, stmt := range []string{
			`ALTER TABLE reviews ADD COLUMN IF NOT EXISTS closed_updated_at TIMESTAMPTZ`,
			`ALTER TABLE reviews ADD COLUMN IF NOT EXISTS closed_updated_by_machine_id UUID`,
			`UPDATE reviews
			 SET closed_updated_at = COALESCE(updated_at, created_at),
			     closed_updated_by_machine_id = updated_by_machine_id
			 WHERE closed_updated_at IS NULL
			   AND (
			     closed = TRUE
			     OR (
			       updated_by_machine_id IS NOT NULL
			       AND job_source_machine_id IS NOT NULL
			       AND updated_by_machine_id <> job_source_machine_id
			       AND NOT EXISTS (SELECT 1 FROM legacy_reviews l WHERE l.uuid = reviews.uuid AND l.resolved_at IS NOT NULL)
			     )
			   )`,
			`ALTER TABLE machines ADD COLUMN IF NOT EXISTS active_instance_id UUID`,
			`ALTER TABLE machines ADD COLUMN IF NOT EXISTS last_host_hash TEXT`,
			`ALTER TABLE machines ADD COLUMN IF NOT EXISTS prev_host_hash TEXT`,
			`ALTER TABLE machines ADD COLUMN IF NOT EXISTS duplicate_detected_at TIMESTAMPTZ`,
			`INSERT INTO schema_version (version) VALUES (30) ON CONFLICT (version) DO NOTHING`,
		} {
			if _, err = tx.Exec(ctx, stmt); err != nil {
				return fmt.Errorf("v30 migration: %w", err)
			}
		}
		if err = tx.Commit(ctx); err != nil {
			return fmt.Errorf("commit v30 migration: %w", err)
		}
	}
	return nil
}

// maintainLegacyReviews archives and restores historical reviews. Background scans
// use NOWAIT so a contended row rolls back the whole batch for retry.
func (p *PgPool) maintainLegacyReviews(ctx context.Context, noWait bool) error {
	if err := p.migrateLegacyReviews(ctx, noWait); err != nil {
		return err
	}
	return p.restoreLegacyReviews(ctx)
}

func (p *PgPool) legacyMaintenancePass(ctx context.Context) error {
	before := p.legacyProgress.Load()
	err := p.maintainLegacyReviews(ctx, true)
	if err != nil && p.legacyProgress.Load() != before {
		return backoff.RetryAfter(0, err)
	}
	return err
}

// GetDatabaseID returns the unique ID for this Postgres database.
// Creates one if it doesn't exist. This ID is used to detect when
// a client is syncing to a different database than before.
func (p *PgPool) GetDatabaseID(ctx context.Context) (uuid.UUID, error) {
	var id string
	err := p.pool.QueryRow(ctx, `SELECT value FROM sync_metadata WHERE key = 'database_id'`).Scan(&id)
	if err == nil {
		parsed, parseErr := uuid.Parse(id) //nolint:forbidigo // sync_metadata TEXT value boundary.
		if parseErr != nil {
			return uuid.Nil(), fmt.Errorf("parse database_id: %w", parseErr)
		}
		return parsed, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil(), fmt.Errorf("query database_id: %w", err)
	}

	// Generate new ID - use ON CONFLICT to handle concurrent creation
	newID := uuid.New()
	_, err = p.pool.Exec(ctx, `
		INSERT INTO sync_metadata (key, value) VALUES ('database_id', $1)
		ON CONFLICT (key) DO NOTHING
	`, newID)
	if err != nil {
		return uuid.Nil(), fmt.Errorf("insert database_id: %w", err)
	}

	// Re-read in case another process inserted first
	err = p.pool.QueryRow(ctx, `SELECT value FROM sync_metadata WHERE key = 'database_id'`).Scan(&id)
	if err != nil {
		return uuid.Nil(), fmt.Errorf("re-read database_id: %w", err)
	}
	parsed, err := uuid.Parse(id) //nolint:forbidigo // sync_metadata TEXT value boundary.
	if err != nil {
		return uuid.Nil(), fmt.Errorf("parse database_id: %w", err)
	}
	return parsed, nil
}

// pgLegacyTables lists tables that may exist in public schema from older installations
var pgLegacyTables = []string{
	"responses",
	"reviews",
	"review_jobs",
	"commits",
	"repos",
	"machines",
	"schema_version",
}

// migrateLegacyTables moves roborev tables from public schema to roborev schema.
// Handles concurrent execution and partial migration states gracefully.
func (p *PgPool) migrateLegacyTables(ctx context.Context) error {
	// Check if any legacy tables exist in public schema
	var hasLegacy bool
	err := p.pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM information_schema.tables
			WHERE table_schema = 'public' AND table_name = 'schema_version'
		)
	`).Scan(&hasLegacy)
	if err != nil {
		return fmt.Errorf("check legacy tables: %w", err)
	}

	if !hasLegacy {
		return nil
	}

	// Ensure target schema exists before moving tables into it.
	// AfterConnect's SET search_path doesn't fail for missing schemas,
	// so the schema may not have been created yet.
	if _, err := p.pool.Exec(ctx, "CREATE SCHEMA IF NOT EXISTS "+pgSchemaName); err != nil {
		return fmt.Errorf("create target schema: %w", err)
	}

	// Migrate tables in dependency order (reverse of pgLegacyTables)
	for _, table := range pgLegacyTables {
		// Check if table exists in public and not in roborev
		var existsInPublic, existsInRoborev bool
		err := p.pool.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM information_schema.tables
				WHERE table_schema = 'public' AND table_name = $1
			)
		`, table).Scan(&existsInPublic)
		if err != nil {
			return fmt.Errorf("check table %s in public: %w", table, err)
		}
		if !existsInPublic {
			continue
		}

		err = p.pool.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM information_schema.tables
				WHERE table_schema = $1 AND table_name = $2
			)
		`, pgSchemaName, table).Scan(&existsInRoborev)
		if err != nil {
			return fmt.Errorf("check table %s in roborev: %w", table, err)
		}

		if existsInRoborev {
			// Table exists in both schemas - this could mean data loss if rows remain in public
			var publicCount, roborevCount int64
			if err := p.pool.QueryRow(ctx, fmt.Sprintf(`SELECT COUNT(*) FROM public.%s`, table)).Scan(&publicCount); err != nil {
				// Handle concurrent drop - treat as empty/gone
				if pgErr, ok := isPgError(err); ok && pgErr == "42P01" {
					continue
				}
				return fmt.Errorf("count rows in public.%s: %w", table, err)
			}
			if err := p.pool.QueryRow(ctx, fmt.Sprintf(`SELECT COUNT(*) FROM %s.%s`, pgSchemaName, table)).Scan(&roborevCount); err != nil {
				// roborev table disappeared - if public still has data, try to move it
				if pgErr, ok := isPgError(err); ok && pgErr == "42P01" {
					if publicCount > 0 {
						// Fall through to move logic below by not continuing
						existsInRoborev = false
					} else {
						// public is empty, roborev gone - nothing to do
						continue
					}
				} else {
					return fmt.Errorf("count rows in %s.%s: %w", pgSchemaName, table, err)
				}
			}
			if existsInRoborev {
				if publicCount > 0 {
					return fmt.Errorf("table %s exists in both public (%d rows) and %s (%d rows) schemas; "+
						"manual reconciliation required - migrate data from public.%s to %s.%s then DROP TABLE public.%s",
						table, publicCount, pgSchemaName, roborevCount, table, pgSchemaName, table, table)
				}
				// public table is empty, safe to drop it
				if _, err := p.pool.Exec(ctx, fmt.Sprintf(`DROP TABLE public.%s`, table)); err != nil {
					// Ignore if already dropped by concurrent process
					if pgErr, ok := isPgError(err); ok && pgErr == "42P01" {
						continue
					}
					return fmt.Errorf("drop empty public.%s: %w", table, err)
				}
				continue
			}
		}

		// Move table to roborev schema
		_, err = p.pool.Exec(ctx, fmt.Sprintf(
			`ALTER TABLE public.%s SET SCHEMA %s`,
			table, pgSchemaName,
		))
		if err != nil {
			// Ignore "relation does not exist" (42P01) - table was moved by concurrent process
			// Ignore "relation already exists" (42P07) - table appeared in roborev concurrently
			if pgErr, ok := isPgError(err); ok && (pgErr == "42P01" || pgErr == "42P07") {
				continue
			}
			return fmt.Errorf("migrate table %s: %w", table, err)
		}
	}

	return nil
}

// isPgError checks if err is a PostgreSQL error and returns its SQLSTATE code.
// Uses errors.As to unwrap wrapped errors.
func isPgError(err error) (string, bool) {
	if err == nil {
		return "", false
	}
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok {
		return pgErr.Code, true
	}
	return "", false
}

// Ping checks if the connection is alive
func (p *PgPool) Ping(ctx context.Context) error {
	return p.pool.Ping(ctx)
}

// RegisterMachine registers or updates this machine in the machines table.
func (p *PgPool) RegisterMachine(ctx context.Context, machineID uuid.UUID, name string) error {
	_, err := p.RegisterMachineInstance(ctx, machineID, name, uuid.Nil(), "")
	return err
}

// RegisterMachineInstance registers this worker instance for machineID.
// A single-machine restart or one-time rename leaves duplicate false; an
// A-B-A host alternation or a recent conflict recorded by another instance
// returns duplicate true.
func (p *PgPool) RegisterMachineInstance(ctx context.Context, machineID uuid.UUID, name string, instanceID uuid.UUID, hostHash string) (bool, error) {
	var inst any
	if instanceID != uuid.Nil() {
		inst = instanceID
	}
	var duplicate bool
	err := p.pool.QueryRow(ctx, `
		INSERT INTO machines (machine_id, name, last_seen_at, active_instance_id, last_host_hash)
		VALUES ($1, $2, NOW(), $3, NULLIF($4, ''))
		ON CONFLICT (machine_id) DO UPDATE SET
			name = COALESCE(NULLIF(EXCLUDED.name, ''), machines.name),
			last_seen_at = NOW(),
			active_instance_id = COALESCE(EXCLUDED.active_instance_id, machines.active_instance_id),
			prev_host_hash = CASE
				WHEN EXCLUDED.last_host_hash IS NOT NULL
				 AND machines.last_host_hash IS NOT NULL
				 AND EXCLUDED.last_host_hash != machines.last_host_hash
				THEN machines.last_host_hash
				ELSE machines.prev_host_hash
			END,
			last_host_hash = COALESCE(EXCLUDED.last_host_hash, machines.last_host_hash),
			duplicate_detected_at = CASE
				WHEN EXCLUDED.last_host_hash IS NOT NULL
				 AND machines.last_host_hash IS NOT NULL
				 AND EXCLUDED.last_host_hash != machines.last_host_hash
				 AND machines.prev_host_hash = EXCLUDED.last_host_hash
				THEN NOW()
				ELSE machines.duplicate_detected_at
			END
		RETURNING COALESCE(duplicate_detected_at > NOW() - INTERVAL '24 hours', FALSE)
	`, machineID, name, inst, hostHash).Scan(&duplicate)
	if err != nil {
		return false, fmt.Errorf("register machine: %w", err)
	}
	return duplicate, nil
}

// TouchMachineInstance verifies that no other running worker replaced this
// instance's claim on machineID and reports whether a duplicate machine ID
// conflict has been detected recently.
func (p *PgPool) TouchMachineInstance(ctx context.Context, machineID uuid.UUID, name string, instanceID uuid.UUID, hostHash string) (bool, error) {
	var duplicate bool
	err := p.Tx(ctx, func(tx pgx.Tx) error {
		var prevInstance *uuid.UUID
		var prevLastHost, prevPrevHost *string
		err := tx.QueryRow(ctx, `
			SELECT active_instance_id, last_host_hash, prev_host_hash
			FROM machines
			WHERE machine_id = $1
			FOR UPDATE`, machineID).Scan(&prevInstance, &prevLastHost, &prevPrevHost)
		if errors.Is(err, pgx.ErrNoRows) {
			var inst any
			if instanceID != uuid.Nil() {
				inst = instanceID
			}
			_, err = tx.Exec(ctx, `
				INSERT INTO machines (machine_id, name, last_seen_at, active_instance_id, last_host_hash)
				VALUES ($1, $2, NOW(), $3, NULLIF($4, ''))
				ON CONFLICT (machine_id) DO NOTHING`, machineID, name, inst, hostHash)
			return err
		}
		if err != nil {
			return err
		}

		instanceConflict := prevInstance != nil && *prevInstance != uuid.Nil() && instanceID != uuid.Nil() && *prevInstance != instanceID
		lastHost := ""
		if prevLastHost != nil {
			lastHost = *prevLastHost
		}
		prevHost := ""
		if prevPrevHost != nil {
			prevHost = *prevPrevHost
		}
		hostBounce := hostHash != "" && lastHost != "" && hostHash != lastHost && prevHost == hostHash
		conflict := instanceConflict || hostBounce

		nextPrevHost := prevHost
		nextLastHost := lastHost
		if hostHash != "" {
			if lastHost != "" && hostHash != lastHost {
				nextPrevHost = lastHost
			}
			nextLastHost = hostHash
		}
		var inst any
		if instanceID != uuid.Nil() {
			inst = instanceID
		}
		return tx.QueryRow(ctx, `
			UPDATE machines
			SET name = COALESCE(NULLIF($2, ''), name),
			    last_seen_at = NOW(),
			    active_instance_id = COALESCE($3, active_instance_id),
			    last_host_hash = NULLIF($4, ''),
			    prev_host_hash = NULLIF($5, ''),
			    duplicate_detected_at = CASE WHEN $6 THEN NOW() ELSE duplicate_detected_at END
			WHERE machine_id = $1
			RETURNING COALESCE(duplicate_detected_at > NOW() - INTERVAL '24 hours', FALSE)`,
			machineID, name, inst, nextLastHost, nextPrevHost, conflict).Scan(&duplicate)
	})
	if err != nil {
		return false, fmt.Errorf("touch machine: %w", err)
	}
	return duplicate, nil
}

// GetOrCreateRepo finds or creates a repo by identity, returns the PostgreSQL ID
func (p *PgPool) GetOrCreateRepo(ctx context.Context, identity string) (int64, error) {
	var id int64
	err := p.pool.QueryRow(ctx, `
		INSERT INTO repos (identity)
		VALUES ($1)
		ON CONFLICT (identity) DO UPDATE SET identity = EXCLUDED.identity
		RETURNING id
	`, identity).Scan(&id)
	if err != nil {
		return 0, fmt.Errorf("get or create repo: %w", err)
	}
	return id, nil
}

const getOrCreateCommitSQL = `INSERT INTO commits (repo_id, sha, author, subject, timestamp)
	VALUES ($1, $2, $3, $4, $5)
	ON CONFLICT (repo_id, sha) DO UPDATE SET sha = EXCLUDED.sha
	RETURNING id`

// GetOrCreateCommit finds or creates a commit, returns the PostgreSQL ID
func (p *PgPool) GetOrCreateCommit(ctx context.Context, repoID int64, sha, author, subject string, timestamp time.Time) (int64, error) {
	var id int64
	err := p.pool.QueryRow(ctx, getOrCreateCommitSQL, repoID, sha, sanitizePostgresText(author), sanitizePostgresText(subject), timestamp).Scan(&id)
	if err != nil {
		return 0, fmt.Errorf("get or create commit: %w", err)
	}
	return id, nil
}

type commitLookup struct {
	repoID               int64
	sha, author, subject string
	timestamp            time.Time
}

// GetOrCreateCommits resolves commits in one round trip, retrying individually
// when a batch fails so one bad commit does not block the others.
func (p *PgPool) GetOrCreateCommits(ctx context.Context, commits []commitLookup) ([]int64, []bool, error) {
	if len(commits) == 0 {
		return nil, nil, nil
	}
	batch := &pgx.Batch{}
	for _, c := range commits {
		batch.Queue(getOrCreateCommitSQL, c.repoID, c.sha, sanitizePostgresText(c.author), sanitizePostgresText(c.subject), c.timestamp)
	}
	ids := make([]int64, len(commits))
	success := make([]bool, len(commits))
	br := p.pool.SendBatch(ctx, batch)
	var firstErr error
	for i := range commits {
		if err := br.QueryRow().Scan(&ids[i]); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if err := br.Close(); err != nil && firstErr == nil {
		firstErr = err
	}
	if firstErr == nil {
		for i := range success {
			success[i] = true
		}
		return ids, success, nil
	}
	if len(commits) == 1 {
		return ids, success, firstErr
	}
	firstErr = nil
	for i, c := range commits {
		id, err := p.GetOrCreateCommit(ctx, c.repoID, c.sha, c.author, c.subject, c.timestamp)
		if err != nil {
			firstErr = preferredSyncError(firstErr, err)
			continue
		}
		ids[i], success[i] = id, true
	}
	return ids, success, firstErr
}

// Tx runs a function within a transaction
func (p *PgPool) Tx(ctx context.Context, fn func(tx pgx.Tx) error) error {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin transaction: %w", err)
	}
	defer func() {
		if err := tx.Rollback(ctx); err != nil && !errors.Is(err, pgx.ErrTxClosed) {
			return
		}
	}()

	if err := fn(tx); err != nil {
		return err
	}

	return tx.Commit(ctx)
}

// Applying or rebasing a fix is local to one checkout. Its completed attempt
// still syncs its prompt, review, and metadata to other machines as done.
func postgresJobStatus(status string) string {
	if status == "applied" || status == "rebased" {
		return "done"
	}
	return status
}

const pgResolveSyncedLegacySQL = `UPDATE legacy_reviews SET resolved_at = COALESCE(resolved_at, clock_timestamp())
 WHERE uuid = $1 AND $2::jsonb IS NOT NULL AND $2::jsonb->'legacy' IS NULL AND NOT $3::boolean
 AND EXISTS (SELECT 1 FROM reviews WHERE reviews.uuid = $1 AND reviews.structured_output = $2::jsonb)`

// errSyncRowRejected marks a row that sync cannot upload for an application
// reason, such as failed local checks or a conflicting experiment, rather
// than a PostgreSQL failure.
var errSyncRowRejected = errors.New("sync row rejected")

var errReviewAttemptPending = errors.New("review attempt association is pending; retry after producer sync")

// A metadata repair is a mirror-side change every machine must pull, including
// the previous editor. As with legacy conversion, a distinct writer prevents
// the normal echo filter from hiding the repaired association and peer edits.
func reviewSyncMachineID(r SyncableReview) uuid.UUID {
	if r.MetadataOnly {
		return uuid.New()
	}
	return r.UpdatedByMachineID
}

// Keep a converted document when a peer closes its cached legacy envelope.
// The closure still applies; $16 identifies that mixed result as mirror-authored
// so the closing machine also pulls the conversion.
const pgKeepConvertedReview = `(EXCLUDED.structured_output->'legacy' IS NOT NULL
 AND reviews.structured_output IS NOT NULL AND reviews.structured_output->'legacy' IS NULL)`

// pgIncomingCloseWins is true when a non-metadata push carries a strictly newer
// (closed_updated_at, closed_updated_by_machine_id) state than PostgreSQL holds,
// or when neither side has a close timestamp (predating close timestamps).
const pgIncomingCloseWins = `(NOT $14::boolean AND (
 (reviews.closed_updated_at IS NULL AND EXCLUDED.closed_updated_at IS NULL)
 OR (EXCLUDED.closed_updated_at IS NOT NULL AND (
  reviews.closed_updated_at IS NULL
  OR EXCLUDED.closed_updated_at > reviews.closed_updated_at
  OR (EXCLUDED.closed_updated_at = reviews.closed_updated_at
   AND COALESCE(EXCLUDED.closed_updated_by_machine_id, '00000000-0000-0000-0000-000000000000'::uuid)
     > COALESCE(reviews.closed_updated_by_machine_id, '00000000-0000-0000-0000-000000000000'::uuid))))))`

const pgIncomingCloseChanged = `(` + pgIncomingCloseWins + ` AND (
 reviews.closed IS DISTINCT FROM EXCLUDED.closed
 OR reviews.closed_updated_at IS DISTINCT FROM EXCLUDED.closed_updated_at
 OR reviews.closed_updated_by_machine_id IS DISTINCT FROM EXCLUDED.closed_updated_by_machine_id))`

// pgAttemptAssocChanged is true when a push updates the review's producing
// attempt association to match PostgreSQL's current review_jobs attempt.
const pgAttemptAssocChanged = `(
 reviews.job_enqueued_at IS DISTINCT FROM EXCLUDED.job_enqueued_at
 OR reviews.job_source_machine_id IS DISTINCT FROM EXCLUDED.job_source_machine_id)`

// pgMetadataChanged is true only when a metadata-only repair actually updates
// the review's producing attempt association. No-op metadata pushes leave
// updated_by_machine_id and updated_at untouched so they do not trigger false pulls.
const pgMetadataChanged = `($14::boolean AND ` + pgAttemptAssocChanged + `)`

// pgRelayKeepsContent protects existing non-legacy review content when a
// non-owner machine ($19, pusher != job_source_machine_id) pushes a review.
// A non-owner may still insert a missing review, advance close state via LWW,
// or upgrade an unstructured legacy envelope to a converted structured review.
const pgRelayKeepsContent = `($19::boolean AND (
 reviews.structured_output IS NULL
 OR reviews.structured_output->'legacy' IS NULL
 OR EXCLUDED.structured_output IS NULL
 OR EXCLUDED.structured_output->'legacy' IS NOT NULL))`

// pgKeepReviewContent is true when an upsert must not overwrite existing
// review content: metadata-only repairs ($14), non-owner relays ($19) against
// non-legacy reviews, or a legacy envelope pushed against a converted review.
const pgKeepReviewContent = `($14::boolean OR ` + pgRelayKeepsContent + ` OR ` + pgKeepConvertedReview + `)`

// pgUpsertReviewSQL merges a pushed review. A NULL verdict normally keeps the
// central value so an older sender cannot wipe one. Two cases must end
// unrated even if a legacy verdict was stored before: output that is not a
// review ($12), and free-form task or insights jobs, looked up by job type.
// Open/closed state uses last-write-wins by (closed_updated_at, closed_updated_by_machine_id)
// so a late-synced offline edit cannot revert a newer close or reopen.
// Lock the parent while accepting a review. An offline edit to the same
// canonical review may predate historical attempt repair; retain the corrected
// parent identity while applying that edit. A different obsolete UUID is ignored.
// If the parent arrived before its review association, defer the editor's pull
// so it cannot retire a pending edit before that association is repaired.
const pgUpsertReviewSQL = `
 WITH locked_job AS MATERIALIZED (
 SELECT enqueued_at, source_machine_id, status FROM review_jobs WHERE uuid = $2 FOR SHARE
 ), current_attempt AS (
 SELECT j.enqueued_at, j.source_machine_id FROM locked_job j
 WHERE j.status IN ('done', 'applied', 'rebased') AND (
 (j.enqueued_at = $13 AND j.source_machine_id = $15)
 OR EXISTS (
 SELECT 1 FROM reviews r WHERE r.uuid = $1 AND r.job_uuid = $2
 AND r.job_enqueued_at = j.enqueued_at AND r.job_source_machine_id = j.source_machine_id
 AND NOT EXISTS (SELECT 1 FROM reviews newer WHERE newer.job_uuid = r.job_uuid
 AND newer.job_enqueued_at = r.job_enqueued_at AND newer.job_source_machine_id = r.job_source_machine_id
 AND (newer.created_at, newer.id) > (r.created_at, r.id))))
 UNION ALL SELECT $13::timestamptz, $15::uuid WHERE NOT EXISTS (SELECT 1 FROM locked_job)
 ), locked_review AS MATERIALIZED (
 SELECT to_jsonb(r) AS record FROM reviews r WHERE r.uuid = $1 FOR UPDATE
 ), eligible_review AS (
 SELECT record FROM locked_review
 WHERE record->>'output' <> '' AND $7::jsonb IS NOT NULL AND NOT $14::boolean
 AND NOT ($19::boolean AND (record->'structured_output' IS NULL OR record->'structured_output'->'legacy' IS NULL))
 ), archived AS (
 INSERT INTO legacy_reviews (uuid, record, migration_error, resolved_at)
 SELECT $1, COALESCE((SELECT record || jsonb_build_object('job_enqueued_at', a.enqueued_at, 'job_source_machine_id', a.source_machine_id) FROM eligible_review), jsonb_build_object('uuid', $1::uuid, 'job_uuid', $2::uuid, 'agent', $3::text,
 'prompt', ''::text, 'output', $7::jsonb->'legacy'->>'markdown', 'closed', $5::boolean,
 'closed_updated_at', $17::timestamptz, 'closed_updated_by_machine_id', $18::uuid,
 'verdict_bool', $6::boolean, 'structured_output', $7::jsonb,
 'reviewed_file_count', $8::integer, 'excluded_file_count', $9::integer,
 'updated_by_machine_id', $10::uuid, 'created_at', $11::timestamptz, 'job_enqueued_at', a.enqueued_at, 'job_source_machine_id', a.source_machine_id)),
 CASE WHEN $7::jsonb->'legacy' IS NOT NULL THEN 'Unstructured historical review' ELSE '' END,
 CASE WHEN $7::jsonb->'legacy' IS NULL THEN clock_timestamp() ELSE NULL END
 FROM current_attempt a WHERE (($7::jsonb->'legacy' IS NOT NULL AND NOT ($19::boolean AND EXISTS (SELECT 1 FROM locked_review))) OR EXISTS (SELECT 1 FROM eligible_review))
 ON CONFLICT DO NOTHING RETURNING 1
 ), resolved AS (
 UPDATE legacy_reviews SET record = record || jsonb_build_object('job_enqueued_at', a.enqueued_at, 'job_source_machine_id', a.source_machine_id),
 resolved_at = CASE WHEN NOT $14::boolean AND $7::jsonb IS NOT NULL AND $7::jsonb->'legacy' IS NULL
 THEN COALESCE(resolved_at, clock_timestamp()) ELSE resolved_at END
 FROM current_attempt a WHERE uuid = $1 AND (SELECT count(*) FROM locked_review) >= 0
 AND (NOT $19::boolean OR NOT EXISTS (SELECT 1 FROM locked_review) OR ($7::jsonb IS NOT NULL AND $7::jsonb->'legacy' IS NULL))
 ), written AS (
 INSERT INTO reviews (
			uuid, job_uuid, agent, prompt, output, closed, closed_updated_at, closed_updated_by_machine_id,
			verdict_bool, structured_output, reviewed_file_count, excluded_file_count,
			updated_by_machine_id, created_at, updated_at, job_enqueued_at, job_source_machine_id
		) SELECT $1, $2, $3, '', CASE WHEN $7::jsonb IS NOT NULL THEN '' ELSE $4 END, $5, $17::timestamptz, $18::uuid,
 CASE WHEN EXISTS (SELECT 1 FROM review_jobs j WHERE j.uuid = $2 AND j.job_type IN ('task', 'insights'))
				THEN NULL ELSE $6::boolean END,
			$7, $8, $9, $10, $11, clock_timestamp(), a.enqueued_at, a.source_machine_id
 FROM current_attempt a WHERE ($7::jsonb IS NOT NULL OR NOT EXISTS (SELECT 1 FROM review_jobs j WHERE j.uuid = $2
 AND j.job_type IN ('review','range','dirty','synthesis','compact','goal_review')))
 AND (SELECT count(*) FROM archived) >= 0
 ON CONFLICT (uuid) DO UPDATE SET
			job_enqueued_at = EXCLUDED.job_enqueued_at,
			job_source_machine_id = EXCLUDED.job_source_machine_id,
			closed = CASE WHEN ` + pgIncomingCloseWins + ` THEN EXCLUDED.closed ELSE reviews.closed END,
			closed_updated_at = CASE WHEN ` + pgIncomingCloseWins + ` THEN EXCLUDED.closed_updated_at ELSE reviews.closed_updated_at END,
			closed_updated_by_machine_id = CASE WHEN ` + pgIncomingCloseWins + ` THEN EXCLUDED.closed_updated_by_machine_id ELSE reviews.closed_updated_by_machine_id END,
 output = CASE WHEN ` + pgKeepReviewContent + ` THEN reviews.output ELSE EXCLUDED.output END,
			verdict_bool = CASE
				WHEN ` + pgKeepReviewContent + ` THEN reviews.verdict_bool
				WHEN $12::boolean THEN NULL
 WHEN EXCLUDED.structured_output->'legacy' IS NOT NULL THEN EXCLUDED.verdict_bool
				WHEN EXISTS (SELECT 1 FROM review_jobs j WHERE j.uuid = EXCLUDED.job_uuid AND j.job_type IN ('task', 'insights')) THEN NULL
				ELSE COALESCE(EXCLUDED.verdict_bool, reviews.verdict_bool) END,
			structured_output = CASE WHEN ` + pgKeepReviewContent + ` THEN reviews.structured_output ELSE COALESCE(EXCLUDED.structured_output, reviews.structured_output) END,
			reviewed_file_count = CASE WHEN ` + pgKeepReviewContent + ` THEN reviews.reviewed_file_count ELSE COALESCE(EXCLUDED.reviewed_file_count, reviews.reviewed_file_count) END,
			excluded_file_count = CASE WHEN ` + pgKeepReviewContent + ` THEN reviews.excluded_file_count ELSE COALESCE(EXCLUDED.excluded_file_count, reviews.excluded_file_count) END,
			updated_by_machine_id = CASE
				WHEN ` + pgKeepConvertedReview + ` THEN $16::uuid
				WHEN ` + pgMetadataChanged + ` THEN EXCLUDED.updated_by_machine_id
				WHEN ` + pgRelayKeepsContent + ` THEN CASE WHEN ` + pgIncomingCloseChanged + ` THEN COALESCE(EXCLUDED.closed_updated_by_machine_id, EXCLUDED.updated_by_machine_id) ELSE reviews.updated_by_machine_id END
				WHEN ` + pgIncomingCloseChanged + `
				  OR (NOT $14::boolean AND (
				    (EXCLUDED.structured_output IS NOT NULL AND reviews.structured_output IS DISTINCT FROM EXCLUDED.structured_output)
				    OR (EXCLUDED.output IS DISTINCT FROM reviews.output)
				    OR (EXCLUDED.verdict_bool IS DISTINCT FROM reviews.verdict_bool)
				    OR (EXCLUDED.reviewed_file_count IS NOT NULL AND reviews.reviewed_file_count IS DISTINCT FROM EXCLUDED.reviewed_file_count)
				    OR (EXCLUDED.excluded_file_count IS NOT NULL AND reviews.excluded_file_count IS DISTINCT FROM EXCLUDED.excluded_file_count)
				  ))
				THEN EXCLUDED.updated_by_machine_id
				ELSE reviews.updated_by_machine_id END,
			updated_at = CASE
				WHEN ` + pgKeepConvertedReview + ` OR ` + pgAttemptAssocChanged + ` OR ` + pgIncomingCloseChanged + `
				  OR (NOT ` + pgKeepReviewContent + ` AND (
				    (EXCLUDED.structured_output IS NOT NULL AND reviews.structured_output IS DISTINCT FROM EXCLUDED.structured_output)
				    OR (EXCLUDED.output IS DISTINCT FROM reviews.output)
				    OR (EXCLUDED.verdict_bool IS DISTINCT FROM reviews.verdict_bool)
				    OR (EXCLUDED.reviewed_file_count IS NOT NULL AND reviews.reviewed_file_count IS DISTINCT FROM EXCLUDED.reviewed_file_count)
				    OR (EXCLUDED.excluded_file_count IS NOT NULL AND reviews.excluded_file_count IS DISTINCT FROM EXCLUDED.excluded_file_count)
				  ))
				THEN clock_timestamp()
				ELSE reviews.updated_at END
 RETURNING closed, closed_updated_at, closed_updated_by_machine_id, updated_by_machine_id, updated_at
 )
 SELECT EXISTS (SELECT 1 FROM written),
 NOT EXISTS (SELECT 1 FROM current_attempt) AND EXISTS (
 SELECT 1 FROM locked_job j
 WHERE j.status IN ('done', 'applied', 'rebased')
 AND EXISTS (SELECT 1 FROM reviews r WHERE r.uuid = $1 AND r.job_uuid = $2)
 AND NOT EXISTS (SELECT 1 FROM reviews r WHERE r.job_uuid = $2
 AND r.job_enqueued_at = j.enqueued_at AND r.job_source_machine_id = j.source_machine_id)),
 (SELECT closed FROM written LIMIT 1),
 (SELECT closed_updated_at FROM written LIMIT 1),
 (SELECT closed_updated_by_machine_id FROM written LIMIT 1),
 (SELECT updated_by_machine_id FROM written LIMIT 1),
 (SELECT updated_at FROM written LIMIT 1)
`

// syncedReviewVerdict returns the verdict to store for a pushed review and
// whether its output is not a review at all, mirroring the SQLite pull path.
func syncedReviewVerdict(r SyncableReview) (*bool, bool) {
	if len(r.StructuredOutput) == 0 && storage.ClassifyOutput(r.Output) != storage.OutputReviewed {
		return nil, true
	}
	return r.VerdictBool, false
}

func (p *PgPool) UpsertExperimentDefinition(ctx context.Context, definition storage.SyncableExperimentDefinition) error {
	if _, err := p.pool.Exec(ctx, `
		INSERT INTO experiment_definitions (
			experiment_id, definition_hash, definition_json, first_seen_at, source_machine_id
		) VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT(experiment_id) DO NOTHING`, definition.ExperimentID,
		definition.DefinitionHash, definition.DefinitionJSON, definition.FirstSeenAt,
		definition.SourceMachineID); err != nil {
		return err
	}
	var storedHash string
	if err := p.pool.QueryRow(ctx,
		`SELECT definition_hash FROM experiment_definitions WHERE experiment_id = $1`,
		definition.ExperimentID).Scan(&storedHash); err != nil {
		return err
	}
	if storedHash != definition.DefinitionHash {
		return fmt.Errorf("%w: experiment definition conflict for %q", errSyncRowRejected, definition.ExperimentID)
	}
	return nil
}

// UpsertExperimentAssignments stores assignments in one transaction. If that
// fails, it stores them one at a time and stops at the first failure. It returns
// how many leading assignments PostgreSQL now holds. Repeating a call is safe.
func (p *PgPool) UpsertExperimentAssignments(ctx context.Context, assignments []storage.SyncableExperimentAssignment) (int, error) {
	if len(assignments) == 0 {
		return 0, nil
	}
	err := p.upsertExperimentAssignmentsTx(ctx, assignments)
	if err == nil {
		return len(assignments), nil
	}
	if len(assignments) == 1 {
		return 0, err
	}
	for i := range assignments {
		if err := p.upsertExperimentAssignmentsTx(ctx, assignments[i:i+1]); err != nil {
			return i, err
		}
	}
	return len(assignments), nil
}

// pgLockReviewUnitsSQL takes locks in key order so that two overlapping pushes
// cannot deadlock.
const pgLockReviewUnitsSQL = `
	SELECT pg_advisory_xact_lock(key)
	FROM (
		SELECT DISTINCT hashtextextended(kind || ':' || unit_uuid::text, 0) AS key
		FROM unnest($1::text[], $2::uuid[]) AS unit(kind, unit_uuid)
		ORDER BY key
	) ordered`

const pgInsertExperimentAssignmentsSQL = `
	INSERT INTO experiment_assignments (
		review_unit_kind, review_unit_uuid, experiment_id, arm, subject_hash,
		effective_config_hash, effective_config_json, assigned_at, source_machine_id
	)
	SELECT kind, unit_uuid::text, experiment_id, arm, subject_hash,
	       config_hash, config_json, assigned_at, machine_id
	FROM unnest($1::text[], $2::uuid[], $3::text[], $4::text[], $5::text[],
	            $6::text[], $7::text[], $8::timestamptz[], $9::uuid[])
	  AS pushed(kind, unit_uuid, experiment_id, arm, subject_hash,
	            config_hash, config_json, assigned_at, machine_id)
	ON CONFLICT(review_unit_kind, review_unit_uuid, experiment_id) DO NOTHING`

const pgConflictingExperimentAssignmentSQL = `
	SELECT stored.review_unit_kind || '/' || stored.review_unit_uuid
	FROM unnest($1::text[], $2::uuid[], $3::text[], $4::text[], $5::text[],
	            $6::text[], $7::text[])
	  AS pushed(kind, unit_uuid, experiment_id, arm, subject_hash, config_hash, config_json)
	JOIN experiment_assignments stored
	  ON stored.review_unit_kind = pushed.kind
	 AND stored.review_unit_uuid = pushed.unit_uuid::text
	WHERE (stored.experiment_id, stored.arm, stored.subject_hash,
	       stored.effective_config_hash, stored.effective_config_json)
	   <> (pushed.experiment_id, pushed.arm, pushed.subject_hash,
	       pushed.config_hash, pushed.config_json)
	LIMIT 1`

func (p *PgPool) upsertExperimentAssignmentsTx(ctx context.Context, assignments []storage.SyncableExperimentAssignment) error {
	n := len(assignments)
	kinds, units := make([]string, n), make([]uuid.UUID, n)
	experimentIDs, arms, subjects := make([]string, n), make([]string, n), make([]string, n)
	configHashes, configs := make([]string, n), make([]string, n)
	assignedAt, machines := make([]time.Time, n), make([]uuid.UUID, n)
	for i, a := range assignments {
		if err := storage.ValidateExperimentAssignment(
			a.ReviewUnitKind, a.ReviewUnitUUID, a.ExperimentID, a.Arm,
			a.SubjectHash, a.EffectiveConfigHash, a.EffectiveConfigJSON,
		); err != nil {
			return fmt.Errorf("%w: %w", errSyncRowRejected, err)
		}
		kinds[i], units[i] = a.ReviewUnitKind, a.ReviewUnitUUID
		experimentIDs[i], arms[i], subjects[i] = a.ExperimentID, a.Arm, a.SubjectHash
		configHashes[i], configs[i] = a.EffectiveConfigHash, a.EffectiveConfigJSON
		assignedAt[i], machines[i] = a.AssignedAt, a.SourceMachineID
	}
	return p.Tx(ctx, func(tx pgx.Tx) error {
		// The schema deliberately permits multiple experiment IDs per review
		// unit for a future active/passive design. Serialize today's
		// one-experiment policy in application code so concurrent sync workers
		// cannot both miss each other's insert.
		batch := &pgx.Batch{}
		batch.Queue(pgLockReviewUnitsSQL, kinds, units)
		batch.Queue(pgInsertExperimentAssignmentsSQL, kinds, units, experimentIDs, arms, subjects,
			configHashes, configs, assignedAt, machines)
		var conflict string
		batch.Queue(pgConflictingExperimentAssignmentSQL, kinds, units, experimentIDs, arms, subjects,
			configHashes, configs).QueryRow(func(row pgx.Row) error {
			if err := row.Scan(&conflict); !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			return nil
		})
		if err := tx.SendBatch(ctx, batch).Close(); err != nil {
			return fmt.Errorf("store experiment assignments: %w", err)
		}
		if conflict != "" {
			return fmt.Errorf("%w: conflicting experiment assignment for %s", errSyncRowRejected, conflict)
		}
		return nil
	})
}

func (p *PgPool) PullExperimentDefinitions(ctx context.Context) ([]storage.SyncableExperimentDefinition, error) {
	rows, err := p.pool.Query(ctx, `
		SELECT experiment_id, definition_hash, definition_json, first_seen_at, source_machine_id
		FROM experiment_definitions
		ORDER BY experiment_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var definitions []storage.SyncableExperimentDefinition
	for rows.Next() {
		var definition storage.SyncableExperimentDefinition
		if err := rows.Scan(&definition.ExperimentID, &definition.DefinitionHash,
			&definition.DefinitionJSON, &definition.FirstSeenAt,
			&definition.SourceMachineID); err != nil {
			return nil, err
		}
		definitions = append(definitions, definition)
	}
	return definitions, rows.Err()
}

const pgPullExperimentAssignmentsQuery = `
		SELECT a.review_unit_kind, a.review_unit_uuid::uuid, a.experiment_id, a.arm, a.subject_hash,
		       a.effective_config_hash, a.effective_config_json, a.assigned_at, a.source_machine_id,
		       a.inserted_at, a.id
		FROM experiment_assignments a
		WHERE (a.inserted_at, a.id) > ($1, $2)
		ORDER BY a.inserted_at, a.id
		LIMIT $3`

func (p *PgPool) PullExperimentAssignments(
	ctx context.Context, cursor string, limit int,
) ([]storage.SyncableExperimentAssignment, string, error) {
	var cursorTime time.Time
	var cursorID int64
	if cursor != "" {
		cursorTime, cursorID, _ = parseTimestampIDCursor(cursor)
	}
	rows, err := p.pool.Query(ctx, pgPullExperimentAssignmentsQuery, cursorTime, cursorID, limit)
	if err != nil {
		return nil, cursor, fmt.Errorf("query experiment assignments: %w", err)
	}
	defer rows.Close()
	var assignments []storage.SyncableExperimentAssignment
	var lastInsertedAt time.Time
	var lastID int64
	for rows.Next() {
		var assignment storage.SyncableExperimentAssignment
		if err := rows.Scan(&assignment.ReviewUnitKind, &assignment.ReviewUnitUUID,
			&assignment.ExperimentID, &assignment.Arm, &assignment.SubjectHash,
			&assignment.EffectiveConfigHash, &assignment.EffectiveConfigJSON,
			&assignment.AssignedAt,
			&assignment.SourceMachineID, &lastInsertedAt, &lastID); err != nil {
			return nil, cursor, fmt.Errorf("scan experiment assignment: %w", err)
		}
		assignments = append(assignments, assignment)
	}
	if err := rows.Err(); err != nil {
		return nil, cursor, fmt.Errorf("experiment assignment rows: %w", err)
	}
	newCursor := cursor
	if len(assignments) > 0 {
		newCursor = formatTimestampIDCursor(lastInsertedAt, lastID)
	}
	return assignments, newCursor, nil
}

// InsertResponse inserts a response in PostgreSQL (append-only, no updates)
func (p *PgPool) InsertResponse(ctx context.Context, r SyncableResponse) error {
	_, err := p.pool.Exec(ctx, pgInsertResponseSQL, r.UUID, r.JobUUID, r.Responder, r.Response, storage.NormalizeResponseSource(r.Source), r.SourceMachineID, r.CreatedAt)
	return err
}

const pgInsertResponseSQL = `
	INSERT INTO responses (
		uuid, job_uuid, responder, response, source, source_machine_id, created_at
	) VALUES ($1, $2, $3, $4, $5, $6, $7)
	ON CONFLICT (uuid) DO NOTHING`

// PulledJob represents a job pulled from PostgreSQL
type PulledJob struct {
	// CurrentReviewUUID identifies the canonical review in the same snapshot
	// as the parent, so a historical attempt repair can retain local edits.
	CurrentReviewUUID     *uuid.UUID
	UUID                  uuid.UUID
	RepoIdentity          string
	RepoIdentitySource    string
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
}

// pgPulledJobPromptExpr selects the prompt a pulled job j stores. A completed
// job whose prompt a rerun rebuilds takes its newest review's prompt when that
// review has one: releases before job_content kept the complete prompt on the
// review and never updated the job's copy on a rerun. Later releases keep the
// prompt on the job and push reviews without one. The job's copy wins for a
// job whose latest attempt did not complete, for jobs that reuse their stored
// prompt on a rerun, and over a review copy that only points to a prompt file.
// A completed job without a prompt of its own, from before review_jobs.prompt
// existed, takes its newest review's prompt.
var pgPulledJobPromptExpr = `COALESCE(
	CASE WHEN j.status IN ('done', 'applied', 'rebased') AND COALESCE(j.job_type, 'review') NOT IN ` + storage.StoredPromptJobTypesSQL + `
		THEN ` + storage.WithoutPromptFileHandoff(pgNewestReviewPrompt(`TRUE`)) + ` END,
	NULLIF(j.prompt, ''),
	CASE WHEN j.status IN ('done', 'applied', 'rebased') THEN ` + pgNewestReviewPrompt(`rv.prompt != ''`) + ` END,
	'')`

// pgNewestReviewPrompt selects the prompt of job j's newest review matching
// filter, or NULL.
func pgNewestReviewPrompt(filter string) string {
	return `(SELECT NULLIF(rv.prompt, '') FROM reviews rv WHERE rv.job_uuid = j.uuid AND rv.job_enqueued_at = j.enqueued_at AND rv.job_source_machine_id = j.source_machine_id AND ` + filter + `
		ORDER BY rv.created_at DESC, rv.id DESC LIMIT 1)`
}

// OFFSET 0 keeps the generic plan from sorting every remaining job before LIMIT.
var pgPullJobsQuery = `
		SELECT
			j.uuid, parent.identity, COALESCE(j.repo_identity_source, ''), COALESCE(parent.sha, ''), COALESCE(parent.author, ''), COALESCE(parent.subject, ''), COALESCE(parent.timestamp, '1970-01-01'::timestamptz),
			j.git_ref, COALESCE(j.branch, ''), COALESCE(j.session_id, ''), COALESCE(j.session_cli, ''), NULLIF(j.resume_source_job_uuid, '')::uuid, j.agent, COALESCE(j.model, ''), COALESCE(j.provider, ''), COALESCE(j.requested_model, ''), COALESCE(j.requested_provider, ''), COALESCE(j.reasoning, ''), COALESCE(j.job_type, 'review'), COALESCE(j.review_type, ''), j.rubric_sha256, COALESCE(j.patch_id, ''), j.status, j.agentic, COALESCE(j.agent_invoked, FALSE), j.attempt_dropped,
			j.enqueued_at, j.started_at, j.finished_at,
			` + pgPulledJobPromptExpr + `,
			j.diff_content, j.dirty_files, COALESCE(j.error, ''), COALESCE(j.token_usage, ''),
			COALESCE(j.worktree_path, ''), COALESCE(j.source, ''), COALESCE(j.min_severity, ''), COALESCE(j.backup_agent, ''), COALESCE(j.backup_model, ''),
			NULLIF(j.panel_run_uuid, '')::uuid, COALESCE(j.panel_role, ''), COALESCE(j.panel_name, ''), COALESCE(j.panel_member_name, ''), COALESCE(j.panel_member_index, 0), COALESCE(j.panel_member_config_json, ''), COALESCE(j.non_voting, FALSE),
			j.source_machine_id, j.updated_at, j.id,
			(SELECT rv.uuid FROM reviews rv WHERE rv.job_uuid = j.uuid
			 AND rv.job_enqueued_at = j.enqueued_at AND rv.job_source_machine_id = j.source_machine_id
			 ORDER BY rv.created_at DESC, rv.id DESC LIMIT 1)
		FROM review_jobs j
		CROSS JOIN LATERAL (
			SELECT r.identity, c.sha, c.author, c.subject, c.timestamp
			FROM repos r
			LEFT JOIN commits c ON c.id = j.commit_id
			WHERE r.id = j.repo_id
			OFFSET 0
		) parent
		WHERE (j.updated_at, j.id) > ($1, $2)
		ORDER BY j.updated_at, j.id
		LIMIT $3
	`

// PullJobs fetches jobs from PostgreSQL updated after the given cursor.
// Cursor format: "updated_at id" (space-separated) or empty for first pull.
// Includes rows carrying this machine's own ID so restored backups and copied
// databases recover missing jobs; local upsert treats unchanged rows as no-ops.
func (p *PgPool) PullJobs(ctx context.Context, cursor string, limit int) ([]PulledJob, string, error) {
	var cursorTime time.Time
	var cursorID int64

	if cursor != "" {
		var ts string
		_, err := fmt.Sscanf(cursor, "%s %d", &ts, &cursorID)
		if err == nil {
			cursorTime, _ = time.Parse(time.RFC3339Nano, ts)
		}
	}

	rows, err := p.pool.Query(ctx, pgPullJobsQuery, cursorTime, cursorID, limit)
	if err != nil {
		return nil, cursor, fmt.Errorf("query jobs: %w", err)
	}
	defer rows.Close()

	var jobs []PulledJob
	var lastUpdatedAt time.Time
	var lastID int64

	for rows.Next() {
		var j PulledJob
		var diffContent *string
		var dirtyFiles *string

		err := rows.Scan(
			&j.UUID, &j.RepoIdentity, &j.RepoIdentitySource, &j.CommitSHA, &j.CommitAuthor, &j.CommitSubject, &j.CommitTimestamp,
			&j.GitRef, &j.Branch, &j.SessionID, &j.SessionCLI, &j.ResumeSourceJobUUID, &j.Agent, &j.Model, &j.Provider, &j.RequestedModel, &j.RequestedProvider, &j.Reasoning, &j.JobType, &j.ReviewType, &j.RubricSHA256, &j.PatchID, &j.Status, &j.Agentic, &j.AgentInvoked, &j.AttemptDropped,
			&j.EnqueuedAt, &j.StartedAt, &j.FinishedAt,
			&j.Prompt, &diffContent, &dirtyFiles, &j.Error, &j.TokenUsage,
			&j.WorktreePath, &j.Source, &j.MinSeverity, &j.BackupAgent, &j.BackupModel,
			&j.PanelRunUUID, &j.PanelRole, &j.PanelName, &j.PanelMemberName, &j.PanelMemberIndex, &j.PanelMemberConfigJSON, &j.NonVoting,
			&j.SourceMachineID, &j.UpdatedAt, &lastID, &j.CurrentReviewUUID,
		)
		if err != nil {
			return nil, cursor, fmt.Errorf("scan job: %w", err)
		}

		j.DiffContent = diffContent
		if dirtyFiles != nil {
			j.DirtyFiles = storage.DecodeDirtyFiles(*dirtyFiles)
		}
		lastUpdatedAt = j.UpdatedAt
		jobs = append(jobs, j)
	}

	if err := rows.Err(); err != nil {
		return nil, cursor, fmt.Errorf("rows error: %w", err)
	}

	// Update cursor if we got results
	newCursor := cursor
	if len(jobs) > 0 {
		newCursor = fmt.Sprintf("%s %d", lastUpdatedAt.Format(time.RFC3339Nano), lastID)
	}

	return jobs, newCursor, nil
}

// PulledReview represents a review pulled from PostgreSQL
type PulledReview struct {
	UUID    uuid.UUID
	JobUUID uuid.UUID
	Agent   string
	// JobPrompt is the prompt the review's job now stores in PostgreSQL. A
	// review can arrive after its job, so pulling it refreshes that prompt.
	// JobEnqueuedAt and JobSourceMachineID identify the producing attempt.
	JobPrompt                string
	JobEnqueuedAt            time.Time
	JobSourceMachineID       uuid.UUID
	Output                   string
	Closed                   bool
	ClosedUpdatedAt          *time.Time
	ClosedUpdatedByMachineID *uuid.UUID
	VerdictBool              *bool
	StructuredOutput         jsontext.Value
	ReviewedFileCount        *int
	ExcludedFileCount        *int
	UpdatedByMachineID       uuid.UUID
	CreatedAt                time.Time
	UpdatedAt                time.Time
}

// OFFSET 0 keeps the planner from hashing every job.
var pgPullReviewsQuery = `
		SELECT
			r.uuid, r.job_uuid, r.agent, r.output, r.closed,
			r.closed_updated_at, r.closed_updated_by_machine_id,
			r.verdict_bool, r.structured_output, r.reviewed_file_count, r.excluded_file_count,
			r.updated_by_machine_id, r.created_at, r.updated_at, r.id, j.prompt, r.job_enqueued_at, r.job_source_machine_id
		FROM reviews r
		CROSS JOIN LATERAL (
			SELECT ` + pgPulledJobPromptExpr + ` AS prompt
			FROM review_jobs j
			WHERE j.uuid = r.job_uuid
			AND r.job_enqueued_at = j.enqueued_at AND r.job_source_machine_id = j.source_machine_id
			AND j.status IN ('done', 'applied', 'rebased')
			AND NOT EXISTS (
				SELECT 1 FROM reviews newer WHERE newer.job_uuid = r.job_uuid AND newer.job_enqueued_at = r.job_enqueued_at AND newer.job_source_machine_id = r.job_source_machine_id
				AND (newer.created_at, newer.id) > (r.created_at, r.id)
			)
			AND (r.structured_output IS NOT NULL OR j.job_type NOT IN ('review','range','dirty','synthesis','compact','goal_review'))
			OFFSET 0
		) j
		WHERE (r.updated_at, r.id) > ($1, $2)
		ORDER BY r.updated_at, r.id
		LIMIT $3
	`

// PullReviews fetches reviews from PostgreSQL updated after the given cursor.
// Only fetches reviews for jobs in knownJobUUIDs to avoid cursor advancement past unknown jobs.
// PostgreSQL retains previous attempts; SQLite stores only the newest review.
func (p *PgPool) PullReviews(ctx context.Context, knownJobUUIDs map[uuid.UUID]struct{}, cursor string, limit int) ([]PulledReview, string, error) {
	var cursorTime time.Time
	var cursorID int64

	if cursor != "" {
		var ts string
		_, err := fmt.Sscanf(cursor, "%s %d", &ts, &cursorID)
		if err == nil {
			cursorTime, _ = time.Parse(time.RFC3339Nano, ts)
		}
	}

	// If no known jobs, return empty (no reviews can match)
	if len(knownJobUUIDs) == 0 {
		return nil, cursor, nil
	}

	var reviews []PulledReview
	newCursor := cursor
	for {
		rows, err := p.pool.Query(ctx, pgPullReviewsQuery, cursorTime, cursorID, limit)
		if err != nil {
			return nil, cursor, fmt.Errorf("query reviews: %w", err)
		}
		pageSize := 0
		var lastID int64
		for rows.Next() {
			var r PulledReview
			var structuredOutput []byte
			var reviewedFileCount, excludedFileCount *int

			err := rows.Scan(
				&r.UUID, &r.JobUUID, &r.Agent, &r.Output, &r.Closed,
				&r.ClosedUpdatedAt, &r.ClosedUpdatedByMachineID,
				&r.VerdictBool, &structuredOutput, &reviewedFileCount, &excludedFileCount,
				&r.UpdatedByMachineID, &r.CreatedAt, &r.UpdatedAt, &lastID, &r.JobPrompt, &r.JobEnqueuedAt, &r.JobSourceMachineID,
			)
			if err != nil {
				rows.Close()
				return nil, cursor, fmt.Errorf("scan review: %w", err)
			}

			cursorTime, cursorID = r.UpdatedAt, lastID
			pageSize++
			if _, known := knownJobUUIDs[r.JobUUID]; !known {
				continue
			}
			newCursor = formatTimestampIDCursor(r.UpdatedAt, lastID)
			r.StructuredOutput = append(jsontext.Value(nil), structuredOutput...)
			r.ReviewedFileCount = reviewedFileCount
			r.ExcludedFileCount = excludedFileCount
			reviews = append(reviews, r)
			if len(reviews) == limit {
				break
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, cursor, fmt.Errorf("rows error: %w", err)
		}
		if len(reviews) == limit || pageSize < limit {
			break
		}
	}

	return reviews, newCursor, nil
}

// PulledResponse represents a response pulled from PostgreSQL
type PulledResponse struct {
	UUID            uuid.UUID
	JobUUID         uuid.UUID
	Responder       string
	Response        string
	Source          string
	SourceMachineID uuid.UUID
	CreatedAt       time.Time
	InsertedAt      time.Time
}

const pgPullResponsesQuery = `
		SELECT
			r.uuid, r.job_uuid, r.responder, r.response, r.source, r.source_machine_id, r.created_at, r.inserted_at, r.id
		FROM responses r
		WHERE (r.inserted_at, r.id) > ($1, $2)
		ORDER BY r.inserted_at, r.id
		LIMIT $3
	`

// PullResponses fetches responses from PostgreSQL inserted after the given cursor.
// Cursor format: "inserted_at id" (space-separated) or empty for first pull.
func (p *PgPool) PullResponses(ctx context.Context, cursor string, limit int) ([]PulledResponse, string, error) {
	var cursorTime time.Time
	var cursorID int64
	if cursor != "" {
		var ok bool
		cursorTime, cursorID, ok = parseTimestampIDCursor(cursor)
		if !ok {
			cursor = ""
		}
	}

	rows, err := p.pool.Query(ctx, pgPullResponsesQuery, cursorTime, cursorID, limit)
	if err != nil {
		return nil, cursor, fmt.Errorf("query responses: %w", err)
	}
	defer rows.Close()

	var responses []PulledResponse
	var lastInsertedAt time.Time
	var lastID int64

	for rows.Next() {
		var r PulledResponse

		err := rows.Scan(
			&r.UUID, &r.JobUUID, &r.Responder, &r.Response, &r.Source, &r.SourceMachineID, &r.CreatedAt, &r.InsertedAt, &lastID,
		)
		if err != nil {
			return nil, cursor, fmt.Errorf("scan response: %w", err)
		}

		lastInsertedAt = r.InsertedAt
		responses = append(responses, r)
	}

	if err := rows.Err(); err != nil {
		return nil, cursor, fmt.Errorf("rows error: %w", err)
	}

	newCursor := cursor
	if len(responses) > 0 {
		newCursor = formatTimestampIDCursor(lastInsertedAt, lastID)
	}

	return responses, newCursor, nil
}

func nullJSON(raw jsontext.Value) any {
	if len(raw) == 0 {
		return nil
	}
	return raw
}

// sanitizePostgresStructuredOutput returns a PostgreSQL-safe copy without
// changing the structured review bytes held by SQLite.
func sanitizePostgresStructuredOutput(raw jsontext.Value) (jsontext.Value, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		if err == nil {
			return nil, errors.New("multiple JSON values")
		}
		return nil, err
	}
	cleaned := sanitizePostgresJSONStrings(value)
	encoded, err := json.Marshal(cleaned)
	if err != nil {
		return nil, err
	}
	return jsontext.Value(encoded), nil
}

func sanitizePostgresJSONStrings(value any) any {
	switch value := value.(type) {
	case string:
		return sanitizePostgresText(value)
	case []any:
		for i := range value {
			value[i] = sanitizePostgresJSONStrings(value[i])
		}
		return value
	case map[string]any:
		cleaned := make(map[string]any, len(value))
		for key, member := range value {
			cleaned[sanitizePostgresText(key)] = sanitizePostgresJSONStrings(member)
		}
		return cleaned
	default:
		return value
	}
}

func sanitizePostgresText(s string) string {
	return strings.ReplaceAll(strings.ToValidUTF8(s, "\uFFFD"), "\x00", "\uFFFD")
}

func sanitizePostgresTextPointer(s *string) *string {
	if s == nil {
		return nil
	}
	sanitized := sanitizePostgresText(*s)
	return &sanitized
}

// BatchUpsertReviews inserts or updates multiple reviews in a single batch operation.
// Returns a boolean slice indicating success/failure for each item at the corresponding index.
func (p *PgPool) BatchUpsertReviews(ctx context.Context, reviews []SyncableReview) ([]bool, error) {
	success, _, err := p.batchUpsertReviewsWithState(ctx, reviews, uuid.Nil())
	return success, err
}

func (p *PgPool) batchUpsertReviewsWithState(ctx context.Context, reviews []SyncableReview, pusherMachineID uuid.UUID) ([]bool, []*ReviewCloseState, error) {
	if len(reviews) == 0 {
		return nil, nil, nil
	}

	structuredOutputs := make([]jsontext.Value, len(reviews))
	for i, r := range reviews {
		structuredOutput, err := sanitizePostgresStructuredOutput(r.StructuredOutput)
		if err != nil {
			return nil, nil, fmt.Errorf("%w: sanitize structured review output for PostgreSQL: %w", errSyncRowRejected, err)
		}
		if err := storage.ValidateStructuredOutputForWrite(structuredOutput); err != nil {
			return nil, nil, fmt.Errorf("%w: %w", errSyncRowRejected, err)
		}
		structuredOutputs[i] = structuredOutput
	}
	batch := &pgx.Batch{}
	for i, r := range reviews {
		verdictBool, noReview := syncedReviewVerdict(r)
		closedAt, closedBy := effectiveReviewClosedState(r.Closed, r.ClosedUpdatedAt, r.ClosedUpdatedByMachineID, r.CreatedAt, r.UpdatedAt, r.UpdatedByMachineID)
		isContentRelay := pusherMachineID != uuid.Nil() && pusherMachineID != r.JobSourceMachineID
		batch.Queue(pgUpsertReviewSQL,
			r.UUID, r.JobUUID, sanitizePostgresText(r.Agent), sanitizePostgresText(r.Output), r.Closed,
			verdictBool, nullJSON(structuredOutputs[i]), r.ReviewedFileCount, r.ExcludedFileCount,
			reviewSyncMachineID(r), r.CreatedAt, noReview, r.JobEnqueuedAt, r.MetadataOnly, r.JobSourceMachineID, uuid.New(),
			closedAt, closedBy, isContentRelay)
		batch.Queue(pgResolveSyncedLegacySQL, r.UUID, nullJSON(structuredOutputs[i]), r.MetadataOnly)
	}

	br := p.pool.SendBatch(ctx, batch)
	defer br.Close()

	success := make([]bool, len(reviews))
	states := make([]*ReviewCloseState, len(reviews))
	var firstErr error
	for i := range reviews {
		var awaitingAssociation bool
		var closed *bool
		var closedAt *time.Time
		var closedBy *uuid.UUID
		var rowUpdatedBy *uuid.UUID
		var rowUpdatedAt *time.Time
		err := br.QueryRow().Scan(&success[i], &awaitingAssociation, &closed, &closedAt, &closedBy, &rowUpdatedBy, &rowUpdatedAt)
		if err == nil && awaitingAssociation {
			err = errReviewAttemptPending
		}
		if err == nil && success[i] && closed != nil {
			st := &ReviewCloseState{
				Closed:    *closed,
				UpdatedAt: closedAt,
				UpdatedBy: closedBy,
			}
			if rowUpdatedBy != nil {
				st.RowUpdatedBy = *rowUpdatedBy
			}
			if rowUpdatedAt != nil {
				st.RowUpdatedAt = *rowUpdatedAt
			}
			states[i] = st
		}
		if err != nil && firstErr == nil {
			firstErr = err
		}
		if _, err := br.Exec(); err != nil && firstErr == nil {
			firstErr = err
		}
	}

	// SendBatch commits as a unit. A later failure rolls back earlier
	// statements, so none of their snapshots may be acknowledged.
	if err := br.Close(); err != nil && firstErr == nil {
		firstErr = err
	}
	if firstErr != nil {
		clear(success)
		clear(states)
	}
	return success, states, firstErr
}

// BatchInsertResponses inserts multiple responses in a single batch operation.
// Returns a boolean slice indicating success/failure for each item at the corresponding index.
func (p *PgPool) BatchInsertResponses(ctx context.Context, responses []SyncableResponse) ([]bool, error) {
	if len(responses) == 0 {
		return nil, nil
	}

	batch := &pgx.Batch{}
	for _, r := range responses {
		batch.Queue(pgInsertResponseSQL, r.UUID, r.JobUUID, r.Responder, r.Response, storage.NormalizeResponseSource(r.Source), r.SourceMachineID, r.CreatedAt)
	}

	success := make([]bool, len(responses))
	err := p.pool.SendBatch(ctx, batch).Close()
	if err == nil {
		for i := range success {
			success[i] = true
		}
		return success, nil
	}
	if len(responses) == 1 {
		return success, err
	}
	return p.insertResponsesIndividually(ctx, responses)
}

func preferredSyncError(first, next error) error {
	if first == nil || (syncDataError(first) && !syncDataError(next)) {
		return next
	}
	return first
}

func (p *PgPool) insertResponsesIndividually(ctx context.Context, responses []SyncableResponse) ([]bool, error) {
	success := make([]bool, len(responses))
	var firstErr error
	for i, response := range responses {
		if err := p.InsertResponse(ctx, response); err != nil {
			firstErr = preferredSyncError(firstErr, err)
			continue
		}
		success[i] = true
	}
	return success, firstErr
}

// JobWithPgIDs represents a job with its resolved PostgreSQL repo and commit IDs
type JobWithPgIDs struct {
	Job             SyncableJob
	PgRepoID        int64
	PgCommitID      *int64
	PusherMachineID uuid.UUID
}

// BatchUpsertJobs inserts or updates multiple jobs in a single batch operation.
// The jobs must have their PgRepoID and PgCommitID already resolved.
// Returns a boolean slice indicating success/failure for each item at the corresponding index.
func (p *PgPool) BatchUpsertJobs(ctx context.Context, jobs []JobWithPgIDs) ([]bool, error) {
	if len(jobs) == 0 {
		return nil, nil
	}

	success, err := p.batchUpsertJobs(ctx, jobs)
	if err == nil || len(jobs) == 1 {
		return success, err
	}
	return p.upsertJobsIndividually(ctx, jobs)
}

func (p *PgPool) batchUpsertJobs(ctx context.Context, jobs []JobWithPgIDs) ([]bool, error) {
	batch := &pgx.Batch{}
	for _, jw := range jobs {
		if err := queueJobUpsert(batch, jw); err != nil {
			return nil, err
		}
	}

	br := p.pool.SendBatch(ctx, batch)

	success := make([]bool, len(jobs))
	var firstErr error
	for i := range jobs {
		_, err := br.Exec()
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		success[i] = true
	}
	if err := br.Close(); err != nil && firstErr == nil {
		firstErr = err
	}

	return success, firstErr
}

func (p *PgPool) upsertJobsIndividually(ctx context.Context, jobs []JobWithPgIDs) ([]bool, error) {
	success := make([]bool, len(jobs))
	var firstErr error
	for i, jw := range jobs {
		batch := &pgx.Batch{}
		if err := queueJobUpsert(batch, jw); err != nil {
			firstErr = preferredSyncError(firstErr, err)
			continue
		}
		br := p.pool.SendBatch(ctx, batch)
		_, execErr := br.Exec()
		closeErr := br.Close()
		if execErr != nil {
			firstErr = preferredSyncError(firstErr, execErr)
			continue
		}
		if closeErr != nil {
			firstErr = preferredSyncError(firstErr, closeErr)
			continue
		}
		success[i] = true
	}
	return success, firstErr
}

func queueJobUpsert(batch *pgx.Batch, jw JobWithPgIDs) error {
	j := jw.Job
	pusherID := jw.PusherMachineID
	if pusherID == uuid.Nil() {
		pusherID = j.SourceMachineID
	}
	dirtyFilesJSON, err := storage.EncodeDirtyFiles(j.DirtyFiles)
	if err != nil {
		return err
	}
	batch.Queue(`
			INSERT INTO review_jobs (
				uuid, repo_id, commit_id, git_ref, branch, session_id, session_cli, resume_source_job_uuid, agent, model, provider, requested_model, requested_provider, reasoning, job_type, review_type, patch_id, status, agentic,
				enqueued_at, started_at, finished_at, prompt, diff_content, dirty_files, error, token_usage,
				worktree_path, source, min_severity,
				panel_run_uuid, panel_role, panel_name, panel_member_name, panel_member_index, panel_member_config_json,
				source_machine_id, backup_agent, backup_model, agent_invoked, non_voting, repo_identity_source, rubric_sha256, attempt_dropped, updated_at
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21, $22, $23, $24, $25, $26, $27, $28, $29, $30, $31, $32, $33, $34, $35, $36, $37, $38, $39, $40, $41, $42, $43, $44, clock_timestamp())
			ON CONFLICT (uuid) DO UPDATE SET
				status = EXCLUDED.status,
			agent = EXCLUDED.agent,
			started_at = CASE WHEN (review_jobs.enqueued_at, review_jobs.source_machine_id) < (EXCLUDED.enqueued_at, EXCLUDED.source_machine_id) THEN EXCLUDED.started_at ELSE COALESCE(EXCLUDED.started_at, review_jobs.started_at) END,
			reasoning = EXCLUDED.reasoning,
			review_type = EXCLUDED.review_type,
				enqueued_at = EXCLUDED.enqueued_at,
				source_machine_id = EXCLUDED.source_machine_id,
				finished_at = CASE WHEN (review_jobs.enqueued_at, review_jobs.source_machine_id) < (EXCLUDED.enqueued_at, EXCLUDED.source_machine_id) THEN EXCLUDED.finished_at ELSE COALESCE(EXCLUDED.finished_at, review_jobs.finished_at) END,
				error = CASE WHEN (review_jobs.enqueued_at, review_jobs.source_machine_id) < (EXCLUDED.enqueued_at, EXCLUDED.source_machine_id) THEN EXCLUDED.error ELSE COALESCE(EXCLUDED.error, review_jobs.error) END,
				model = EXCLUDED.model,
				provider = EXCLUDED.provider,
				requested_model = EXCLUDED.requested_model,
				requested_provider = EXCLUDED.requested_provider,
				git_ref = EXCLUDED.git_ref,
				branch = EXCLUDED.branch,
				session_id = CASE WHEN (review_jobs.enqueued_at, review_jobs.source_machine_id) < (EXCLUDED.enqueued_at, EXCLUDED.source_machine_id) AND EXCLUDED.status IN ('done', 'failed', 'canceled', 'skipped', 'applied', 'rebased') THEN EXCLUDED.session_id ELSE COALESCE(EXCLUDED.session_id, review_jobs.session_id) END,
				session_cli = CASE WHEN (review_jobs.enqueued_at, review_jobs.source_machine_id) < (EXCLUDED.enqueued_at, EXCLUDED.source_machine_id) AND EXCLUDED.status IN ('done', 'failed', 'canceled', 'skipped', 'applied', 'rebased') THEN EXCLUDED.session_cli ELSE COALESCE(EXCLUDED.session_cli, review_jobs.session_cli) END,
				resume_source_job_uuid = CASE WHEN (review_jobs.enqueued_at, review_jobs.source_machine_id) < (EXCLUDED.enqueued_at, EXCLUDED.source_machine_id) AND EXCLUDED.status IN ('done', 'failed', 'canceled', 'skipped', 'applied', 'rebased') THEN EXCLUDED.resume_source_job_uuid ELSE COALESCE(EXCLUDED.resume_source_job_uuid, review_jobs.resume_source_job_uuid) END,
				commit_id = EXCLUDED.commit_id,
				patch_id = CASE WHEN (review_jobs.enqueued_at, review_jobs.source_machine_id) < (EXCLUDED.enqueued_at, EXCLUDED.source_machine_id) THEN EXCLUDED.patch_id ELSE COALESCE(EXCLUDED.patch_id, review_jobs.patch_id) END,
				prompt = CASE WHEN (review_jobs.enqueued_at, review_jobs.source_machine_id) < (EXCLUDED.enqueued_at, EXCLUDED.source_machine_id) THEN EXCLUDED.prompt ELSE COALESCE(NULLIF(EXCLUDED.prompt, ''), review_jobs.prompt) END,
				dirty_files = COALESCE(EXCLUDED.dirty_files, review_jobs.dirty_files),
				token_usage = CASE WHEN (review_jobs.enqueued_at, review_jobs.source_machine_id) < (EXCLUDED.enqueued_at, EXCLUDED.source_machine_id) AND EXCLUDED.status IN ('done', 'failed', 'canceled', 'skipped', 'applied', 'rebased') THEN EXCLUDED.token_usage ELSE COALESCE(EXCLUDED.token_usage, review_jobs.token_usage) END,
				attempt_dropped = review_jobs.attempt_dropped OR EXCLUDED.attempt_dropped,
				agent_invoked = CASE WHEN (review_jobs.enqueued_at, review_jobs.source_machine_id) < (EXCLUDED.enqueued_at, EXCLUDED.source_machine_id) AND EXCLUDED.status IN ('done', 'failed', 'canceled', 'skipped', 'applied', 'rebased') THEN EXCLUDED.agent_invoked ELSE (review_jobs.agent_invoked OR EXCLUDED.agent_invoked) END,
				worktree_path = COALESCE(EXCLUDED.worktree_path, review_jobs.worktree_path),
				source = COALESCE(EXCLUDED.source, review_jobs.source),
				repo_identity_source = CASE WHEN review_jobs.repo_id = EXCLUDED.repo_id THEN COALESCE(EXCLUDED.repo_identity_source, review_jobs.repo_identity_source) ELSE review_jobs.repo_identity_source END,
				min_severity = EXCLUDED.min_severity,
				backup_agent = EXCLUDED.backup_agent, backup_model = EXCLUDED.backup_model,
				panel_run_uuid = EXCLUDED.panel_run_uuid,
				panel_role = EXCLUDED.panel_role,
				panel_name = EXCLUDED.panel_name,
				panel_member_name = EXCLUDED.panel_member_name,
				panel_member_index = EXCLUDED.panel_member_index,
				panel_member_config_json = EXCLUDED.panel_member_config_json,
				non_voting = EXCLUDED.non_voting,
				rubric_sha256 = CASE WHEN (review_jobs.enqueued_at, review_jobs.source_machine_id) < (EXCLUDED.enqueued_at, EXCLUDED.source_machine_id) THEN EXCLUDED.rubric_sha256 ELSE COALESCE(NULLIF(EXCLUDED.rubric_sha256, ''), review_jobs.rubric_sha256) END,
				updated_at = clock_timestamp()
			WHERE (
				(review_jobs.enqueued_at, review_jobs.source_machine_id) < (EXCLUDED.enqueued_at, EXCLUDED.source_machine_id)
				OR (
					(review_jobs.enqueued_at, review_jobs.source_machine_id) = (EXCLUDED.enqueued_at, EXCLUDED.source_machine_id)
					AND $45::uuid = EXCLUDED.source_machine_id
				)
			)
			-- A rerun without a review can't replace another machine's completed review.
			AND NOT (review_jobs.source_machine_id <> EXCLUDED.source_machine_id
				AND review_jobs.status IN ('done', 'applied', 'rebased')
				AND EXCLUDED.status IN ('failed', 'canceled', 'skipped'))
		`, j.UUID, jw.PgRepoID, jw.PgCommitID, j.GitRef, storage.NullString(j.Branch), storage.NullString(j.SessionID), storage.NullString(j.SessionCLI), j.ResumeSourceJobUUID, j.Agent, storage.NullString(j.Model), storage.NullString(j.Provider), storage.NullString(j.RequestedModel), storage.NullString(j.RequestedProvider), storage.NullString(j.Reasoning),
		cmp.Or(j.JobType, "review"), j.ReviewType, storage.NullString(j.PatchID), postgresJobStatus(j.Status), j.Agentic, j.EnqueuedAt, j.StartedAt, j.FinishedAt,
		storage.NullString(sanitizePostgresText(j.Prompt)), sanitizePostgresTextPointer(j.DiffContent), storage.NullString(dirtyFilesJSON), storage.NullString(sanitizePostgresText(j.Error)), storage.NullString(j.TokenUsage), storage.NullString(j.WorktreePath), storage.NullString(j.Source), storage.NormalizeMinSeverityForWrite(j.MinSeverity),
		j.PanelRunUUID, storage.NullString(j.PanelRole), storage.NullString(j.PanelName), storage.NullString(j.PanelMemberName), j.PanelMemberIndex, storage.NullString(j.PanelMemberConfigJSON),
		j.SourceMachineID, j.BackupAgent, j.BackupModel, j.AgentInvoked, j.NonVoting, storage.NullString(j.RepoIdentitySource), j.RubricSHA256, j.AttemptDropped, pusherID)
	return nil
}
