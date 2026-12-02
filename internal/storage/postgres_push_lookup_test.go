//go:build postgres

package storage

import (
	"context"
	"fmt"
	"path/filepath"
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
	since := held[0].Since
	var syncedCount int
	require.NoError(t, nodeA.DB.QueryRowContext(t.Context(), `SELECT count(*) FROM responses WHERE job_id = ? AND synced_at IS NOT NULL`, job.ID).Scan(&syncedCount))
	assert.Equal(t, syncBatchSize-1, syncedCount)
	nodeB := env.setupNode("comments-b", "comments-repo", "1h")
	_, err = nodeB.Worker.SyncNow()
	require.NoError(t, err)
	var peerCount int
	require.NoError(t, nodeB.DB.QueryRowContext(t.Context(), `
		SELECT count(*) FROM responses r JOIN review_jobs j ON j.id = r.job_id WHERE j.uuid = ?
	`, job.UUID).Scan(&peerCount))
	assert.Equal(t, syncBatchSize-1, peerCount)
	for range 2 {
		err = nodeA.Worker.syncPass(syncPassTimeout, &pushCursor{})
		require.NoError(t, err)
	}
	held, err = nodeA.DB.HeldSyncItems(t.Context(), machineID)
	require.NoError(t, err)
	require.Len(t, held, 1)
	assert.True(t, held[0].Exhausted)
	assert.Equal(t, 3, held[0].Attempts)
	assert.Equal(t, since, held[0].Since)
	uploadable, err := nodeA.DB.uploadableComments(machineID, 0, 100)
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

	var response string
	require.NoError(t, env.Pool.pool.QueryRow(t.Context(), `SELECT response FROM roborev.responses WHERE response = 'healthy after refused page'`).Scan(&response))
	assert.Equal(t, "healthy after refused page", response)
}

func TestIntegration_SyncNowUploadsCommentAfterLaterSyncedParent(t *testing.T) { //nolint:paralleltest // owns its PostgreSQL schema
	for _, alreadySyncedComments := range []int{1, syncBatchSize} {
		t.Run(fmt.Sprintf("page size %d", alreadySyncedComments), func(t *testing.T) {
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
			var firstSyncedCommentID int64
			for i := range alreadySyncedComments {
				comment, err := node.DB.AddCommentToJob(firstJob.ID, "user", fmt.Sprintf("comment on synced parent %02d", i))
				require.NoError(t, err)
				if i == 0 {
					firstSyncedCommentID = comment.ID
				}
			}
			assert.Less(t, lateParentComment.ID, firstSyncedCommentID)

			_, err = node.Worker.SyncNow()
			require.NoError(t, err)
			var count int
			require.NoError(t, env.Pool.pool.QueryRow(t.Context(), `SELECT count(*) FROM roborev.responses
				WHERE response = 'comment on later parent' OR response LIKE 'comment on synced parent %'`).Scan(&count))
			assert.Equal(t, alreadySyncedComments+1, count,
				"advancing past a comment on an already-synced parent must not skip an earlier comment when its parent uploads later")
		})
	}
}

