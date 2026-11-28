//go:build postgres

package storage

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
)

type pushLookupTracer struct{ repos, batches, commits, singleCommits int }

func (tr *pushLookupTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	if strings.Contains(d.SQL, "INSERT INTO repos ") {
		tr.repos++
	}
	if strings.Contains(d.SQL, "INSERT INTO commits ") {
		tr.singleCommits++
	}
	return ctx
}
func (*pushLookupTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}
func (tr *pushLookupTracer) TraceBatchStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceBatchStartData) context.Context {
	if len(d.Batch.QueuedQueries) > 0 && strings.Contains(d.Batch.QueuedQueries[0].SQL, "INSERT INTO commits ") {
		tr.batches++
		tr.commits += len(d.Batch.QueuedQueries)
	}
	return ctx
}
func (*pushLookupTracer) TraceBatchQuery(context.Context, *pgx.Conn, pgx.TraceBatchQueryData) {}
func (*pushLookupTracer) TraceBatchEnd(context.Context, *pgx.Conn, pgx.TraceBatchEndData)     {}

func TestIntegration_PushLookupBatch(t *testing.T) { //nolint:paralleltest // shares PostgreSQL schema
	env := newIntegrationEnv(t)
	db := env.openDB("lookup.db")
	repos := make([]*Repo, 2)
	for i := range repos {
		var err error
		repos[i], err = db.GetOrCreateRepo(fmt.Sprintf("/test/repo-%d", i), fmt.Sprintf("repo-%d", i))
		require.NoError(t, err)
	}
	var expectedIDs []string
	for i := range 60 {
		if i == 7 || i == 32 {
			job, err := tryCreateCompletedReviewWithoutCommit(t.Context(), db, repos[i%2].ID)
			require.NoError(t, err)
			expectedIDs = append(expectedIDs, job.UUID.String())
		} else {
			job, _ := createCompletedReview(t, db, repos[i%2].ID, fmt.Sprintf("sha-%d", i%13), "author", "subject", "prompt", "output")
			expectedIDs = append(expectedIDs, job.UUID.String())
		}
	}
	machineID, err := db.GetMachineID()
	require.NoError(t, err)
	require.NoError(t, env.Pool.RegisterMachine(t.Context(), machineID, "test"))
	trace := &pushLookupTracer{}
	cfg := env.Pool.pool.Config().Copy()
	cfg.ConnConfig.Tracer = trace
	traced, err := pgxpool.NewWithConfig(t.Context(), cfg)
	require.NoError(t, err)
	defer traced.Close()
	pool := &PgPool{pool: traced}
	worker := NewSyncWorker(db, config.SyncConfig{})
	cur := &pushCursor{}
	for range 3 {
		_, err = worker.pushChangesWithStats(t.Context(), pool, cur)
		require.NoError(t, err)
	}
	require.NoError(t, worker.passError)
	assert.Equal(t, 2, trace.repos)
	assert.Equal(t, 2, trace.batches)
	assert.Equal(t, 26, trace.commits)
	pending, err := db.GetJobsToSync(machineID, 100)
	require.NoError(t, err)
	assert.Empty(t, pending)
	rows, err := env.Pool.pool.Query(t.Context(), `SELECT j.uuid::text, r.identity, c.sha FROM roborev.review_jobs j JOIN roborev.repos r ON r.id = j.repo_id LEFT JOIN roborev.commits c ON c.id = j.commit_id ORDER BY j.id`)
	require.NoError(t, err)
	defer rows.Close()
	i := 0
	for rows.Next() {
		var id, identity string
		var sha *string
		require.NoError(t, rows.Scan(&id, &identity, &sha))
		require.Less(t, i, len(expectedIDs))
		assert.Equal(t, expectedIDs[i], id)
		assert.Equal(t, fmt.Sprintf("repo-%d", i%2), identity)
		if i == 7 || i == 32 {
			assert.Nil(t, sha)
		} else if assert.NotNil(t, sha) {
			assert.Equal(t, fmt.Sprintf("sha-%d", i%13), *sha)
		}
		i++
	}
	require.NoError(t, rows.Err())
	assert.Equal(t, 60, i)
}

func TestIntegration_PushLookupFailureRetry(t *testing.T) { //nolint:paralleltest // shares PostgreSQL schema
	env := newIntegrationEnv(t)
	db := env.openDB("failure.db")
	repo, err := db.GetOrCreateRepo("/test/repo", "repo")
	require.NoError(t, err)
	for _, sha := range []string{"good-a", "bad", "good-b"} {
		createCompletedReview(t, db, repo.ID, sha, "author", "subject", "prompt", "output")
	}
	machineID, err := db.GetMachineID()
	require.NoError(t, err)
	require.NoError(t, env.Pool.RegisterMachine(t.Context(), machineID, "test"))
	_, err = env.Pool.pool.Exec(t.Context(), `CREATE FUNCTION roborev.reject_commit() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF NEW.sha = 'bad' THEN RAISE EXCEPTION 'rejected'; END IF; RETURN NEW; END $$; CREATE TRIGGER reject_commit BEFORE INSERT ON roborev.commits FOR EACH ROW EXECUTE FUNCTION roborev.reject_commit()`)
	require.NoError(t, err)
	worker := NewSyncWorker(db, config.SyncConfig{})
	cur := &pushCursor{}
	_, err = worker.pushChangesWithStats(t.Context(), env.Pool, cur)
	require.NoError(t, err)
	require.Error(t, worker.passError)
	assert.Len(t, cur.commitIDs, 2)
	pending, err := db.GetJobsToSync(machineID, 100)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	assert.Equal(t, "bad", pending[0].CommitSHA)
	_, err = env.Pool.pool.Exec(t.Context(), `DROP TRIGGER reject_commit ON roborev.commits; DROP FUNCTION roborev.reject_commit()`)
	require.NoError(t, err)
	worker.passError = nil
	_, err = worker.pushChangesWithStats(t.Context(), env.Pool, &pushCursor{})
	require.NoError(t, err)
	require.NoError(t, worker.passError)
	pending, err = db.GetJobsToSync(machineID, 100)
	require.NoError(t, err)
	assert.Empty(t, pending)
}

