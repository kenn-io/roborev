//go:build postgres

package pgsync

import (
	"context"
	_ "embed"
	"strings"
	"testing"
	"uuid"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
)

//go:embed schemas/postgres_v11.sql
var postgresV11Schema string

//go:embed schemas/postgres_v13.sql
var postgresV13Schema string

//go:embed schemas/postgres_v14.sql
var postgresV14Schema string

//go:embed schemas/postgres_v17.sql
var postgresV17Schema string

//go:embed schemas/postgres_v18.sql
var postgresV18Schema string

//go:embed schemas/postgres_v23.sql
var postgresV23Schema string

//go:embed schemas/postgres_v24.sql
var postgresV24Schema string

//go:embed schemas/postgres_v29.sql
var postgresV29Schema string

// openTestPgPoolRawAtVersion bootstraps a fresh Postgres test pool at the
// given older schema version by running only the corresponding embedded
// schema file and seeding schema_version. It deliberately does NOT call
// EnsureSchema, so a subsequent openTestPgPool(t) call triggers the upgrade
// path under test.
func openTestPgPoolRawAtVersion(t *testing.T, version int) *PgPool {
	t.Helper()
	connString := getTestPostgresURL(t)
	ctx := t.Context()

	pool, err := NewPgPool(ctx, connString, DefaultPgPoolConfig())
	require.NoError(t, err, "Failed to connect: %v")
	t.Cleanup(func() { pool.Close() })

	// Wipe any pre-existing roborev schema so we start clean.
	_, err = pool.pool.Exec(ctx, `DROP SCHEMA IF EXISTS roborev CASCADE`)
	require.NoError(t, err, "drop existing roborev schema")
	// Don't leave a partial fixture for later tests that share the schema.
	t.Cleanup(func() {
		_, err := pool.pool.Exec(context.WithoutCancel(ctx), `DROP SCHEMA IF EXISTS roborev CASCADE`)
		require.NoError(t, err, "drop fixture roborev schema")
	})

	schemas := map[int]string{
		11: postgresV11Schema,
		13: postgresV13Schema,
		14: postgresV14Schema,
		17: postgresV17Schema,
		18: postgresV18Schema,
		23: postgresV23Schema,
		24: postgresV24Schema,
		29: postgresV29Schema,
	}
	schemaSQL, ok := schemas[version]
	require.Truef(t, ok, "openTestPgPoolRawAtVersion: no embedded schema for version %d", version)

	for stmt := range strings.SplitSeq(schemaSQL, ";") {
		s := strings.TrimSpace(stmt)
		if s == "" {
			continue
		}
		// Skip pure comment-only statements
		isComment := true
		for line := range strings.SplitSeq(s, "\n") {
			if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "--") {
				isComment = false
				break
			}
		}
		if isComment {
			continue
		}
		_, err = pool.pool.Exec(ctx, s)
		require.NoError(t, err, "execute statement: %s", s)
	}

	_, err = pool.pool.Exec(ctx,
		`INSERT INTO roborev.schema_version (version) VALUES ($1) ON CONFLICT (version) DO NOTHING`, version)
	require.NoError(t, err, "seed schema_version")

	return pool
}

func TestIntegration_EnsureSchema_RestoresJobIndexes(t *testing.T) { //nolint:paralleltest // shares the roborev schema at TEST_POSTGRES_URL
	// First setup records v23 before creating any of these indexes.
	pool := openTestPgPoolRawAtVersion(t, 23)
	ctx := t.Context()
	want := []string{"idx_review_jobs_branch", "idx_review_jobs_job_type", "idx_review_jobs_patch_id", "idx_review_jobs_panel"}
	checkIndexes := func() {
		t.Helper()
		require.NoError(t, pool.EnsureSchema(ctx))
		var indexes []string
		require.NoError(t, pool.pool.QueryRow(ctx, `
			SELECT array_agg(indexname::text) FROM pg_indexes
			WHERE schemaname = 'roborev' AND tablename = 'review_jobs' AND indexname = ANY($1)
		`, want).Scan(&indexes))
		require.ElementsMatch(t, want, indexes)
	}
	checkIndexes()

	// A database already at the current version can also be missing just one.
	_, err := pool.pool.Exec(ctx, `DROP INDEX roborev.idx_review_jobs_panel`)
	require.NoError(t, err)
	checkIndexes()
}