func TestIntegration_SyncReplaysPastRefusedCommentPage(t *testing.T) { //nolint:paralleltest // owns its PostgreSQL schema
	for _, mode := range []string{"sync now", "background pass"} {
		t.Run(mode, func(t *testing.T) {
			env := newIntegrationEnv(t)
			db := env.openDB("comment-replay-" + strings.ReplaceAll(mode, " ", "-") + ".db")
			repo, err := db.GetOrCreateRepo(filepath.Join(env.TmpDir, "comment-replay-repo"), "comment-replay-repo")
			require.NoError(t, err)
			worker := NewSyncWorker(db, config.SyncConfig{})
			worker.pgPool = env.Pool
			worker.mu.Lock()
			worker.running = true
			worker.mu.Unlock()

			alreadySynced, _ := createCompletedReview(t, db, repo.ID, "comment-replay-parent", "author", "subject", "prompt", "output")
			require.NoError(t, worker.syncPass(syncPassTimeout, &pushCursor{}))
			for i := range syncBatchSize {
				_, err := db.AddCommentToJob(alreadySynced.ID, "user", fmt.Sprintf("healthy comment %02d", i))
				require.NoError(t, err)
			}
			for i := range syncBatchSize {
				_, err := db.AddCommentToJob(alreadySynced.ID, "user", fmt.Sprintf("refused comment %02d", i))
				require.NoError(t, err)
			}
			_, err = db.AddCommentToJob(alreadySynced.ID, "user", "healthy trailing comment")
			require.NoError(t, err)

			for i := range 2 * syncBatchSize {
				createCompletedReview(t, db, repo.ID, fmt.Sprintf("pending-job-%02d", i), "author", "subject", "prompt", "output")
			}
			_, err = env.Pool.pool.Exec(t.Context(), `
				CREATE FUNCTION roborev.reject_test_response() RETURNS trigger LANGUAGE plpgsql AS $$
				BEGIN
					IF NEW.response LIKE 'refused comment %' THEN
						RAISE EXCEPTION 'test response refused' USING ERRCODE = '23514';
					END IF;
					RETURN NEW;
				END $$;
				CREATE TRIGGER reject_test_response BEFORE INSERT ON roborev.responses
				FOR EACH ROW EXECUTE FUNCTION roborev.reject_test_response()`)
			require.NoError(t, err)
			t.Cleanup(func() {
				_, _ = env.Pool.pool.Exec(context.WithoutCancel(t.Context()), `
					DROP TRIGGER IF EXISTS reject_test_response ON roborev.responses;
					DROP FUNCTION IF EXISTS roborev.reject_test_response()`)
			})

			if mode == "sync now" {
				_, err = worker.SyncNow()
			} else {
				err = worker.syncPass(syncPassTimeout, &pushCursor{})
			}
			require.NoError(t, err)

			var healthyCount, refusedCount int
			require.NoError(t, env.Pool.pool.QueryRow(t.Context(), `
				SELECT count(*) FROM roborev.responses
				WHERE response LIKE 'healthy comment %' OR response = 'healthy trailing comment'`).Scan(&healthyCount))
			require.NoError(t, env.Pool.pool.QueryRow(t.Context(), `
				SELECT count(*) FROM roborev.responses WHERE response LIKE 'refused comment %'`).Scan(&refusedCount))
			assert.Equal(t, syncBatchSize+1, healthyCount, "a refused replay page must not hide the healthy comment after it")
			assert.Zero(t, refusedCount)
		})
	}
}

