//go:build postgres

package storage

import (
	"context"
	"fmt"
	"math"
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
	require.Len(t, success, 1)
	require.NoError(t, success[0])
	require.Len(t, ids, 1)
	id, err := env.Pool.GetOrCreateCommit(t.Context(), c.repoID, c.sha, c.author, c.subject, c.timestamp)
	require.NoError(t, err)
	assert.Equal(t, ids[0], id)
	id, err = env.Pool.GetOrCreateCommit(t.Context(), repoID, "invalid-single", "Ren\xe9", "caf\xe9 fix", time.Now())
	require.NoError(t, err)
	ids, success, err = env.Pool.GetOrCreateCommits(t.Context(), []commitLookup{{repoID, "invalid-batch", "Ren\xe9", "caf\xe9 fix", time.Now()}})
	require.NoError(t, err)
	require.Len(t, success, 1)
	require.NoError(t, success[0])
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
	require.Len(t, success, 1)
	require.Error(t, success[0])
	assert.Zero(t, trace.singleCommits)
	_, success, err = pool.GetOrCreateCommits(t.Context(), []commitLookup{badData, good})
	require.Error(t, err)
	assert.True(t, syncDataError(err))
	require.Len(t, success, 2)
	require.Error(t, success[0])
	require.NoError(t, success[1])
	assert.Equal(t, 2, trace.singleCommits)
	_, success, err = pool.GetOrCreateCommits(t.Context(), []commitLookup{badData, good, badOther})
	require.Error(t, err)
	assert.False(t, syncDataError(err))
	require.Len(t, success, 3)
	require.Error(t, success[0])
	require.NoError(t, success[1])
	require.Error(t, success[2])
}

func TestIntegration_HeldJobs(t *testing.T) { //nolint:paralleltest // owns its PostgreSQL schema
	env := newIntegrationEnv(t)
	db := env.openDB("held.db")
	repo, err := db.GetOrCreateRepo("/test/repo", "held-repo")
	require.NoError(t, err)
	bad, _ := createCompletedReview(t, db, repo.ID, "3f2a1c9e8d7b6a5f4e3d2c1b0a9f8e7d6c5b4a39", "author", "subject", "prompt", "output")
	bad2, _ := createCompletedReview(t, db, repo.ID, "4f2a1c9e8d7b6a5f4e3d2c1b0a9f8e7d6c5b4a39", "author", "subject", "prompt", "output")
	good, _ := createCompletedReview(t, db, repo.ID, "good", "author", "subject", "prompt", "output")
	env.rejectCommitWrites("NEW.sha IN ('3f2a1c9e8d7b6a5f4e3d2c1b0a9f8e7d6c5b4a39', '4f2a1c9e8d7b6a5f4e3d2c1b0a9f8e7d6c5b4a39')", "23514", "invalid commit")
	machineID, err := db.GetMachineID()
	require.NoError(t, err)
	require.NoError(t, env.Pool.RegisterMachine(t.Context(), machineID, "test"))
	worker := NewSyncWorker(db, config.SyncConfig{})
	_, err = worker.pushChangesWithStats(t.Context(), env.Pool, &pushCursor{})
	require.NoError(t, err)
	held, err := db.HeldSyncItems(t.Context(), machineID)
	require.NoError(t, err)
	require.Len(t, held, 2)
	assert.Equal(t, bad.ID, held[0].ID)
	assert.Equal(t, bad2.ID, held[1].ID)
	assert.Equal(t, "commit 3f2a1c9", held[0].Label)
	assert.Contains(t, held[0].Reason, "invalid commit")
	pending, err := db.GetJobsToSync(machineID, 10)
	require.NoError(t, err)
	require.Len(t, pending, 2)
	assert.Equal(t, bad.ID, pending[0].ID)
	assert.Equal(t, bad2.ID, pending[1].ID)
	assert.NotEqual(t, good.ID, pending[0].ID)
	assert.NotEqual(t, good.ID, pending[1].ID)
}