func TestIntegration_PushRepoLookupFailureRetry(t *testing.T) { //nolint:paralleltest // shares PostgreSQL schema
	env := newIntegrationEnv(t)
	db := env.openDB("repo-failure.db")
	for _, identity := range []string{"bad", "good"} {
		repo, err := db.GetOrCreateRepo("/test/"+identity, identity)
		require.NoError(t, err)
		createCompletedReview(t, db, repo.ID, "sha", "author", "subject", "prompt", "output")
	}
	machineID, err := db.GetMachineID()
	require.NoError(t, err)
	require.NoError(t, env.Pool.RegisterMachine(t.Context(), machineID, "test"))
	_, err = env.Pool.pool.Exec(t.Context(), `CREATE FUNCTION roborev.reject_repo() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF NEW.identity = 'bad' THEN RAISE EXCEPTION 'rejected'; END IF; RETURN NEW; END $$; CREATE TRIGGER reject_repo BEFORE INSERT ON roborev.repos FOR EACH ROW EXECUTE FUNCTION roborev.reject_repo()`)
	require.NoError(t, err)
	worker := NewSyncWorker(db, config.SyncConfig{})
	cur := &pushCursor{}
	_, err = worker.pushChangesWithStats(t.Context(), env.Pool, cur)
	require.NoError(t, err)
	require.Error(t, worker.passError)
	assert.NotContains(t, cur.repoIDs, "bad")
	pending, err := db.GetJobsToSync(machineID, 100)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	assert.Equal(t, "bad", pending[0].RepoIdentity)
	_, err = env.Pool.pool.Exec(t.Context(), `DROP TRIGGER reject_repo ON roborev.repos; DROP FUNCTION roborev.reject_repo()`)
	require.NoError(t, err)
	worker.passError = nil
	_, err = worker.pushChangesWithStats(t.Context(), env.Pool, &pushCursor{})
	require.NoError(t, err)
	require.NoError(t, worker.passError)
	pending, err = db.GetJobsToSync(machineID, 100)
	require.NoError(t, err)
	assert.Empty(t, pending)
}

func TestIntegration_GetOrCreateCommits(t *testing.T) { //nolint:paralleltest // shares PostgreSQL schema
	env := newIntegrationEnv(t)
	repoID, err := env.Pool.GetOrCreateRepo(t.Context(), "repo")
	require.NoError(t, err)
	c := commitLookup{repoID, "sha", "author", "subject", time.Now()}
	ids, success, err := env.Pool.GetOrCreateCommits(t.Context(), []commitLookup{c, c})
	require.NoError(t, err)
	assert.Equal(t, []bool{true, true}, success)
	require.Len(t, ids, 2)
	assert.Equal(t, ids[0], ids[1])
	id, err := env.Pool.GetOrCreateCommit(t.Context(), c.repoID, c.sha, c.author, c.subject, c.timestamp)
	require.NoError(t, err)
	assert.Equal(t, ids[0], id)
	ids, success, err = env.Pool.GetOrCreateCommits(t.Context(), nil)
	require.NoError(t, err)
	assert.Empty(t, ids)
	assert.Empty(t, success)
}

func TestIntegration_CommitLookupPermissionFailure(t *testing.T) { //nolint:paralleltest // shares PostgreSQL schema
	env := newIntegrationEnv(t)
	repoID, err := env.Pool.GetOrCreateRepo(t.Context(), "repo")
	require.NoError(t, err)
	_, err = env.Pool.pool.Exec(t.Context(), `CREATE FUNCTION roborev.reject_commit_permission() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'permission denied' USING ERRCODE = '42501'; END $$; CREATE TRIGGER reject_commit_permission BEFORE INSERT ON roborev.commits FOR EACH ROW EXECUTE FUNCTION roborev.reject_commit_permission()`)
	require.NoError(t, err)
	trace := &pushLookupTracer{}
	cfg := env.Pool.pool.Config().Copy()
	cfg.ConnConfig.Tracer = trace
	traced, err := pgxpool.NewWithConfig(t.Context(), cfg)
	require.NoError(t, err)
	defer traced.Close()
	pool := &PgPool{pool: traced}
	commits := []commitLookup{{repoID: repoID, sha: "a"}, {repoID: repoID, sha: "b"}}
	_, success, err := pool.GetOrCreateCommits(t.Context(), commits)
	require.Error(t, err)
	assert.Equal(t, "auth", syncFailureReason(err))
	assert.Equal(t, []bool{false, false}, success)
	assert.Equal(t, 1, trace.batches)
	assert.Zero(t, trace.singleCommits)
}