func TestIntegration_InitialSyncResumesInterruptedCommentReplay(t *testing.T) { //nolint:paralleltest // owns its PostgreSQL schema
	env := newIntegrationEnv(t)
	db := env.openDB("initial-comment-replay.db")
	repo, err := db.GetOrCreateRepo(filepath.Join(env.TmpDir, "initial-comment-replay-repo"), "initial-comment-replay-repo")
	require.NoError(t, err)
	worker := NewSyncWorker(db, config.SyncConfig{})
	worker.pgPool = env.Pool

	alreadySynced, _ := createCompletedReview(t, db, repo.ID, "initial-comment-parent", "author", "subject", "prompt", "output")
	require.NoError(t, worker.syncPass(syncPassTimeout, &pushCursor{}))
	var laterParent *ReviewJob
	for i := range syncBatchSize + 1 {
		laterParent, _ = createCompletedReview(t, db, repo.ID, fmt.Sprintf("initial-pending-job-%02d", i), "author", "subject", "prompt", "output")
	}
	laterComment, err := db.AddCommentToJob(laterParent.ID, "user", "comment on later parent")
	require.NoError(t, err)
	for i := range syncBatchSize {
		_, err := db.AddCommentToJob(alreadySynced.ID, "user", fmt.Sprintf("earlier comment %02d", i))
		require.NoError(t, err)
	}
	_, err = env.Pool.pool.Exec(t.Context(), `
		CREATE FUNCTION roborev.slow_late_response() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			IF NEW.response = 'comment on later parent' THEN PERFORM pg_sleep(2); END IF;
			RETURN NEW;
		END $$;
		CREATE TRIGGER slow_late_response BEFORE INSERT ON roborev.responses
		FOR EACH ROW EXECUTE FUNCTION roborev.slow_late_response()`)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = env.Pool.pool.Exec(context.WithoutCancel(t.Context()), `
			DROP TRIGGER IF EXISTS slow_late_response ON roborev.responses;
			DROP FUNCTION IF EXISTS roborev.slow_late_response()`)
	})

	cur := pushCursor{}
	firstBatch, err := worker.pushChangesWithStats(t.Context(), env.Pool, &cur)
	require.NoError(t, err)
	assert.Equal(t, syncBatchSize, firstBatch.Jobs)
	assert.Equal(t, syncBatchSize, firstBatch.Responses)
	assert.Greater(t, cur.commentID, laterComment.ID, "the first page must pass the comment before its parent uploads")
	attempts := 0
	connected := initialSync(t.Context(), &cur, func() error {
		attempts++
		// The PostgreSQL trigger stalls a response insert, which runs outside synctest.
		err := worker.syncPass(300*time.Millisecond, &cur) //nolint:kennlint // deadlinetest: PostgreSQL's stalled response insert runs outside synctest
		if attempts == 1 {
			require.ErrorIs(t, err, errSyncPassDeadline)
			assert.Zero(t, cur.commentID, "a newly interrupted replay restarts at its first response")
			assert.False(t, cur.commentReplayPending)
			assert.True(t, cur.commentReplayActive)
			var remoteLaterParent int
			require.NoError(t, env.Pool.pool.QueryRow(t.Context(), `
				SELECT count(*) FROM roborev.review_jobs WHERE uuid = $1`, laterParent.UUID).Scan(&remoteLaterParent))
			assert.Equal(t, 1, remoteLaterParent, "the parent must upload before its comment stalls")
			env.assertPgCount("responses", syncBatchSize)
		}
		return err
	}, func() error {
		if err := worker.pingPool(t.Context(), env.Pool); err != nil {
			return err
		}
		_, err := env.Pool.pool.Exec(t.Context(), `
			DROP TRIGGER slow_late_response ON roborev.responses;
			DROP FUNCTION roborev.slow_late_response()`)
		require.NoError(t, err)
		machineID, idErr := db.GetMachineID()
		require.NoError(t, idErr)
		eligible, queryErr := db.uploadableComments(machineID, cur.commentID, syncBatchSize)
		require.NoError(t, queryErr)
		require.Len(t, eligible, 1)
		assert.Equal(t, "comment on later parent", eligible[0].Response)
		return nil
	})
	require.True(t, connected)
	assert.Equal(t, 2, attempts)
	var delivered int
	require.NoError(t, env.Pool.pool.QueryRow(t.Context(), `
		SELECT count(*) FROM roborev.responses WHERE response = 'comment on later parent'`).Scan(&delivered))
	assert.Equal(t, 1, delivered, "the resumed initial sync must replay from the start of the interrupted range")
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
	require.Error(t, worker.passError)
	held, err := db.HeldSyncItems(t.Context(), machineID)
	require.NoError(t, err)
	assert.Empty(t, held)
	pending, err := db.GetCommentsToSync(machineID, 10)
	require.NoError(t, err)
	assert.Len(t, pending, 1)
}