func TestIntegration_HeldJobsIgnorePermissionErrors(t *testing.T) { //nolint:paralleltest // owns its PostgreSQL schema
	env := newIntegrationEnv(t)
	db := env.openDB("permission.db")
	repo, err := db.GetOrCreateRepo("/test/repo", "permission-repo")
	require.NoError(t, err)
	createCompletedReview(t, db, repo.ID, "abc", "author", "subject", "prompt", "output")
	machineID, err := db.GetMachineID()
	require.NoError(t, err)
	require.NoError(t, env.Pool.RegisterMachine(t.Context(), machineID, "test"))
	_, err = env.Pool.pool.Exec(t.Context(), `CREATE FUNCTION roborev.deny_commit() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'permission denied' USING ERRCODE = '42501'; END $$; CREATE TRIGGER deny_commit BEFORE INSERT ON roborev.commits FOR EACH ROW EXECUTE FUNCTION roborev.deny_commit()`)
	require.NoError(t, err)
	worker := NewSyncWorker(db, config.SyncConfig{})
	_, err = worker.pushChangesWithStats(t.Context(), env.Pool, &pushCursor{})
	require.NoError(t, err)
	require.Error(t, worker.passError)
	held, err := db.HeldSyncItems(t.Context(), machineID)
	require.NoError(t, err)
	assert.Empty(t, held)
}

func TestIntegration_HeldJobRow(t *testing.T) { //nolint:paralleltest // owns its PostgreSQL schema
	env := newIntegrationEnv(t)
	db := env.openDB("job-row.db")
	repo, err := db.GetOrCreateRepo("/test/repo", "job-row-repo")
	require.NoError(t, err)
	bad, _ := createCompletedReview(t, db, repo.ID, "bad", "author", "subject", "prompt", "output")
	createCompletedReview(t, db, repo.ID, "good", "author", "subject", "prompt", "output")
	machineID, err := db.GetMachineID()
	require.NoError(t, err)
	require.NoError(t, env.Pool.RegisterMachine(t.Context(), machineID, "test"))
	env.rejectJobWrites("NEW.uuid = '"+bad.UUID.String()+"'", "23514", "invalid job", false)
	worker := NewSyncWorker(db, config.SyncConfig{})
	_, err = worker.pushChangesWithStats(t.Context(), env.Pool, &pushCursor{})
	require.NoError(t, err)
	held, err := db.HeldSyncItems(t.Context(), machineID)
	require.NoError(t, err)
	require.Len(t, held, 1)
	assert.Equal(t, bad.ID, held[0].ID)
	assert.Contains(t, held[0].Reason, "invalid job")
}

func TestIntegration_SyncNowContinuesPastRefusedJobBatch(t *testing.T) { //nolint:paralleltest // owns its PostgreSQL schema
	env := newIntegrationEnv(t)
	db := env.openDB("sync-now-refused-batch.db")
	repo, err := db.GetOrCreateRepo("/test/repo", "sync-now-refused-batch")
	require.NoError(t, err)
	for i := range syncBatchSize {
		createCompletedReview(t, db, repo.ID, fmt.Sprintf("refused-%02d", i), "author", "subject", "prompt", "output")
	}
	healthy, _ := createCompletedReview(t, db, repo.ID, "healthy", "author", "subject", "prompt", "output")
	env.rejectJobWrites("NEW.git_ref LIKE 'refused-%'", "23514", "synthetic row refusal", false)
	worker := startSyncWorkerNoSync(t, db, env.pgURL, "sync-now-refused-batch", "1h")

	_, err = worker.SyncNow()
	require.NoError(t, err)

	var count int
	require.NoError(t, env.Pool.pool.QueryRow(t.Context(), `
		SELECT count(*) FROM roborev.review_jobs WHERE uuid = $1
	`, healthy.UUID).Scan(&count))
	assert.Equal(t, 1, count, "the healthy job after the refused batch must upload during manual sync")
}

