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
	require.Greater(t, syncBatchSize, 10)
	jobCount := 2*syncBatchSize + 10
	for i := range jobCount {
		if i == 7 || i == syncBatchSize+7 {
			job, err := tryCreateCompletedReviewWithoutCommit(t.Context(), db, repos[i%2].ID)
			require.NoError(t, err)
			expectedIDs = append(expectedIDs, job.UUID.String())
		} else {
			job, _ := createCompletedReview(t, db, repos[i%2].ID, fmt.Sprintf("sha-%d", i%3), "author", "subject", "prompt", "output")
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
	for range (jobCount + syncBatchSize - 1) / syncBatchSize {
		_, err = worker.pushChangesWithStats(t.Context(), pool, cur)
		require.NoError(t, err)
	}
	require.NoError(t, worker.passError)
	assert.Equal(t, 2, trace.repos)
	assert.Equal(t, 1, trace.batches)
	assert.Equal(t, 6, trace.commits)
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
		if i == 7 || i == syncBatchSize+7 {
			assert.Nil(t, sha)
		} else if assert.NotNil(t, sha) {
			assert.Equal(t, fmt.Sprintf("sha-%d", i%3), *sha)
		}
		i++
	}
	require.NoError(t, rows.Err())
	assert.Equal(t, jobCount, i)
}

func TestIntegration_PushLookupFailureRetry(t *testing.T) { //nolint:paralleltest // shares PostgreSQL schema
	for _, kind := range []string{"repo", "commit"} {
		t.Run(kind, func(t *testing.T) {
			env := newIntegrationEnv(t)
			db := env.openDB("failure.db")
			for _, name := range []string{"good-a", "bad", "good-b"} {
				identity, sha := "repo", name
				if kind == "repo" {
					identity, sha = name, "sha"
				}
				repo, err := db.GetOrCreateRepo("/test/"+identity, identity)
				require.NoError(t, err)
				createCompletedReview(t, db, repo.ID, sha, "author", "subject", "prompt", "output")
			}
			machineID, err := db.GetMachineID()
			require.NoError(t, err)
			require.NoError(t, env.Pool.RegisterMachine(t.Context(), machineID, "test"))
			statement := `CREATE FUNCTION roborev.reject_lookup() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF NEW.sha = 'bad' THEN RAISE EXCEPTION 'rejected'; END IF; RETURN NEW; END $$; CREATE TRIGGER reject_lookup BEFORE INSERT ON roborev.commits FOR EACH ROW EXECUTE FUNCTION roborev.reject_lookup()`
			if kind == "repo" {
				statement = `CREATE FUNCTION roborev.reject_lookup() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF NEW.identity = 'bad' THEN RAISE EXCEPTION 'rejected'; END IF; RETURN NEW; END $$; CREATE TRIGGER reject_lookup BEFORE INSERT ON roborev.repos FOR EACH ROW EXECUTE FUNCTION roborev.reject_lookup()`
			}
			_, err = env.Pool.pool.Exec(t.Context(), statement)
			require.NoError(t, err)
			worker := NewSyncWorker(db, config.SyncConfig{})
			cur := &pushCursor{}
			_, err = worker.pushChangesWithStats(t.Context(), env.Pool, cur)
			require.NoError(t, err)
			require.Error(t, worker.passError)
			pending, err := db.GetJobsToSync(machineID, 100)
			require.NoError(t, err)
			require.Len(t, pending, 1)
			if kind == "repo" {
				assert.NotContains(t, cur.repoIDs, "bad")
				assert.Equal(t, "bad", pending[0].RepoIdentity)
			} else {
				assert.Len(t, cur.commitIDs, 2)
				assert.Equal(t, "bad", pending[0].CommitSHA)
			}
		})
	}
}