func TestPostgresMigration_SessionCLIFromV24(t *testing.T) { //nolint:paralleltest // shares the roborev schema in the PostgreSQL database at TEST_POSTGRES_URL
	pool := openTestPgPoolRawAtVersion(t, 24)
	ctx := t.Context()
	repoID := createTestRepo(t, pool.Pool(), TestRepoOpts{})
	commitID := createTestCommit(t, pool.Pool(), TestCommitOpts{RepoID: repoID})
	jobUUID := uuid.New()
	createTestJob(t, pool.Pool(), TestJobOpts{
		UUID:     jobUUID,
		RepoID:   repoID,
		CommitID: commitID,
	})

	require.NoError(t, pool.EnsureSchema(ctx))
	require.NoError(t, pool.EnsureSchema(ctx))

	var hasSessionCLI bool
	require.NoError(t, pool.Pool().QueryRow(ctx, `SELECT EXISTS (
		SELECT 1 FROM information_schema.columns
		WHERE table_schema = 'roborev' AND table_name = 'review_jobs' AND column_name = 'session_cli'
	)`).Scan(&hasSessionCLI))
	assert.True(t, hasSessionCLI)
	var sessionCLI *string
	require.NoError(t, pool.Pool().QueryRow(ctx,
		`SELECT session_cli FROM review_jobs WHERE uuid = $1`, jobUUID,
	).Scan(&sessionCLI))
	assert.Nil(t, sessionCLI, "jobs created before the migration have no CLI provenance")
}

func TestPostgresMigration_CanonicalReview(t *testing.T) { //nolint:paralleltest // shares the roborev schema in the PostgreSQL database at TEST_POSTGRES_URL
	openTestPgPoolRawAtVersion(t, 18)
	ctx := t.Context()

	pg := openTestPgPool(t)
	defer pg.Close()

	var count int
	require.NoError(t, pgxPool(pg).QueryRow(ctx, `
		SELECT COUNT(*) FROM information_schema.columns
		WHERE table_schema = 'roborev'
		  AND table_name = 'reviews'
		  AND column_name IN ('verdict_bool', 'structured_output')
	`).Scan(&count))
	assert.Equal(t, 2, count)
}

func TestPostgresMigration_ResponseSource(t *testing.T) { //nolint:paralleltest // shares the roborev schema in the PostgreSQL database at TEST_POSTGRES_URL
	oldPool := openTestPgPoolRawAtVersion(t, 17)
	ctx := t.Context()

	var repoID int
	require.NoError(t, pgxPool(oldPool).QueryRow(ctx,
		`INSERT INTO roborev.repos (identity) VALUES ($1) RETURNING id`,
		"example.com/owner/response-source.git").Scan(&repoID))
	jobUUID := uuid.New()
	_, err := pgxPool(oldPool).Exec(ctx, `
		INSERT INTO roborev.review_jobs
		  (uuid, repo_id, git_ref, agent, status, enqueued_at, source_machine_id)
		VALUES ($1, $2, 'abc', 'test', 'done', NOW(), $3)
	`, jobUUID, repoID, uuid.New())
	require.NoError(t, err)
	responseUUID := uuid.New()
	_, err = pgxPool(oldPool).Exec(ctx, `
		INSERT INTO roborev.responses
		  (uuid, job_uuid, responder, response, source_machine_id, created_at)
		VALUES ($1, $2, 'human', 'legacy response', $3, NOW())
	`, responseUUID, jobUUID, uuid.New())
	require.NoError(t, err)

	pg := openTestPgPool(t)
	defer pg.Close()

	var source string
	require.NoError(t, pgxPool(pg).QueryRow(ctx,
		`SELECT source FROM roborev.responses WHERE uuid = $1`, responseUUID,
	).Scan(&source))
	assert.Equal(t, storage.ResponseSourceLocal, source)
}

// pgxPool returns the underlying pgxpool.Pool for low-level access in tests.
func pgxPool(p *PgPool) *pgxpool.Pool { return p.pool }