func TestIntegration_HeldJobsRejectedRepo(t *testing.T) { //nolint:paralleltest // owns its PostgreSQL schema
	env := newIntegrationEnv(t)
	db := env.openDB("repo-refusal.db")
	repo, err := db.GetOrCreateRepo("/test/repo", "rejected-repo")
	require.NoError(t, err)
	first, _ := createCompletedReview(t, db, repo.ID, "first", "author", "subject", "prompt", "output")
	second, _ := createCompletedReview(t, db, repo.ID, "second", "author", "subject", "prompt", "output")
	machineID, err := db.GetMachineID()
	require.NoError(t, err)
	require.NoError(t, env.Pool.RegisterMachine(t.Context(), machineID, "test"))
	_, err = env.Pool.pool.Exec(t.Context(), `CREATE FUNCTION roborev.reject_repo() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'invalid repo' USING ERRCODE = '23514'; END $$; CREATE TRIGGER reject_repo BEFORE INSERT ON roborev.repos FOR EACH ROW EXECUTE FUNCTION roborev.reject_repo()`)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, cleanupErr := env.Pool.pool.Exec(context.WithoutCancel(t.Context()), `DROP TRIGGER IF EXISTS reject_repo ON roborev.repos`)
		require.NoError(t, cleanupErr)
	})
	worker := NewSyncWorker(db, config.SyncConfig{})
	_, err = worker.pushChangesWithStats(t.Context(), env.Pool, &pushCursor{})
	require.NoError(t, err)
	held, err := db.HeldSyncItems(t.Context(), machineID)
	require.NoError(t, err)
	require.Len(t, held, 2)
	assert.Equal(t, first.ID, held[0].ID)
	assert.Equal(t, second.ID, held[1].ID)
	assert.Contains(t, held[0].Reason, "invalid repo")
	assert.Contains(t, held[1].Reason, "invalid repo")
}

func TestIntegration_HeldJobWriteFailure(t *testing.T) { //nolint:paralleltest // owns its PostgreSQL schema
	for _, location := range []string{"commit", "job"} {
		t.Run(location, func(t *testing.T) {
			env := newIntegrationEnv(t)
			db := env.openDB("hold-write.db")
			repo, err := db.GetOrCreateRepo("/test/repo", "hold-write-repo")
			require.NoError(t, err)
			createCompletedReview(t, db, repo.ID, "held-write", "author", "subject", "prompt", "output")
			machineID, err := db.GetMachineID()
			require.NoError(t, err)
			require.NoError(t, env.Pool.RegisterMachine(t.Context(), machineID, "test"))
			if location == "job" {
				env.rejectJobWrites("true", "23514", "invalid job", false)
			} else {
				env.rejectCommitWrites("NEW.sha = 'held-write'", "23514", "invalid commit")
			}
			_, err = db.ExecContext(t.Context(), `CREATE TRIGGER reject_hold BEFORE INSERT ON sync_state WHEN NEW.key LIKE 'held:job:%' BEGIN SELECT RAISE(FAIL, 'hold write failed'); END`)
			require.NoError(t, err)
			worker := NewSyncWorker(db, config.SyncConfig{})
			_, err = worker.pushChangesWithStats(t.Context(), env.Pool, &pushCursor{})
			require.ErrorContains(t, err, "hold write failed")
		})
	}
}

