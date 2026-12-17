//go:build postgres

package storage

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
)

// getIntegrationPostgresURL returns the postgres URL for integration tests.
// Set via TEST_POSTGRES_URL environment variable or use default from docker-compose.test.yml
func getIntegrationPostgresURL() string {
	if url := os.Getenv("TEST_POSTGRES_URL"); url != "" {
		return url
	}
	return "postgres://roborev_test:roborev_test_password@localhost:5433/roborev_test"
}

// integrationEnv manages Postgres connection, schema, and temp directory for integration tests.
type integrationEnv struct {
	T      testing.TB
	Pool   *PgPool
	TmpDir string
	pgURL  string
}

func (e *integrationEnv) rejectWrites(table, condition, errorCode, message string, count bool) {
	e.T.Helper()
	counter := ""
	if count {
		_, err := e.Pool.pool.Exec(e.T.Context(), `CREATE SEQUENCE roborev.rejected_job_writes`)
		require.NoError(e.T, err)
		counter = "PERFORM nextval('roborev.rejected_job_writes');"
		e.T.Cleanup(func() {
			_, _ = e.Pool.pool.Exec(context.WithoutCancel(e.T.Context()), `DROP SEQUENCE IF EXISTS roborev.rejected_job_writes`)
		})
	}
	_, err := e.Pool.pool.Exec(e.T.Context(), fmt.Sprintf(`
		CREATE FUNCTION roborev.reject_job_write() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			IF %s THEN
				%s
				RAISE EXCEPTION '%s' USING ERRCODE = '%s';
			END IF;
			RETURN NEW;
		END $$;
		CREATE TRIGGER reject_job_write BEFORE INSERT OR UPDATE ON roborev.%s
		FOR EACH ROW EXECUTE FUNCTION roborev.reject_job_write()`, condition, counter, message, errorCode, table))
	require.NoError(e.T, err)
	e.T.Cleanup(func() {
		_, _ = e.Pool.pool.Exec(context.WithoutCancel(e.T.Context()), fmt.Sprintf(`
			DROP TRIGGER IF EXISTS reject_job_write ON roborev.%s;
			DROP FUNCTION IF EXISTS roborev.reject_job_write()`, table))
	})
}

// newIntegrationEnv creates a test environment: connects to Postgres, wipes and recreates the schema,
// and provides a temp directory for SQLite databases.
func newIntegrationEnv(t testing.TB) *integrationEnv {
	t.Helper()
	url := getIntegrationPostgresURL()
	ctx := t.Context()

	pool, err := NewPgPool(ctx, url, DefaultPgPoolConfig())
	if err != nil {
		require.Condition(t, func() bool {
			return false
		}, "Failed to connect to postgres: %v (is docker-compose running?)", err)
	}

	_, _ = pool.pool.Exec(ctx, "DROP SCHEMA IF EXISTS roborev CASCADE")
	if err := pool.EnsureSchema(ctx); err != nil {
		pool.Close()
		require.Condition(t, func() bool {
			return false
		}, "EnsureSchema failed: %v", err)
	}

	env := &integrationEnv{
		T:      t,
		Pool:   pool,
		TmpDir: t.TempDir(),
		pgURL:  url,
	}
	t.Cleanup(func() {
		pool.Close()
	})
	t.Cleanup(func() {
		// Drop the schema after test-specific cleanups (stopping workers,
		// rolling back transactions) finish so injected triggers, functions,
		// and seeded rows cannot leak into later tests that reuse the shared
		// roborev schema via openTestPgPool.
		_, err := pool.pool.Exec(context.WithoutCancel(ctx), "DROP SCHEMA IF EXISTS roborev CASCADE")
		require.NoError(t, err, "drop roborev schema")
	})
	return env
}

func (e *integrationEnv) waitForLocalJobs(t *testing.T, db *DB, expected int, timeout time.Duration) {
	t.Helper()
	waitCondition(t, timeout, fmt.Sprintf("local job count %d", expected), func() (bool, error) {
		jobs, err := db.ListJobs("", "", 1000, 0)
		if err != nil {
			return false, err
		}
		return len(jobs) >= expected, nil
	})
}

// openDB creates a new SQLite database in the temp directory.
func (e *integrationEnv) openDB(name string) *DB {
	e.T.Helper()
	db, err := Open(filepath.Join(e.TmpDir, name))
	if err != nil {
		e.T.Fatalf("Failed to open SQLite %s: %v", name, err)
	}
	e.T.Cleanup(func() { db.Close() })
	return db
}

type testNode struct {
	DB     *DB
	Repo   *Repo
	Worker *SyncWorker
}

func (e *integrationEnv) setupNode(name, repoIdentity, syncInterval string) testNode {
	e.T.Helper()
	db := e.openDB(name + ".db")
	repo, err := db.GetOrCreateRepo(filepath.Join(e.TmpDir, "repo_"+name), repoIdentity)
	if err != nil {
		e.T.Fatalf("%s: GetOrCreateRepo failed: %v", name, err)
	}
	worker := startSyncWorker(e.T, db, e.pgURL, name, syncInterval)
	return testNode{DB: db, Repo: repo, Worker: worker}
}

func (e *integrationEnv) setupNodeNoSync(name, repoIdentity, syncInterval string) testNode {
	e.T.Helper()
	db := e.openDB(name + ".db")
	repo, err := db.GetOrCreateRepo(filepath.Join(e.TmpDir, "repo_"+name), repoIdentity)
	require.NoError(e.T, err)
	worker := startSyncWorkerNoSync(e.T, db, e.pgURL, name, syncInterval)
	return testNode{DB: db, Repo: repo, Worker: worker}
}

// validPgTables is the allowlist of tables that may be queried by test helpers.
var validPgTables = map[string]bool{
	"machines":    true,
	"repos":       true,
	"commits":     true,
	"review_jobs": true,
	"reviews":     true,
	"responses":   true,
}

// assertPgCount asserts the row count of a table in Postgres.
// The table parameter is validated against an allowlist to prevent SQL injection.
func (e *integrationEnv) assertPgCount(table string, expected int) {
	e.T.Helper()
	if !validPgTables[table] {
		e.T.Fatalf("assertPgCount: invalid table name %q", table)
	}
	var count int
	err := e.Pool.pool.QueryRow(e.T.Context(), fmt.Sprintf("SELECT COUNT(*) FROM roborev.%s", table)).Scan(&count)
	if err != nil {
		e.T.Fatalf("Failed to query postgres %s count: %v", table, err)
	}
	if count != expected {
		e.T.Errorf("Expected %d rows in %s, got %d", expected, table, count)
	}
}

// assertPgCountWhere asserts the row count with a WHERE clause.
// The table parameter is validated against an allowlist to prevent SQL injection.
func (e *integrationEnv) assertPgCountWhere(table, where string, args []any, expected int) {
	e.T.Helper()
	if !validPgTables[table] {
		e.T.Fatalf("assertPgCountWhere: invalid table name %q", table)
	}
	var count int
	query := fmt.Sprintf("SELECT COUNT(*) FROM roborev.%s WHERE %s", table, where)
	err := e.Pool.pool.QueryRow(e.T.Context(), query, args...).Scan(&count)
	if err != nil {
		e.T.Fatalf("Failed to query postgres %s: %v", table, err)
	}
	if count != expected {
		e.T.Errorf("Expected %d rows in %s WHERE %s, got %d", expected, table, where, count)
	}
}

// pgQueryUUID returns a single UUID value from a Postgres query.
func (e *integrationEnv) pgQueryUUID(query string, args ...any) uuid.UUID {
	e.T.Helper()
	var val uuid.UUID
	if err := e.Pool.pool.QueryRow(e.T.Context(), query, args...).Scan(&val); err != nil {
		e.T.Fatalf("pgQueryUUID failed: %v", err)
	}
	return val
}

// tryCreateCompletedReview creates a repo, commit, enqueues a job, marks it running, and completes it.
// Returns the job, review, and any error. Safe to call from goroutines (does not call t.Fatalf).
func tryCreateCompletedReview(ctx context.Context, db *DB, repoID int64, sha, author, subject, prompt, output string) (*ReviewJob, *Review, error) {
	commit, err := db.GetOrCreateCommit(repoID, sha, author, subject, time.Now())
	if err != nil {
		return nil, nil, fmt.Errorf("GetOrCreateCommit failed: %w", err)
	}
	job, err := db.EnqueueJob(EnqueueOpts{RepoID: repoID, CommitID: commit.ID, GitRef: sha, Agent: "test"})
	if err != nil {
		return nil, nil, fmt.Errorf("EnqueueJob failed: %w", err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE review_jobs SET status = 'running', started_at = datetime('now') WHERE id = ?`, job.ID); err != nil {
		return nil, nil, fmt.Errorf("failed to set job running: %w", err)
	}
	if err := completeReviewFixture(db, job.ID, "test", prompt, output); err != nil {
		return nil, nil, fmt.Errorf("CompleteJob failed: %w", err)
	}
	review, err := db.GetReviewByJobID(job.ID)
	if err != nil {
		return nil, nil, fmt.Errorf("GetReviewByJobID failed: %w", err)
	}
	// Re-fetch job to get UUID
	jobs, err := db.ListJobs("", "", 1000, 0)
	if err != nil {
		return nil, nil, fmt.Errorf("ListJobs failed: %w", err)
	}
	for _, j := range jobs {
		if j.ID == job.ID {
			job = &j
			break
		}
	}
	return job, review, nil
}

// tryCreateCompletedReviewWithoutCommit creates a job and completes it without an underlying commit.
func tryCreateCompletedReviewWithoutCommit(ctx context.Context, db *DB, repoID int64) (*ReviewJob, error) {
	job, err := db.EnqueueJob(EnqueueOpts{RepoID: repoID, CommitID: 0, GitRef: "HEAD", Agent: "test"})
	if err != nil {
		return nil, fmt.Errorf("EnqueueJob failed: %w", err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE review_jobs SET status = 'running', started_at = datetime('now') WHERE id = ?`, job.ID); err != nil {
		return nil, fmt.Errorf("failed to set job running: %w", err)
	}
	if err := completeReviewFixture(db, job.ID, "test", "prompt", "output"); err != nil {
		return nil, fmt.Errorf("CompleteJob failed: %w", err)
	}
	return job, nil
}

// createCompletedReview creates a repo, commit, enqueues a job, marks it running, and completes it.
// Returns the job and review. Must NOT be called from a goroutine (uses t.Fatalf).
func createCompletedReview(t *testing.T, db *DB, repoID int64, sha, author, subject, prompt, output string) (*ReviewJob, *Review) {
	t.Helper()
	job, review, err := tryCreateCompletedReview(t.Context(), db, repoID, sha, author, subject, prompt, output)
	if err != nil {
		require.Condition(t, func() bool {
			return false
		}, "createCompletedReview failed: %v", err)
	}
	return job, review
}

// startSyncWorker creates a SyncWorker with the given config, starts it, waits for connection,
// and registers cleanup. Returns the worker.
func startSyncWorker(t testing.TB, db *DB, pgURL, machineName, interval string) *SyncWorker {
	t.Helper()
	if interval == "" {
		interval = "100ms"
	}
	cfg := config.SyncConfig{
		Enabled:        true,
		PostgresURL:    pgURL,
		Interval:       interval,
		MachineName:    machineName,
		ConnectTimeout: "5s",
	}
	worker := NewSyncWorker(db, cfg)
	if err := worker.Start(); err != nil {
		require.Condition(t, func() bool {
			return false
		}, "SyncWorker.Start failed for %s: %v", machineName, err)
	}
	t.Cleanup(func() { worker.Stop() })

	if err := waitForSyncWorkerConnection(worker, 10*time.Second); err != nil {
		require.Condition(t, func() bool {
			return false
		}, "Failed to connect for %s: %v", machineName, err)
	}
	return worker
}

// waitForSyncWorkerConnection waits for the SyncWorker to establish a postgres connection
func waitForSyncWorkerConnection(worker *SyncWorker, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		_, err := worker.SyncNow()
		if err == nil {
			return nil
		}
		if err.Error() != "not connected to PostgreSQL" {
			return err
		}
		time.Sleep(100 * time.Millisecond) //nolint:kennlint // sleeptest: waits for the sync worker to reach PostgreSQL
	}
	return fmt.Errorf("timeout waiting for sync worker connection")
}

// startSyncWorkerNoSync starts a SyncWorker with initial sync
// disabled and waits for its background goroutine to establish
// a Postgres connection. Uses HealthCheck to poll connection
// status. With skipInitialSync set, no data is pushed or pulled
// until the first ticker tick. Use this when testing
// ticker-driven sync behavior.
func startSyncWorkerNoSync(
	t testing.TB,
	db *DB,
	pgURL, machineName, interval string,
) *SyncWorker {
	t.Helper()
	if interval == "" {
		interval = "100ms"
	}
	cfg := config.SyncConfig{
		Enabled:        true,
		PostgresURL:    pgURL,
		Interval:       interval,
		MachineName:    machineName,
		ConnectTimeout: "5s",
	}
	worker := NewSyncWorker(db, cfg)
	if err := worker.SetSkipInitialSync(true); err != nil {
		require.Condition(t, func() bool {
			return false
		}, "SetSkipInitialSync failed for %s: %v", machineName, err)
	}
	if err := worker.Start(); err != nil {
		require.Condition(t, func() bool {
			return false
		}, "SyncWorker.Start failed for %s: %v",
			machineName, err)
	}
	t.Cleanup(func() { worker.Stop() })

	// Poll HealthCheck until connected (no sync triggered)
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		healthy, _ := worker.HealthCheck()
		if healthy {
			return worker
		}
		time.Sleep(50 * time.Millisecond) //nolint:kennlint // sleeptest: waits for the sync worker to reach PostgreSQL
	}
	require.Condition(t, func() bool {
		return false
	}, "Timeout waiting for %s to connect via HealthCheck",
		machineName)

	return nil
}

// createBatchReviews creates N completed reviews and returns their UUIDs.
func createBatchReviews(t *testing.T, db *DB, repoID int64, count int, shaPrefix, author, subjectPrefix string) []uuid.UUID {
	t.Helper()
	var uuids []uuid.UUID
	for i := range count {
		sha := fmt.Sprintf("%s_%02d", shaPrefix, i)
		subject := fmt.Sprintf("%s %d", subjectPrefix, i)
		job, _ := createCompletedReview(t, db, repoID, sha, author, subject, "prompt", fmt.Sprintf("Review %s", sha))
		require.NotNil(t, job.UUID)
		uuids = append(uuids, *job.UUID)
	}
	return uuids
}