func TestPostgresMigration_SkipReasonAndClassify(t *testing.T) { //nolint:paralleltest // shares the roborev schema in the PostgreSQL database at TEST_POSTGRES_URL
	// Bootstrap at v11 (pre skip_reason/source) so this exercises the v12
	// migration it is named for, independent of the current schema version.
	oldPool := openTestPgPoolRawAtVersion(t, 11)
	ctx := t.Context()

	var repoID int
	require.NoError(t, pgxPool(oldPool).QueryRow(ctx,
		`INSERT INTO roborev.repos (identity) VALUES ($1) RETURNING id`,
		"git@example.com:owner/test-repo.git").Scan(&repoID))
	jobUUID := uuid.New()
	_, err := pgxPool(oldPool).Exec(ctx, `
		INSERT INTO roborev.review_jobs
		  (uuid, repo_id, git_ref, agent, status, enqueued_at, source_machine_id)
		VALUES ($1, $2, 'abc', 'test', 'done', NOW(), $3)
	`, jobUUID, repoID, uuid.New())
	require.NoError(t, err)
	_, err = pgxPool(oldPool).Exec(ctx, `
		INSERT INTO roborev.responses
		  (uuid, job_uuid, responder, response, source_machine_id, created_at)
		VALUES ($1, $2, 'human', 'legacy response', $3, NOW())
	`, uuid.New(), jobUUID, uuid.New())
	require.NoError(t, err)

	pg := openTestPgPool(t)
	defer pg.Close()

	var n int
	require.NoError(t, pgxPool(pg).QueryRow(ctx,
		`SELECT COUNT(*) FROM roborev.review_jobs WHERE git_ref = 'abc'`).Scan(&n))
	require.Equal(t, 1, n)
	require.NoError(t, pgxPool(pg).QueryRow(ctx,
		`SELECT COUNT(*) FROM roborev.responses WHERE inserted_at IS NOT NULL`).Scan(&n))
	require.Equal(t, 1, n)

	machineID := uuid.New()
	_, err = pgxPool(pg).Exec(ctx, `
		INSERT INTO roborev.review_jobs
		  (uuid, repo_id, git_ref, agent, job_type, review_type, status, enqueued_at,
		   source_machine_id, skip_reason, source)
		VALUES ($1, $2, 'after', 'test', 'review', 'design', 'skipped', NOW(), $3, 'trivial', 'auto_design')
	`, uuid.New(), repoID, machineID)
	require.NoError(t, err)
}