func TestIntegration_HeldJobsStopRetrying(t *testing.T) { //nolint:paralleltest // owns its PostgreSQL schema
	env := newIntegrationEnv(t)
	db := env.openDB("retry-limit.db")
	repo, err := db.GetOrCreateRepo("/test/repo", "retry-limit-repo")
	require.NoError(t, err)
	for i := range syncBatchSize + 1 {
		createCompletedReview(t, db, repo.ID, fmt.Sprintf("bad-%d", i), "author", "subject", "prompt", "output")
	}
	env.rejectCommitWrites("NEW.sha LIKE 'bad-%'", "23514", "invalid commit")
	machineID, err := db.GetMachineID()
	require.NoError(t, err)
	require.NoError(t, env.Pool.RegisterMachine(t.Context(), machineID, "test"))
	worker := NewSyncWorker(db, config.SyncConfig{})
	for pass := 1; pass <= maxJobSyncRefusals; pass++ {
		cur := &pushCursor{}
		for range 2 {
			_, err = worker.pushChangesWithStats(t.Context(), env.Pool, cur)
			require.NoError(t, err)
		}
		held, err := db.HeldSyncItems(t.Context(), machineID)
		require.NoError(t, err)
		require.Len(t, held, syncBatchSize+1)
		for _, item := range held {
			assert.Equal(t, pass, item.Attempts)
			assert.Equal(t, pass == maxJobSyncRefusals, item.Exhausted)
		}
	}
	good, _ := createCompletedReview(t, db, repo.ID, "good-after-exhausted", "author", "subject", "prompt", "output")
	_, err = worker.pushChangesWithStats(t.Context(), env.Pool, &pushCursor{})
	require.NoError(t, err)
	pending, err := db.GetJobsToSync(machineID, 100)
	require.NoError(t, err)
	require.Len(t, pending, syncBatchSize+1)
	for _, item := range pending {
		assert.NotEqual(t, good.ID, item.ID)
	}
}

func TestIntegration_SyncNowRetriesHeldJob(t *testing.T) { //nolint:paralleltest // owns its PostgreSQL schema
	env := newIntegrationEnv(t)
	db := env.openDB("sync-now-held.db")
	repo, err := db.GetOrCreateRepo("/test/repo", "sync-now-held-repo")
	require.NoError(t, err)
	job, _ := createCompletedReview(t, db, repo.ID, "sync-now-held", "author", "subject", "prompt", "output")
	env.rejectCommitWrites("NEW.sha = 'sync-now-held'", "23514", "invalid commit")
	machineID, err := db.GetMachineID()
	require.NoError(t, err)
	require.NoError(t, env.Pool.RegisterMachine(t.Context(), machineID, "test"))
	worker := NewSyncWorker(db, config.SyncConfig{})
	for range maxJobSyncRefusals {
		_, err = worker.pushChangesWithStats(t.Context(), env.Pool, &pushCursor{})
		require.NoError(t, err)
	}
	_, err = env.Pool.pool.Exec(t.Context(), `DROP TRIGGER reject_commit_write ON roborev.commits`)
	require.NoError(t, err)
	worker = startSyncWorkerNoSync(t, db, env.pgURL, "test", "1h")
	before, err := db.HeldSyncItems(t.Context(), machineID)
	require.NoError(t, err)
	require.Len(t, before, 1)
	require.True(t, before[0].Exhausted)
	_, err = worker.SyncNow()
	require.NoError(t, err)
	held, err := db.HeldSyncItems(t.Context(), machineID)
	require.NoError(t, err)
	assert.Empty(t, held)
	var count int
	require.NoError(t, env.Pool.pool.QueryRow(t.Context(), `SELECT count(*) FROM roborev.review_jobs WHERE uuid = $1`, job.UUID).Scan(&count))
	assert.Equal(t, 1, count)
}