// waitCondition waits for a condition to be true or times out.
func waitCondition(t *testing.T, timeout time.Duration, msg string, condition func() (bool, error)) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var lastErr error
	for time.Now().Before(deadline) {
		ok, err := condition()
		if err != nil {
			lastErr = err
		}
		if ok {
			return
		}
		time.Sleep(50 * time.Millisecond) //nolint:kennlint // sleeptest: polls state that syncs through PostgreSQL
	}
	if lastErr != nil {
		require.Condition(t, func() bool {
			return false
		}, "Timeout waiting for: %s (last error: %v)", msg, lastErr)
	}
	require.Condition(t, func() bool {
		return false
	}, "Timeout waiting for: %s", msg)
}

func jobUUIDSet(jobs []ReviewJob) map[uuid.UUID]bool {
	uuids := make(map[uuid.UUID]bool, len(jobs))
	for _, job := range jobs {
		uuids[*job.UUID] = true
	}
	return uuids
}

func requireLocalJobByUUID(t *testing.T, db *DB, jobUUID *uuid.UUID) ReviewJob {
	t.Helper()
	require.NotNil(t, jobUUID)
	jobs, err := db.ListJobs("", "", 1000, 0)
	require.NoError(t, err)
	var found *ReviewJob
	for _, job := range jobs {
		if job.UUID != nil && *job.UUID == *jobUUID {
			j := job
			found = &j
			break
		}
	}
	require.NotNil(t, found, "job UUID %s not found", jobUUID)
	return *found
}

// TestIntegration_MigrationV6Idempotent verifies the v5→v6 migration
// (addressed→closed rename) succeeds when the reviews table already
// has the closed column. This happens when legacy schema_version
// exists at an old version but data tables were created fresh.
func TestIntegration_MigrationV6Idempotent(t *testing.T) { //nolint:paralleltest // shares the roborev schema in the PostgreSQL database at TEST_POSTGRES_URL
	url := getIntegrationPostgresURL()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	pool, err := NewPgPool(ctx, url, DefaultPgPoolConfig())
	if err != nil {
		require.Condition(t, func() bool {
			return false
		}, "Failed to connect: %v", err)
	}
	defer pool.Close()

	// Start clean
	_, _ = pool.pool.Exec(ctx, "DROP SCHEMA IF EXISTS roborev CASCADE")

	// Create schema and run EnsureSchema to get fresh tables
	// (with closed column, not addressed)
	if err := pool.EnsureSchema(ctx); err != nil {
		require.Condition(t, func() bool {
			return false
		}, "Initial EnsureSchema failed: %v", err)
	}

	// Simulate legacy state: downgrade version to 5 so the
	// v5→v6 migration will run again, but the table already
	// has closed (not addressed).
	_, err = pool.pool.Exec(ctx, `DELETE FROM schema_version`)
	if err != nil {
		require.Condition(t, func() bool {
			return false
		}, "Failed to clear schema_version: %v", err)
	}
	_, err = pool.pool.Exec(ctx, `INSERT INTO schema_version (version) VALUES (5)`)
	if err != nil {
		require.Condition(t, func() bool {
			return false
		}, "Failed to insert version 5: %v", err)
	}

	// This should succeed — the migration must be idempotent
	if err := pool.EnsureSchema(ctx); err != nil {
		require.Condition(t, func() bool {
			return false
		}, "EnsureSchema with v5→v6 on fresh table failed: %v", err)
	}

	// Verify the column is named closed
	var colName string
	err = pool.pool.QueryRow(ctx, `
		SELECT column_name FROM information_schema.columns
		WHERE table_schema = 'roborev'
		AND table_name = 'reviews'
		AND column_name = 'closed'
	`).Scan(&colName)
	if err != nil {
		require.Condition(t, func() bool {
			return false
		}, "closed column not found: %v", err)
	}
}

func TestIntegration_SyncOutageFromSwallowedWrite(t *testing.T) { //nolint:paralleltest // shares the roborev schema in the PostgreSQL database at TEST_POSTGRES_URL
	for _, mode := range []string{"background pass", "sync now"} {
		t.Run(mode, func(t *testing.T) {
			env := newIntegrationEnv(t)
			db := env.openDB("outage.db")
			worker := NewSyncWorker(db, config.SyncConfig{PostgresURL: env.pgURL, MachineName: "outage-test"})
			_, err := worker.connect(5 * time.Second)
			require.NoError(t, err)
			t.Cleanup(worker.pgPool.Close)
			worker.running = true
			var reasons []string
			worker.SetOnSyncFailed(func(reason string) { reasons = append(reasons, reason) })
			pass := worker.doSync
			if mode == "sync now" {
				pass = func() error { _, err := worker.SyncNow(); return err }
			}
			require.NoError(t, pass())
			repo, err := db.GetOrCreateRepo(env.TmpDir, "https://example.com/repo.git")
			require.NoError(t, err)
			job, err := db.EnqueueJob(EnqueueOpts{RepoID: repo.ID, GitRef: "HEAD", Agent: "test"})
			require.NoError(t, err)
			require.NoError(t, db.CancelJob(job.ID))
			env.rejectWrites("review_jobs", "TRUE", "23514", "invalid job row", false)
			for range 2 {
				require.NoError(t, pass(), "row errors remain swallowed")
				assert.Empty(t, reasons, "a constraint violation is not an outage")
			}
			_, err = env.Pool.pool.Exec(env.T.Context(), `
				CREATE OR REPLACE FUNCTION roborev.reject_job_write() RETURNS trigger LANGUAGE plpgsql AS $$
				BEGIN RAISE EXCEPTION 'job writes denied' USING ERRCODE = '42501'; END $$`)
			require.NoError(t, err)
			for range 2 {
				if mode == "sync now" {
					require.Error(t, pass())
				} else {
					require.NoError(t, pass())
				}
				assert.Equal(t, []string{"auth"}, reasons)
			}
			env.assertPgCount("review_jobs", 0)
			_, err = env.Pool.pool.Exec(env.T.Context(), "ALTER TABLE roborev.review_jobs DISABLE TRIGGER reject_job_write")
			require.NoError(t, err)
			require.NoError(t, pass())
			env.assertPgCount("review_jobs", 1)
			assert.Equal(t, []string{"auth"}, reasons)
			job, err = db.EnqueueJob(EnqueueOpts{RepoID: repo.ID, GitRef: "HEAD", Agent: "test"})
			require.NoError(t, err)
			require.NoError(t, db.CancelJob(job.ID))
			_, err = env.Pool.pool.Exec(env.T.Context(), "ALTER TABLE roborev.review_jobs ENABLE TRIGGER reject_job_write")
			require.NoError(t, err)
			if mode == "sync now" {
				require.Error(t, pass())
			} else {
				require.NoError(t, pass())
			}
			assert.Equal(t, []string{"auth", "auth"}, reasons)
		})
	}
}

func TestIntegration_SyncOutageIgnoresUnsyncableReview(t *testing.T) { //nolint:paralleltest // shares the roborev schema in the PostgreSQL database at TEST_POSTGRES_URL
	env := newIntegrationEnv(t)
	db := env.openDB("unsyncable.db")
	worker := NewSyncWorker(db, config.SyncConfig{PostgresURL: env.pgURL, MachineName: "unsyncable-test"})
	_, err := worker.connect(5 * time.Second)
	require.NoError(t, err)
	t.Cleanup(worker.pgPool.Close)
	var reasons []string
	worker.SetOnSyncFailed(func(reason string) { reasons = append(reasons, reason) })
	require.NoError(t, worker.doSync())
	repo, err := db.GetOrCreateRepo(env.TmpDir, "https://example.com/repo.git")
	require.NoError(t, err)
	job, err := db.EnqueueJob(EnqueueOpts{RepoID: repo.ID, GitRef: "HEAD", Agent: "test"})
	require.NoError(t, err)
	_, err = db.ClaimJob("worker")
	require.NoError(t, err)
	require.NoError(t, db.CompleteJobResult(job.ID, "test", ReviewCompletion{
		StructuredOutput: reviewFixtureJSON("output"), Output: "output", Verdict: VerdictFail,
	}))
	// Truncated JSON decodes with io.ErrUnexpectedEOF, which would otherwise
	// read as a dropped connection.
	_, err = db.ExecContext(t.Context(), `UPDATE reviews SET structured_output = ? WHERE job_id = ?`, `{"summary":`, job.ID)
	require.NoError(t, err)
	require.ErrorIs(t, worker.doSync(), errSyncRowRejected)
	assert.Empty(t, reasons)
}

