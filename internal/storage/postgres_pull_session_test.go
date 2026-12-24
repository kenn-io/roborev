//go:build postgres

package storage

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIntegration_PullFailureKeepsCursorAndRetries(t *testing.T) { //nolint:paralleltest // shares the PostgreSQL schema
	env := newIntegrationEnv(t)
	seedPullHistory(t, env.Pool, 101)
	db := openTestDB(t)
	machineID, err := db.GetMachineID()
	require.NoError(t, err)
	_, pageCursor, err := env.Pool.PullJobs(t.Context(), machineID, "", 100)
	require.NoError(t, err)
	worker := NewSyncWorker(db, testSyncConfig())
	_, err = db.ExecContext(t.Context(), `CREATE TRIGGER fail_pull BEFORE INSERT ON review_jobs WHEN (SELECT count(*) FROM review_jobs) = 100 BEGIN SELECT RAISE(ABORT, 'injected job failure'); END`)
	require.NoError(t, err)
	_, err = worker.pullChangesWithStats(t.Context(), env.Pool)
	require.ErrorContains(t, err, "injected job failure")
	cursor, err := db.GetSyncState(SyncStateLastJobCursor)
	require.NoError(t, err)
	assert.Equal(t, pageCursor, cursor, "failed page must leave the preceding page cursor intact")
	var committed int
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT count(*) FROM review_jobs`).Scan(&committed))
	assert.Equal(t, 100, committed, "the committed first page survives the next page's failure")
	_, err = db.ExecContext(t.Context(), `DROP TRIGGER fail_pull`)
	require.NoError(t, err)
	_, err = worker.pullChangesWithStats(t.Context(), env.Pool)
	require.NoError(t, err)
	cursor, err = db.GetSyncState(SyncStateLastJobCursor)
	require.NoError(t, err)
	assert.NotEqual(t, pageCursor, cursor)
	for _, table := range []string{"review_jobs", "reviews", "responses"} {
		var count int
		require.NoError(t, db.QueryRowContext(t.Context(), `SELECT count(*) FROM `+table).Scan(&count))
		assert.Equal(t, 101, count, table)
	}
}

func TestIntegration_PullAutoDesignDuplicateContinues(t *testing.T) { //nolint:paralleltest // shares the PostgreSQL schema
	env := newIntegrationEnv(t)
	seedPullHistory(t, env.Pool, 2)
	_, err := env.Pool.pool.Exec(t.Context(), `UPDATE review_jobs SET source = 'auto_design', review_type = 'design' WHERE uuid = md5('job-1')::uuid`)
	require.NoError(t, err)
	var identity string
	require.NoError(t, env.Pool.pool.QueryRow(t.Context(), `SELECT identity FROM repos LIMIT 1`).Scan(&identity))
	db := openTestDB(t)
	repo := createRepo(t, db, "/synthetic/repo")
	require.NoError(t, db.SetRepoIdentity(repo.ID, identity))
	id, err := db.EnqueueAutoDesignJob(EnqueueOpts{RepoID: repo.ID, GitRef: "main", ReviewType: "design"})
	require.NoError(t, err)
	require.NotZero(t, id)
	_, err = db.ClaimJob("worker")
	require.NoError(t, err)
	require.NoError(t, db.CompleteJob(id, "test", string(reviewFixtureJSON("No issues found."))))
	worker := startSyncWorkerNoSync(t, db, env.pgURL, "local", "1h")
	cur := pushCursor{}
	require.NoError(t, worker.syncPass(time.Minute, &cur))
	var remoteJobs int
	require.NoError(t, env.Pool.pool.QueryRow(t.Context(), `SELECT count(*) FROM review_jobs WHERE source = 'auto_design' AND job_type = 'review'`).Scan(&remoteJobs))
	assert.Equal(t, 1, remoteJobs, "PostgreSQL rejects the conflicting local upload")
	localMachine, err := db.GetMachineID()
	require.NoError(t, err)
	pending, err := db.GetJobsToSync(localMachine, 10)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	assert.Equal(t, id, pending[0].ID)
	for table, want := range map[string]int{"review_jobs": 3, "reviews": 3, "responses": 2} {
		var count int
		require.NoError(t, db.QueryRowContext(t.Context(), `SELECT count(*) FROM `+table).Scan(&count))
		assert.Equal(t, want, count, table)
	}
	_, err = env.Pool.pool.Exec(t.Context(), `UPDATE review_jobs SET agent = 'updated', updated_at = updated_at + interval '1 hour' WHERE uuid = md5('job-1')::uuid;
		INSERT INTO review_jobs (uuid, repo_id, git_ref, agent, status, enqueued_at, updated_at, source_machine_id)
		SELECT md5('job-3')::uuid, repo_id, 'later', 'test', 'done', updated_at + interval '2 hours', updated_at + interval '2 hours', source_machine_id FROM review_jobs WHERE uuid = md5('job-1')::uuid;
		INSERT INTO reviews (uuid, job_uuid, agent, prompt, output, structured_output, job_enqueued_at, job_source_machine_id, updated_by_machine_id, created_at, updated_at)
		SELECT md5('review-3')::uuid, j.uuid, r.agent, r.prompt, r.output, r.structured_output, j.enqueued_at, j.source_machine_id, j.source_machine_id, j.updated_at, j.updated_at FROM reviews r, review_jobs j WHERE r.uuid = md5('review-1')::uuid AND j.uuid = md5('job-3')::uuid;
		INSERT INTO responses (uuid, job_uuid, responder, response, source_machine_id, created_at, inserted_at)
		SELECT md5('response-3')::uuid, uuid, 'test', 'later', source_machine_id, updated_at, updated_at FROM review_jobs WHERE uuid = md5('job-3')::uuid`)
	require.NoError(t, err)
	require.NoError(t, worker.syncPass(time.Minute, &cur))
	for table, want := range map[string]int{"review_jobs": 4, "reviews": 4, "responses": 3} {
		var count int
		require.NoError(t, db.QueryRowContext(t.Context(), `SELECT count(*) FROM `+table).Scan(&count))
		assert.Equal(t, want, count, table)
	}
	var agent string
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT agent FROM review_jobs WHERE source = 'auto_design' AND job_type = 'review' AND id != ?`, id).Scan(&agent))
	assert.Equal(t, "updated", agent)
}