func TestIntegration_HeldComments(t *testing.T) { //nolint:paralleltest // owns its PostgreSQL schema
	env := newIntegrationEnv(t)
	nodeA := env.setupNode("comments-a", "comments-repo", "1h")
	nodeB := env.setupNode("comments-b", "comments-repo", "1h")
	job, _ := createCompletedReview(t, nodeA.DB, nodeA.Repo.ID, "abc1234567", "author", "subject", "prompt", "output")
	_, err := nodeA.Worker.SyncNow()
	require.NoError(t, err)
	for i := range syncBatchSize {
		body := fmt.Sprintf("comment %02d", i)
		if i == 4 {
			body = "bad\x00comment"
		}
		_, err := nodeA.DB.AddCommentToJob(job.ID, "user", body)
		require.NoError(t, err)
	}
	_, err = nodeA.Worker.SyncNow()
	require.NoError(t, err)
	machineID, err := nodeA.DB.GetMachineID()
	require.NoError(t, err)
	pending, err := nodeA.DB.GetCommentsToSync(machineID, 100)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	held, err := nodeA.DB.HeldSyncItems(t.Context(), machineID)
	require.NoError(t, err)
	require.Len(t, held, 1)
	assert.Equal(t, "comment", held[0].Kind)
	assert.Equal(t, "commit abc1234", held[0].Label)
	assert.Equal(t, 1, held[0].Attempts)
	assert.Contains(t, held[0].Reason, "invalid byte sequence")
	var refusedResponse string
	require.NoError(t, nodeA.DB.QueryRowContext(t.Context(), `SELECT response FROM responses WHERE id = ?`, pending[0].ID).Scan(&refusedResponse))
	assert.Equal(t, "bad\x00comment", refusedResponse, "a refusal must leave the original local comment intact")
	since := held[0].Since
	var pgCount int
	require.NoError(t, env.Pool.pool.QueryRow(t.Context(), `SELECT count(*) FROM roborev.responses`).Scan(&pgCount))
	assert.Equal(t, syncBatchSize-1, pgCount)
	var syncedCount int
	require.NoError(t, nodeA.DB.QueryRowContext(t.Context(), `SELECT count(*) FROM responses WHERE job_id = ? AND synced_at IS NOT NULL`, job.ID).Scan(&syncedCount))
	assert.Equal(t, syncBatchSize-1, syncedCount)
	_, err = nodeB.Worker.SyncNow()
	require.NoError(t, err)
	require.NoError(t, nodeB.DB.QueryRowContext(t.Context(), `SELECT count(*) FROM responses`).Scan(&pgCount))
	assert.Equal(t, syncBatchSize-1, pgCount)
	for range 2 {
		err = nodeA.Worker.syncPass(syncPassTimeout, &pushCursor{})
		require.NoError(t, err)
	}
	held, err = nodeA.DB.HeldSyncItems(t.Context(), machineID)
	require.NoError(t, err)
	require.Len(t, held, 1)
	assert.Equal(t, true, held[0].Exhausted)
	assert.Equal(t, 3, held[0].Attempts)
	assert.Equal(t, since, held[0].Since)
	uploadable, err := nodeA.DB.uploadableComments(machineID, 0, 0, math.MaxInt64, 100)
	require.NoError(t, err)
	assert.Empty(t, uploadable)
	_, err = nodeA.DB.ExecContext(t.Context(), `UPDATE responses SET response = 'fixed comment' WHERE id = ?`, pending[0].ID)
	require.NoError(t, err)
	_, err = nodeA.Worker.SyncNow()
	require.NoError(t, err)
	held, err = nodeA.DB.HeldSyncItems(t.Context(), machineID)
	require.NoError(t, err)
	assert.Empty(t, held)
	env.assertPgCount("responses", syncBatchSize)
	_, err = nodeB.Worker.SyncNow()
	require.NoError(t, err)
	require.NoError(t, nodeB.DB.QueryRowContext(t.Context(), `SELECT count(*) FROM responses`).Scan(&pgCount))
	assert.Equal(t, syncBatchSize, pgCount)
	assert.NotZero(t, since)
}

