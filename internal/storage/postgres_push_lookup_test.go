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
	bad, _ := createCompletedReview(t, db, repo.ID, "3f2a1c9e8d7b6a5f4e3d2c1b0a9f8e7d6c5b4a39", string([]byte{0xff}), "subject", "prompt", "output")
	bad2, _ := createCompletedReview(t, db, repo.ID, "4f2a1c9e8d7b6a5f4e3d2c1b0a9f8e7d6c5b4a39", "author", string([]byte{0xff}), "prompt", "output")
	good, _ := createCompletedReview(t, db, repo.ID, "good", "author", "subject", "prompt", "output")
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
	assert.Contains(t, held[0].Reason, "UTF8")
	pending, err := db.GetJobsToSync(machineID, 10)
	require.NoError(t, err)
	require.Len(t, pending, 2)
	assert.NotEqual(t, good.ID, pending[0].ID)
	first, second := held[0].Since, held[1].Since
	_, err = worker.pushChangesWithStats(t.Context(), env.Pool, &pushCursor{})
	require.NoError(t, err)
	reopened, err := Open(filepath.Join(env.TmpDir, "held.db"))
	require.NoError(t, err)
	defer reopened.Close()
	held, err = reopened.HeldSyncItems(t.Context(), machineID)
	require.NoError(t, err)
	require.Len(t, held, 2)
	assert.Equal(t, first, held[0].Since)
	assert.Equal(t, second, held[1].Since)
	_, err = db.ExecContext(t.Context(), `UPDATE commits SET author = 'author' WHERE sha = ?`, "3f2a1c9e8d7b6a5f4e3d2c1b0a9f8e7d6c5b4a39")
	require.NoError(t, err)
	_, err = worker.pushChangesWithStats(t.Context(), env.Pool, &pushCursor{})
	require.NoError(t, err)
	held, err = db.HeldSyncItems(t.Context(), machineID)
	require.NoError(t, err)
	require.Len(t, held, 1)
	assert.Equal(t, bad2.ID, held[0].ID)
	assert.Equal(t, second, held[0].Since)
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
	good, _ := createCompletedReview(t, db, repo.ID, "good", "author", "subject", "prompt", "output")
	machineID, err := db.GetMachineID()
	require.NoError(t, err)
	require.NoError(t, env.Pool.RegisterMachine(t.Context(), machineID, "test"))
	_, err = env.Pool.pool.Exec(t.Context(), `CREATE FUNCTION roborev.reject_held_job() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF NEW.uuid = '`+bad.UUID.String()+`' THEN RAISE EXCEPTION 'invalid job' USING ERRCODE = '23514'; END IF; RETURN NEW; END $$; CREATE TRIGGER reject_held_job BEFORE INSERT ON roborev.review_jobs FOR EACH ROW EXECUTE FUNCTION roborev.reject_held_job()`)
	require.NoError(t, err)
	worker := NewSyncWorker(db, config.SyncConfig{})
	_, err = worker.pushChangesWithStats(t.Context(), env.Pool, &pushCursor{})
	require.NoError(t, err)
	held, err := db.HeldSyncItems(t.Context(), machineID)
	require.NoError(t, err)
	require.Len(t, held, 1)
	assert.Equal(t, bad.ID, held[0].ID)
	assert.Contains(t, held[0].Reason, "invalid job")
	since := held[0].Since
	_, err = worker.pushChangesWithStats(t.Context(), env.Pool, &pushCursor{})
	require.NoError(t, err)
	held, err = db.HeldSyncItems(t.Context(), machineID)
	require.NoError(t, err)
	require.Len(t, held, 1)
	assert.Equal(t, since, held[0].Since)
	pending, err := db.GetJobsToSync(machineID, 10)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	assert.NotEqual(t, good.ID, pending[0].ID)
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

	for range 4 {
		_, err := worker.SyncNow()
		require.NoError(t, err)
	}

	var count int
	require.NoError(t, env.Pool.pool.QueryRow(t.Context(), `
		SELECT count(*) FROM roborev.review_jobs WHERE uuid = $1
	`, healthy.UUID).Scan(&count))
	assert.Equal(t, 1, count, "the healthy job after the refused batch must upload during manual sync")
}