func TestIntegration_AutoDesignDirtyIndexUpgrade(t *testing.T) { //nolint:paralleltest // shares the PostgreSQL schema
	env := newIntegrationEnv(t)
	ctx := t.Context()
	seedPullHistory(t, env.Pool, 2)
	_, err := env.Pool.pool.Exec(ctx, `DELETE FROM schema_version WHERE version > 28;
 DROP INDEX idx_review_jobs_auto_design_dedup;
 CREATE UNIQUE INDEX idx_review_jobs_auto_design_dedup ON review_jobs(repo_id,commit_id,review_type) WHERE source='auto_design';
 DROP INDEX idx_review_jobs_auto_design_dedup_ref;
 CREATE UNIQUE INDEX idx_review_jobs_auto_design_dedup_ref ON review_jobs(repo_id,git_ref,review_type) WHERE source='auto_design'`)
	require.NoError(t, err)
	require.NoError(t, env.Pool.EnsureSchema(ctx))
	var version int
	require.NoError(t, env.Pool.pool.QueryRow(ctx, `SELECT MAX(version) FROM schema_version`).Scan(&version))
	assert.GreaterOrEqual(t, version, 29)
	indexOID := func() uint32 {
		var oid uint32
		require.NoError(t, env.Pool.pool.QueryRow(ctx, `SELECT 'idx_review_jobs_auto_design_dedup_ref'::regclass::oid`).Scan(&oid))
		return oid
	}
	before := indexOID()
	require.NoError(t, env.Pool.EnsureSchema(ctx))
	assert.Equal(t, before, indexOID())
	var repoID int64
	require.NoError(t, env.Pool.pool.QueryRow(ctx, "SELECT repo_id FROM review_jobs LIMIT 1").Scan(&repoID))
	base := createTestCommit(t, env.Pool.pool, TestCommitOpts{RepoID: repoID})
	result, err := env.Pool.pool.Exec(ctx, `UPDATE review_jobs SET commit_id=$1,source='auto_design',review_type='design',git_ref='dirty',job_type='dirty' WHERE git_ref='main'`, base)
	require.NoError(t, err)
	assert.EqualValues(t, 2, result.RowsAffected())
}