func TestIntegration_SyncNowContinuesPastRefusedCommentPage(t *testing.T) { //nolint:paralleltest // owns its PostgreSQL schema
	env := newIntegrationEnv(t)
	node := env.setupNode("comment-page", "comment-page-repo", "1h")
	job, _ := createCompletedReview(t, node.DB, node.Repo.ID, "comment-page", "author", "subject", "prompt", "output")
	_, err := node.Worker.SyncNow()
	require.NoError(t, err)
	for range syncBatchSize {
		_, err := node.DB.AddCommentToJob(job.ID, "user", "bad\x00comment")
		require.NoError(t, err)
	}
	_, err = node.DB.AddCommentToJob(job.ID, "user", "healthy after refused page")
	require.NoError(t, err)
	_, err = node.Worker.SyncNow()
	require.NoError(t, err)

	machineID, err := node.DB.GetMachineID()
	require.NoError(t, err)
	pending, err := node.DB.GetCommentsToSync(machineID, 100)
	require.NoError(t, err)
	require.Len(t, pending, syncBatchSize)
	held, err := node.DB.HeldSyncItems(t.Context(), machineID)
	require.NoError(t, err)
	assert.Len(t, held, syncBatchSize)
	var response string
	require.NoError(t, env.Pool.pool.QueryRow(t.Context(), `SELECT response FROM roborev.responses WHERE response = 'healthy after refused page'`).Scan(&response))
	assert.Equal(t, "healthy after refused page", response)
	var pgCount int
	require.NoError(t, env.Pool.pool.QueryRow(t.Context(), `SELECT count(*) FROM roborev.responses`).Scan(&pgCount))
	assert.Equal(t, 1, pgCount)
}

func TestIntegration_SyncNowUploadsCommentAfterLaterSyncedParent(t *testing.T) { //nolint:paralleltest // owns its PostgreSQL schema
	env := newIntegrationEnv(t)
	node := env.setupNode("comment-parent-order", "comment-parent-order-repo", "1h")
	firstJob, _ := createCompletedReview(t, node.DB, node.Repo.ID, "comment-parent-first", "author", "subject", "prompt", "output")
	_, err := node.Worker.SyncNow()
	require.NoError(t, err)

	var laterJob *ReviewJob
	for i := range syncBatchSize + 1 {
		laterJob, _ = createCompletedReview(t, node.DB, node.Repo.ID, fmt.Sprintf("comment-parent-%02d", i), "author", "subject", "prompt", "output")
	}
	lateParentComment, err := node.DB.AddCommentToJob(laterJob.ID, "user", "comment on later parent")
	require.NoError(t, err)
	firstParentComment, err := node.DB.AddCommentToJob(firstJob.ID, "user", "comment on synced parent")
	require.NoError(t, err)
	assert.Less(t, lateParentComment.ID, firstParentComment.ID)

	_, err = node.Worker.SyncNow()
	require.NoError(t, err)
	var count int
	require.NoError(t, env.Pool.pool.QueryRow(t.Context(), `SELECT count(*) FROM roborev.responses WHERE response IN ('comment on later parent', 'comment on synced parent')`).Scan(&count))
	assert.Equal(t, 2, count, "advancing past a comment on an already-synced parent must not skip an earlier comment when its parent uploads later")
}

func TestIntegration_HeldCommentsIgnoreOutage(t *testing.T) { //nolint:paralleltest // owns its PostgreSQL schema
	env := newIntegrationEnv(t)
	db := env.openDB("comments-outage.db")
	repo, err := db.GetOrCreateRepo("/test/repo", "comments-outage")
	require.NoError(t, err)
	job, _ := createCompletedReview(t, db, repo.ID, "outage", "author", "subject", "prompt", "output")
	machineID, err := db.GetMachineID()
	require.NoError(t, err)
	require.NoError(t, env.Pool.RegisterMachine(t.Context(), machineID, "test"))
	worker := NewSyncWorker(db, config.SyncConfig{})
	_, err = worker.pushChangesWithStats(t.Context(), env.Pool, &pushCursor{})
	require.NoError(t, err)
	_, err = db.AddCommentToJob(job.ID, "user", "comment")
	require.NoError(t, err)
	env.Pool.pool.Close()
	_, err = worker.pushChangesWithStats(t.Context(), env.Pool, &pushCursor{})
	require.NoError(t, err)
	assert.Error(t, worker.passError)
	held, err := db.HeldSyncItems(t.Context(), machineID)
	require.NoError(t, err)
	assert.Empty(t, held)
	pending, err := db.GetCommentsToSync(machineID, 10)
	require.NoError(t, err)
	assert.Len(t, pending, 1)
}