func TestIntegration_HeldJobsFollowSyncTarget(t *testing.T) { //nolint:paralleltest // owns its PostgreSQL schema
	for _, changed := range []bool{false, true} {
		t.Run(fmt.Sprint(changed), func(t *testing.T) {
			env := newIntegrationEnv(t)
			db := env.openDB("target.db")
			repo, err := db.GetOrCreateRepo("/test/repo", "target-repo")
			require.NoError(t, err)
			job, _ := createCompletedReview(t, db, repo.ID, "abc", "author", "subject", "prompt", "output")
			machineID, err := db.GetMachineID()
			require.NoError(t, err)
			jobs, err := db.GetJobsToSync(machineID, 100)
			require.NoError(t, err)
			require.Len(t, jobs, 1)
			err = db.HoldJob(t.Context(), NewJobSyncMark(jobs[0]), "invalid job")
			require.NoError(t, err)
			target, err := env.Pool.GetDatabaseID(t.Context())
			require.NoError(t, err)
			targetID := target.String()
			if changed {
				targetID = "different-target"
			}
			require.NoError(t, db.SetSyncState(SyncStateSyncTargetID, targetID))
			worker := NewSyncWorker(db, config.SyncConfig{PostgresURL: env.pgURL, MachineName: "test"})
			_, err = worker.connect(5 * time.Second)
			require.NoError(t, err)
			t.Cleanup(worker.pgPool.Close)
			held, err := db.HeldSyncItems(t.Context(), machineID)
			require.NoError(t, err)
			if changed {
				assert.Empty(t, held)
			} else {
				require.Len(t, held, 1)
				assert.Equal(t, job.ID, held[0].ID)
			}
		})
	}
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
			author := "author"
			if location == "commit" {
				author = string([]byte{0xff})
			}
			job, _ := createCompletedReview(t, db, repo.ID, "held-write", author, "subject", "prompt", "output")
			machineID, err := db.GetMachineID()
			require.NoError(t, err)
			require.NoError(t, env.Pool.RegisterMachine(t.Context(), machineID, "test"))
			if location == "job" {
				_, err = env.Pool.pool.Exec(t.Context(), `CREATE FUNCTION roborev.reject_job_write() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'invalid job' USING ERRCODE = '23514'; END $$; CREATE TRIGGER reject_job_write BEFORE INSERT ON roborev.review_jobs FOR EACH ROW EXECUTE FUNCTION roborev.reject_job_write()`)
				require.NoError(t, err)
				t.Cleanup(func() {
					_, cleanupErr := env.Pool.pool.Exec(context.WithoutCancel(t.Context()), `DROP TRIGGER IF EXISTS reject_job_write ON roborev.review_jobs`)
					require.NoError(t, cleanupErr)
				})
			}
			_, err = db.ExecContext(t.Context(), `CREATE TRIGGER reject_hold BEFORE INSERT ON sync_state WHEN NEW.key LIKE 'held:job:%' BEGIN SELECT RAISE(FAIL, 'hold write failed'); END`)
			require.NoError(t, err)
			worker := NewSyncWorker(db, config.SyncConfig{})
			_, err = worker.pushChangesWithStats(t.Context(), env.Pool, &pushCursor{})
			require.ErrorContains(t, err, "hold write failed")
			pending, err := db.GetJobsToSync(machineID, 10)
			require.NoError(t, err)
			require.Len(t, pending, 1)
			assert.Equal(t, job.ID, pending[0].ID)
		})
	}
}

func TestIntegration_HeldJobsStopRetrying(t *testing.T) { //nolint:paralleltest // owns its PostgreSQL schema
	env := newIntegrationEnv(t)
	db := env.openDB("retry-limit.db")
	repo, err := db.GetOrCreateRepo("/test/repo", "retry-limit-repo")
	require.NoError(t, err)
	for i := range syncBatchSize + 1 {
		createCompletedReview(t, db, repo.ID, fmt.Sprintf("bad-%d", i), string([]byte{0xff}), "subject", "prompt", "output")
	}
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
	reopened, err := Open(filepath.Join(env.TmpDir, "retry-limit.db"))
	require.NoError(t, err)
	defer reopened.Close()
	heldAfterRestart, err := reopened.HeldSyncItems(t.Context(), machineID)
	require.NoError(t, err)
	require.Len(t, heldAfterRestart, syncBatchSize+1)
	assert.Equal(t, maxJobSyncRefusals, heldAfterRestart[0].Attempts)
	assert.True(t, heldAfterRestart[0].Exhausted)
	assert.Contains(t, heldAfterRestart[0].Reason, "UTF8")
	good, _ := createCompletedReview(t, db, repo.ID, "good-after-exhausted", "author", "subject", "prompt", "output")
	_, err = worker.pushChangesWithStats(t.Context(), env.Pool, &pushCursor{})
	require.NoError(t, err)
	pending, err := db.GetJobsToSync(machineID, 100)
	require.NoError(t, err)
	require.Len(t, pending, syncBatchSize+1)
	for _, item := range pending {
		assert.NotEqual(t, good.ID, item.ID)
	}
	held, err := db.HeldSyncItems(t.Context(), machineID)
	require.NoError(t, err)
	require.Len(t, held, syncBatchSize+1)
	assert.Equal(t, maxJobSyncRefusals, held[0].Attempts)
	require.NoError(t, db.ReenqueueJob(pending[0].ID, ReenqueueOpts{}))
	held, err = db.HeldSyncItems(t.Context(), machineID)
	require.NoError(t, err)
	assert.Len(t, held, syncBatchSize)
	require.NoError(t, db.ClearAllSyncedAt())
	available, err := db.uploadableJobs(machineID, 0, 100)
	require.NoError(t, err)
	assert.Len(t, available, syncBatchSize+1)
	held, err = db.HeldSyncItems(t.Context(), machineID)
	require.NoError(t, err)
	assert.Empty(t, held)
}