func TestPostgresMigration_ResponseInsertedAt(t *testing.T) { //nolint:paralleltest // shares the roborev schema in the PostgreSQL database at TEST_POSTGRES_URL
	oldPool := openTestPgPoolRawAtVersion(t, 13)
	ctx := t.Context()

	var repoID int
	require.NoError(t, pgxPool(oldPool).QueryRow(ctx,
		`INSERT INTO roborev.repos (identity) VALUES ($1) RETURNING id`,
		"git@example.com:owner/response-migration.git").Scan(&repoID))
	jobUUID := uuid.New()
	_, err := pgxPool(oldPool).Exec(ctx, `
		INSERT INTO roborev.review_jobs
		  (uuid, repo_id, git_ref, agent, status, enqueued_at, source_machine_id)
		VALUES ($1, $2, 'abc', 'test', 'done', NOW(), $3)
	`, jobUUID, repoID, uuid.New())
	require.NoError(t, err)
	_, err = pgxPool(oldPool).Exec(ctx, `
		INSERT INTO roborev.responses
		  (uuid, job_uuid, responder, response, source_machine_id, created_at)
		VALUES ($1, $2, 'human', 'legacy response', $3, NOW())
	`, uuid.New(), jobUUID, uuid.New())
	require.NoError(t, err)

	pg := openTestPgPool(t)
	defer pg.Close()

	var n int
	require.NoError(t, pgxPool(pg).QueryRow(ctx,
		`SELECT COUNT(*) FROM roborev.responses WHERE inserted_at IS NOT NULL`).Scan(&n))
	require.Equal(t, 1, n)

	var indexExists bool
	require.NoError(t, pgxPool(pg).QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM pg_indexes
			WHERE schemaname = 'roborev' AND indexname = 'idx_responses_inserted'
		)
	`).Scan(&indexExists))
	require.True(t, indexExists)
}

// TestPostgresMigration_PanelColumns verifies that upgrading a pre-panel (v13)
// database to the current schema adds the panel columns and the panel index
// without error. Regression guard: the embedded base schema is replayed on
// every startup, so a panel index in the base schema would try to index
// columns that the v15 migration has not added yet and abort the upgrade.
func TestPostgresMigration_PanelColumns(t *testing.T) { //nolint:paralleltest // shares the roborev schema in the PostgreSQL database at TEST_POSTGRES_URL
	oldPool := openTestPgPoolRawAtVersion(t, 13)
	ctx := t.Context()

	var repoID int
	require.NoError(t, pgxPool(oldPool).QueryRow(ctx,
		`INSERT INTO roborev.repos (identity) VALUES ($1) RETURNING id`,
		"git@example.com:owner/panel-migrate.git").Scan(&repoID))
	// A v13-shaped row has no panel columns.
	_, err := pgxPool(oldPool).Exec(ctx, `
		INSERT INTO roborev.review_jobs
		  (uuid, repo_id, git_ref, agent, status, enqueued_at, source_machine_id)
		VALUES ($1, $2, 'pre-panel', 'test', 'done', NOW(), $3)
	`, uuid.New(), repoID, uuid.New())
	require.NoError(t, err)

	// Triggers the v13->current upgrade (v14 inserted_at, then v15 panels +
	// backup). Fails here if the base-schema replay tries to index panel
	// columns before the migration adds them.
	pg := openTestPgPool(t)
	defer pg.Close()

	for _, col := range []string{
		"panel_run_uuid", "panel_role", "panel_name",
		"panel_member_name", "panel_member_index", "panel_member_config_json",
	} {
		var n int
		require.NoError(t, pgxPool(pg).QueryRow(ctx, `
			SELECT COUNT(*) FROM information_schema.columns
			WHERE table_schema = 'roborev' AND table_name = 'review_jobs' AND column_name = $1
		`, col).Scan(&n))
		require.Equal(t, 1, n, "column %s should exist after v15 upgrade", col)
	}

	var idxCount int
	require.NoError(t, pgxPool(pg).QueryRow(ctx, `
		SELECT COUNT(*) FROM pg_indexes
		WHERE schemaname = 'roborev' AND indexname = 'idx_review_jobs_panel'
	`).Scan(&idxCount))
	require.Equal(t, 1, idxCount, "idx_review_jobs_panel should exist after v15 upgrade")

	// The pre-existing row survived the upgrade.
	var n int
	require.NoError(t, pgxPool(pg).QueryRow(ctx,
		`SELECT COUNT(*) FROM roborev.review_jobs WHERE git_ref = 'pre-panel'`).Scan(&n))
	require.Equal(t, 1, n)
}

// TestPostgresMigration_BackupColumns verifies that upgrading a pre-backup
// (v14) database to the current schema adds backup_agent/backup_model (F7)
// without error and preserves existing rows.
func TestPostgresMigration_BackupColumns(t *testing.T) { //nolint:paralleltest // shares the roborev schema in the PostgreSQL database at TEST_POSTGRES_URL
	oldPool := openTestPgPoolRawAtVersion(t, 14)
	ctx := t.Context()

	var repoID int
	require.NoError(t, pgxPool(oldPool).QueryRow(ctx,
		`INSERT INTO roborev.repos (identity) VALUES ($1) RETURNING id`,
		"git@example.com:owner/backup-migrate.git").Scan(&repoID))
	// A v14-shaped row has no backup columns.
	_, err := pgxPool(oldPool).Exec(ctx, `
		INSERT INTO roborev.review_jobs
		  (uuid, repo_id, git_ref, agent, status, enqueued_at, source_machine_id)
		VALUES ($1, $2, 'pre-backup', 'test', 'done', NOW(), $3)
	`, uuid.New(), repoID, uuid.New())
	require.NoError(t, err)

	// Triggers the v14->v15 upgrade.
	pg := openTestPgPool(t)
	defer pg.Close()

	for _, col := range []string{"backup_agent", "backup_model"} {
		var n int
		require.NoError(t, pgxPool(pg).QueryRow(ctx, `
			SELECT COUNT(*) FROM information_schema.columns
			WHERE table_schema = 'roborev' AND table_name = 'review_jobs' AND column_name = $1
		`, col).Scan(&n))
		require.Equal(t, 1, n, "column %s should exist after v15 upgrade", col)
	}

	// The pre-existing row survived and backfilled to '' (NOT NULL DEFAULT '').
	var ba, bm string
	require.NoError(t, pgxPool(pg).QueryRow(ctx,
		`SELECT backup_agent, backup_model FROM roborev.review_jobs WHERE git_ref = 'pre-backup'`,
	).Scan(&ba, &bm))
	require.Empty(t, ba)
	require.Empty(t, bm)
}

func TestIntegration_PostgresMigration_V29ToV30(t *testing.T) { //nolint:paralleltest // shares the roborev schema in the PostgreSQL database at TEST_POSTGRES_URL
	assert := assert.New(t)
	pool := openTestPgPoolRawAtVersion(t, 29)
	ctx := t.Context()

	machineID := uuid.New()
	peerID := uuid.New()
	_, err := pool.pool.Exec(ctx, `INSERT INTO roborev.machines (machine_id, name) VALUES ($1, 'legacy-host'), ($2, 'peer-host')`, machineID, peerID)
	require.NoError(t, err)
	repoID := createTestRepo(t, pool.Pool(), TestRepoOpts{})
	commitID := createTestCommit(t, pool.Pool(), TestCommitOpts{RepoID: repoID})

	closedJobUUID := uuid.New()
	openJobUUID := uuid.New()
	peerReopenJobUUID := uuid.New()
	createTestJob(t, pool.Pool(), TestJobOpts{UUID: closedJobUUID, RepoID: repoID, CommitID: commitID, SourceMachineID: machineID})
	createTestJob(t, pool.Pool(), TestJobOpts{UUID: openJobUUID, RepoID: repoID, CommitID: commitID, SourceMachineID: machineID})
	createTestJob(t, pool.Pool(), TestJobOpts{UUID: peerReopenJobUUID, RepoID: repoID, CommitID: commitID, SourceMachineID: machineID})

	closedReviewUUID := uuid.New()
	openReviewUUID := uuid.New()
	peerReopenReviewUUID := uuid.New()
	_, err = pool.pool.Exec(ctx, `
		INSERT INTO roborev.reviews
		  (uuid, job_uuid, job_enqueued_at, job_source_machine_id, agent, prompt, output, closed, updated_by_machine_id, created_at, updated_at)
		VALUES
		  ($1, $2, NOW(), $3, 'test', '', '', TRUE, $3, '2026-06-01T10:00:00Z', '2026-06-01T10:05:00Z'),
		  ($4, $5, NOW(), $3, 'test', '', '', FALSE, $3, '2026-06-01T10:00:00Z', '2026-06-01T10:05:00Z'),
		  ($6, $7, NOW(), $3, 'test', '', '', FALSE, $8, '2026-06-01T10:00:00Z', '2026-06-01T10:06:00Z')
	`, closedReviewUUID, closedJobUUID, machineID, openReviewUUID, openJobUUID, peerReopenReviewUUID, peerReopenJobUUID, peerID)
	require.NoError(t, err)

	// Upgrade v29 -> v30, then rerun EnsureSchema to verify idempotency.
	require.NoError(t, pool.EnsureSchema(ctx))
	require.NoError(t, pool.EnsureSchema(ctx))

	var closedUpdatedAt *string
	var closedUpdatedBy *uuid.UUID
	require.NoError(t, pool.pool.QueryRow(ctx,
		`SELECT to_char(closed_updated_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"'), closed_updated_by_machine_id
		 FROM roborev.reviews WHERE uuid = $1`, closedReviewUUID,
	).Scan(&closedUpdatedAt, &closedUpdatedBy))
	require.NotNil(t, closedUpdatedAt)
	assert.Equal("2026-06-01T10:05:00Z", *closedUpdatedAt)
	require.NotNil(t, closedUpdatedBy)
	assert.Equal(machineID, *closedUpdatedBy)

	var openUpdatedAt *string
	var openUpdatedBy *uuid.UUID
	require.NoError(t, pool.pool.QueryRow(ctx,
		`SELECT to_char(closed_updated_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"'), closed_updated_by_machine_id
		 FROM roborev.reviews WHERE uuid = $1`, openReviewUUID,
	).Scan(&openUpdatedAt, &openUpdatedBy))
	assert.Nil(openUpdatedAt, "untouched open review must not receive a synthetic close timestamp")
	assert.Nil(openUpdatedBy)

	var peerReopenAt *string
	var peerReopenBy *uuid.UUID
	require.NoError(t, pool.pool.QueryRow(ctx,
		`SELECT to_char(closed_updated_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"'), closed_updated_by_machine_id
		 FROM roborev.reviews WHERE uuid = $1`, peerReopenReviewUUID,
	).Scan(&peerReopenAt, &peerReopenBy))
	require.NotNil(t, peerReopenAt, "cross-machine reopen must be backfilled")
	assert.Equal("2026-06-01T10:06:00Z", *peerReopenAt)
	require.NotNil(t, peerReopenBy)
	assert.Equal(peerID, *peerReopenBy)

	for _, col := range []string{"active_instance_id", "last_host_hash", "prev_host_hash", "duplicate_detected_at"} {
		var exists bool
		require.NoError(t, pool.pool.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM information_schema.columns
				WHERE table_schema = 'roborev' AND table_name = 'machines' AND column_name = $1
			)
		`, col).Scan(&exists))
		assert.Truef(exists, "machines.%s should exist after v30 upgrade", col)
	}
}