func TestIntegration_HeldExperimentDefinitionKeepsOtherSyncMoving(t *testing.T) { //nolint:paralleltest // owns its PostgreSQL schema
	env := newIntegrationEnv(t)
	localDB := env.openDB("experiment-local.db")
	peerDB := env.openDB("experiment-peer.db")
	localMachine, err := localDB.GetMachineID()
	require.NoError(t, err)
	peerMachine, err := peerDB.GetMachineID()
	require.NoError(t, err)
	require.NoError(t, env.Pool.RegisterMachine(t.Context(), localMachine, "local"))
	require.NoError(t, env.Pool.RegisterMachine(t.Context(), peerMachine, "peer"))

	peerRepo, err := peerDB.GetOrCreateRepo("/test/experiment-peer", "experiment-peer-repo")
	require.NoError(t, err)
	peerJob, peerReview := createCompletedReview(t, peerDB, peerRepo.ID,
		"experiment-peer-sha", "author", "subject", "prompt", "peer output")
	peerComment, err := peerDB.AddCommentToJob(peerJob.ID, "peer", "peer comment")
	require.NoError(t, err)
	peerWorker := NewSyncWorker(peerDB, config.SyncConfig{})
	_, err = peerWorker.pushChangesWithStats(t.Context(), env.Pool, &pushCursor{})
	require.NoError(t, err)

	definition := SyncableExperimentDefinition{
		ExperimentID: "prompt-v2", DefinitionHash: "peer-hash",
		DefinitionJSON: `{"ratio":0.5}`, FirstSeenAt: time.Now().UTC(),
		// A restored backup can reuse the local machine ID even though the
		// conflicting definition came from another copy of that machine.
		SourceMachineID: localMachine,
	}
	require.NoError(t, env.Pool.UpsertExperimentDefinition(t.Context(), definition))
	peerAssignment := SyncableExperimentAssignment{
		ReviewUnitKind: ReviewUnitJob, ReviewUnitUUID: *peerJob.UUID,
		ExperimentID: definition.ExperimentID, Arm: "experiment",
		SubjectHash: "peer-subject", EffectiveConfigHash: "peer-config",
		EffectiveConfigJSON: `{"agent":"codex"}`, AssignedAt: time.Now().UTC(),
		SourceMachineID: peerMachine,
	}
	require.NoError(t, env.Pool.UpsertExperimentAssignment(t.Context(), peerAssignment))

	localRepo, err := localDB.GetOrCreateRepo("/test/experiment-local", "experiment-local-repo")
	require.NoError(t, err)
	localDefinition := definition
	localDefinition.DefinitionHash = "local-hash"
	localDefinition.SourceMachineID = localMachine
	require.NoError(t, localDB.UpsertPulledExperimentDefinition(t.Context(), localDefinition))
	var definitionSyncedAt string
	require.NoError(t, localDB.QueryRowContext(t.Context(),
		`SELECT synced_at FROM experiment_definitions WHERE experiment_id = ?`,
		localDefinition.ExperimentID).Scan(&definitionSyncedAt))
	localExperimentJob, err := localDB.EnqueueJob(EnqueueOpts{
		RepoID: localRepo.ID, GitRef: "experiment-local", Agent: "codex",
		Experiment: &ExperimentAssignmentInput{
			ExperimentID:   localDefinition.ExperimentID,
			DefinitionHash: localDefinition.DefinitionHash,
			DefinitionJSON: localDefinition.DefinitionJSON, Arm: "experiment",
			SubjectHash: "local-subject", EffectiveConfigHash: "local-config",
			EffectiveConfigJSON: `{"agent":"codex"}`,
		},
	})
	require.NoError(t, err)
	localJob, localReview := createCompletedReview(t, localDB, localRepo.ID,
		"experiment-unrelated-sha", "author", "subject", "prompt", "local output")
	localComment, err := localDB.AddCommentToJob(localJob.ID, "local", "local comment")
	require.NoError(t, err)
	worker := NewSyncWorker(localDB, config.SyncConfig{})

	_, err = worker.pushChangesWithStats(t.Context(), env.Pool, &pushCursor{})
	require.NoError(t, err)
	var syncedAtAfterPush string
	require.NoError(t, localDB.QueryRowContext(t.Context(),
		`SELECT synced_at FROM experiment_definitions WHERE experiment_id = ?`,
		localDefinition.ExperimentID).Scan(&syncedAtAfterPush))
	assert.Equal(t, definitionSyncedAt, syncedAtAfterPush)
	var count int
	require.NoError(t, env.Pool.pool.QueryRow(t.Context(),
		`SELECT count(*) FROM roborev.experiment_assignments WHERE review_unit_uuid = $1`,
		localExperimentJob.UUID).Scan(&count))
	assert.Zero(t, count, "a pending assignment must wait while its definition conflicts")

	_, err = worker.pullChangesWithStats(t.Context(), env.Pool)
	require.NoError(t, err)

	require.NoError(t, env.Pool.pool.QueryRow(t.Context(),
		`SELECT count(*) FROM roborev.review_jobs WHERE uuid = $1`, localJob.UUID).Scan(&count))
	assert.Equal(t, 1, count)
	require.NotNil(t, localReview.UUID)
	require.NoError(t, env.Pool.pool.QueryRow(t.Context(),
		`SELECT count(*) FROM roborev.reviews WHERE uuid = $1`, *localReview.UUID).Scan(&count))
	assert.Equal(t, 1, count)
	require.NotNil(t, localComment.UUID)
	require.NoError(t, env.Pool.pool.QueryRow(t.Context(),
		`SELECT count(*) FROM roborev.responses WHERE uuid = $1`, *localComment.UUID).Scan(&count))
	assert.Equal(t, 1, count)
	require.NoError(t, localDB.QueryRowContext(t.Context(),
		`SELECT count(*) FROM review_jobs WHERE uuid = ?`, peerJob.UUID).Scan(&count))
	assert.Equal(t, 1, count)
	require.NoError(t, localDB.QueryRowContext(t.Context(),
		`SELECT count(*) FROM reviews WHERE uuid = ?`, *peerReview.UUID).Scan(&count))
	assert.Equal(t, 1, count)
	require.NoError(t, localDB.QueryRowContext(t.Context(),
		`SELECT count(*) FROM responses WHERE uuid = ?`, peerComment.UUID).Scan(&count))
	assert.Equal(t, 1, count)

	var syncedAtAfterPull string
	require.NoError(t, localDB.QueryRowContext(t.Context(),
		`SELECT synced_at FROM experiment_definitions WHERE experiment_id = ?`,
		localDefinition.ExperimentID).Scan(&syncedAtAfterPull))
	assert.Equal(t, definitionSyncedAt, syncedAtAfterPull)
	require.NoError(t, localDB.QueryRowContext(t.Context(),
		`SELECT count(*) FROM experiment_assignments WHERE review_unit_uuid = ? AND synced_at IS NULL`,
		localExperimentJob.UUID).Scan(&count))
	assert.Equal(t, 1, count)
	require.NoError(t, env.Pool.pool.QueryRow(t.Context(),
		`SELECT count(*) FROM roborev.experiment_assignments WHERE review_unit_uuid = $1`,
		localExperimentJob.UUID).Scan(&count))
	assert.Zero(t, count)
	require.NoError(t, localDB.QueryRowContext(t.Context(),
		`SELECT count(*) FROM experiment_assignments WHERE review_unit_uuid = ?`,
		peerAssignment.ReviewUnitUUID).Scan(&count))
	assert.Zero(t, count)

	held, err := localDB.HeldSyncItems(t.Context(), localMachine)
	require.NoError(t, err)
	require.Len(t, held, 1)
	assert.Equal(t, "experiment", held[0].Kind)
	assert.Equal(t, "prompt-v2", held[0].Label)
	assert.Equal(t, ExperimentDefinitionConflictReason+"; local pending assignments: job "+
		fmt.Sprint(localExperimentJob.ID), held[0].Reason)
	assert.Zero(t, held[0].Attempts)
}