func TestIntegration_HeldJobManualRecovery(t *testing.T) { //nolint:paralleltest // owns its PostgreSQL schema
	env := newIntegrationEnv(t)
	db := env.openDB("manual-recovery.db")
	repo, err := db.GetOrCreateRepo("/test/repo", "manual-recovery-repo")
	require.NoError(t, err)
	job, review := createCompletedReview(t, db, repo.ID, "held-recovery", string([]byte{0xff}), "subject", "prompt", "output")
	machineID, err := db.GetMachineID()
	require.NoError(t, err)
	require.NoError(t, env.Pool.RegisterMachine(t.Context(), machineID, "test"))
	worker := NewSyncWorker(db, config.SyncConfig{})
	for range maxJobSyncRefusals {
		_, err = worker.pushChangesWithStats(t.Context(), env.Pool, &pushCursor{})
		require.NoError(t, err)
	}
	before, err := db.HeldSyncItems(t.Context(), machineID)
	require.NoError(t, err)
	require.Len(t, before, 1)
	require.True(t, before[0].Exhausted)
	// A manual retry without repair keeps the first failure time.
	require.NoError(t, db.ResetExhaustedJobHolds(t.Context()))
	_, err = worker.pushChangesWithStats(t.Context(), env.Pool, &pushCursor{})
	require.NoError(t, err)
	held, err := db.HeldSyncItems(t.Context(), machineID)
	require.NoError(t, err)
	require.Len(t, held, 1)
	assert.Equal(t, 1, held[0].Attempts)
	assert.False(t, held[0].Exhausted)
	assert.Equal(t, before[0].Since, held[0].Since)
	for range maxJobSyncRefusals - 1 {
		_, err = worker.pushChangesWithStats(t.Context(), env.Pool, &pushCursor{})
		require.NoError(t, err)
	}
	_, err = db.ExecContext(t.Context(), `UPDATE commits SET author = 'author' WHERE sha = ?`, "held-recovery")
	require.NoError(t, err)
	_, err = worker.pushChangesWithStats(t.Context(), env.Pool, &pushCursor{})
	require.NoError(t, err)
	held, err = db.HeldSyncItems(t.Context(), machineID)
	require.NoError(t, err)
	require.Len(t, held, 1)
	require.True(t, held[0].Exhausted)
	require.NoError(t, db.ResetExhaustedJobHolds(t.Context()))
	_, err = worker.pushChangesWithStats(t.Context(), env.Pool, &pushCursor{})
	require.NoError(t, err)
	held, err = db.HeldSyncItems(t.Context(), machineID)
	require.NoError(t, err)
	assert.Empty(t, held)
	pending, err := db.GetJobsToSync(machineID, 100)
	require.NoError(t, err)
	assert.Empty(t, pending)
	var count int
	require.NoError(t, env.Pool.pool.QueryRow(t.Context(), `SELECT count(*) FROM roborev.review_jobs WHERE uuid = $1`, job.UUID).Scan(&count))
	assert.Equal(t, 1, count)
	after, err := db.GetReviewByJobID(job.ID)
	require.NoError(t, err)
	assert.Equal(t, review.ID, after.ID)
	assert.Equal(t, review.Output, after.Output)
}

func TestIntegration_SyncNowRetriesHeldJob(t *testing.T) { //nolint:paralleltest // owns its PostgreSQL schema
	env := newIntegrationEnv(t)
	db := env.openDB("sync-now-held.db")
	repo, err := db.GetOrCreateRepo("/test/repo", "sync-now-held-repo")
	require.NoError(t, err)
	job, review := createCompletedReview(t, db, repo.ID, "sync-now-held", string([]byte{0xff}), "subject", "prompt", "output")
	machineID, err := db.GetMachineID()
	require.NoError(t, err)
	require.NoError(t, env.Pool.RegisterMachine(t.Context(), machineID, "test"))
	worker := NewSyncWorker(db, config.SyncConfig{})
	for range maxJobSyncRefusals {
		_, err = worker.pushChangesWithStats(t.Context(), env.Pool, &pushCursor{})
		require.NoError(t, err)
	}
	_, err = db.ExecContext(t.Context(), `UPDATE commits SET author = 'author' WHERE sha = ?`, "sync-now-held")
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
	after, err := db.GetReviewByJobID(job.ID)
	require.NoError(t, err)
	assert.Equal(t, review.ID, after.ID)
	assert.Equal(t, review.Output, after.Output)
}