func TestIntegration_InitialSyncRetriesStalledFirstBatch(t *testing.T) { //nolint:paralleltest // shares the PostgreSQL schema
	env := newIntegrationEnv(t)
	db := env.openDB("initial-retry.db")
	repo, err := db.GetOrCreateRepo(env.TmpDir, "https://example.com/repo.git")
	require.NoError(t, err)
	createBatchReviews(t, db, repo.ID, 30, "initial", "Test", "Review")
	worker := NewSyncWorker(db, config.SyncConfig{})
	worker.pgPool = env.Pool
	cur := pushCursor{}
	tx, err := env.Pool.pool.Begin(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback(context.WithoutCancel(t.Context())) })
	_, err = tx.Exec(t.Context(), `LOCK TABLE roborev.repos IN ACCESS EXCLUSIVE MODE`)
	require.NoError(t, err)
	attempts := 0
	unlocked := false
	connected := initialSync(t.Context(), &cur, func() error {
		attempts++
		timeout := syncPassTimeout
		if attempts == 1 {
			timeout = 300 * time.Millisecond //nolint:kennlint // deadlinetest: PostgreSQL's held table lock runs outside synctest
		}
		return worker.syncPass(timeout, &cur)
	}, func() error {
		if err := worker.pingPool(t.Context(), env.Pool); err != nil {
			return err
		}
		if unlocked {
			return nil
		}
		if err := tx.Rollback(t.Context()); err != nil {
			return err
		}
		unlocked = true
		return nil
	})
	require.True(t, connected)
	require.Equal(t, 2, attempts)
	var remote, pending int
	require.NoError(t, env.Pool.pool.QueryRow(t.Context(), `SELECT count(*) FROM roborev.review_jobs`).Scan(&remote))
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT count(*) FROM review_jobs WHERE synced_at IS NULL`).Scan(&pending))
	assert.Equal(t, 30, remote)
	assert.Zero(t, pending)
}

func TestIntegration_InitialSyncReplaysCommentsAfterDeadline(t *testing.T) { //nolint:paralleltest // shares PostgreSQL schema
	env := newIntegrationEnv(t)
	node := env.setupNode("source", "synthetic-repo", "1h")
	var jobs []int64
	for range syncBatchSize + 1 {
		job, err := node.DB.EnqueueJob(EnqueueOpts{RepoID: node.Repo.ID, GitRef: "HEAD", Agent: "test"})
		require.NoError(t, err)
		require.NoError(t, node.DB.CancelJob(job.ID))
		jobs = append(jobs, job.ID)
	}
	_, err := node.DB.AddCommentToJob(jobs[syncBatchSize], "human", "slow")
	require.NoError(t, err)
	for range syncBatchSize {
		_, err = node.DB.AddCommentToJob(jobs[0], "human", "bad")
		require.NoError(t, err)
	}
	env.rejectWrites("responses", "NEW.response = 'bad'", "23514", "invalid row", true)
	_, err = env.Pool.pool.Exec(t.Context(), `CREATE FUNCTION roborev.slow_comment() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF NEW.response = 'slow' THEN PERFORM pg_sleep(2); END IF; RETURN NEW; END $$; CREATE TRIGGER slow_comment BEFORE INSERT ON roborev.responses FOR EACH ROW EXECUTE FUNCTION roborev.slow_comment()`)
	require.NoError(t, err)
	cur := pushCursor{}
	attempts := 0
	connected := initialSync(t.Context(), &cur, func() error {
		attempts++
		timeout := syncPassTimeout
		if attempts == 1 {
			timeout = 300 * time.Millisecond //nolint:kennlint // deadlinetest: PostgreSQL's stalled comment insert runs outside synctest
		}
		return node.Worker.syncPass(timeout, &cur)
	}, func() error {
		_, err := env.Pool.pool.Exec(t.Context(), `DROP TRIGGER IF EXISTS slow_comment ON roborev.responses`)
		return err
	})
	require.True(t, connected)
	assert.Equal(t, 2, attempts)
	env.assertPgCount("responses", 1)
	var rejected int
	require.NoError(t, env.Pool.pool.QueryRow(t.Context(), `SELECT last_value FROM roborev.rejected_job_writes`).Scan(&rejected))
	assert.Equal(t, 1+syncBatchSize, rejected)
}

func TestIntegration_SyncStopsScanningAfterRemoteWriteFailure(t *testing.T) { //nolint:paralleltest // shares the PostgreSQL schema
	env := newIntegrationEnv(t)
	db := env.openDB("remote-write-failure.db")
	repo, err := db.GetOrCreateRepo(env.TmpDir, "https://example.com/repo.git")
	require.NoError(t, err)
	for range 3 * syncBatchSize {
		job, err := db.EnqueueJob(EnqueueOpts{RepoID: repo.ID, GitRef: "HEAD", Agent: "test"})
		require.NoError(t, err)
		require.NoError(t, db.CancelJob(job.ID))
	}
	env.rejectWrites("review_jobs", "TRUE", "42501", "write rejected", true)
	worker := NewSyncWorker(db, config.SyncConfig{})
	worker.pgPool = env.Pool
	_ = worker.doSync()
	var attempts int
	require.NoError(t, env.Pool.pool.QueryRow(t.Context(), `SELECT last_value FROM roborev.rejected_job_writes`).Scan(&attempts))
	// One batch attempt falls back to one attempt for each job in the batch.
	assert.Equal(t, 1+syncBatchSize, attempts)
}

func TestIntegration_SyncScansPastUnpushableJobs(t *testing.T) { //nolint:paralleltest // shares the PostgreSQL schema
	for _, rejected := range []bool{false, true} {
		name := "missing identity"
		if rejected {
			name = "rejected repository"
		}
		t.Run(name, func(t *testing.T) {
			env := newIntegrationEnv(t)
			db := env.openDB("unpushable.db")
			bad, err := db.GetOrCreateRepo(filepath.Join(env.TmpDir, "bad"), "https://example.com/bad.git")
			require.NoError(t, err)
			good, err := db.GetOrCreateRepo(filepath.Join(env.TmpDir, "good"), "https://example.com/good.git")
			require.NoError(t, err)
			badCount := syncBatchSize + 1
			for _, repo := range []*Repo{bad, good} {
				count := 2
				if repo.ID == bad.ID {
					count = badCount
				}
				for range count {
					job, err := db.EnqueueJob(EnqueueOpts{RepoID: repo.ID, GitRef: "HEAD", Agent: "test"})
					require.NoError(t, err)
					require.NoError(t, db.CancelJob(job.ID))
				}
			}
			if rejected {
				env.rejectWrites("repos", "NEW.identity = 'https://example.com/bad.git'", "23514", "repository rejected", true)
			} else {
				_, err = db.ExecContext(t.Context(), `UPDATE repos SET identity = '' WHERE id = ?`, bad.ID)
				require.NoError(t, err)
			}
			worker := NewSyncWorker(db, config.SyncConfig{})
			worker.pgPool = env.Pool
			require.NoError(t, worker.doSync())
			var remote, pending int
			require.NoError(t, env.Pool.pool.QueryRow(t.Context(), `SELECT count(*) FROM roborev.review_jobs`).Scan(&remote))
			assert.Equal(t, 2, remote)
			require.NoError(t, db.QueryRowContext(t.Context(), `SELECT count(*) FROM review_jobs WHERE repo_id = ? AND synced_at IS NULL`, bad.ID).Scan(&pending))
			assert.Equal(t, badCount, pending)
			if rejected {
				var attempts int
				require.NoError(t, env.Pool.pool.QueryRow(t.Context(), `SELECT CASE WHEN is_called THEN last_value ELSE 0 END FROM roborev.rejected_job_writes`).Scan(&attempts))
				assert.Equal(t, 1, attempts)
				_, err = env.Pool.pool.Exec(t.Context(), `DROP TRIGGER reject_job_write ON roborev.repos`)
			} else {
				_, err = db.ExecContext(t.Context(), `UPDATE repos SET identity = 'https://example.com/bad.git' WHERE id = ?`, bad.ID)
			}
			require.NoError(t, err)
			require.NoError(t, worker.doSync())
			require.NoError(t, db.QueryRowContext(t.Context(), `SELECT count(*) FROM review_jobs WHERE synced_at IS NULL`).Scan(&pending))
			assert.Zero(t, pending)
		})
	}
}

func TestIntegration_InitialSyncDoesNotRetryStalledPull(t *testing.T) { //nolint:paralleltest // shares the PostgreSQL schema
	env := newIntegrationEnv(t)
	db := env.openDB("stalled-pull.db")
	worker := NewSyncWorker(db, config.SyncConfig{})
	worker.pgPool = env.Pool
	cur := pushCursor{}
	tx, err := env.Pool.pool.Begin(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback(context.WithoutCancel(t.Context())) })
	_, err = tx.Exec(t.Context(), `LOCK TABLE roborev.experiment_definitions IN ACCESS EXCLUSIVE MODE`)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	attempts, probes := 0, 0
	connected := initialSync(ctx, &cur, func() error {
		attempts++
		if attempts > 1 {
			cancel()
		}
		return worker.syncPass(300*time.Millisecond, &cur) //nolint:kennlint // deadlinetest: PostgreSQL's held table lock runs outside synctest
	}, func() error {
		probes++
		return nil
	})
	assert.True(t, connected)
	assert.Equal(t, 1, attempts)
	assert.Zero(t, probes)
}

func TestIntegration_SyncFullCycle(t *testing.T) { //nolint:paralleltest // shares the roborev schema in the PostgreSQL database at TEST_POSTGRES_URL
	env := newIntegrationEnv(t)
	db := env.openDB("test.db")

	repo, err := db.GetOrCreateRepo(env.TmpDir, "git@github.com:test/integration.git")
	if err != nil {
		require.Condition(t, func() bool {
			return false
		}, "GetOrCreateRepo failed: %v", err)
	}

	_, review := createCompletedReview(t, db, repo.ID, "abc123def456", "Test Author", "Test subject", "Test prompt", "Test review output")

	worker := startSyncWorker(t, db, env.pgURL, "integration-test", "1s")
	_ = worker

	env.assertPgCount("repos", 1)
	env.assertPgCount("review_jobs", 1)
	env.assertPgCount("reviews", 1)

	pgReviewUUID := env.pgQueryUUID("SELECT uuid FROM roborev.reviews")
	require.NotNil(t, review.UUID)
	if pgReviewUUID != *review.UUID {
		assert.Condition(t, func() bool {
			return false
		}, "Review UUID mismatch: postgres=%s, local=%s", pgReviewUUID, review.UUID)
	}
}

func TestIntegration_SyncMultipleRepos(t *testing.T) { //nolint:paralleltest // shares the roborev schema in the PostgreSQL database at TEST_POSTGRES_URL
	env := newIntegrationEnv(t)
	db := env.openDB("test.db")

	repo1, _ := db.GetOrCreateRepo(filepath.Join(env.TmpDir, "repo1"), "git@github.com:test/repo1.git")
	repo2, _ := db.GetOrCreateRepo(filepath.Join(env.TmpDir, "repo2"), "git@github.com:test/repo2.git")

	sameSHA := "deadbeef12345678"
	createCompletedReview(t, db, repo1.ID, sameSHA, "Author", "Subject", "prompt", "output")
	createCompletedReview(t, db, repo2.ID, sameSHA, "Author", "Subject", "prompt", "output")

	startSyncWorker(t, db, env.pgURL, "multi-repo-test", "1s")

	env.assertPgCount("repos", 2)
	env.assertPgCountWhere("commits", "sha = $1", []any{sameSHA}, 2)
}

func TestIntegration_PullFromRemote(t *testing.T) { //nolint:paralleltest // shares the roborev schema in the PostgreSQL database at TEST_POSTGRES_URL
	env := newIntegrationEnv(t)

	// Insert data directly into postgres (simulating another machine's sync)
	remoteMachineUUID := testUUID("pull-from-remote-machine")
	_, err := env.Pool.pool.Exec(env.T.Context(), `
		INSERT INTO roborev.machines (machine_id, name, last_seen_at)
		VALUES ($1, 'remote-test', NOW())
	`, remoteMachineUUID)
	if err != nil {
		require.Condition(t, func() bool {
			return false
		}, "Failed to insert machine: %v", err)
	}

	_, err = env.Pool.pool.Exec(env.T.Context(), `
		INSERT INTO roborev.repos (identity, created_at)
		VALUES ('git@github.com:test/pull-test.git', NOW())
	`)
	if err != nil {
		require.Condition(t, func() bool {
			return false
		}, "Failed to insert repo: %v", err)
	}

	var pgRepoID int64
	env.Pool.pool.QueryRow(env.T.Context(), "SELECT id FROM roborev.repos WHERE identity = $1", "git@github.com:test/pull-test.git").Scan(&pgRepoID)

	remoteJobUUID := testUUID("pull-from-remote-job")
	_, err = env.Pool.pool.Exec(env.T.Context(), `
		INSERT INTO roborev.review_jobs (uuid, repo_id, git_ref, status, agent, reasoning, job_type, review_type, source_machine_id, enqueued_at, created_at, updated_at)
		VALUES ($1, $2, 'main', 'done', 'test', '', 'review', '', $3, NOW(), NOW(), NOW())
	`, remoteJobUUID, pgRepoID, remoteMachineUUID)
	if err != nil {
		require.Condition(t, func() bool {
			return false
		}, "Failed to insert job: %v", err)
	}

	db := env.openDB("test.db")
	worker := startSyncWorker(t, db, env.pgURL, "local-test", "1s")

	if _, err := worker.SyncNow(); err != nil {
		require.Condition(t, func() bool {
			return false
		}, "SyncNow failed: %v", err)
	}

	jobs, err := db.ListJobs("", "", 100, 0)
	if err != nil {
		require.Condition(t, func() bool {
			return false
		}, "ListJobs failed: %v", err)
	}
	if len(jobs) != 1 {
		assert.Condition(t, func() bool {
			return false
		}, "Expected 1 job in local DB, got %d", len(jobs))
	}
	if len(jobs) > 0 && (jobs[0].UUID == nil || *jobs[0].UUID != remoteJobUUID) {
		assert.Condition(t, func() bool {
			return false
		}, "Expected job UUID '%s', got %s", remoteJobUUID, jobs[0].UUID)
	}
}

func TestIntegration_SyncNowBackfillsVerifiedJobIdentity(t *testing.T) { //nolint:paralleltest // shares the PostgreSQL test schema
	env := newIntegrationEnv(t)
	const identity = "https://example.com/example/project.git"
	sourceDB := env.openDB("identity-source.db")
	root := filepath.Join(env.TmpDir, "source")
	repo, err := sourceDB.GetOrCreateRepo(root, identity)
	require.NoError(t, err)
	source := startSyncWorkerNoSync(t, sourceDB, env.pgURL, "identity-source", "1h")
	job, _ := createCompletedReview(t, sourceDB, repo.ID, "feedface12345678", "Test", "Identity", "prompt", "review")
	require.NotNil(t, job.UUID)
	_, err = source.SyncNow()
	require.NoError(t, err)

	// A peer already imported this job without its source. Move the job
	// outside the lookback so only a published source change can reach it.
	peer := env.openDB("identity-peer.db")
	reader := NewSyncWorker(peer, testSyncConfig())
	require.NoError(t, reader.pullChanges(t.Context(), env.Pool))
	_, err = env.Pool.pool.Exec(t.Context(), `UPDATE review_jobs SET updated_at = NOW() - INTERVAL '1 year' WHERE uuid = $1`, *job.UUID)
	require.NoError(t, err)

	_, err = sourceDB.GetOrCreateRepo(root, identity, "remote")
	require.NoError(t, err)
	_, err = source.SyncNow()
	require.NoError(t, err)
	var sourceType string
	require.NoError(t, env.Pool.pool.QueryRow(t.Context(), `SELECT COALESCE(repo_identity_source, '') FROM roborev.review_jobs WHERE uuid = $1`, *job.UUID).Scan(&sourceType))
	assert.Equal(t, "remote", sourceType)
	require.NoError(t, reader.pullChanges(t.Context(), env.Pool))
	owner, err := peer.GetRepoByIdentity(identity)
	require.NoError(t, err)
	require.NotNil(t, owner)
	assert.Equal(t, "remote", owner.IdentitySource)

	targetDB := env.openDB("identity-target.db")
	targetRepo, err := targetDB.GetOrCreateRepo(filepath.Join(env.TmpDir, "target"), "git@example.com:example/project.git", "remote")
	require.NoError(t, err)
	target := startSyncWorkerNoSync(t, targetDB, env.pgURL, "identity-target", "1h")
	_, err = target.SyncNow()
	require.NoError(t, err)
	jobs, err := targetDB.ListJobs("", "", 10, 0)
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	assert.Equal(t, targetRepo.ID, jobs[0].RepoID)
}

func TestIntegration_RecoveryOfSyncedRepositoryIdentity(t *testing.T) { //nolint:paralleltest // shares the PostgreSQL test schema
	env := newIntegrationEnv(t)
	ctx := t.Context()
	const ssh = "git@example.com:team/shared.git"
	source := env.setupNodeNoSync("source", ssh, "1h")
	_, err := source.DB.GetOrCreateRepo(source.Repo.RootPath, ssh, "remote")
	require.NoError(t, err)
	job, _ := createCompletedReview(t, source.DB, source.Repo.ID, "feedface12345678", "Test", "Subject", "prompt", "review")
	_, err = source.Worker.SyncNow()
	require.NoError(t, err)

	db := env.openDB("target.db")
	var clones []int64
	for range 2 {
		clone, err := db.GetOrCreateRepo(t.TempDir(), "https://example.com/team/shared", "remote")
		require.NoError(t, err)
		clones = append(clones, clone.ID)
	}
	worker := NewSyncWorker(db, testSyncConfig())
	require.NoError(t, worker.pullChanges(ctx, env.Pool))
	jobs, err := db.ListJobs("", "", 10, 0)
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	require.Equal(t, job.UUID, jobs[0].UUID)
	owner := jobs[0].RepoID
	require.NotContains(t, clones, owner)

	// Simulate an older client that imported the job but lost its source.
	_, err = db.ExecContext(ctx, `UPDATE repos SET identity_source = '' WHERE id = ?`, owner)
	require.NoError(t, err)
	_, err = env.Pool.pool.Exec(ctx, `UPDATE review_jobs SET updated_at = NOW() - INTERVAL '1 year' WHERE uuid = $1`, *job.UUID)
	require.NoError(t, err)
	restarted := NewSyncWorker(db, testSyncConfig())
	stats, err := restarted.pullChangesWithStats(ctx, env.Pool)
	require.NoError(t, err)
	assert.Zero(t, stats.Jobs, "recovery does not replay old jobs")
	ids, err := db.SearchRepoIDs(ctx, ssh)
	require.NoError(t, err)
	assert.ElementsMatch(t, []int64{owner, clones[0], clones[1]}, ids)

	// Identity alone cannot recover the source once both kinds of jobs exist.
	explicit := env.setupNodeNoSync("explicit", ssh, "1h")
	_, err = explicit.DB.GetOrCreateRepo(explicit.Repo.RootPath, ssh, "explicit")
	require.NoError(t, err)
	createCompletedReview(t, explicit.DB, explicit.Repo.ID, "abcdef1234567890", "Test", "Other", "prompt", "review")
	_, err = explicit.Worker.SyncNow()
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `UPDATE repos SET identity_source = '' WHERE id = ?`, owner)
	require.NoError(t, err)
	session := newNotifyingPullSession(t, restarted)
	require.NoError(t, restarted.recoverPlaceholderSources(ctx, env.Pool, session))
	placeholder, err := db.GetRepoByID(owner)
	require.NoError(t, err)
	assert.Empty(t, placeholder.IdentitySource)
}

func TestIntegration_SearchWakeFollowsCommittedPullsWithoutPostgresSidecars(t *testing.T) { //nolint:paralleltest // shares the roborev schema in the PostgreSQL database at TEST_POSTGRES_URL
	env := newIntegrationEnv(t)
	const identity = "git@github.com:test/search-wake.git"

	source := env.setupNode("search-wake-source", identity, "1h")
	targetDB := env.openDB("search-wake-target.db")
	_, err := targetDB.GetOrCreateRepo(filepath.Join(env.TmpDir, "search-wake-target"), identity)
	require.NoError(t, err)
	target := startSyncWorkerNoSync(t, targetDB, env.pgURL, "search-wake-target", "1h")

	job, review := createCompletedReview(
		t, source.DB, source.Repo.ID, "feedface12345678", "Test", "Synced search",
		"prompt", "PostgreSQL pulled semantic history",
	)
	_, err = source.DB.AddCommentToJob(job.ID, "human", "synced response")
	require.NoError(t, err)
	_, err = source.Worker.SyncNow()
	require.NoError(t, err)

	var wakes atomic.Int64
	target.SetAfterPullWrite(func() { wakes.Add(1) })
	stats, err := target.SyncNow()
	require.NoError(t, err)
	assert.Equal(t, 1, stats.PulledJobs)
	assert.Equal(t, 1, stats.PulledReviews)
	assert.Equal(t, 1, stats.PulledResponses)
	assert.Equal(t, int64(3), wakes.Load(), "job with its parents, review, and response each wake after commit")

	document, err := feedDocument(targetDB, review.UUID.String())
	require.NoError(t, err)
	require.NotNil(t, document)
	assert.Equal(t, "PostgreSQL pulled semantic history", document.StructuredOutput["summary"])
	require.Len(t, document.Responses, 1)
	assert.Equal(t, "synced response", document.Responses[0].Response)

	var sidecarTables int
	err = env.Pool.pool.QueryRow(env.T.Context(), `
		SELECT COUNT(*)
		  FROM information_schema.tables
		 WHERE table_schema = 'roborev'
		   AND (table_name LIKE 'review_vectors%'
		        OR table_name LIKE 'review_mirror%'
		        OR table_name LIKE 'review_fts%'
		        OR table_name LIKE 'search_%')
	`).Scan(&sidecarTables)
	require.NoError(t, err)
	assert.Zero(t, sidecarTables, "derived search state must stay out of PostgreSQL")

	wakesBeforeReplay := wakes.Load()
	_, err = target.SyncNow()
	require.NoError(t, err)
	assert.Equal(t, wakesBeforeReplay, wakes.Load(), "cursor lookback replay must not wake search")
}

func TestIntegration_SearchWakeKeepsEarlierCommittedWritesWhenReviewPullFails(t *testing.T) { //nolint:paralleltest // shares the roborev schema in the PostgreSQL database at TEST_POSTGRES_URL
	env := newIntegrationEnv(t)
	const identity = "git@github.com:test/search-wake-late-failure.git"

	source := env.setupNode("search-wake-failure-source", identity, "1h")
	targetDB := env.openDB("search-wake-failure-target.db")
	_, err := targetDB.GetOrCreateRepo(filepath.Join(env.TmpDir, "search-wake-failure-target"), identity)
	require.NoError(t, err)
	target := startSyncWorkerNoSync(t, targetDB, env.pgURL, "search-wake-failure-target", "1h")

	job, review := createCompletedReview(
		t, source.DB, source.Repo.ID, "deadbeef12345678", "Test", "Synced search failure",
		"prompt", "review that fails after its job commits",
	)
	_, err = source.Worker.SyncNow()
	require.NoError(t, err)

	_, err = targetDB.ExecContext(t.Context(), `
		CREATE TRIGGER fail_pulled_review_insert
		BEFORE INSERT ON reviews
		BEGIN
			SELECT RAISE(ABORT, 'injected pulled review failure');
		END
	`)
	require.NoError(t, err)
	var wakes atomic.Int64
	target.SetAfterPullWrite(func() { wakes.Add(1) })

	var pulls int
	target.SetAfterPull(func() {
		pulls++
		require.True(t, target.syncMu.TryAcquire(1), "partial pulls notify after releasing syncMu")
		target.syncMu.Release(1)
	})
	stats, err := target.SyncNow()
	require.Equal(t, 1, pulls)
	require.ErrorContains(t, err, "injected pulled review failure")
	assert.Nil(t, stats)
	assert.Equal(t, int64(1), wakes.Load(), "committed job and parents must notify before review failure")

	var jobCount, reviewCount int
	require.NoError(t, targetDB.QueryRowContext(t.Context(), `SELECT count(*) FROM review_jobs WHERE uuid = ?`, job.UUID).Scan(&jobCount))
	require.NoError(t, targetDB.QueryRowContext(t.Context(), `SELECT count(*) FROM reviews WHERE uuid = ?`, review.UUID).Scan(&reviewCount))
	assert.Equal(t, 1, jobCount)
	assert.Zero(t, reviewCount)
}

func TestIntegration_SyncPullsLateVisibleJobBeforeCursor(t *testing.T) { //nolint:paralleltest // shares the roborev schema in the PostgreSQL database at TEST_POSTGRES_URL
	env := newIntegrationEnv(t)

	repoIdentity := "git@github.com:test/late-visible.git"
	nodeA := env.setupNode("late-visible-a", repoIdentity, "1h")
	nodeB := env.setupNode("late-visible-b", repoIdentity, "1h")

	createCompletedReview(t, nodeB.DB, nodeB.Repo.ID, "late_01", "Bob", "First", "prompt", "output")
	createCompletedReview(t, nodeB.DB, nodeB.Repo.ID, "late_02", "Bob", "Second", "prompt", "output")
	_, err := nodeB.Worker.SyncNow()
	require.NoError(t, err)
	_, err = nodeA.Worker.SyncNow()
	require.NoError(t, err)

	cursor, err := nodeA.DB.GetSyncState(SyncStateLastJobCursor)
	require.NoError(t, err)
	cursorTime, _, ok := parseTimestampIDCursor(cursor)
	require.True(t, ok)

	machineB, err := nodeB.DB.GetMachineID()
	require.NoError(t, err)
	pgRepoID, err := env.Pool.GetOrCreateRepo(env.T.Context(), repoIdentity)
	require.NoError(t, err)
	lateUUID := testUUID("late-visible-job")
	_, err = env.Pool.pool.Exec(env.T.Context(), `
		INSERT INTO roborev.review_jobs (
			uuid, repo_id, git_ref, agent, job_type, review_type, status,
			enqueued_at, source_machine_id, updated_at
		) VALUES ($1, $2, $3, 'test', 'review', '', 'done', $4, $5, $6)
	`, lateUUID, pgRepoID, "late_stale", cursorTime.Add(-10*time.Second), machineB, cursorTime.Add(-10*time.Second))
	require.NoError(t, err)

	_, err = nodeA.Worker.SyncNow()
	require.NoError(t, err)

	jobs, err := nodeA.DB.ListJobs("", "", 1000, 0)
	require.NoError(t, err)
	assert.Contains(t, jobUUIDSet(jobs), lateUUID)
}

func TestIntegration_SyncLookbackDoesNotRevertAppliedFixJob(t *testing.T) {
	t.Setenv(syncCursorLookbackEnv, "1h")
	env := newIntegrationEnv(t)

	repoIdentity := "git@github.com:test/lookback-applied.git"
	nodeA := env.setupNode("lookback-applied-a", repoIdentity, "1h")
	nodeB := env.setupNode("lookback-applied-b", repoIdentity, "1h")

	commit, err := nodeB.DB.GetOrCreateCommit(nodeB.Repo.ID, "fix_01", "Bob", "Fix patch", time.Now())
	require.NoError(t, err)
	fixJob, err := nodeB.DB.EnqueueJob(EnqueueOpts{
		RepoID:   nodeB.Repo.ID,
		CommitID: commit.ID,
		GitRef:   "fix_01",
		Agent:    "test",
		JobType:  JobTypeFix,
	})
	require.NoError(t, err)
	_, err = nodeB.DB.ExecContext(t.Context(), `UPDATE review_jobs SET status = 'running', started_at = datetime('now') WHERE id = ?`, fixJob.ID)
	require.NoError(t, err)
	require.NoError(t, completeReviewFixture(nodeB.DB, fixJob.ID, "test", "prompt", "patch output"))

	_, err = nodeB.Worker.SyncNow()
	require.NoError(t, err)
	_, err = nodeA.Worker.SyncNow()
	require.NoError(t, err)

	localFixJob := requireLocalJobByUUID(t, nodeA.DB, fixJob.UUID)
	assert.Equal(t, JobStatusDone, localFixJob.Status)

	require.NoError(t, nodeA.DB.MarkJobApplied(localFixJob.ID))

	_, err = nodeA.Worker.SyncNow()
	require.NoError(t, err)

	localFixJob = requireLocalJobByUUID(t, nodeA.DB, fixJob.UUID)
	assert.Equal(t, JobStatusApplied, localFixJob.Status)
}

func TestIntegration_SyncPullsLateVisibleResponseBeforeCursor(t *testing.T) { //nolint:paralleltest // shares the roborev schema in the PostgreSQL database at TEST_POSTGRES_URL
	env := newIntegrationEnv(t)

	repoIdentity := "git@github.com:test/late-response.git"
	nodeA := env.setupNode("late-response-a", repoIdentity, "1h")
	nodeB := env.setupNode("late-response-b", repoIdentity, "1h")

	jobB, _ := createCompletedReview(t, nodeB.DB, nodeB.Repo.ID, "resp_01", "Bob", "First", "prompt", "output")
	_, err := nodeB.Worker.SyncNow()
	require.NoError(t, err)
	_, err = nodeA.Worker.SyncNow()
	require.NoError(t, err)

	machineB, err := nodeB.DB.GetMachineID()
	require.NoError(t, err)

	tx, err := env.Pool.pool.Begin(env.T.Context())
	require.NoError(t, err)
	defer tx.Rollback(env.T.Context())

	lateUUID := testUUID("late-visible-response")
	_, err = tx.Exec(env.T.Context(), `
		INSERT INTO roborev.responses (uuid, job_uuid, responder, response, source_machine_id, created_at)
		VALUES ($1, $2, 'human', 'late response', $3, clock_timestamp())
	`, lateUUID, jobB.UUID, machineB)
	require.NoError(t, err)

	highUUID := testUUID("high-visible-response")
	_, err = env.Pool.pool.Exec(env.T.Context(), `
		INSERT INTO roborev.responses (uuid, job_uuid, responder, response, source_machine_id, created_at)
		VALUES ($1, $2, 'human', 'high response', $3, clock_timestamp())
	`, highUUID, jobB.UUID, machineB)
	require.NoError(t, err)

	_, err = nodeA.Worker.SyncNow()
	require.NoError(t, err)

	err = tx.Commit(env.T.Context())
	require.NoError(t, err)

	_, err = nodeA.Worker.SyncNow()
	require.NoError(t, err)

	rows, err := nodeA.DB.QueryContext(t.Context(), `SELECT uuid FROM responses WHERE uuid IN (?, ?)`, lateUUID, highUUID)
	require.NoError(t, err)
	defer rows.Close()

	uuids := map[uuid.UUID]bool{}
	for rows.Next() {
		var responseUUID uuid.UUID
		require.NoError(t, rows.Scan(&responseUUID))
		uuids[responseUUID] = true
	}
	require.NoError(t, rows.Err())
	assert.Contains(t, uuids, highUUID)
	assert.Contains(t, uuids, lateUUID)
}

func TestIntegration_ExperimentAssignmentConflictLeavesOriginalRow(t *testing.T) { //nolint:paralleltest // shares the roborev schema in the PostgreSQL database at TEST_POSTGRES_URL
	env := newIntegrationEnv(t)
	assignedAt := time.Date(2026, 8, 18, 12, 0, 0, 0, time.UTC)
	machineID := testUUID("experiment-assignment-machine")

	for _, definition := range []SyncableExperimentDefinition{
		{
			ExperimentID: "session-v1", DefinitionHash: "definition-a",
			DefinitionJSON: `{"ratio":0.5}`, FirstSeenAt: assignedAt,
			SourceMachineID: machineID,
		},
		{
			ExperimentID: "model-v1", DefinitionHash: "definition-b",
			DefinitionJSON: `{"ratio":0.5}`, FirstSeenAt: assignedAt,
			SourceMachineID: machineID,
		},
	} {
		require.NoError(t, env.Pool.UpsertExperimentDefinition(env.T.Context(), definition))
	}

	original := SyncableExperimentAssignment{
		ReviewUnitKind: ReviewUnitJob, ReviewUnitUUID: testUUID("job-unit-1"),
		ExperimentID: "session-v1", Arm: "experiment",
		SubjectHash: "subject-a", EffectiveConfigHash: "config-a",
		EffectiveConfigJSON: `{"agent":"codex"}`,
		AssignedAt:          assignedAt, SourceMachineID: machineID,
	}
	require.NoError(t, env.Pool.UpsertExperimentAssignment(env.T.Context(), original))
	require.NoError(t, env.Pool.UpsertExperimentAssignment(env.T.Context(), original))

	conflicting := original
	conflicting.ExperimentID = "model-v1"
	conflicting.SubjectHash = "subject-b"
	conflicting.EffectiveConfigHash = "config-b"
	require.Error(t, env.Pool.UpsertExperimentAssignment(env.T.Context(), conflicting))

	var experimentID, arm, subjectHash, effectiveConfigHash string
	var assignmentCount int
	err := env.Pool.pool.QueryRow(env.T.Context(), `
		SELECT experiment_id, arm, subject_hash, effective_config_hash, COUNT(*) OVER ()
		FROM roborev.experiment_assignments
		WHERE review_unit_kind = $1 AND review_unit_uuid = $2`,
		ReviewUnitJob, original.ReviewUnitUUID,
	).Scan(&experimentID, &arm, &subjectHash, &effectiveConfigHash, &assignmentCount)
	require.NoError(t, err)
	assert.Equal(t, 1, assignmentCount)
	assert.Equal(t, original.ExperimentID, experimentID)
	assert.Equal(t, original.Arm, arm)
	assert.Equal(t, original.SubjectHash, subjectHash)
	assert.Equal(t, original.EffectiveConfigHash, effectiveConfigHash)
}

func TestIntegration_PullExperimentAssignmentsUsesInsertionCursor(t *testing.T) { //nolint:paralleltest // shares the roborev schema in the PostgreSQL database at TEST_POSTGRES_URL
	env := newIntegrationEnv(t)
	sourceMachineID := testUUID("experiment-source-machine")
	excludeMachineID := testUUID("experiment-excluded-machine")
	assignedAt := time.Date(2026, 8, 18, 12, 0, 0, 0, time.UTC)
	definition := SyncableExperimentDefinition{
		ExperimentID: "session-v1", DefinitionHash: "definition-a",
		DefinitionJSON: `{"ratio":0.5}`, FirstSeenAt: assignedAt,
		SourceMachineID: sourceMachineID,
	}
	require.NoError(t, env.Pool.UpsertExperimentDefinition(env.T.Context(), definition))

	for i := range 3 {
		assignment := SyncableExperimentAssignment{
			ReviewUnitKind:      ReviewUnitJob,
			ReviewUnitUUID:      testUUID(fmt.Sprintf("job-unit-%d", i)),
			ExperimentID:        definition.ExperimentID,
			Arm:                 "experiment",
			SubjectHash:         fmt.Sprintf("subject-%d", i),
			EffectiveConfigHash: fmt.Sprintf("config-%d", i),
			EffectiveConfigJSON: `{"agent":"codex"}`,
			AssignedAt:          assignedAt, SourceMachineID: sourceMachineID,
		}
		require.NoError(t, env.Pool.UpsertExperimentAssignment(env.T.Context(), assignment))
	}

	first, cursor, err := env.Pool.PullExperimentAssignments(
		env.T.Context(), excludeMachineID, "", 2,
	)
	require.NoError(t, err)
	require.Len(t, first, 2)
	require.NotEmpty(t, cursor)

	second, cursor, err := env.Pool.PullExperimentAssignments(
		env.T.Context(), excludeMachineID, cursor, 2,
	)
	require.NoError(t, err)
	require.Len(t, second, 1)
	assert.Equal(t, testUUID("job-unit-2"), second[0].ReviewUnitUUID)

	late := SyncableExperimentAssignment{
		ReviewUnitKind: ReviewUnitJob, ReviewUnitUUID: testUUID("job-unit-late"),
		ExperimentID: definition.ExperimentID, Arm: "experiment",
		SubjectHash: "subject-late", EffectiveConfigHash: "config-late",
		EffectiveConfigJSON: `{"agent":"codex"}`,
		AssignedAt:          assignedAt.Add(-24 * time.Hour), SourceMachineID: sourceMachineID,
	}
	require.NoError(t, env.Pool.UpsertExperimentAssignment(env.T.Context(), late))

	third, _, err := env.Pool.PullExperimentAssignments(
		env.T.Context(), excludeMachineID, cursor, 2,
	)
	require.NoError(t, err)
	require.Len(t, third, 1)
	assert.Equal(t, late.ReviewUnitUUID, third[0].ReviewUnitUUID)
}

func TestIntegration_FinalPush(t *testing.T) { //nolint:paralleltest // shares the roborev schema in the PostgreSQL database at TEST_POSTGRES_URL
	env := newIntegrationEnv(t)
	db := env.openDB("test.db")

	repo, _ := db.GetOrCreateRepo(env.TmpDir, "git@github.com:test/finalpush.git")

	// One more than a full batch proves FinalPush drains multiple batches.
	jobCount := syncBatchSize + 1
	for range jobCount {
		if _, err := tryCreateCompletedReviewWithoutCommit(t.Context(), db, repo.ID); err != nil {
			require.Condition(t, func() bool {
				return false
			}, "tryCreateCompletedReviewWithoutCommit failed: %v", err)
		}
	}

	worker := startSyncWorkerNoSync(t, db, env.pgURL, "finalpush-test", "1h")

	if err := worker.FinalPush(); err != nil {
		require.Condition(t, func() bool {
			return false
		}, "FinalPush failed: %v", err)
	}

	env.assertPgCount("review_jobs", jobCount)
	env.assertPgCountWhere(
		"review_jobs", "commit_id IS NULL", nil, jobCount,
	)
	env.assertPgCount("commits", 0)
	env.assertPgCount("reviews", jobCount)

	_, err := db.GetOrCreateRepo(env.TmpDir, repo.Identity, "remote")
	require.NoError(t, err)
	require.NoError(t, worker.FinalPush())
	env.assertPgCountWhere("review_jobs", "repo_identity_source = 'remote'", nil, jobCount)
}

func TestIntegration_Multiplayer(t *testing.T) { //nolint:paralleltest // shares the roborev schema in the PostgreSQL database at TEST_POSTGRES_URL
	env := newIntegrationEnv(t)

	sharedRepoIdentity := "git@github.com:test/multiplayer-repo.git"

	nodeA := env.setupNode("machine-a", sharedRepoIdentity, "100ms")
	nodeB := env.setupNode("machine-b", sharedRepoIdentity, "100ms")

	dbA, dbB := nodeA.DB, nodeB.DB
	workerA, workerB := nodeA.Worker, nodeB.Worker

	jobA, reviewA := createCompletedReview(t, dbA, nodeA.Repo.ID, "aaaa1111", "Alice", "Feature A", "prompt A", "Review from Machine A")
	jobB, reviewB := createCompletedReview(t, dbB, nodeB.Repo.ID, "bbbb2222", "Bob", "Feature B", "prompt B", "Review from Machine B")
	require.NotNil(t, jobA.UUID)
	require.NotNil(t, jobB.UUID)
	_, err := dbB.ExecContext(t.Context(),
		`UPDATE reviews
		 SET verdict_bool = 0, structured_output = ?, synced_at = NULL,
		     updated_at = datetime('now')
		 WHERE id = ?`,
		`{"schema_version":1,"summary":"Canonical remote result.","findings":[]}`,
		reviewB.ID,
	)
	require.NoError(t, err)

	// Sync to push, then sync again to pull each other's data
	if _, err := workerA.SyncNow(); err != nil {
		require.Condition(t, func() bool {
			return false
		}, "Machine A: SyncNow failed: %v", err)
	}
	if _, err := workerB.SyncNow(); err != nil {
		require.Condition(t, func() bool {
			return false
		}, "Machine B: SyncNow failed: %v", err)
	}
	if _, err := workerA.SyncNow(); err != nil {
		require.Condition(t, func() bool {
			return false
		}, "Machine A: Second SyncNow failed: %v", err)
	}
	if _, err := workerB.SyncNow(); err != nil {
		require.Condition(t, func() bool {
			return false
		}, "Machine B: Second SyncNow failed: %v", err)
	}

	env.waitForLocalJobs(t, dbA, 2, 10*time.Second)
	env.waitForLocalJobs(t, dbB, 2, 10*time.Second)

	env.assertPgCount("review_jobs", 2)
	env.assertPgCount("reviews", 2)

	// Verify Machine A can see Machine B's review
	jobsA, err := dbA.ListJobs("", "", 100, 0)
	if err != nil {
		require.Condition(t, func() bool {
			return false
		}, "Machine A: ListJobs failed: %v", err)
	}
	if len(jobsA) != 2 {
		assert.Condition(t, func() bool {
			return false
		}, "Machine A should see 2 jobs (own + pulled), got %d", len(jobsA))
	}

	var foundBinA bool
	for _, j := range jobsA {
		if j.UUID != nil && *j.UUID == *jobB.UUID {
			foundBinA = true
			break
		}
	}
	if !foundBinA {
		assert.Condition(t, func() bool {
			return false
		}, "Machine A should have pulled Machine B's job")
	}

	// Verify Machine B can see Machine A's review
	jobsB, err := dbB.ListJobs("", "", 100, 0)
	if err != nil {
		require.Condition(t, func() bool {
			return false
		}, "Machine B: ListJobs failed: %v", err)
	}
	if len(jobsB) != 2 {
		assert.Condition(t, func() bool {
			return false
		}, "Machine B should see 2 jobs (own + pulled), got %d", len(jobsB))
	}

	var foundAinB bool
	for _, j := range jobsB {
		if j.UUID != nil && *j.UUID == *jobA.UUID {
			foundAinB = true
			break
		}
	}
	if !foundAinB {
		assert.Condition(t, func() bool {
			return false
		}, "Machine B should have pulled Machine A's job")
	}

	// Verify review content was pulled correctly
	reviewBinA, err := dbA.GetReviewByCommitSHA("bbbb2222")
	if err != nil {
		require.Condition(t, func() bool {
			return false
		}, "Machine A: GetReviewByCommitSHA for B's commit failed: %v", err)
	}
	if reviewBinA.UUID == nil || reviewB.UUID == nil || *reviewBinA.UUID != *reviewB.UUID {
		assert.Condition(t, func() bool {
			return false
		}, "Machine A: pulled review UUID mismatch: got %s, want %s", reviewBinA.UUID, reviewB.UUID)
	}
	require.NotNil(t, reviewBinA.VerdictBool)
	assert.Equal(t, 0, *reviewBinA.VerdictBool)
	assert.Equal(t, "Canonical remote result.", reviewBinA.StructuredOutput["summary"])

	reviewAinB, err := dbB.GetReviewByCommitSHA("aaaa1111")
	if err != nil {
		require.Condition(t, func() bool {
			return false
		}, "Machine B: GetReviewByCommitSHA for A's commit failed: %v", err)
	}
	if reviewAinB.UUID == nil || reviewA.UUID == nil || *reviewAinB.UUID != *reviewA.UUID {
		assert.Condition(t, func() bool {
			return false
		}, "Machine B: pulled review UUID mismatch: got %s, want %s", reviewAinB.UUID, reviewA.UUID)
	}

	t.Log("Multiplayer sync verified: both machines can see each other's reviews")
}

func TestIntegration_MultiplayerSameCommit(t *testing.T) { //nolint:paralleltest // shares the roborev schema in the PostgreSQL database at TEST_POSTGRES_URL
	env := newIntegrationEnv(t)

	sharedRepoIdentity := "git@github.com:test/same-commit-repo.git"
	sharedCommitSHA := "cccc3333"

	nodeA := env.setupNode("machine-a", sharedRepoIdentity, "100ms")
	nodeB := env.setupNode("machine-b", sharedRepoIdentity, "100ms")
	dbA, dbB := nodeA.DB, nodeB.DB
	workerA, workerB := nodeA.Worker, nodeB.Worker

	jobA, reviewA := createCompletedReview(t, dbA, nodeA.Repo.ID, sharedCommitSHA, "Charlie", "Shared commit", "prompt", "Machine A's review of shared commit")
	jobB, reviewB := createCompletedReview(t, dbB, nodeB.Repo.ID, sharedCommitSHA, "Charlie", "Shared commit", "prompt", "Machine B's review of shared commit")
	require.NotNil(t, jobA.UUID)
	require.NotNil(t, jobB.UUID)

	if *jobA.UUID == *jobB.UUID {
		require.Condition(t, func() bool {
			return false
		}, "Jobs from different machines should have different UUIDs")
	}

	// Sync both, then pull each other's data
	if _, err := workerA.SyncNow(); err != nil {
		require.Condition(t, func() bool {
			return false
		}, "Machine A: SyncNow failed: %v", err)
	}
	if _, err := workerB.SyncNow(); err != nil {
		require.Condition(t, func() bool {
			return false
		}, "Machine B: SyncNow failed: %v", err)
	}
	if _, err := workerA.SyncNow(); err != nil {
		require.Condition(t, func() bool {
			return false
		}, "Machine A: Second SyncNow failed: %v", err)
	}
	if _, err := workerB.SyncNow(); err != nil {
		require.Condition(t, func() bool {
			return false
		}, "Machine B: Second SyncNow failed: %v", err)
	}

	env.waitForLocalJobs(t, dbA, 2, 10*time.Second)
	env.waitForLocalJobs(t, dbB, 2, 10*time.Second)

	env.assertPgCount("review_jobs", 2)
	env.assertPgCount("reviews", 2)

	// Both machines should now have both jobs
	jobsA, err := dbA.ListJobs("", "", 100, 0)
	if err != nil {
		require.Condition(t, func() bool {
			return false
		}, "Machine A: ListJobs failed: %v", err)
	}
	jobsB, err := dbB.ListJobs("", "", 100, 0)
	if err != nil {
		require.Condition(t, func() bool {
			return false
		}, "Machine B: ListJobs failed: %v", err)
	}

	if len(jobsA) != 2 {
		assert.Condition(t, func() bool {
			return false
		}, "Machine A should have 2 jobs, got %d", len(jobsA))
	}
	if len(jobsB) != 2 {
		assert.Condition(t, func() bool {
			return false
		}, "Machine B should have 2 jobs, got %d", len(jobsB))
	}

	// Verify both job UUIDs are present in each machine's database
	jobsAMap := make(map[uuid.UUID]bool)
	for _, j := range jobsA {
		jobsAMap[*j.UUID] = true
	}
	if !jobsAMap[*jobA.UUID] || !jobsAMap[*jobB.UUID] {
		assert.Condition(t, func() bool {
			return false
		}, "Machine A missing expected job UUIDs: has A=%v, has B=%v", jobsAMap[*jobA.UUID], jobsAMap[*jobB.UUID])
	}

	jobsBMap := make(map[uuid.UUID]bool)
	for _, j := range jobsB {
		jobsBMap[*j.UUID] = true
	}
	if !jobsBMap[*jobA.UUID] || !jobsBMap[*jobB.UUID] {
		assert.Condition(t, func() bool {
			return false
		}, "Machine B missing expected job UUIDs: has A=%v, has B=%v", jobsBMap[*jobA.UUID], jobsBMap[*jobB.UUID])
	}

	// Verify reviews are present on both machines
	reviewAonA, err := dbA.GetReviewByJobID(jobA.ID)
	if err != nil {
		t.Logf("Machine A: local review A query by job ID: %v (expected for pulled jobs)", err)
	} else if reviewAonA.UUID == nil || reviewA.UUID == nil || *reviewAonA.UUID != *reviewA.UUID {
		assert.Condition(t, func() bool {
			return false
		}, "Machine A: review A UUID mismatch")
	}

	var jobBIDonA int64
	for _, j := range jobsA {
		if j.UUID != nil && *j.UUID == *jobB.UUID {
			jobBIDonA = j.ID
			break
		}
	}
	if jobBIDonA == 0 {
		assert.Condition(t, func() bool {
			return false
		}, "Machine A: could not find job B by UUID")
	} else {
		reviewBonA, err := dbA.GetReviewByJobID(jobBIDonA)
		if err != nil {
			assert.Condition(t, func() bool {
				return false
			}, "Machine A: failed to get review B: %v", err)
		} else if reviewBonA.UUID == nil || reviewB.UUID == nil || *reviewBonA.UUID != *reviewB.UUID {
			assert.Condition(t, func() bool {
				return false
			}, "Machine A: review B UUID mismatch: got %s, want %s", reviewBonA.UUID, reviewB.UUID)
		}
	}

	var jobAIDonB int64
	for _, j := range jobsB {
		if j.UUID != nil && *j.UUID == *jobA.UUID {
			jobAIDonB = j.ID
			break
		}
	}
	if jobAIDonB == 0 {
		assert.Condition(t, func() bool {
			return false
		}, "Machine B: could not find job A by UUID")
	} else {
		reviewAonB, err := dbB.GetReviewByJobID(jobAIDonB)
		if err != nil {
			assert.Condition(t, func() bool {
				return false
			}, "Machine B: failed to get review A: %v", err)
		} else if reviewAonB.UUID == nil || reviewA.UUID == nil || *reviewAonB.UUID != *reviewA.UUID {
			assert.Condition(t, func() bool {
				return false
			}, "Machine B: review A UUID mismatch: got %s, want %s", reviewAonB.UUID, reviewA.UUID)
		}
	}

	reviewBonB, err := dbB.GetReviewByJobID(jobB.ID)
	if err != nil {
		t.Logf("Machine B: local review B query by job ID: %v (expected for pulled jobs)", err)
	} else if reviewBonB.UUID == nil || reviewB.UUID == nil || *reviewBonB.UUID != *reviewB.UUID {
		assert.Condition(t, func() bool {
			return false
		}, "Machine B: review B UUID mismatch")
	}

	t.Log("Same-commit multiplayer verified: both reviews preserved with unique UUIDs")
}

func runConcurrentReviewsAndSync(ctx context.Context, start <-chan struct{}, db *DB, repoID int64, worker *SyncWorker, prefix, author string, count int, results chan<- uuid.UUID, errs chan<- error, done chan<- bool) {
	go func() {
		defer func() { done <- true }()
		<-start
		for i := range count {
			job, _, err := tryCreateCompletedReview(ctx, db, repoID, fmt.Sprintf("%s_%02d", prefix, i), author, fmt.Sprintf("%s concurrent %d", author, i), "prompt", fmt.Sprintf("Review %s-%d", prefix, i))
			if err != nil {
				errs <- err
				continue
			}
			results <- *job.UUID
			if i%3 == 0 {
				if _, err := worker.SyncNow(); err != nil {
					errs <- fmt.Errorf("%s sync at job %d: %w", author, i, err)
				}
			}
		}
	}()
}

func TestIntegration_MultiplayerRealistic(t *testing.T) { //nolint:paralleltest // shares the roborev schema in the PostgreSQL database at TEST_POSTGRES_URL
	env := newIntegrationEnv(t)

	sharedRepoIdentity := "git@github.com:team/shared-project.git"

	nodeA := env.setupNode("alice-laptop", sharedRepoIdentity, "1h")
	nodeB := env.setupNode("bob-desktop", sharedRepoIdentity, "1h")
	nodeC := env.setupNode("carol-workstation", sharedRepoIdentity, "1h")

	dbA, repoA, workerA := nodeA.DB, nodeA.Repo, nodeA.Worker
	dbB, repoB, workerB := nodeB.DB, nodeB.Repo, nodeB.Worker
	dbC, repoC, workerC := nodeC.DB, nodeC.Repo, nodeC.Worker

	var jobsCreatedByA, jobsCreatedByB, jobsCreatedByC []uuid.UUID

	syncAll := func(t *testing.T) {
		t.Helper()
		if _, err := workerA.SyncNow(); err != nil {
			require.Condition(t, func() bool {
				return false
			}, "Machine A sync failed: %v", err)
		}
		if _, err := workerB.SyncNow(); err != nil {
			require.Condition(t, func() bool {
				return false
			}, "Machine B sync failed: %v", err)
		}
		if _, err := workerC.SyncNow(); err != nil {
			require.Condition(t, func() bool {
				return false
			}, "Machine C sync failed: %v", err)
		}
	}

	t.Run("Round 1: Sequential", func(t *testing.T) {
		t.Log("Round 1: Each machine creates 10 reviews (no sync yet)")
		jobsCreatedByA = append(jobsCreatedByA, createBatchReviews(t, dbA, repoA.ID, 10, "a1", "Alice", "Alice commit")...)
		jobsCreatedByB = append(jobsCreatedByB, createBatchReviews(t, dbB, repoB.ID, 10, "b1", "Bob", "Bob commit")...)
		jobsCreatedByC = append(jobsCreatedByC, createBatchReviews(t, dbC, repoC.ID, 10, "c1", "Carol", "Carol commit")...)

		// Sync twice to push and pull
		syncAll(t)
		syncAll(t)

		env.waitForLocalJobs(t, dbA, 30, 10*time.Second)
		env.assertPgCount("review_jobs", 30)
	})

	t.Run("Round 2: Interleaved", func(t *testing.T) {
		t.Log("Round 2: Interleaved creation and syncing")
		jobsCreatedByA = append(jobsCreatedByA, createBatchReviews(t, dbA, repoA.ID, 5, "a2", "Alice", "Alice round2")...)
		if _, err := workerA.SyncNow(); err != nil {
			require.Condition(t, func() bool {
				return false
			}, "Machine A round 2: SyncNow failed: %v", err)
		}

		jobsCreatedByB = append(jobsCreatedByB, createBatchReviews(t, dbB, repoB.ID, 5, "b2", "Bob", "Bob round2")...)
		if _, err := workerB.SyncNow(); err != nil {
			require.Condition(t, func() bool {
				return false
			}, "Machine B round 2: SyncNow failed: %v", err)
		}

		jobsCreatedByC = append(jobsCreatedByC, createBatchReviews(t, dbC, repoC.ID, 5, "c2", "Carol", "Carol round2")...)
		if _, err := workerC.SyncNow(); err != nil {
			require.Condition(t, func() bool {
				return false
			}, "Machine C round 2: SyncNow failed: %v", err)
		}

		// All machines sync again
		syncAll(t)

		env.waitForLocalJobs(t, dbA, 45, 10*time.Second)
		env.assertPgCount("review_jobs", 45)
	})

	t.Run("Round 3: Concurrent", func(t *testing.T) {
		t.Log("Round 3: Concurrent creation during sync")

		jobResultsA := make(chan uuid.UUID, 10)
		jobResultsB := make(chan uuid.UUID, 10)
		jobResultsC := make(chan uuid.UUID, 10)
		syncErrsA := make(chan error, 4)
		syncErrsB := make(chan error, 4)
		syncErrsC := make(chan error, 4)
		done := make(chan bool, 3)
		start := make(chan struct{})

		runConcurrentReviewsAndSync(t.Context(), start, dbA, repoA.ID, workerA, "a3", "Alice", 10, jobResultsA, syncErrsA, done)
		runConcurrentReviewsAndSync(t.Context(), start, dbB, repoB.ID, workerB, "b3", "Bob", 10, jobResultsB, syncErrsB, done)
		runConcurrentReviewsAndSync(t.Context(), start, dbC, repoC.ID, workerC, "c3", "Carol", 10, jobResultsC, syncErrsC, done)
		// Release all machines together so their writes and syncs overlap.
		close(start)

		<-done
		<-done
		<-done

		close(jobResultsA)
		close(jobResultsB)
		close(jobResultsC)
		close(syncErrsA)
		close(syncErrsB)
		close(syncErrsC)

		for uuid := range jobResultsA {
			jobsCreatedByA = append(jobsCreatedByA, uuid)
		}
		for uuid := range jobResultsB {
			jobsCreatedByB = append(jobsCreatedByB, uuid)
		}
		for uuid := range jobResultsC {
			jobsCreatedByC = append(jobsCreatedByC, uuid)
		}

		for err := range syncErrsA {
			assert.Condition(t, func() bool {
				return false
			}, "%v", err)
		}
		for err := range syncErrsB {
			assert.Condition(t, func() bool {
				return false
			}, "%v", err)
		}
		for err := range syncErrsC {
			assert.Condition(t, func() bool {
				return false
			}, "%v", err)
		}

		expectedTotal := 75

		// Workers run with a long interval in this test, so convergence
		// requires explicit repeated SyncNow calls until all nodes have
		// pulled the full set.
		waitCondition(t, 20*time.Second, fmt.Sprintf("all machines converge to %d jobs", expectedTotal), func() (bool, error) {
			if _, err := workerA.SyncNow(); err != nil {
				return false, fmt.Errorf("Machine A sync failed: %w", err)
			}
			if _, err := workerB.SyncNow(); err != nil {
				return false, fmt.Errorf("Machine B sync failed: %w", err)
			}
			if _, err := workerC.SyncNow(); err != nil {
				return false, fmt.Errorf("Machine C sync failed: %w", err)
			}

			jobsA, err := dbA.ListJobs("", "", 1000, 0)
			if err != nil {
				return false, fmt.Errorf("Machine A list jobs failed: %w", err)
			}
			jobsB, err := dbB.ListJobs("", "", 1000, 0)
			if err != nil {
				return false, fmt.Errorf("Machine B list jobs failed: %w", err)
			}
			jobsC, err := dbC.ListJobs("", "", 1000, 0)
			if err != nil {
				return false, fmt.Errorf("Machine C list jobs failed: %w", err)
			}
			return len(jobsA) >= expectedTotal &&
				len(jobsB) >= expectedTotal &&
				len(jobsC) >= expectedTotal, nil
		})

		env.assertPgCount("review_jobs", expectedTotal)

		// Verify each machine can see all jobs
		jobsA, err := dbA.ListJobs("", "", 1000, 0)
		if err != nil {
			require.Condition(t, func() bool {
				return false
			}, "Machine A: ListJobs failed: %v", err)
		}
		jobsB, err := dbB.ListJobs("", "", 1000, 0)
		if err != nil {
			require.Condition(t, func() bool {
				return false
			}, "Machine B: ListJobs failed: %v", err)
		}
		jobsC, err := dbC.ListJobs("", "", 1000, 0)
		if err != nil {
			require.Condition(t, func() bool {
				return false
			}, "Machine C: ListJobs failed: %v", err)
		}

		if len(jobsA) != expectedTotal {
			assert.Condition(t, func() bool {
				return false
			}, "Machine A should see %d jobs, got %d", expectedTotal, len(jobsA))
		}
		if len(jobsB) != expectedTotal {
			assert.Condition(t, func() bool {
				return false
			}, "Machine B should see %d jobs, got %d", expectedTotal, len(jobsB))
		}
		if len(jobsC) != expectedTotal {
			assert.Condition(t, func() bool {
				return false
			}, "Machine C should see %d jobs, got %d", expectedTotal, len(jobsC))
		}

		// Verify each machine has the others' specific jobs
		jobsAMap := make(map[uuid.UUID]bool)
		for _, j := range jobsA {
			jobsAMap[*j.UUID] = true
		}
		jobsBMap := make(map[uuid.UUID]bool)
		for _, j := range jobsB {
			jobsBMap[*j.UUID] = true
		}
		jobsCMap := make(map[uuid.UUID]bool)
		for _, j := range jobsC {
			jobsCMap[*j.UUID] = true
		}

		for _, uuid := range jobsCreatedByB {
			if !jobsAMap[uuid] {
				assert.Condition(t, func() bool {
					return false
				}, "Machine A missing job %s created by B", uuid)
			}
		}
		for _, uuid := range jobsCreatedByC {
			if !jobsAMap[uuid] {
				assert.Condition(t, func() bool {
					return false
				}, "Machine A missing job %s created by C", uuid)
			}
		}
		for _, uuid := range jobsCreatedByA {
			if !jobsBMap[uuid] {
				assert.Condition(t, func() bool {
					return false
				}, "Machine B missing job %s created by A", uuid)
			}
		}
		for _, uuid := range jobsCreatedByC {
			if !jobsBMap[uuid] {
				assert.Condition(t, func() bool {
					return false
				}, "Machine B missing job %s created by C", uuid)
			}
		}
		for _, uuid := range jobsCreatedByA {
			if !jobsCMap[uuid] {
				assert.Condition(t, func() bool {
					return false
				}, "Machine C missing job %s created by A", uuid)
			}
		}
		for _, uuid := range jobsCreatedByB {
			if !jobsCMap[uuid] {
				assert.Condition(t, func() bool {
					return false
				}, "Machine C missing job %s created by B", uuid)
			}
		}
	})

	t.Logf("Realistic multiplayer test passed")
	t.Logf("  Machine A created: %d, Machine B created: %d, Machine C created: %d",
		len(jobsCreatedByA), len(jobsCreatedByB), len(jobsCreatedByC))
}

func TestIntegration_MultiplayerOfflineReconnect(t *testing.T) { //nolint:paralleltest // shares the roborev schema in the PostgreSQL database at TEST_POSTGRES_URL
	env := newIntegrationEnv(t)

	dbA := env.openDB("machine_a.db")

	repoA, err := dbA.GetOrCreateRepo(filepath.Join(env.TmpDir, "repo_a"), "git@github.com:test/offline-repo.git")
	if err != nil {
		require.Condition(t, func() bool {
			return false
		}, "Machine A: GetOrCreateRepo failed: %v", err)
	}
	createCompletedReview(t, dbA, repoA.ID, "dddd4444", "Dave", "Commit 1", "prompt", "Online review")

	// Start worker, sync, then stop (simulate going offline)
	cfgA := config.SyncConfig{
		Enabled:        true,
		PostgresURL:    env.pgURL,
		Interval:       "100ms",
		MachineName:    "machine-a",
		ConnectTimeout: "5s",
	}
	workerA := NewSyncWorker(dbA, cfgA)
	if err := workerA.Start(); err != nil {
		require.Condition(t, func() bool {
			return false
		}, "Machine A: SyncWorker.Start failed: %v", err)
	}
	if err := waitForSyncWorkerConnection(workerA, 10*time.Second); err != nil {
		workerA.Stop()
		require.Condition(t, func() bool {
			return false
		}, "Machine A: Failed to connect: %v", err)
	}
	if _, err := workerA.SyncNow(); err != nil {
		workerA.Stop()
		require.Condition(t, func() bool {
			return false
		}, "Machine A: SyncNow failed: %v", err)
	}
	workerA.Stop()

	// Machine A creates more reviews while "offline"
	createCompletedReview(t, dbA, repoA.ID, "eeee5555", "Dave", "Commit 2", "prompt", "Offline review 1")
	createCompletedReview(t, dbA, repoA.ID, "ffff6666", "Dave", "Commit 3", "prompt", "Offline review 2")

	env.assertPgCount("review_jobs", 1)

	// Machine A reconnects
	workerA2 := startSyncWorker(t, dbA, env.pgURL, "machine-a", "100ms")
	if _, err := workerA2.SyncNow(); err != nil {
		require.Condition(t, func() bool {
			return false
		}, "Machine A reconnect: SyncNow failed: %v", err)
	}

	env.assertPgCount("review_jobs", 3)

	// Machine B connects and should see all of Machine A's reviews
	dbB := env.openDB("machine_b.db")
	workerB := startSyncWorker(t, dbB, env.pgURL, "machine-b", "100ms")
	if _, err := workerB.SyncNow(); err != nil {
		require.Condition(t, func() bool {
			return false
		}, "Machine B: SyncNow failed: %v", err)
	}

	env.waitForLocalJobs(t, dbB, 3, 10*time.Second)

	jobsB, err := dbB.ListJobs("", "", 100, 0)
	if err != nil {
		require.Condition(t, func() bool {
			return false
		}, "Machine B: ListJobs failed: %v", err)
	}
	if len(jobsB) != 3 {
		assert.Condition(t, func() bool {
			return false
		}, "Machine B should see all 3 jobs from Machine A, got %d", len(jobsB))
	}

	t.Log("Offline/reconnect verified: reviews created offline sync correctly after reconnect")
}

func TestIntegration_SyncNowTakesOverFromBackgroundPush(t *testing.T) { //nolint:paralleltest // shares the PostgreSQL schema
	for _, tc := range []struct {
		name        string
		rejectWrite bool
	}{
		{name: "takeover"},
		{name: "rejected write", rejectWrite: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			env := newIntegrationEnv(t)
			db := env.openDB("takeover.db")
			worker := startSyncWorkerNoSync(t, db, env.pgURL, "takeover-test", "1h")
			require.NoError(t, worker.doSync())
			repo, err := db.GetOrCreateRepo(env.TmpDir, "https://example.com/repo.git")
			require.NoError(t, err)
			if tc.rejectWrite {
				var reasons []string
				worker.SetOnSyncFailed(func(reason string) { reasons = append(reasons, reason) })
				t.Cleanup(func() { assert.Equal([]string{"auth"}, reasons) })
				job, err := db.EnqueueJob(EnqueueOpts{RepoID: repo.ID, GitRef: "rejected", Agent: "test"})
				require.NoError(t, err)
				require.NoError(t, db.CancelJob(job.ID))
				env.rejectWrites("review_jobs", "NEW.git_ref = 'rejected'", "42501", "job writes denied", false)
			}
			createBatchReviews(t, db, repo.ID, 200, "takeover", "Test", "Review")
			entered, release := make(chan struct{}), make(chan struct{})
			var firstBatch, unblock sync.Once
			worker.SetAfterReviewPush(func([]string) {
				firstBatch.Do(func() {
					close(entered)
					<-release
				})
			})
			background := make(chan struct{})
			var backgroundErr error
			go func() {
				defer close(background)
				backgroundErr = worker.doSync()
			}()
			t.Cleanup(func() {
				unblock.Do(func() { close(release) })
				<-background
			})
			<-entered
			done := make(chan struct{})
			var stats *SyncStats
			var syncErr error
			go func() {
				defer close(done)
				stats, syncErr = worker.SyncNowWithProgress(func(SyncProgress) bool { return false })
			}()
			t.Cleanup(func() {
				unblock.Do(func() { close(release) })
				<-done
			})
			// PostgreSQL work runs outside virtual time. A zero-weight acquire only
			// fails when a caller is queued, even while the background pass holds the gate.
			waitCondition(t, 5*time.Second, "sync now queued behind the background push", func() (bool, error) {
				return !worker.syncMu.TryAcquire(0), nil
			})
			unblock.Do(func() { close(release) })
			<-done
			<-background
			require.NoError(t, backgroundErr)
			if tc.rejectWrite {
				require.Error(t, syncErr)
				assert.Nil(stats)
			} else {
				require.NoError(t, syncErr)
				require.NotNil(t, stats)
				assert.Positive(stats.PushedJobs)
				assert.Positive(stats.PushedReviews)
			}
			machineID, err := db.GetMachineID()
			require.NoError(t, err)
			jobs, err := db.GetJobsToSync(machineID, 1000)
			require.NoError(t, err)
			if tc.rejectWrite {
				assert.Len(jobs, 1)
				assert.False(worker.working, "later batches must preserve the background pass failure")
			} else {
				assert.Empty(jobs)
			}
			env.assertPgCount("review_jobs", 200)
			env.assertPgCount("reviews", 200)
		})
	}
}

func TestIntegration_SyncNowPushesAllBatches(t *testing.T) { //nolint:paralleltest // shares the roborev schema in the PostgreSQL database at TEST_POSTGRES_URL
	env := newIntegrationEnv(t)
	db := env.openDB("test.db")

	// Start sync worker FIRST, before creating jobs
	worker := startSyncWorker(t, db, env.pgURL, "", "1h")

	repo, err := db.GetOrCreateRepo("/test/batch-sync-repo", "batch-sync-test-identity")
	if err != nil {
		require.Condition(t, func() bool {
			return false
		}, "Failed to create repo: %v", err)
	}

	numJobs := 80
	t.Logf("Creating %d jobs to test batch syncing", numJobs)
	createBatchReviews(t, db, repo.ID, numJobs, "commit", "Author", "Message")

	machineID, err := db.GetMachineID()
	if err != nil {
		require.Condition(t, func() bool {
			return false
		}, "Failed to get machine ID: %v", err)
	}
	pendingJobs, err := db.GetJobsToSync(machineID, 1000)
	if err != nil {
		require.Condition(t, func() bool {
			return false
		}, "Failed to get pending jobs: %v", err)
	}
	t.Logf("Pending jobs before sync: %d", len(pendingJobs))
	if len(pendingJobs) < numJobs {
		require.Condition(t, func() bool {
			return false
		}, "Expected %d pending jobs, got %d", numJobs, len(pendingJobs))
	}

	t.Log("Calling SyncNow to push all batches")
	stats, err := worker.SyncNow()
	if err != nil {
		require.Condition(t, func() bool {
			return false
		}, "SyncNow failed: %v", err)
	}

	t.Logf("SyncNow stats: pushed %d jobs, %d reviews, %d responses",
		stats.PushedJobs, stats.PushedReviews, stats.PushedResponses)

	if stats.PushedJobs < numJobs {
		assert.Condition(t, func() bool {
			return false
		}, "Expected SyncNow to push %d jobs, only pushed %d", numJobs, stats.PushedJobs)
	}
	if stats.PushedReviews < numJobs {
		assert.Condition(t, func() bool {
			return false
		}, "Expected SyncNow to push %d reviews, only pushed %d", numJobs, stats.PushedReviews)
	}

	var pgJobCount int
	if err := env.Pool.pool.QueryRow(env.T.Context(), "SELECT COUNT(*) FROM roborev.review_jobs").Scan(&pgJobCount); err != nil {
		require.Condition(t, func() bool {
			return false
		}, "Failed to count jobs in postgres: %v", err)
	}
	if pgJobCount < numJobs {
		assert.Condition(t, func() bool {
			return false
		}, "Expected %d jobs in postgres, got %d", numJobs, pgJobCount)
	}

	var pgReviewCount int
	if err := env.Pool.pool.QueryRow(env.T.Context(), "SELECT COUNT(*) FROM roborev.reviews").Scan(&pgReviewCount); err != nil {
		require.Condition(t, func() bool {
			return false
		}, "Failed to count reviews in postgres: %v", err)
	}
	if pgReviewCount < numJobs {
		assert.Condition(t, func() bool {
			return false
		}, "Expected %d reviews in postgres, got %d", numJobs, pgReviewCount)
	}

	pendingJobsAfter, err := db.GetJobsToSync(machineID, 1000)
	if err != nil {
		require.Condition(t, func() bool {
			return false
		}, "Failed to get pending jobs after sync: %v", err)
	}
	if len(pendingJobsAfter) > 0 {
		assert.Condition(t, func() bool {
			return false
		}, "Expected 0 pending jobs after sync, got %d", len(pendingJobsAfter))
	}

	t.Logf("Batch sync test passed: %d jobs and %d reviews pushed in batches of %d",
		stats.PushedJobs, stats.PushedReviews, syncBatchSize)
}

func TestIntegration_SyncNowWithProgressAbort(t *testing.T) { //nolint:paralleltest // shares the roborev schema in the PostgreSQL database at TEST_POSTGRES_URL
	env := newIntegrationEnv(t)
	db := env.openDB("test.db")

	worker := startSyncWorker(t, db, env.pgURL, "", "1h")

	repo, err := db.GetOrCreateRepo(
		"/test/progress-abort-repo", "progress-abort-identity",
	)
	if err != nil {
		require.Condition(t, func() bool {
			return false
		}, "Failed to create repo: %v", err)
	}

	// Create enough jobs to require multiple push batches
	numJobs := 80
	createBatchReviews(t, db, repo.ID, numJobs, "abort", "Author", "Message")

	// progressFn returns false on first call to simulate
	// client disconnect; sync should abort early
	calls := 0
	stats, err := worker.SyncNowWithProgress(
		func(SyncProgress) bool {
			calls++
			return false
		},
	)
	if err != nil {
		require.Condition(t, func() bool {
			return false
		}, "SyncNowWithProgress failed: %v", err)
	}

	if calls != 1 {
		assert.Condition(t, func() bool {
			return false
		}, "Expected progressFn called once, got %d", calls)
	}

	// Should have pushed only one batch worth, not all jobs
	if stats.PushedJobs >= numJobs {
		assert.Condition(t, func() bool {
			return false
		}, "Expected partial push (abort after 1 batch), "+
			"but pushed %d/%d jobs",
			stats.PushedJobs, numJobs)
	}

	t.Logf("Progress abort test passed: pushed %d/%d jobs "+
		"before abort (1 callback call)",
		stats.PushedJobs, numJobs)
}

func TestIntegration_TickerSync(t *testing.T) { //nolint:paralleltest // shares the roborev schema in the PostgreSQL database at TEST_POSTGRES_URL
	env := newIntegrationEnv(t)

	dbA := env.openDB("machine_a.db")
	dbB := env.openDB("machine_b.db")

	identity := "git@github.com:test/ticker-sync.git"

	repoA, err := dbA.GetOrCreateRepo(
		filepath.Join(env.TmpDir, "repo_a"), identity,
	)
	if err != nil {
		require.Condition(t, func() bool {
			return false
		}, "Machine A: GetOrCreateRepo failed: %v", err)
	}

	_, err = dbB.GetOrCreateRepo(
		filepath.Join(env.TmpDir, "repo_b"), identity,
	)
	if err != nil {
		require.Condition(t, func() bool {
			return false
		}, "Machine B: GetOrCreateRepo failed: %v", err)
	}

	// Start both workers using startSyncWorkerNoSync, which
	// waits for connection via HealthCheck without calling
	// SyncNow — no sync operations happen during startup.
	// skipInitialSync is set, so the only sync path is the
	// periodic ticker.
	startSyncWorkerNoSync(
		t, dbA, env.pgURL, "ticker-a", "200ms",
	)
	startSyncWorkerNoSync(
		t, dbB, env.pgURL, "ticker-b", "200ms",
	)

	// Create a review on machine A AFTER both workers are
	// connected and initial sync is skipped, so it can only
	// propagate via ticker ticks.
	createCompletedReview(
		t, dbA, repoA.ID,
		"tick1111", "Alice", "First ticker commit",
		"prompt", "First ticker review",
	)

	// Wait for machine B to pull machine A's review via ticker
	waitCondition(
		t, 10*time.Second,
		"Machine B pulls A's first review via ticker",
		func() (bool, error) {
			jobs, err := dbB.ListJobs("", "", 100, 0)
			if err != nil {
				return false, err
			}
			return len(jobs) >= 1, nil
		},
	)

	env.assertPgCount("review_jobs", 1)
	env.assertPgCount("reviews", 1)

	// Verify periodic behavior — create a second review and
	// confirm it propagates in a later interval.
	createCompletedReview(
		t, dbA, repoA.ID,
		"tick2222", "Alice", "Second ticker commit",
		"prompt", "Second ticker review",
	)

	waitCondition(
		t, 10*time.Second,
		"Machine B pulls A's second review via ticker",
		func() (bool, error) {
			jobs, err := dbB.ListJobs("", "", 100, 0)
			if err != nil {
				return false, err
			}
			return len(jobs) >= 2, nil
		},
	)

	env.assertPgCount("review_jobs", 2)
	env.assertPgCount("reviews", 2)
}

func TestIntegration_AfterPullNotifiesAfterFreshBulkPull(t *testing.T) { //nolint:paralleltest // shares the PostgreSQL schema
	env := newIntegrationEnv(t)
	const identity = "https://github.com/example/setup-pull.git"
	source := env.setupNode("setup-source", identity, "1h")
	targetDB := env.openDB("setup-target.db")
	target := startSyncWorkerNoSync(t, targetDB, env.pgURL, "setup-target", "1h")
	for i := range 500 {
		createCompletedReview(t, source.DB, source.Repo.ID, fmt.Sprintf("%040x", i+1), "Test", "Synced review", "prompt", "No issues found.")
	}
	_, err := source.Worker.SyncNow()
	require.NoError(t, err)
	var pulls, writes int
	target.SetAfterPullWrite(func() { writes++ })
	target.SetAfterPull(func() {
		pulls++
		require.True(t, target.syncMu.TryAcquire(1), "pull callback must follow syncMu release")
		target.syncMu.Release(1)
		var reviews int
		require.NoError(t, targetDB.QueryRowContext(t.Context(), `SELECT count(*) FROM reviews`).Scan(&reviews))
		assert.Equal(t, 499+pulls, reviews, "callback follows the job and review phases")
	})
	stats, err := target.SyncNow()
	require.NoError(t, err)
	assert.Equal(t, 500, stats.PulledJobs)
	assert.Equal(t, 500, stats.PulledReviews)
	assert.Equal(t, 1, pulls)
	assert.Positive(t, writes, "committed transactions wake search during the pull")
	require.NoError(t, target.doSync())
	assert.Equal(t, 1, pulls, "empty background pulls do not notify")
	_, err = target.SyncNow()
	require.NoError(t, err)
	assert.Equal(t, 1, pulls, "unchanged lookback rows do not notify")
	createCompletedReview(t, source.DB, source.Repo.ID, fmt.Sprintf("%040x", 501), "Test", "Later review", "prompt", "No issues found.")
	_, err = source.Worker.SyncNow()
	require.NoError(t, err)
	require.NoError(t, target.doSync())
	assert.Equal(t, 2, pulls, "background sync also notifies after releasing syncMu")
}

func TestIntegration_SyncNowPullsAfterUploadRefusal(t *testing.T) { //nolint:paralleltest // shares the PostgreSQL schema
	for _, kind := range []string{"jobs", "comments", "jobs and reviews"} {
		t.Run(kind, func(t *testing.T) {
			env := newIntegrationEnv(t)
			source := env.setupNode("source", "synthetic-repo", "1h")
			target := env.setupNode("target", "synthetic-repo", "1h")
			local, _ := createCompletedReview(t, target.DB, target.Repo.ID, "local", "Test", "Test", "prompt", "review")
			if kind != "jobs" {
				_, err := target.Worker.SyncNow()
				require.NoError(t, err)
			}
			if kind == "comments" {
				_, err := target.DB.AddCommentToJob(local.ID, "human", "comment")
				require.NoError(t, err)
			}
			if kind == "jobs and reviews" {
				require.NoError(t, target.DB.MarkReviewClosedByJobID(local.ID, true))
				job, err := target.DB.EnqueueJob(EnqueueOpts{RepoID: target.Repo.ID, GitRef: "HEAD", Agent: "test"})
				require.NoError(t, err)
				require.NoError(t, target.DB.CancelJob(job.ID))
			}
			remoteJob, remoteReview := createCompletedReview(t, source.DB, source.Repo.ID, "remote", "Test", "Test", "prompt", "review")
			_, err := source.Worker.SyncNow()
			require.NoError(t, err)
			if kind == "comments" {
				env.rejectWrites("responses", "TRUE", "42501", "write denied", false)
			} else {
				env.rejectWrites("review_jobs", "TRUE", "42501", "private database detail", false)
			}
			if kind == "jobs and reviews" {
				_, err = env.Pool.pool.Exec(t.Context(), `CREATE FUNCTION roborev.reject_review() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'review write denied' USING ERRCODE = '42501'; END $$; CREATE TRIGGER reject_review BEFORE INSERT OR UPDATE ON roborev.reviews FOR EACH ROW EXECUTE FUNCTION roborev.reject_review()`)
				require.NoError(t, err)
				t.Cleanup(func() {
					_, _ = env.Pool.pool.Exec(context.WithoutCancel(t.Context()), `DROP TRIGGER IF EXISTS reject_review ON roborev.reviews; DROP FUNCTION IF EXISTS roborev.reject_review()`)
				})
			}
			var pulled int
			stats, err := target.Worker.SyncNowWithProgress(func(p SyncProgress) bool {
				if p.Phase == "pull" {
					pulled = p.TotalJobs
				}
				return false
			})
			require.EqualError(t, err, "PostgreSQL authentication or permission denied; some work wasn't uploaded")
			assert.Nil(t, stats)
			assert.Equal(t, 1, pulled)
			storedReview, err := target.DB.GetReviewByCommitSHA("remote")
			require.NoError(t, err)
			require.NotNil(t, storedReview.UUID)
			require.Equal(t, remoteReview.UUID, storedReview.UUID)
			storedJob, err := target.DB.GetJobByID(storedReview.JobID)
			require.NoError(t, err)
			assert.Equal(t, remoteJob.UUID, storedJob.UUID)
		})
	}
}

func TestIntegration_SyncNowReportsUploadLimit(t *testing.T) { //nolint:paralleltest // shares the PostgreSQL schema
	const limit = syncBatchSize * maxPushBatches
	for _, tc := range []struct {
		name             string
		kind             string
		count            int
		refused, changed bool
		remaining        bool
	}{
		{"jobs at limit", "jobs", limit, false, false, false},
		{"jobs over limit", "jobs", limit + 1, false, false, true},
		{"comments at limit", "comments", limit, false, false, false},
		{"comments over limit", "comments", limit + 1, false, false, true},
		{"refused job", "jobs", 1, true, false, false},
		{"edited refused job", "jobs", 2, true, true, true},
		{"edited uploaded job", "jobs", 1, false, true, true},
		{"edited uploaded review", "reviews", 1, false, true, true},
		{"refused review", "reviews", 1, true, false, false},
		{"edited refused review", "reviews", 1, true, true, true},
		{"refused comment", "comments", 1, true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newIntegrationEnv(t)
			node := env.setupNodeNoSync("source", "synthetic-repo", "1h")
			var first int64
			switch tc.kind {
			case "jobs":
				for i := range tc.count {
					ref := "good"
					if tc.refused && i == 0 {
						ref = "bad"
					}
					job, err := node.DB.EnqueueJob(EnqueueOpts{RepoID: node.Repo.ID, GitRef: ref, Agent: "test"})
					require.NoError(t, err)
					require.NoError(t, node.DB.CancelJob(job.ID))
					if i == 0 {
						first = job.ID
					}
				}
				if tc.refused {
					env.rejectWrites("review_jobs", "NEW.git_ref = 'bad' AND NEW.token_usage IS NULL", "23514", "invalid row", false)
				}
			case "comments":
				job, _ := createCompletedReview(t, node.DB, node.Repo.ID, "abc123", "Test", "Test", "prompt", "review")
				_, err := node.Worker.SyncNow()
				require.NoError(t, err)
				for i := range tc.count {
					body := "good"
					if tc.refused && i == 0 {
						body = "bad"
					}
					_, err := node.DB.AddCommentToJob(job.ID, "human", body)
					require.NoError(t, err)
				}
				if tc.refused {
					env.rejectWrites("responses", "NEW.response = 'bad'", "23514", "invalid row", false)
				}
			case "reviews":
				createBatchReviews(t, node.DB, node.Repo.ID, tc.count, "commit", "Test", "Review")
				var reviewUUID string
				err := node.DB.QueryRowContext(t.Context(), "SELECT id, uuid FROM reviews ORDER BY id LIMIT 1").Scan(&first, &reviewUUID)
				require.NoError(t, err)
				if tc.refused {
					_, err = env.Pool.pool.Exec(t.Context(), fmt.Sprintf(`CREATE FUNCTION roborev.skip_review() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF NEW.uuid = '%s' THEN RETURN NULL; END IF; RETURN NEW; END $$; CREATE TRIGGER skip_review BEFORE INSERT ON roborev.reviews FOR EACH ROW EXECUTE FUNCTION roborev.skip_review()`, reviewUUID))
					require.NoError(t, err)
				}
			}
			stats, err := node.Worker.SyncNowWithProgress(func(p SyncProgress) bool {
				if tc.changed && p.Phase == "push" && p.BatchNum == 1 {
					if tc.kind == "jobs" {
						_, err := node.DB.ExecContext(t.Context(), `UPDATE review_jobs SET token_usage = ?, synced_at = NULL WHERE id = ?`, `{"total_tokens":42}`, first)
						require.NoError(t, err)
					} else {
						_, err := node.DB.ExecContext(t.Context(), "UPDATE reviews SET updated_at = '2099-01-01 00:00:00', synced_at = NULL WHERE id = ?", first)
						require.NoError(t, err)
					}
				}
				return true
			})
			require.NoError(t, err)
			assert.Equal(t, tc.remaining, stats.UploadsRemaining)
			if !tc.refused && tc.kind != "reviews" {
				if tc.kind == "jobs" {
					assert.Equal(t, min(limit, tc.count), stats.PushedJobs)
				} else {
					assert.Equal(t, min(limit, tc.count), stats.PushedResponses)
				}
			}
			if tc.refused && tc.kind != "reviews" {
				machine, err := node.DB.GetMachineID()
				require.NoError(t, err)
				if tc.kind == "comments" {
					pending, err := node.DB.GetCommentsToSync(machine, 10)
					require.NoError(t, err)
					assert.Len(t, pending, 1)
				} else {
					pending, err := node.DB.GetJobsToSync(machine, 10)
					require.NoError(t, err)
					assert.Len(t, pending, 1)
				}
			}
		})
	}
}

func TestIntegration_SyncNowCapsReviewsDuringCommentScan(t *testing.T) { //nolint:paralleltest // shares the PostgreSQL schema
	const limit = syncBatchSize * maxPushBatches
	env := newIntegrationEnv(t)
	node := env.setupNodeNoSync("source", "synthetic-repo", "1h")
	createBatchReviews(t, node.DB, node.Repo.ID, limit+1, "review", "Test", "Review")
	_, err := node.Worker.SyncNow()
	require.NoError(t, err)
	_, err = node.Worker.SyncNow()
	require.NoError(t, err)
	_, err = node.DB.ExecContext(t.Context(), "UPDATE reviews SET output = 'edited', updated_at = strftime('%Y-%m-%d %H:%M:%f', 'now'), synced_at = NULL")
	require.NoError(t, err)
	for i := range limit {
		job, err := node.DB.EnqueueJob(EnqueueOpts{RepoID: node.Repo.ID, GitRef: "pending", Agent: "test"})
		require.NoError(t, err)
		require.NoError(t, node.DB.CancelJob(job.ID))
		if i == 0 {
			_, err := node.DB.AddCommentToJob(job.ID, "human", "comment")
			require.NoError(t, err)
		}
	}

	stats, err := node.Worker.SyncNow()
	require.NoError(t, err)
	assert.Equal(t, limit, stats.PushedReviews)
	assert.Equal(t, 1, stats.PushedResponses)
	assert.True(t, stats.UploadsRemaining)
	stats, err = node.Worker.SyncNow()
	require.NoError(t, err)
	assert.Equal(t, 1, stats.PushedReviews)
	assert.False(t, stats.UploadsRemaining)
}

func TestIntegration_SyncNowRevisitsCommentsAfterParentUploads(t *testing.T) { //nolint:paralleltest // shares PostgreSQL schema
	env := newIntegrationEnv(t)
	node := env.setupNode("source", "synthetic-repo", "1h")
	var jobs []int64
	for range syncBatchSize + 5 {
		job, err := node.DB.EnqueueJob(EnqueueOpts{RepoID: node.Repo.ID, GitRef: "HEAD", Agent: "test"})
		require.NoError(t, err)
		require.NoError(t, node.DB.CancelJob(job.ID))
		jobs = append(jobs, job.ID)
	}
	_, err := node.DB.AddCommentToJob(jobs[len(jobs)-1], "human", "late parent")
	require.NoError(t, err)
	for range syncBatchSize {
		_, err := node.DB.AddCommentToJob(jobs[0], "human", "early parent")
		require.NoError(t, err)
	}
	stats, err := node.Worker.SyncNow()
	require.NoError(t, err)
	assert.Equal(t, syncBatchSize+1, stats.PushedResponses)
}

func TestIntegration_SyncContinuesPastRefusedCommentBatches(t *testing.T) { //nolint:paralleltest // shares PostgreSQL schema
	for _, mode := range []string{"sync now", "background", "final push"} {
		t.Run(mode, func(t *testing.T) {
			env := newIntegrationEnv(t)
			node := env.setupNode("source", "synthetic-repo", "1h")
			job, err := node.DB.EnqueueJob(EnqueueOpts{RepoID: node.Repo.ID, GitRef: "HEAD", Agent: "test"})
			require.NoError(t, err)
			require.NoError(t, node.DB.CancelJob(job.ID))
			for range syncBatchSize + 1 {
				_, err := node.DB.AddCommentToJob(job.ID, "human", "bad")
				require.NoError(t, err)
			}
			for range syncBatchSize + 1 {
				_, err := node.DB.AddCommentToJob(job.ID, "human", "good")
				require.NoError(t, err)
			}
			env.rejectWrites("responses", "NEW.response = 'bad'", "23514", "invalid row", true)
			switch mode {
			case "sync now":
				_, err = node.Worker.SyncNow()
			case "background":
				err = node.Worker.doSync()
			default:
				err = node.Worker.FinalPush()
			}
			require.NoError(t, err)
			env.assertPgCount("responses", syncBatchSize+1)
			var attempts int
			err = env.Pool.pool.QueryRow(t.Context(), "SELECT last_value FROM roborev.rejected_job_writes").Scan(&attempts)
			require.NoError(t, err)
			assert.Equal(t, syncBatchSize+3, attempts, "each refused comment is retried individually after its batch fails")
		})
	}
}

func TestIntegration_SyncNowRetriesRefusedComments(t *testing.T) { //nolint:paralleltest // shares PostgreSQL schema
	env := newIntegrationEnv(t)
	node := env.setupNodeNoSync("source", "synthetic-repo", "1h")
	job, err := node.DB.EnqueueJob(EnqueueOpts{RepoID: node.Repo.ID, GitRef: "HEAD", Agent: "test"})
	require.NoError(t, err)
	require.NoError(t, node.DB.CancelJob(job.ID))
	for range syncBatchSize*maxPushBatches + 10 {
		_, err := node.DB.AddCommentToJob(job.ID, "human", "bad")
		require.NoError(t, err)
	}
	for range 10 {
		_, err := node.DB.AddCommentToJob(job.ID, "human", "good")
		require.NoError(t, err)
	}
	env.rejectWrites("responses", "NEW.response = 'bad'", "23514", "invalid row", false)
	first, err := node.Worker.SyncNow()
	require.NoError(t, err)
	assert.Equal(t, 0, first.PushedResponses)
	assert.True(t, first.UploadsRemaining)
	_, err = env.Pool.pool.Exec(t.Context(), "DROP TRIGGER reject_job_write ON roborev.responses")
	require.NoError(t, err)
	second, err := node.Worker.SyncNow()
	require.NoError(t, err)
	assert.LessOrEqual(t, second.PushedResponses, syncBatchSize*maxPushBatches)
	assert.True(t, second.UploadsRemaining)
	third, err := node.Worker.SyncNow()
	require.NoError(t, err)
	assert.LessOrEqual(t, third.PushedResponses, syncBatchSize*maxPushBatches)
	assert.False(t, third.UploadsRemaining)
	assert.Equal(t, syncBatchSize*maxPushBatches+20, second.PushedResponses+third.PushedResponses)
	env.assertPgCount("responses", syncBatchSize*maxPushBatches+20)
}

func TestIntegration_NewIntegrationEnvDropsSchemaOnCleanup(t *testing.T) { //nolint:paralleltest // shares the PostgreSQL schema
	t.Run("seed state", func(t *testing.T) {
		env := newIntegrationEnv(t)
		_, err := env.Pool.GetOrCreateRepo(t.Context(), "leaked-repo")
		require.NoError(t, err)
		_, err = env.Pool.pool.Exec(t.Context(), `
			CREATE FUNCTION roborev.leaked_review_blocker() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN RAISE EXCEPTION 'leaked trigger' USING ERRCODE = '42501'; END $$;
			CREATE TRIGGER leaked_review_blocker BEFORE INSERT ON roborev.reviews
			FOR EACH ROW EXECUTE FUNCTION roborev.leaked_review_blocker()`)
		require.NoError(t, err)
	})

	pool := openTestPgPool(t)
	ctx := t.Context()
	t.Cleanup(func() {
		// Drop the schema after verifying openTestPgPool recovery so this test
		// leaves no rows behind either.
		_, err := pool.pool.Exec(context.WithoutCancel(ctx), "DROP SCHEMA IF EXISTS roborev CASCADE")
		require.NoError(t, err, "drop roborev schema")
	})

	var leakedRepos int
	require.NoError(t, pool.pool.QueryRow(ctx, `SELECT COUNT(*) FROM repos WHERE identity = 'leaked-repo'`).Scan(&leakedRepos))
	assert.Zero(t, leakedRepos, "seeded rows must not survive newIntegrationEnv cleanup")

	machineID := uuid.New()
	require.NoError(t, pool.RegisterMachine(ctx, machineID, "test"))
	repoID, err := pool.GetOrCreateRepo(ctx, "clean-repo-"+uuid.New().String())
	require.NoError(t, err)
	jobUUID := uuid.New()
	_, err = pool.pool.Exec(ctx, `
		INSERT INTO review_jobs (uuid, repo_id, git_ref, agent, status, source_machine_id, enqueued_at, created_at, updated_at)
		VALUES ($1, $2, 'a..b', 'test', 'done', $3, NOW(), NOW(), NOW())`, jobUUID, repoID, machineID)
	require.NoError(t, err)
	_, err = pool.pool.Exec(ctx, `
		INSERT INTO reviews (uuid, job_uuid, job_enqueued_at, job_source_machine_id, agent, prompt, output, structured_output, updated_by_machine_id)
		VALUES ($1, $2, (SELECT enqueued_at FROM review_jobs WHERE uuid = $2), (SELECT source_machine_id FROM review_jobs WHERE uuid = $2), 'test', 'prompt', '', $3, $4)`,
		uuid.New(), jobUUID, string(reviewFixtureJSON("No issues found.")), machineID)
	require.NoError(t, err, "review insert must not hit triggers left by a prior newIntegrationEnv test")
}