func TestIntegration_AssignmentAddedDuringPushWaitsForDefinitionValidation(t *testing.T) { //nolint:paralleltest // owns its PostgreSQL schema
	env := newIntegrationEnv(t)
	db := env.openDB("experiment-mid-sync.db")
	machineID, err := db.GetMachineID()
	require.NoError(t, err)
	require.NoError(t, env.Pool.RegisterMachine(t.Context(), machineID, "local"))
	localDefinition := SyncableExperimentDefinition{
		ExperimentID: "mid-sync", DefinitionHash: "local-hash",
		DefinitionJSON: `{}`, FirstSeenAt: time.Now().UTC(),
		SourceMachineID: machineID,
	}
	require.NoError(t, db.UpsertPulledExperimentDefinition(t.Context(), localDefinition))
	require.NoError(t, db.MarkExperimentDefinitionSynced(localDefinition.ExperimentID))
	remoteDefinition := localDefinition
	remoteDefinition.DefinitionHash = "remote-hash"
	require.NoError(t, env.Pool.UpsertExperimentDefinition(t.Context(), remoteDefinition))

	repo, err := db.GetOrCreateRepo("/test/experiment-mid-sync", "experiment-mid-sync")
	require.NoError(t, err)
	job, _ := createCompletedReview(t, db, repo.ID, "experiment-mid-sync-job", "author", "subject", "prompt", "output")

	_, err = env.Pool.pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE FUNCTION roborev.wait_for_mid_sync_job() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			IF NEW.uuid = '%s' THEN
				PERFORM pg_advisory_xact_lock(4731, 116);
			END IF;
			RETURN NEW;
		END $$;
		CREATE TRIGGER wait_for_mid_sync_job BEFORE INSERT ON roborev.review_jobs
		FOR EACH ROW EXECUTE FUNCTION roborev.wait_for_mid_sync_job()`, job.UUID))
	require.NoError(t, err)
	t.Cleanup(func() {
		_, cleanupErr := env.Pool.pool.Exec(context.WithoutCancel(t.Context()), `
			DROP TRIGGER IF EXISTS wait_for_mid_sync_job ON roborev.review_jobs;
			DROP FUNCTION IF EXISTS roborev.wait_for_mid_sync_job()`)
		require.NoError(t, cleanupErr)
	})

	lockConn, err := env.Pool.pool.Acquire(t.Context())
	require.NoError(t, err)
	defer lockConn.Release()
	lockTx, err := lockConn.Begin(t.Context())
	require.NoError(t, err)
	defer func() { _ = lockTx.Rollback(context.WithoutCancel(t.Context())) }()
	_, err = lockTx.Exec(t.Context(), `SELECT pg_advisory_xact_lock(4731, 116)`)
	require.NoError(t, err)

	worker := NewSyncWorker(db, config.SyncConfig{})
	done := make(chan error, 1)
	workerFinished := false
	defer func() {
		if !workerFinished {
			_ = lockTx.Rollback(context.WithoutCancel(t.Context()))
			<-done
		}
	}()
	go func() {
		_, syncErr := worker.pushChangesWithStats(t.Context(), env.Pool, &pushCursor{})
		done <- syncErr
	}()
	// The PostgreSQL trigger blocks a real sync write, which lets this test add
	// an assignment between the worker's snapshot and its later upload phase.
	require.Eventually(t, func() bool {
		var blocked bool
		queryErr := env.Pool.pool.QueryRow(t.Context(), `
			SELECT EXISTS (
				SELECT 1 FROM pg_stat_activity
				WHERE pid <> pg_backend_pid() AND datname = current_database()
				  AND wait_event_type = 'Lock' AND wait_event = 'advisory'
				  AND query ILIKE '%review_jobs%'
			)`).Scan(&blocked)
		return queryErr == nil && blocked
	}, 5*time.Second, 10*time.Millisecond, "sync job insert did not reach its PostgreSQL lock")

	assignment := &ExperimentAssignmentInput{
		ExperimentID: localDefinition.ExperimentID, DefinitionHash: localDefinition.DefinitionHash,
		DefinitionJSON: localDefinition.DefinitionJSON, Arm: "experiment", SubjectHash: "local-subject",
		EffectiveConfigHash: "local-config", EffectiveConfigJSON: `{"agent":"codex"}`,
	}
	require.NoError(t, insertExperimentAssignmentTx(t.Context(), db, ReviewUnitJob,
		*job.UUID, assignment, machineID, time.Now().UTC()))
	require.NoError(t, lockTx.Commit(t.Context()))
	var syncErr error
	// The sync is still finishing the PostgreSQL writes released by the lock.
	require.Eventually(t, func() bool {
		select {
		case syncErr = <-done:
			return true
		default:
			return false
		}
	}, 5*time.Second, 10*time.Millisecond, "sync did not finish after releasing its PostgreSQL lock")
	workerFinished = true
	require.NoError(t, syncErr)

	var count int
	require.NoError(t, env.Pool.pool.QueryRow(t.Context(), `
		SELECT count(*) FROM roborev.experiment_assignments WHERE review_unit_uuid = $1`,
		job.UUID.String()).Scan(&count))
	assert.Zero(t, count, "an assignment added after the snapshot must remain local")
	require.NoError(t, env.Pool.pool.QueryRow(t.Context(), `
		SELECT count(*) FROM roborev.review_jobs WHERE uuid = $1`, job.UUID.String()).Scan(&count))
	assert.Equal(t, 1, count, "the unrelated job should still upload")
	require.NoError(t, db.QueryRowContext(t.Context(), `
		SELECT count(*) FROM experiment_assignments WHERE review_unit_uuid = ? AND synced_at IS NULL`,
		job.UUID.String()).Scan(&count))
	assert.Equal(t, 1, count, "the later assignment must remain pending")

	_, err = worker.pushChangesWithStats(t.Context(), env.Pool, &pushCursor{})
	require.NoError(t, err)
	require.NoError(t, env.Pool.pool.QueryRow(t.Context(), `
		SELECT count(*) FROM roborev.experiment_assignments WHERE review_unit_uuid = $1`,
		job.UUID.String()).Scan(&count))
	assert.Zero(t, count, "a conflicting definition must never upload its assignment")
	held, err := db.HeldSyncItems(t.Context(), machineID)
	require.NoError(t, err)
	require.Len(t, held, 1)
	assert.Equal(t, "experiment", held[0].Kind)
	assert.Equal(t, localDefinition.ExperimentID, held[0].Label)
}

func TestIntegration_PullOnlyExperimentConflictIsHeld(t *testing.T) { //nolint:paralleltest // owns its PostgreSQL schema
	env := newIntegrationEnv(t)
	db := env.openDB("experiment-pull-only.db")
	machineID, err := db.GetMachineID()
	require.NoError(t, err)
	peerDB := env.openDB("experiment-pull-only-peer.db")
	peerMachine, err := peerDB.GetMachineID()
	require.NoError(t, err)
	require.NoError(t, env.Pool.RegisterMachine(t.Context(), machineID, "local"))
	require.NoError(t, env.Pool.RegisterMachine(t.Context(), peerMachine, "peer"))

	local := SyncableExperimentDefinition{
		ExperimentID: "pull-only", DefinitionHash: "local-hash",
		DefinitionJSON: `{}`, FirstSeenAt: time.Now().UTC(),
		// A restored copy can reuse the original source machine ID, which
		// makes the normal peer-definition filter hide this conflict.
		SourceMachineID: machineID,
	}
	require.NoError(t, db.UpsertPulledExperimentDefinition(t.Context(), local))
	remote := local
	remote.DefinitionHash = "peer-hash"
	remote.SourceMachineID = machineID
	require.NoError(t, env.Pool.UpsertExperimentDefinition(t.Context(), remote))
	assignment := SyncableExperimentAssignment{
		ReviewUnitKind: ReviewUnitJob, ReviewUnitUUID: testUUID("pull-only-job"),
		ExperimentID: remote.ExperimentID, Arm: "experiment", SubjectHash: "subject",
		EffectiveConfigHash: "config", EffectiveConfigJSON: `{}`,
		AssignedAt: time.Now().UTC(), SourceMachineID: peerMachine,
	}
	require.NoError(t, env.Pool.UpsertExperimentAssignment(t.Context(), assignment))

	worker := NewSyncWorker(db, config.SyncConfig{})
	_, err = worker.pullChangesWithStats(t.Context(), env.Pool)
	require.NoError(t, err)
	held, err := db.HeldSyncItems(t.Context(), machineID)
	require.NoError(t, err)
	require.Len(t, held, 1)
	assert.Equal(t, "experiment", held[0].Kind)
	assert.Equal(t, remote.ExperimentID, held[0].Label)
	var count int
	require.NoError(t, db.QueryRowContext(t.Context(),
		`SELECT count(*) FROM experiment_assignments WHERE review_unit_uuid = ?`, assignment.ReviewUnitUUID).Scan(&count))
	assert.Zero(t, count)
}

func TestIntegration_PullAssignmentChecksDefinitionAfterDefinitionRead(t *testing.T) { //nolint:paralleltest // owns its PostgreSQL schema
	env := newIntegrationEnv(t)
	db := env.openDB("experiment-assignment-race.db")
	machineID, err := db.GetMachineID()
	require.NoError(t, err)
	peerDB := env.openDB("experiment-assignment-race-peer.db")
	peerMachine, err := peerDB.GetMachineID()
	require.NoError(t, err)
	require.NoError(t, env.Pool.RegisterMachine(t.Context(), machineID, "local"))
	require.NoError(t, env.Pool.RegisterMachine(t.Context(), peerMachine, "peer"))

	local := SyncableExperimentDefinition{
		ExperimentID: "prompt-v2", DefinitionHash: "local-hash",
		DefinitionJSON: `{"ratio":0.2}`, FirstSeenAt: time.Now().UTC(),
		SourceMachineID: machineID,
	}
	require.NoError(t, db.UpsertPulledExperimentDefinition(t.Context(), local))

	definitions, err := env.Pool.PullExperimentDefinitions(t.Context())
	require.NoError(t, err)
	assert.Empty(t, definitions)
	remote := local
	remote.DefinitionHash = "peer-hash"
	remote.DefinitionJSON = `{"ratio":0.8}`
	remote.SourceMachineID = peerMachine
	require.NoError(t, env.Pool.UpsertExperimentDefinition(t.Context(), remote))
	assignment := SyncableExperimentAssignment{
		ReviewUnitKind: ReviewUnitJob, ReviewUnitUUID: testUUID("late-conflicting-assignment"),
		ExperimentID: remote.ExperimentID, Arm: "experiment", SubjectHash: "peer-subject",
		EffectiveConfigHash: "peer-config", EffectiveConfigJSON: `{"agent":"codex"}`,
		AssignedAt: time.Now().UTC(), SourceMachineID: peerMachine,
	}
	require.NoError(t, env.Pool.UpsertExperimentAssignment(t.Context(), assignment))

	page, _, err := env.Pool.PullExperimentAssignments(t.Context(), machineID, "", 100)
	require.NoError(t, err)
	require.Len(t, page, 1)
	assert.Equal(t, remote.ExperimentID, page[0].Definition.ExperimentID)
	assert.Equal(t, remote.DefinitionHash, page[0].Definition.DefinitionHash)
	assert.Equal(t, remote.DefinitionJSON, page[0].Definition.DefinitionJSON)
	assert.Equal(t, remote.SourceMachineID, page[0].Definition.SourceMachineID)
	worker := NewSyncWorker(db, config.SyncConfig{})
	require.NoError(t, worker.storePulledExperimentAssignment(t.Context(), page[0]))

	held, err := db.HeldSyncItems(t.Context(), machineID)
	require.NoError(t, err)
	require.Len(t, held, 1)
	assert.Equal(t, remote.ExperimentID, held[0].Label)
	var count int
	require.NoError(t, db.QueryRowContext(t.Context(),
		`SELECT count(*) FROM experiment_assignments WHERE review_unit_uuid = ?`, assignment.ReviewUnitUUID).Scan(&count))
	assert.Zero(t, count, "the peer assignment must stay off the conflicting local definition")
}