func TestIntegration_GetOrCreateCommits(t *testing.T) { //nolint:paralleltest // shares PostgreSQL schema
	env := newIntegrationEnv(t)
	repoID, err := env.Pool.GetOrCreateRepo(t.Context(), "repo")
	require.NoError(t, err)
	c := commitLookup{repoID, "sha", "author", "subject", time.Now()}
	ids, success, err := env.Pool.GetOrCreateCommits(t.Context(), []commitLookup{c})
	require.NoError(t, err)
	assert.Equal(t, []bool{true}, success)
	require.Len(t, ids, 1)
	id, err := env.Pool.GetOrCreateCommit(t.Context(), c.repoID, c.sha, c.author, c.subject, c.timestamp)
	require.NoError(t, err)
	assert.Equal(t, ids[0], id)
	id, err = env.Pool.GetOrCreateCommit(t.Context(), repoID, "invalid-single", "Ren\xe9", "caf\xe9 fix", time.Now())
	require.NoError(t, err)
	ids, success, err = env.Pool.GetOrCreateCommits(t.Context(), []commitLookup{{repoID, "invalid-batch", "Ren\xe9", "caf\xe9 fix", time.Now()}})
	require.NoError(t, err)
	require.Equal(t, []bool{true}, success)
	require.Len(t, ids, 1)
	for _, commitID := range []int64{id, ids[0]} {
		var author, subject string
		require.NoError(t, env.Pool.pool.QueryRow(t.Context(), `SELECT author, subject FROM roborev.commits WHERE id = $1`, commitID).Scan(&author, &subject))
		assert.Equal(t, "Ren�", author)
		assert.Equal(t, "caf� fix", subject)
	}
	ids, success, err = env.Pool.GetOrCreateCommits(t.Context(), nil)
	require.NoError(t, err)
	assert.Empty(t, ids)
	assert.Empty(t, success)

	_, err = env.Pool.pool.Exec(t.Context(), `CREATE FUNCTION roborev.reject_commit() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF NEW.sha = 'bad-data' THEN RAISE EXCEPTION 'bad data' USING ERRCODE = '23514'; ELSIF NEW.sha = 'bad-other' THEN RAISE EXCEPTION 'other failure'; END IF; RETURN NEW; END $$; CREATE TRIGGER reject_commit BEFORE INSERT ON roborev.commits FOR EACH ROW EXECUTE FUNCTION roborev.reject_commit()`)
	require.NoError(t, err)
	badData := commitLookup{repoID: repoID, sha: "bad-data"}
	badOther := commitLookup{repoID: repoID, sha: "bad-other"}
	good := commitLookup{repoID: repoID, sha: "good"}
	trace := &pushLookupTracer{}
	cfg := env.Pool.pool.Config().Copy()
	cfg.ConnConfig.Tracer = trace
	traced, err := pgxpool.NewWithConfig(t.Context(), cfg)
	require.NoError(t, err)
	defer traced.Close()
	pool := &PgPool{pool: traced}
	_, success, err = pool.GetOrCreateCommits(t.Context(), []commitLookup{badData})
	require.Error(t, err)
	assert.True(t, syncDataError(err))
	assert.Equal(t, []bool{false}, success)
	assert.Zero(t, trace.singleCommits)
	_, success, err = pool.GetOrCreateCommits(t.Context(), []commitLookup{badData, good})
	require.Error(t, err)
	assert.True(t, syncDataError(err))
	assert.Equal(t, []bool{false, true}, success)
	assert.Equal(t, 2, trace.singleCommits)
	_, success, err = pool.GetOrCreateCommits(t.Context(), []commitLookup{badData, good, badOther})
	require.Error(t, err)
	assert.False(t, syncDataError(err))
	assert.Equal(t, []bool{false, true, false}, success)
}

type cancelResponseRetry struct {
	cancel  context.CancelFunc
	inserts int
}

func (tr *cancelResponseRetry) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	// SendBatch doesn't trace individual queries. Stop after the first retry commits.
	if d.SQL == pgInsertResponseSQL {
		tr.inserts++
		if tr.inserts == 2 {
			tr.cancel()
		}
	}
	return ctx
}

func (*cancelResponseRetry) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func TestIntegration_CanceledPushKeepsCommittedComments(t *testing.T) { //nolint:paralleltest // shares PostgreSQL schema
	env := newIntegrationEnv(t)
	node := env.setupNode("source", "synthetic-repo", "1h")
	job, err := node.DB.EnqueueJob(EnqueueOpts{RepoID: node.Repo.ID, GitRef: "HEAD", Agent: "test"})
	require.NoError(t, err)
	require.NoError(t, node.DB.CancelJob(job.ID))
	_, err = node.Worker.pushChangesWithStats(t.Context(), env.Pool, &pushCursor{})
	require.NoError(t, err)
	for _, body := range []string{"saved", "bad"} {
		_, err = node.DB.AddCommentToJob(job.ID, "human", body)
		require.NoError(t, err)
	}
	env.rejectWrites("responses", "NEW.response = 'bad'", "23514", "invalid row", true)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cfg := env.Pool.pool.Config().Copy()
	cfg.ConnConfig.Tracer = &cancelResponseRetry{cancel: cancel}
	traced, err := pgxpool.NewWithConfig(t.Context(), cfg)
	require.NoError(t, err)
	defer traced.Close()
	_, err = node.Worker.pushChangesWithStats(ctx, &PgPool{pool: traced}, &pushCursor{})
	require.ErrorIs(t, ctx.Err(), context.Canceled)
	if err != nil {
		require.ErrorIs(t, err, context.Canceled)
	}
	env.assertPgCount("responses", 1)
	machine, err := node.DB.GetMachineID()
	require.NoError(t, err)
	pending, err := node.DB.GetCommentsToSync(machine, syncBatchSize)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	assert.Equal(t, "bad", pending[0].Response)
}
