package storage

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json/jsontext"
	"fmt"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"modernc.org/sqlite"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/pkg/structuredreview"
)

//nolint:paralleltest // Mutates package-level repoIdentityGitTimeout and getRemoteURLContextFn hooks.
func TestBackfillRepoIdentitiesContextSkipsTimedOutRemote(t *testing.T) {
	assert := assert.New(t)
	db := openTestDB(t)
	t.Cleanup(func() { require.NoError(t, db.Close()) })

	stalledDir := filepath.Join(t.TempDir(), "stalled-repo")
	okDir := filepath.Join(t.TempDir(), "ok-repo")
	stalledRepo, err := db.GetOrCreateRepo(stalledDir)
	require.NoError(t, err)
	okRepo, err := db.GetOrCreateRepo(okDir)
	require.NoError(t, err)
	h := &syncTestHelper{t: t, db: db}
	h.clearRepoIdentity(stalledRepo.ID)
	h.clearRepoIdentity(okRepo.ID)

	origTimeout := repoIdentityGitTimeout
	origRemote := getRemoteURLContextFn
	t.Cleanup(func() {
		repoIdentityGitTimeout = origTimeout
		getRemoteURLContextFn = origRemote
	})

	synctest.Test(t, func(t *testing.T) {
		repoIdentityGitTimeout = 2 * time.Second
		getRemoteURLContextFn = func(ctx context.Context, repoPath, _ string) string {
			if filepath.ToSlash(repoPath) == filepath.ToSlash(stalledDir) {
				<-ctx.Done()
				return ""
			}
			return "https://example.com/team/ok-repo.git"
		}

		count, err := db.BackfillRepoIdentitiesContext(t.Context())
		require.NoError(t, err)
		assert.Equal(1, count)
	})

	var stalledIdentity sql.NullString
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT identity FROM repos WHERE id = ?`, stalledRepo.ID).Scan(&stalledIdentity))
	assert.Empty(stalledIdentity.String, "timed-out git remote must not persist a fallback local:// identity")

	var okIdentity string
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT identity FROM repos WHERE id = ?`, okRepo.ID).Scan(&okIdentity))
	assert.Equal("https://example.com/team/ok-repo.git", okIdentity)
}

//nolint:paralleltest // Mutates package-level getRemoteURLContextFn hook.
func TestSyncWorkerStartRunsBackfillsAsynchronously(t *testing.T) {
	assert := assert.New(t)
	h := newSyncTestHelper(t)

	job := h.createPendingJob("abc123")
	h.clearSourceMachineID(job.ID)
	h.clearRepoIdentity(job.RepoID)

	remoteEntered := make(chan struct{})
	releaseRemote := make(chan struct{})
	origRemote := getRemoteURLContextFn
	getRemoteURLContextFn = func(ctx context.Context, _, _ string) string {
		select {
		case <-remoteEntered:
		default:
			close(remoteEntered)
		}
		select {
		case <-releaseRemote:
			return "https://example.com/team/async-repo.git"
		case <-ctx.Done():
			return ""
		}
	}
	t.Cleanup(func() { getRemoteURLContextFn = origRemote })

	cfg := config.SyncConfig{
		Enabled:        true,
		Interval:       "1h",
		ConnectTimeout: "1s",
	}
	worker := NewSyncWorker(h.db, cfg)
	require.NoError(t, worker.Start())
	t.Cleanup(worker.Stop)

	// Start must return immediately without waiting for the git remote lookup.
	entered := false
	select {
	case <-remoteEntered:
		entered = true
	case <-time.After(5 * time.Second):
	}
	require.True(t, entered, "sync worker did not enter background repo identity backfill")

	close(releaseRemote)

	// Wall-clock wait: background backfill writes to SQLite.
	require.Eventually(t, func() bool {
		var identity sql.NullString
		err := h.db.QueryRowContext(t.Context(), `SELECT identity FROM repos WHERE id = ?`, job.RepoID).Scan(&identity)
		return err == nil && identity.String == "https://example.com/team/async-repo.git"
	}, 5*time.Second, time.Millisecond)

	machineID, err := h.db.GetMachineID()
	require.NoError(t, err)
	var sourceMachineID uuid.UUID
	require.NoError(t, h.db.QueryRowContext(t.Context(), `SELECT source_machine_id FROM review_jobs WHERE id = ?`, job.ID).Scan(&sourceMachineID))
	assert.Equal(machineID, sourceMachineID)
}

func TestOpenWithDeferMaintenanceDefersPostSchemaBackfills(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)

	path := filepath.Join(t.TempDir(), "reviews.db")
	db, err := Open(path)
	require.NoError(t, err)

	repo := createRepo(t, db, t.TempDir())
	// Reset historical migration marker and seed a legacy prose review plus a
	// structured review missing verdict_bool.
	_, err = db.ExecContext(t.Context(), `DELETE FROM sync_state WHERE key = ?`, SyncStateHistoricalReviewsMigrated)
	require.NoError(t, err)
	fixture := seedLegacyMarkdownReview(t, db, repo.ID, "deferred", legacyNoIssuesMarkdown, nil, false)
	verdictJob, err := db.EnqueueJob(EnqueueOpts{RepoID: repo.ID, GitRef: "deferred-verdict", Agent: "test"})
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `UPDATE review_jobs SET status = 'done' WHERE id = ?`, verdictJob.ID)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `
		INSERT INTO reviews (job_id, agent, output, structured_output, verdict_bool, uuid)
		VALUES (?, 'test', '', '{"schema_version":4,"summary":"Clean.","verdict":"pass","findings":[]}', NULL, ?)
	`, verdictJob.ID, testUUID("deferred-verdict-review"))
	require.NoError(t, err)
	require.NoError(t, db.Close())

	deferred, err := OpenWithOptions(path, OpenOptions{DeferMaintenance: true})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, deferred.Close()) })

	// Post-schema backfills must not have run during Open.
	state, err := deferred.GetSyncState(SyncStateHistoricalReviewsMigrated)
	require.NoError(t, err)
	assert.Empty(state)
	assert.Empty(readStoredReview(t, deferred, fixture.jobID).document)
	var verdictBefore sql.NullInt64
	require.NoError(t, deferred.QueryRowContext(t.Context(), `SELECT verdict_bool FROM reviews WHERE job_id = ?`, verdictJob.ID).Scan(&verdictBefore))
	assert.False(verdictBefore.Valid)

	// Running startup maintenance completes historical review conversion and
	// verdict backfills.
	require.NoError(t, deferred.RunStartupMaintenance(t.Context()))
	state, err = deferred.GetSyncState(SyncStateHistoricalReviewsMigrated)
	require.NoError(t, err)
	assert.Equal("done", state)
	assert.NotEmpty(readStoredReview(t, deferred, fixture.jobID).document)
	var verdictAfter sql.NullInt64
	require.NoError(t, deferred.QueryRowContext(t.Context(), `SELECT verdict_bool FROM reviews WHERE job_id = ?`, verdictJob.ID).Scan(&verdictAfter))
	require.True(t, verdictAfter.Valid)
	assert.Equal(int64(1), verdictAfter.Int64)
}

func TestIsWideAutoDesignDedupRefIndexDef(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)

	wide := `CREATE UNIQUE INDEX idx_review_jobs_auto_design_dedup_ref ON roborev.review_jobs USING btree (repo_id, git_ref, review_type) WHERE (source = 'auto_design'::text)`
	narrow := `CREATE UNIQUE INDEX idx_review_jobs_auto_design_dedup_ref ON roborev.review_jobs USING btree (repo_id, git_ref, review_type) WHERE ((source = 'auto_design'::text) AND (commit_id IS NULL))`
	nonUnique := `CREATE INDEX idx_review_jobs_auto_design_dedup_ref ON roborev.review_jobs USING btree (repo_id, git_ref, review_type) WHERE (source = 'auto_design'::text)`

	assert.True(isWideAutoDesignDedupRefIndexDef(wide))
	assert.False(isWideAutoDesignDedupRefIndexDef(narrow))
	assert.False(isWideAutoDesignDedupRefIndexDef(nonUnique))
	assert.False(isWideAutoDesignDedupRefIndexDef(""))
}

func TestRunStartupMaintenanceCancelsResumesAndAvoids409Window(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	ctx := t.Context()

	path := filepath.Join(t.TempDir(), "reviews.db")
	db, err := Open(path)
	require.NoError(t, err)

	repo := createRepo(t, db, t.TempDir())
	_, err = db.ExecContext(ctx, `DELETE FROM sync_state WHERE key = ?`, SyncStateHistoricalReviewsMigrated)
	require.NoError(t, err)

	// Seed more than one batch (100 rows) of unconvertible prose reviews so
	// migration spans multiple transactions.
	const totalLegacy = legacyReviewBatchSize + 25
	seededJobIDs := make([]int64, 0, totalLegacy)
	failVerdict := 0
	for i := range totalLegacy {
		var verdict *int
		if i == 0 {
			verdict = &failVerdict
		}
		fixture := seedLegacyMarkdownReview(
			t, db, repo.ID, fmt.Sprintf("legacy-%03d", i),
			fmt.Sprintf("Unstructured finding %d without severity or fix.", i),
			verdict, false,
		)
		seededJobIDs = append(seededJobIDs, fixture.jobID)
	}
	require.NoError(t, db.Close())

	deferred, err := OpenWithOptions(path, OpenOptions{DeferMaintenance: true})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, deferred.Close()) })

	// Before the first conversion batch runs, readers must load prose-only
	// historical reviews while preserving original text and recorded verdict.
	beforeFirstBatch, err := deferred.GetReviewByJobID(seededJobIDs[0])
	require.NoError(t, err)
	assert.Contains(beforeFirstBatch.Output, "Unstructured finding 0")
	assert.Equal(VerdictFail, beforeFirstBatch.Verdict())
	assert.NotNil(beforeFirstBatch.StructuredOutput)

	// Run one batch directly to simulate in-progress deferred maintenance.
	machineID, err := deferred.GetMachineID()
	require.NoError(t, err)
	require.NoError(t, deferred.ensureLegacyReviewsTable(ctx))
	_, scanned, err := deferred.migrateLegacyReviewsBatch(ctx, 0, machineID, true)
	require.NoError(t, err)
	assert.Equal(legacyReviewBatchSize, scanned)

	// Reviews archived in batch 1 and unconverted reviews awaiting batch 2 must
	// both remain readable via GetReviewByJobID while batch 1 is recorded as
	// unresolved in legacy_reviews.
	firstReview, err := deferred.GetReviewByJobID(seededJobIDs[0])
	require.NoError(t, err)
	assert.Contains(firstReview.Output, "Unstructured finding 0")
	assert.Equal(VerdictFail, firstReview.Verdict())
	pendingBatch2Review, err := deferred.GetReviewByJobID(seededJobIDs[totalLegacy-1])
	require.NoError(t, err)
	assert.Contains(pendingBatch2Review.Output, fmt.Sprintf("Unstructured finding %d", totalLegacy-1))
	unresolved, err := deferred.UnresolvedLegacyReviews()
	require.NoError(t, err)
	assert.Len(unresolved, legacyReviewBatchSize)

	// Live structured review writes must continue working while maintenance is incomplete.
	liveJob, err := deferred.EnqueueJob(EnqueueOpts{RepoID: repo.ID, GitRef: "live-head", Agent: "test"})
	require.NoError(t, err)
	claimed, err := deferred.ClaimJob("worker")
	require.NoError(t, err)
	require.Equal(t, liveJob.ID, claimed.ID)
	require.NoError(t, deferred.CompleteJobResult(liveJob.ID, "test", ReviewCompletion{
		StructuredOutput: jsontext.Value(`{"schema_version":2,"summary":"Live structured review.","verdict":"pass","findings":[]}`),
	}))
	liveReview, err := deferred.GetReviewByJobID(liveJob.ID)
	require.NoError(t, err)
	assert.Contains(liveReview.Output, "Live structured review.")

	// Canceling RunStartupMaintenance before completion must not record "done".
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	require.ErrorIs(t, deferred.RunStartupMaintenance(canceledCtx), context.Canceled)
	state, err := deferred.GetSyncState(SyncStateHistoricalReviewsMigrated)
	require.NoError(t, err)
	assert.Empty(state)

	// Open a multi-row query snapshot before deferred conversion completes and
	// verify scanning its pre-conversion prose rows still succeeds after
	// RunStartupMaintenance marks historical_reviews_migrated = "done".
	preCompletionRows, err := deferred.QueryContext(ctx, `
		SELECT `+reviewSelectColumns+`
		FROM reviews rv
		WHERE rv.job_id = ?
	`, seededJobIDs[totalLegacy-1])
	require.NoError(t, err)
	t.Cleanup(func() { _ = preCompletionRows.Close() })

	// Resuming RunStartupMaintenance finishes the remaining reviews and sets "done".
	require.NoError(t, deferred.RunStartupMaintenance(ctx))
	state, err = deferred.GetSyncState(SyncStateHistoricalReviewsMigrated)
	require.NoError(t, err)
	assert.Equal("done", state)

	require.True(t, preCompletionRows.Next())
	snapshotReview, err := deferred.scanReview(preCompletionRows)
	require.NoError(t, err)
	assert.Contains(snapshotReview.Output, fmt.Sprintf("Unstructured finding %d", totalLegacy-1))
	require.NoError(t, preCompletionRows.Close())

	unresolved, err = deferred.UnresolvedLegacyReviews()
	require.NoError(t, err)
	assert.Len(unresolved, totalLegacy)

	lastReview, err := deferred.GetReviewByJobID(seededJobIDs[totalLegacy-1])
	require.NoError(t, err)
	assert.Contains(lastReview.Output, fmt.Sprintf("Unstructured finding %d", totalLegacy-1))
}

//nolint:paralleltest // Mutates package-level repoIdentityGitTimeout and getRemoteURLContextFn hooks.
func TestSyncWorkerRetriesTimedOutRepoBackfillAndSyncNowDoesNotStall(t *testing.T) {
	assert := assert.New(t)
	h := newSyncTestHelper(t)

	job := h.createPendingJob("retry-backfill")
	h.clearSourceMachineID(job.ID)
	h.clearRepoIdentity(job.RepoID)

	origTimeout := repoIdentityGitTimeout
	origRemote := getRemoteURLContextFn
	t.Cleanup(func() {
		repoIdentityGitTimeout = origTimeout
		getRemoteURLContextFn = origRemote
	})

	cfg := config.SyncConfig{
		Enabled:        true,
		Interval:       "1h",
		ConnectTimeout: "1s",
	}
	worker := NewSyncWorker(h.db, cfg)

	// Part 1: a timed-out remote leaves repoIdentitiesBackfilled false so a
	// subsequent pass retries and persists the real identity.
	synctest.Test(t, func(t *testing.T) {
		repoIdentityGitTimeout = time.Second
		var attempts atomic.Int32
		getRemoteURLContextFn = func(ctx context.Context, _, _ string) string {
			if attempts.Add(1) == 1 {
				<-ctx.Done()
				return ""
			}
			return "https://example.com/team/retried-repo.git"
		}

		worker.ensureStartupBackfills(t.Context())
		assert.False(worker.repoIdentitiesBackfilled.Load(), "timed-out repo must keep backfill eligible for retry")
		assert.True(worker.sourceMachineIDBackfilled.Load())

		worker.ensureStartupBackfills(t.Context())
		assert.True(worker.repoIdentitiesBackfilled.Load(), "clean retry pass must mark repo identity backfill complete")
	})

	var identity string
	require.NoError(t, h.db.QueryRowContext(t.Context(), `SELECT identity FROM repos WHERE id = ?`, job.RepoID).Scan(&identity))
	assert.Equal("https://example.com/team/retried-repo.git", identity)

	// Part 2: when a background repo backfill is blocked on a hung remote for
	// one repo, SyncNowWithProgress on a connected worker still backfills
	// source_machine_id before upload selection and sends an upload query for
	// a finished job on another repo whose identity is already resolved.
	h.clearRepoIdentity(job.RepoID)
	worker.repoIdentitiesBackfilled.Store(false)

	readyRepo, err := h.db.GetOrCreateRepo(t.TempDir(), "https://example.com/team/ready-to-push.git")
	require.NoError(t, err)
	pushJob, err := h.db.EnqueueJob(EnqueueOpts{RepoID: readyRepo.ID, GitRef: "ready-push-head", Agent: "test"})
	require.NoError(t, err)
	_, err = h.db.ExecContext(t.Context(), `UPDATE review_jobs SET status = 'done' WHERE id = ?`, pushJob.ID)
	require.NoError(t, err)

	pgPool, pgLog := openStubSyncPgPool(t, "sync push reached")
	worker.mu.Lock()
	worker.running = true
	worker.pgPool = pgPool
	worker.mu.Unlock()
	t.Cleanup(func() {
		worker.mu.Lock()
		worker.running = false
		worker.pgPool = nil
		worker.mu.Unlock()
	})

	entered := make(chan struct{})
	release := make(chan struct{})
	getRemoteURLContextFn = func(ctx context.Context, _, _ string) string {
		select {
		case <-entered:
		default:
			close(entered)
		}
		select {
		case <-release:
			return "https://example.com/team/unblocked-repo.git"
		case <-ctx.Done():
			return ""
		}
	}

	bgDone := make(chan struct{})
	go func() {
		defer close(bgDone)
		worker.ensureStartupBackfills(t.Context())
	}()

	enteredBlocked := false
	select {
	case <-entered:
		enteredBlocked = true
	case <-time.After(5 * time.Second):
	}
	require.True(t, enteredBlocked, "background backfill did not enter remote lookup")

	// Clear source_machine_id on the finished job now that the background
	// goroutine is blocked in git for the other repo.
	h.clearSourceMachineID(pushJob.ID)
	worker.sourceMachineIDBackfilled.Store(false)

	// SyncNowWithProgress must backfill source_machine_id before push selection
	// and send an upload-specific query to PostgreSQL while the hung repo
	// lookup still holds backfillSem.
	_, syncErr := worker.SyncNowWithProgress(nil)
	require.ErrorContains(t, syncErr, "sync push reached")
	assert.True(worker.sourceMachineIDBackfilled.Load())
	assert.True(pgLog.HasQueryContaining("INSERT INTO repos"), "SyncNowWithProgress must reach upload query before hung repo lookup finishes; saw queries: %v", pgLog.Queries())

	machineID, err := h.db.GetMachineID()
	require.NoError(t, err)
	var sourceMachineID uuid.UUID
	require.NoError(t, h.db.QueryRowContext(t.Context(), `SELECT source_machine_id FROM review_jobs WHERE id = ?`, pushJob.ID).Scan(&sourceMachineID))
	assert.Equal(machineID, sourceMachineID, "SyncNowWithProgress must record originating machine before push")

	close(release)
	<-bgDone
	assert.True(worker.repoIdentitiesBackfilled.Load())
}

type stubSyncPgLog struct {
	mu      sync.Mutex
	count   atomic.Int32
	queries []string
}

func (l *stubSyncPgLog) recordQuery(sqlText string) {
	l.mu.Lock()
	l.queries = append(l.queries, sqlText)
	l.mu.Unlock()
}

func (l *stubSyncPgLog) Count() int32 {
	return l.count.Load()
}

func (l *stubSyncPgLog) Queries() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]string, len(l.queries))
	copy(out, l.queries)
	return out
}

func (l *stubSyncPgLog) HasQueryContaining(substr string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, q := range l.queries {
		if strings.Contains(q, substr) {
			return true
		}
	}
	return false
}

func openStubSyncPgPool(t *testing.T, queryErrMsg string) (*PgPool, *stubSyncPgLog) {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)

	pgLog := &stubSyncPgLog{}
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			conn, acceptErr := listener.Accept()
			if acceptErr != nil {
				return
			}
			wg.Go(func() {
				defer conn.Close()
				backend := pgproto3.NewBackend(conn, conn)
				if _, err := backend.ReceiveStartupMessage(); err != nil {
					return
				}
				backend.Send(&pgproto3.AuthenticationOk{})
				backend.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
				if backend.Flush() != nil {
					return
				}
				for {
					msg, err := backend.Receive()
					if err != nil {
						return
					}
					switch m := msg.(type) {
					case *pgproto3.Parse:
						pgLog.recordQuery(m.Query)
					case *pgproto3.Query:
						pgLog.recordQuery(m.String)
						pgLog.count.Add(1)
						backend.Send(&pgproto3.ErrorResponse{
							Severity: "ERROR",
							Code:     "08006",
							Message:  queryErrMsg,
						})
						backend.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
						if backend.Flush() != nil {
							return
						}
					case *pgproto3.Sync:
						pgLog.count.Add(1)
						backend.Send(&pgproto3.ErrorResponse{
							Severity: "ERROR",
							Code:     "08006",
							Message:  queryErrMsg,
						})
						backend.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
						if backend.Flush() != nil {
							return
						}
					case *pgproto3.Terminate:
						return
					}
				}
			})
		}
	})
	t.Cleanup(func() {
		_ = listener.Close()
		wg.Wait()
	})

	pool, err := pgxpool.New(t.Context(), "postgres://test:test@"+listener.Addr().String()+"/test?sslmode=disable")
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	return &PgPool{pool: pool}, pgLog
}

func TestBackfillVerdictBatchAtomicWithReplacement(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	db := openTestDB(t)
	t.Cleanup(func() { require.NoError(t, db.Close()) })

	repo := createRepo(t, db, t.TempDir())
	job, err := db.EnqueueJob(EnqueueOpts{RepoID: repo.ID, GitRef: "atomic-verdict", Agent: "test"})
	require.NoError(t, err)
	claimed, err := db.ClaimJob("worker")
	require.NoError(t, err)
	require.Equal(t, job.ID, claimed.ID)

	// Seed a passing review with verdict_bool NULL as if awaiting backfill.
	res, err := db.ExecContext(ctx, `
		INSERT INTO reviews (job_id, agent, output, structured_output, verdict_bool, uuid)
		VALUES (?, 'test', '', ?, NULL, ?)
	`, job.ID, `{"schema_version":2,"summary":"Passing.","verdict":"pass","findings":[]}`, testUUID("pass-review"))
	require.NoError(t, err)
	revID, err := res.LastInsertId()
	require.NoError(t, err)

	// Hold the SQLite write gate while replacing that review ID with a failing review.
	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, `DELETE FROM reviews WHERE id = ?`, revID)
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, `
		INSERT INTO reviews (id, job_id, agent, output, structured_output, verdict_bool, uuid)
		VALUES (?, ?, 'test', '', ?, 0, ?)
	`, revID, job.ID, `{"schema_version":2,"summary":"Failing.","verdict":"fail","findings":[{"severity":"high","problem":"Broken.","fix":"Fix it.","location":null}]}`, testUUID("fail-review"))
	require.NoError(t, err)

	// Start backfillVerdictBatch directly and wait until it is parked on the
	// SQLite write gate before committing the replacement. Calling the batch
	// helper directly avoids any preceding cleanup UPDATE masking the race: if
	// backfill read before acquiring the write gate and updated only by id, it
	// would read the stale passing row before tx commits and overwrite the
	// failing replacement with pass.
	type backfillResult struct {
		updated int
		err     error
	}
	backfillDone := make(chan backfillResult, 1)
	go func() {
		_, _, updated, err := db.backfillVerdictBatch(ctx, 0)
		backfillDone <- backfillResult{updated: updated, err: err}
	}()

	// Wall-clock wait: goroutine acquires the real SQLite write gate semaphore.
	require.Eventually(t, func() bool {
		return db.writeGateWaiters() > 0
	}, 5*time.Second, time.Millisecond)

	require.NoError(t, tx.Commit())
	got := <-backfillDone
	require.NoError(t, got.err)
	assert.Zero(t, got.updated, "backfill must not update a row already replaced with a failing verdict")

	var gotVerdict int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT verdict_bool FROM reviews WHERE id = ?`, revID).Scan(&gotVerdict))
	assert.Equal(t, 0, gotVerdict, "backfill must preserve the replacement review's failing verdict")
}

type execHookConnector struct {
	driver.Connector
	onExec func(ctx context.Context, query string) error
}

func (c *execHookConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &execHookConn{sqliteGateConn: conn.(sqliteGateConn), onExec: c.onExec}, nil
}

type execHookConn struct {
	sqliteGateConn
	onExec func(ctx context.Context, query string) error
}

func (c *execHookConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if c.onExec != nil {
		if err := c.onExec(ctx, query); err != nil {
			return nil, err
		}
	}
	return c.sqliteGateConn.ExecContext(ctx, query, args)
}

func openHookedTestDB(t *testing.T, path string, onExec func(ctx context.Context, query string) error) *DB {
	t.Helper()
	require.NoError(t, registerContentFunctions())
	base, err := sqlite.NewConnector(fmt.Sprintf("%s?_pragma=journal_mode(WAL)&_pragma=busy_timeout(%d)", path, sqliteWriteWait.Milliseconds()))
	require.NoError(t, err)
	gateConn := newWriteGateConnector(&execHookConnector{Connector: base, onExec: onExec})
	wrapped := &DB{DB: sql.OpenDB(gateConn), gate: gateConn.gate}
	t.Cleanup(func() { require.NoError(t, wrapped.Close()) })
	return wrapped
}

func TestGetPanelMemberReviewsPreservesPendingLegacyProse(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	ctx := t.Context()

	path := filepath.Join(t.TempDir(), "reviews.db")
	db, err := Open(path)
	require.NoError(t, err)

	repo := createRepo(t, db, t.TempDir())
	runID := testUUID("pending-legacy-panel")
	member, err := db.EnqueueJob(EnqueueOpts{
		RepoID:           repo.ID,
		GitRef:           "panel-head",
		Agent:            "test",
		ReviewType:       "security",
		PanelRunUUID:     &runID,
		PanelRole:        PanelRoleMember,
		PanelMemberName:  "sec",
		PanelMemberIndex: 0,
	})
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `UPDATE review_jobs SET status = 'done' WHERE id = ?`, member.ID)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `
		INSERT INTO reviews (job_id, agent, output, structured_output, verdict_bool, uuid)
		VALUES (?, 'test', 'High: missing lock on shared map.', NULL, 0, ?)
	`, member.ID, testUUID("pending-legacy-member-review"))
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `DELETE FROM sync_state WHERE key = ?`, SyncStateHistoricalReviewsMigrated)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	deferred, err := OpenWithOptions(path, OpenOptions{DeferMaintenance: true})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, deferred.Close()) })

	// Before deferred historical conversion finishes, GetPanelMemberReviews
	// must still return the unconverted member's Markdown and legacy JSON so
	// queued synthesis jobs preserve its findings and verdict.
	members, err := deferred.GetPanelMemberReviews(runID)
	require.NoError(t, err)
	require.Len(t, members, 1)
	assert.Contains(members[0].Output, "High: missing lock on shared map.")
	require.NotNil(t, members[0].VerdictBool)
	assert.Equal(0, *members[0].VerdictBool)
	doc, err := structuredreview.Decode(members[0].StructuredOutput)
	require.NoError(t, err)
	require.NotNil(t, doc.Legacy)
	assert.Equal("High: missing lock on shared map.", doc.Legacy.Markdown)
	require.NotNil(t, doc.Legacy.RecordedVerdict)
	assert.False(*doc.Legacy.RecordedVerdict)
}

func TestSyncWorkerCancelStartupBackfillsInterruptsActiveWriteAndPreservesFinalPush(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	path := filepath.Join(t.TempDir(), "reviews.db")
	setupDB, err := Open(path)
	require.NoError(t, err)
	repo, err := setupDB.GetOrCreateRepo(t.TempDir(), "https://example.com/team/sync-cancel.git")
	require.NoError(t, err)
	job, err := setupDB.EnqueueJob(EnqueueOpts{RepoID: repo.ID, GitRef: "sync-cancel", Agent: "test"})
	require.NoError(t, err)
	_, err = setupDB.ExecContext(ctx, `UPDATE review_jobs SET source_machine_id = NULL WHERE id = ?`, job.ID)
	require.NoError(t, err)
	// Seed a second completed job owned by this machine so FinalPush has work
	// to push after startup backfills are canceled.
	readyJob, err := setupDB.EnqueueJob(EnqueueOpts{RepoID: repo.ID, GitRef: "sync-ready", Agent: "test"})
	require.NoError(t, err)
	_, err = setupDB.ExecContext(ctx, `UPDATE review_jobs SET status = 'done' WHERE id = ?`, readyJob.ID)
	require.NoError(t, err)
	require.NoError(t, setupDB.Close())

	pausedInUpdate := make(chan struct{})
	var once sync.Once
	db := openHookedTestDB(t, path, func(execCtx context.Context, query string) error {
		if !strings.Contains(query, "SET source_machine_id = ?") {
			return nil
		}
		if execCtx.Done() == nil {
			return fmt.Errorf("backfill update dropped caller context")
		}
		once.Do(func() { close(pausedInUpdate) })
		<-execCtx.Done()
		return execCtx.Err()
	})

	worker := NewSyncWorker(db, config.SyncConfig{
		Enabled:        true,
		Interval:       "1h",
		ConnectTimeout: "1s",
	})
	pgPool, pgLog := openStubSyncPgPool(t, "final push reached")
	worker.mu.Lock()
	worker.pgPool = pgPool
	worker.mu.Unlock()

	backfillDone := make(chan struct{})
	go func() {
		defer close(backfillDone)
		worker.ensureStartupBackfills(ctx)
	}()

	entered := false
	select {
	case <-pausedInUpdate:
		entered = true
	case <-time.After(5 * time.Second):
	}
	require.True(t, entered, "sync startup backfill did not reach source_machine_id update")

	// Queue a shutdown drain write behind the active sync backfill.
	drainDone := make(chan error, 1)
	go func() {
		drainDone <- db.SetShutdownDraining(true)
	}()
	// Wall-clock wait: drain write queues behind sync backfill on the SQLite write gate.
	require.Eventually(t, func() bool {
		return db.writeGateWaiters() > 0
	}, 5*time.Second, time.Millisecond)

	// CancelStartupBackfills interrupts the SQLite update so SetShutdownDraining
	// completes promptly while leaving the PostgreSQL pool usable for FinalPush.
	worker.CancelStartupBackfills()
	<-backfillDone
	require.NoError(t, <-drainDone)
	require.NoError(t, worker.FinalPush())
	assert.Positive(t, pgLog.Count(), "FinalPush must still query the connected PostgreSQL pool after CancelStartupBackfills")
	assert.True(t, pgLog.HasQueryContaining("INSERT INTO repos"), "FinalPush must issue an upload query; saw: %v", pgLog.Queries())
}

func TestRestoreLegacyPageSkipsArchiveRetiredByRerun(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	env := setupJobEnv(t, t.TempDir(), "restore-rerun")
	claimJob(t, env.db, "worker")
	_, err := env.db.ExecContext(ctx, `
		INSERT INTO reviews (job_id, agent, output, uuid)
		VALUES (?, 'test', 'A finding without a severity or fix.', ?)
	`, env.job.ID, testUUID("restore-rerun-legacy"))
	require.NoError(t, err)
	_, err = env.db.ExecContext(ctx, `UPDATE review_jobs SET status = 'done' WHERE id = ?`, env.job.ID)
	require.NoError(t, err)
	require.NoError(t, env.db.migrateLegacyReviews())

	// Fetch candidate archives before a concurrent rerun retires the archive.
	candidates, err := env.db.unresolvedLegacyReviews(0, legacyReviewBatchSize, true)
	require.NoError(t, err)
	require.Len(t, candidates, 1)

	require.NoError(t, env.db.ReenqueueJob(env.job.ID, ReenqueueOpts{}))

	machineID, err := env.db.GetMachineID()
	require.NoError(t, err)
	tx, err := env.db.BeginTx(ctx, nil)
	require.NoError(t, err)
	restored, unstructured, err := restoreLegacyPage(tx, candidates, machineID)
	require.NoError(t, err)
	require.NoError(t, tx.Commit())
	assert.Zero(t, restored, "retired archive must not be restored over an active rerun")
	assert.Zero(t, unstructured)

	// Completing the rerun must succeed without colliding on reviews(job_id).
	claimed, err := env.db.ClaimJob("worker")
	require.NoError(t, err)
	require.Equal(t, env.job.ID, claimed.ID)
	require.NoError(t, env.db.CompleteJobResult(env.job.ID, "test", ReviewCompletion{
		StructuredOutput: jsontext.Value(`{"schema_version":2,"summary":"Rerun passed.","verdict":"pass","findings":[]}`),
	}))
	got, err := env.db.GetReviewByJobID(env.job.ID)
	require.NoError(t, err)
	assert.Contains(t, got.Output, "Rerun passed.")
}

func TestGetPanelMemberReviewsIncludesArchivedLegacyReview(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	ctx := t.Context()

	path := filepath.Join(t.TempDir(), "reviews.db")
	db, err := Open(path)
	require.NoError(t, err)

	repo := createRepo(t, db, t.TempDir())
	runID := testUUID("archived-legacy-panel")
	archivedMember, err := db.EnqueueJob(EnqueueOpts{
		RepoID:           repo.ID,
		GitRef:           "panel-head",
		Agent:            "test",
		ReviewType:       "security",
		PanelRunUUID:     &runID,
		PanelRole:        PanelRoleMember,
		PanelMemberName:  "sec",
		PanelMemberIndex: 0,
	})
	require.NoError(t, err)
	retiredMember, err := db.EnqueueJob(EnqueueOpts{
		RepoID:           repo.ID,
		GitRef:           "panel-head",
		Agent:            "test",
		ReviewType:       "default",
		PanelRunUUID:     &runID,
		PanelRole:        PanelRoleMember,
		PanelMemberName:  "general",
		PanelMemberIndex: 1,
	})
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `UPDATE review_jobs SET status = 'done' WHERE id IN (?, ?)`, archivedMember.ID, retiredMember.ID)
	require.NoError(t, err)
	// Seed an unresolved archive awaiting restoration (no active reviews row)
	// and a retired archive (resolved_at set) that must stay ignored.
	_, err = db.ExecContext(ctx, `
		INSERT INTO legacy_reviews (job_id, agent, output, created_at, closed, verdict_bool, structured_output, uuid, migration_error, resolved_at)
		VALUES (?, 'test', 'Medium: archived finding awaits restoration.', datetime('now'), 0, 0, NULL, ?, 'unstructured', NULL),
		       (?, 'test', 'Retired finding from superseded attempt.', datetime('now'), 0, 0, NULL, ?, 'unstructured', datetime('now'))
	`, archivedMember.ID, testUUID("archived-legacy-member"), retiredMember.ID, testUUID("retired-legacy-member"))
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `DELETE FROM sync_state WHERE key = ?`, SyncStateHistoricalReviewsMigrated)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	deferred, err := OpenWithOptions(path, OpenOptions{DeferMaintenance: true})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, deferred.Close()) })

	members, err := deferred.GetPanelMemberReviews(runID)
	require.NoError(t, err)
	require.Len(t, members, 2)

	assert.Equal(archivedMember.ID, members[0].JobID)
	assert.Contains(members[0].Output, "Medium: archived finding awaits restoration.")
	require.NotNil(t, members[0].VerdictBool)
	assert.Equal(0, *members[0].VerdictBool)
	doc, err := structuredreview.Decode(members[0].StructuredOutput)
	require.NoError(t, err)
	require.NotNil(t, doc.Legacy)
	assert.Equal("Medium: archived finding awaits restoration.", doc.Legacy.Markdown)
	require.NotNil(t, doc.Legacy.RecordedVerdict)
	assert.False(*doc.Legacy.RecordedVerdict)

	assert.Equal(retiredMember.ID, members[1].JobID)
	assert.Empty(members[1].Output)
	assert.Empty(members[1].StructuredOutput)
}

func TestExportReviewsContentPreservesPendingLegacyProseAndSubagents(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	ctx := t.Context()

	path := filepath.Join(t.TempDir(), "reviews.db")
	db, err := Open(path)
	require.NoError(t, err)

	repo := createRepo(t, db, t.TempDir())
	standaloneJob, err := db.EnqueueJob(EnqueueOpts{RepoID: repo.ID, GitRef: "standalone-legacy", Agent: "test"})
	require.NoError(t, err)
	runID := testUUID("export-legacy-panel")
	memberJob, err := db.EnqueueJob(EnqueueOpts{
		RepoID:           repo.ID,
		GitRef:           "panel-head",
		Agent:            "test",
		ReviewType:       "security",
		PanelRunUUID:     &runID,
		PanelRole:        PanelRoleMember,
		PanelMemberName:  "sec",
		PanelMemberIndex: 0,
	})
	require.NoError(t, err)
	synthJob, err := db.EnqueueJob(EnqueueOpts{
		RepoID:       repo.ID,
		GitRef:       "panel-head",
		Agent:        "test",
		JobType:      JobTypeSynthesis,
		PanelRunUUID: &runID,
		PanelRole:    PanelRoleSynthesis,
	})
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `UPDATE review_jobs SET status = 'done' WHERE id IN (?, ?, ?)`, standaloneJob.ID, memberJob.ID, synthJob.ID)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `
		INSERT INTO reviews (job_id, agent, output, structured_output, verdict_bool, uuid)
		VALUES (?, 'test', 'High: standalone legacy prose.', NULL, 0, ?),
		       (?, 'test', 'Medium: panel member legacy prose.', NULL, 0, ?),
		       (?, 'test', 'Combined legacy panel summary.', NULL, 1, ?)
	`,
		standaloneJob.ID, testUUID("export-standalone-rev"),
		memberJob.ID, testUUID("export-member-rev"),
		synthJob.ID, testUUID("export-synth-rev"),
	)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `DELETE FROM sync_state WHERE key = ?`, SyncStateHistoricalReviewsMigrated)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	deferred, err := OpenWithOptions(path, OpenOptions{DeferMaintenance: true})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, deferred.Close()) })

	page, err := deferred.ExportReviews(ExportReviewsOptions{Profile: ExportProfileContent})
	require.NoError(t, err)
	require.Len(t, page.Reviews, 2)

	byID := make(map[uuid.UUID]ExportReview, len(page.Reviews))
	for _, r := range page.Reviews {
		byID[r.ReviewID] = r
	}

	standalone := byID[testUUID("export-standalone-rev")]
	require.NotNil(t, standalone.Content)
	assert.Contains(*standalone.Content, "High: standalone legacy prose.")
	require.NotNil(t, standalone.Document)
	require.NotNil(t, standalone.Document.Legacy)
	assert.Equal("High: standalone legacy prose.", standalone.Document.Legacy.Markdown)
	require.NotNil(t, standalone.Document.Legacy.RecordedVerdict)
	assert.False(*standalone.Document.Legacy.RecordedVerdict)

	synth := byID[testUUID("export-synth-rev")]
	require.NotNil(t, synth.Content)
	assert.Contains(*synth.Content, "Combined legacy panel summary.")
	require.NotNil(t, synth.Document)
	require.NotNil(t, synth.Document.Legacy)
	assert.Equal("Combined legacy panel summary.", synth.Document.Legacy.Markdown)
	require.NotNil(t, synth.Document.Legacy.RecordedVerdict)
	assert.True(*synth.Document.Legacy.RecordedVerdict)

	require.Len(t, synth.Subagents, 1)
	require.NotNil(t, synth.Subagents[0].Content)
	assert.Contains(*synth.Subagents[0].Content, "Medium: panel member legacy prose.")
	require.NotNil(t, synth.Subagents[0].Document)
	require.NotNil(t, synth.Subagents[0].Document.Legacy)
	assert.Equal("Medium: panel member legacy prose.", synth.Subagents[0].Document.Legacy.Markdown)
	require.NotNil(t, synth.Subagents[0].Document.Legacy.RecordedVerdict)
	assert.False(*synth.Subagents[0].Document.Legacy.RecordedVerdict)
}

func TestCIStartupAttemptRepairContextCancelsActiveWrite(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	t.Run("rearm failed attempts", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(t.TempDir(), "reviews.db")
		setupDB, err := Open(path)
		require.NoError(t, err)
		repo := createRepo(t, setupDB, t.TempDir())
		runID := testUUID("ci-rearm-cancel-panel")
		member, err := setupDB.EnqueueJob(EnqueueOpts{
			RepoID:           repo.ID,
			GitRef:           "deadbeef",
			Agent:            "test",
			PanelRunUUID:     &runID,
			PanelRole:        PanelRoleMember,
			PanelMemberName:  "m0",
			PanelMemberIndex: 0,
		})
		require.NoError(t, err)
		_, err = setupDB.ExecContext(ctx, `UPDATE review_jobs SET status = 'failed', error = 'provider failure' WHERE id = ?`, member.ID)
		require.NoError(t, err)
		_, err = setupDB.ExecContext(ctx, `
			INSERT INTO ci_pr_panels (github_repo, pr_number, head_sha, panel_run_uuid, outcome)
			VALUES ('org/repo', 42, 'deadbeef', ?, ?)
		`, runID, PanelOutcomeNoReviewPosted)
		require.NoError(t, err)
		_, err = setupDB.ExecContext(ctx, `
			INSERT INTO ci_pr_review_attempts (github_repo, pr_number, head_sha, state, attempt, last_error_class, first_attempt_at, updated_at)
			VALUES ('org/repo', 42, 'deadbeef', 'done', 3, 'transient', datetime('now'), datetime('now'))
		`)
		require.NoError(t, err)
		require.NoError(t, setupDB.Close())

		paused := make(chan struct{})
		var once sync.Once
		db := openHookedTestDB(t, path, func(execCtx context.Context, query string) error {
			if !strings.Contains(query, "UPDATE ci_pr_review_attempts") {
				return nil
			}
			if execCtx.Done() == nil {
				return fmt.Errorf("rearm update dropped caller context")
			}
			once.Do(func() { close(paused) })
			<-execCtx.Done()
			return execCtx.Err()
		})

		repairCtx, cancelRepair := context.WithCancel(ctx)
		defer cancelRepair()
		repairErr := make(chan error, 1)
		go func() {
			_, err := db.RearmFailedReviewAttemptsContext(repairCtx, time.Now())
			repairErr <- err
		}()

		entered := false
		select {
		case <-paused:
			entered = true
		case <-time.After(5 * time.Second):
		}
		require.True(t, entered, "RearmFailedReviewAttemptsContext did not reach active UPDATE")

		drainDone := make(chan error, 1)
		go func() {
			drainDone <- db.SetShutdownDraining(true)
		}()
		// Wall-clock wait: drain write queues behind active SQLite transaction on the write gate.
		require.Eventually(t, func() bool {
			return db.writeGateWaiters() > 0
		}, 5*time.Second, time.Millisecond)

		cancelRepair()
		require.ErrorIs(t, <-repairErr, context.Canceled)
		require.NoError(t, <-drainDone)
	})

	t.Run("make transient attempts due", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(t.TempDir(), "reviews.db")
		setupDB, err := Open(path)
		require.NoError(t, err)
		future := time.Now().Add(time.Hour).Format(time.RFC3339)
		_, err = setupDB.ExecContext(ctx, `
			INSERT INTO ci_pr_review_attempts (github_repo, pr_number, head_sha, state, attempt, last_error_class, first_attempt_at, next_attempt_at, updated_at)
			VALUES ('org/repo', 43, 'cafebabe', 'deferred', 1, 'transient', datetime('now'), ?, datetime('now'))
		`, future)
		require.NoError(t, err)
		require.NoError(t, setupDB.Close())

		paused := make(chan struct{})
		var once sync.Once
		db := openHookedTestDB(t, path, func(execCtx context.Context, query string) error {
			if !strings.Contains(query, "UPDATE ci_pr_review_attempts") {
				return nil
			}
			if execCtx.Done() == nil {
				return fmt.Errorf("transient due update dropped caller context")
			}
			once.Do(func() { close(paused) })
			<-execCtx.Done()
			return execCtx.Err()
		})

		repairCtx, cancelRepair := context.WithCancel(ctx)
		defer cancelRepair()
		repairErr := make(chan error, 1)
		go func() {
			_, err := db.MakeTransientReviewAttemptsDueContext(repairCtx, time.Now())
			repairErr <- err
		}()

		entered := false
		select {
		case <-paused:
			entered = true
		case <-time.After(5 * time.Second):
		}
		require.True(t, entered, "MakeTransientReviewAttemptsDueContext did not reach active UPDATE")

		drainDone := make(chan error, 1)
		go func() {
			drainDone <- db.SetShutdownDraining(true)
		}()
		// Wall-clock wait: drain write queues behind active SQLite update on the write gate.
		require.Eventually(t, func() bool {
			return db.writeGateWaiters() > 0
		}, 5*time.Second, time.Millisecond)

		cancelRepair()
		require.ErrorIs(t, <-repairErr, context.Canceled)
		require.NoError(t, <-drainDone)
	})
}

func TestExportReviewsPendingLegacyWithoutVerdictAndArchivedRestoration(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	t.Run("pending prose without verdict included while unable_to_review excluded", func(t *testing.T) {
		t.Parallel()
		assert := assert.New(t)
		path := filepath.Join(t.TempDir(), "reviews.db")
		db, err := Open(path)
		require.NoError(t, err)

		repo := createRepo(t, db, t.TempDir())
		proseNoVerdictJob, err := db.EnqueueJob(EnqueueOpts{RepoID: repo.ID, GitRef: "prose-no-verdict", Agent: "test"})
		require.NoError(t, err)
		unableJob, err := db.EnqueueJob(EnqueueOpts{RepoID: repo.ID, GitRef: "unable-structured", Agent: "test"})
		require.NoError(t, err)
		runID := testUUID("export-unknown-verdict-panel")
		memberJob, err := db.EnqueueJob(EnqueueOpts{
			RepoID:           repo.ID,
			GitRef:           "panel-head",
			Agent:            "test",
			ReviewType:       "security",
			PanelRunUUID:     &runID,
			PanelRole:        PanelRoleMember,
			PanelMemberName:  "sec",
			PanelMemberIndex: 0,
		})
		require.NoError(t, err)
		synthJob, err := db.EnqueueJob(EnqueueOpts{
			RepoID:       repo.ID,
			GitRef:       "panel-head",
			Agent:        "test",
			JobType:      JobTypeSynthesis,
			PanelRunUUID: &runID,
			PanelRole:    PanelRoleSynthesis,
		})
		require.NoError(t, err)
		_, err = db.ExecContext(ctx, `UPDATE review_jobs SET status = 'done' WHERE id IN (?, ?, ?, ?)`, proseNoVerdictJob.ID, unableJob.ID, memberJob.ID, synthJob.ID)
		require.NoError(t, err)
		proseUUID := testUUID("export-prose-no-verdict")
		synthUUID := testUUID("export-synth-no-verdict")
		_, err = db.ExecContext(ctx, `
			INSERT INTO reviews (job_id, agent, output, structured_output, verdict_bool, created_at, uuid)
			VALUES (?, 'test', 'Legacy prose with unknown verdict.', NULL, NULL, '2026-06-01 00:00:00', ?),
			       (?, 'test', '', '{"schema_version":4,"summary":"Could not review.","verdict":"unable_to_review","findings":[]}', NULL, '2026-06-01 00:00:01', ?),
			       (?, 'test', 'Legacy member prose with unknown verdict.', NULL, NULL, '2026-06-01 00:00:02', ?),
			       (?, 'test', 'Legacy synth prose with unknown verdict.', NULL, NULL, '2026-06-01 00:00:03', ?)
		`,
			proseNoVerdictJob.ID, proseUUID,
			unableJob.ID, testUUID("export-unable-structured"),
			memberJob.ID, testUUID("export-member-no-verdict"),
			synthJob.ID, synthUUID,
		)
		require.NoError(t, err)
		_, err = db.ExecContext(ctx, `DELETE FROM sync_state WHERE key = ?`, SyncStateHistoricalReviewsMigrated)
		require.NoError(t, err)
		require.NoError(t, db.Close())

		deferred, err := OpenWithOptions(path, OpenOptions{DeferMaintenance: true})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, deferred.Close()) })

		// Metadata profile paginating 1 row at a time must include both pending
		// prose reviews (verdict=unknown), validate cursor landing on one, and
		// exclude the structured unable_to_review row.
		page1, err := deferred.ExportReviews(ExportReviewsOptions{Profile: ExportProfileMetadata, Limit: 1})
		require.NoError(t, err)
		require.Len(t, page1.Reviews, 1)
		assert.Equal(proseUUID, page1.Reviews[0].ReviewID)
		assert.Equal(exportReviewVerdictUnknown, page1.Reviews[0].Verdict)
		require.NotNil(t, page1.NextCursor)

		page2, err := deferred.ExportReviews(ExportReviewsOptions{Profile: ExportProfileMetadata, Limit: 10, Cursor: *page1.NextCursor})
		require.NoError(t, err)
		require.Len(t, page2.Reviews, 1)
		assert.Equal(synthUUID, page2.Reviews[0].ReviewID)
		assert.Equal(exportReviewVerdictUnknown, page2.Reviews[0].Verdict)
		require.Len(t, page2.Reviews[0].Subagents, 1)
		assert.Equal(exportReviewVerdictUnknown, page2.Reviews[0].Subagents[0].Verdict)

		// Content profile preserves prose and legacy documents for both rows and subagents.
		contentPage, err := deferred.ExportReviews(ExportReviewsOptions{Profile: ExportProfileContent, Limit: 10})
		require.NoError(t, err)
		require.Len(t, contentPage.Reviews, 2)
		require.NotNil(t, contentPage.Reviews[0].Content)
		assert.Contains(*contentPage.Reviews[0].Content, "Legacy prose with unknown verdict.")
		require.NotNil(t, contentPage.Reviews[1].Subagents[0].Content)
		assert.Contains(*contentPage.Reviews[1].Subagents[0].Content, "Legacy member prose with unknown verdict.")
	})

	t.Run("archived legacy reviews awaiting restoration return retryable error until restored", func(t *testing.T) {
		t.Parallel()
		assert := assert.New(t)
		path := filepath.Join(t.TempDir(), "reviews.db")
		db, err := Open(path)
		require.NoError(t, err)

		repo := createRepo(t, db, t.TempDir())
		job, err := db.EnqueueJob(EnqueueOpts{RepoID: repo.ID, GitRef: "archived-export", Agent: "test"})
		require.NoError(t, err)
		_, err = db.ExecContext(ctx, `UPDATE review_jobs SET status = 'done' WHERE id = ?`, job.ID)
		require.NoError(t, err)
		archivedUUID := testUUID("export-archived-legacy")
		_, err = db.ExecContext(ctx, `
			INSERT INTO legacy_reviews (job_id, agent, output, created_at, closed, verdict_bool, structured_output, uuid, migration_error, resolved_at)
			VALUES (?, 'test', 'Archived legacy review prose.', '2026-06-01 00:00:00', 0, 0, NULL, ?, 'unstructured', NULL)
		`, job.ID, archivedUUID)
		require.NoError(t, err)
		_, err = db.ExecContext(ctx, `DELETE FROM sync_state WHERE key = ?`, SyncStateHistoricalReviewsMigrated)
		require.NoError(t, err)
		require.NoError(t, db.Close())

		deferred, err := OpenWithOptions(path, OpenOptions{DeferMaintenance: true})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, deferred.Close()) })

		_, err = deferred.ExportReviews(ExportReviewsOptions{Profile: ExportProfileContent, Limit: 10})
		require.ErrorIs(t, err, ErrHistoricalReviewRestorationPending)

		// Once background maintenance restores the archive, export succeeds
		// and includes the restored review without skipping it.
		require.NoError(t, deferred.RunStartupMaintenance(ctx))
		page, err := deferred.ExportReviews(ExportReviewsOptions{Profile: ExportProfileContent, Limit: 10})
		require.NoError(t, err)
		require.Len(t, page.Reviews, 1)
		assert.Equal(archivedUUID, page.Reviews[0].ReviewID)
		require.NotNil(t, page.Reviews[0].Content)
		assert.Contains(*page.Reviews[0].Content, "Archived legacy review prose.")
	})

	t.Run("each pending verdict condition independently blocks both export profiles", func(t *testing.T) {
		t.Parallel()

		type verdictCase struct {
			name string
			seed func(t *testing.T, db *DB, repoID int64) (expectStandalone, expectSynth uuid.UUID, expectMember bool)
		}
		cases := []verdictCase{
			{
				name: "missing standalone structured verdict",
				seed: func(t *testing.T, db *DB, repoID int64) (uuid.UUID, uuid.UUID, bool) {
					job, err := db.EnqueueJob(EnqueueOpts{RepoID: repoID, GitRef: "verdict-missing-standalone", Agent: "test"})
					require.NoError(t, err)
					_, err = db.ExecContext(ctx, `UPDATE review_jobs SET status = 'done' WHERE id = ?`, job.ID)
					require.NoError(t, err)
					revUUID := testUUID("export-missing-standalone-rev")
					_, err = db.ExecContext(ctx, `
						INSERT INTO reviews (job_id, agent, output, structured_output, verdict_bool, created_at, uuid)
						VALUES (?, 'test', '', '{"schema_version":4,"summary":"Found bug.","verdict":"fail","findings":[{"severity":"high","kind":"defect","confidence":0.9,"problem":"Bug.","fix":"Fix.","file":null,"start_line":null,"end_line":null}]}', NULL, '2026-06-02 00:00:00', ?)
					`, job.ID, revUUID)
					require.NoError(t, err)
					return revUUID, uuid.Nil(), false
				},
			},
			{
				name: "stale standalone unable_to_review verdict",
				seed: func(t *testing.T, db *DB, repoID int64) (uuid.UUID, uuid.UUID, bool) {
					cleanJob, err := db.EnqueueJob(EnqueueOpts{RepoID: repoID, GitRef: "verdict-clean-standalone", Agent: "test"})
					require.NoError(t, err)
					unableJob, err := db.EnqueueJob(EnqueueOpts{RepoID: repoID, GitRef: "verdict-stale-unable", Agent: "test"})
					require.NoError(t, err)
					_, err = db.ExecContext(ctx, `UPDATE review_jobs SET status = 'done' WHERE id IN (?, ?)`, cleanJob.ID, unableJob.ID)
					require.NoError(t, err)
					cleanUUID := testUUID("export-clean-standalone-rev")
					_, err = db.ExecContext(ctx, `
						INSERT INTO reviews (job_id, agent, output, structured_output, verdict_bool, created_at, uuid)
						VALUES (?, 'test', '', '{"schema_version":4,"summary":"Clean.","verdict":"pass","findings":[]}', 1, '2026-06-02 00:00:00', ?),
						       (?, 'test', '', '{"schema_version":4,"summary":"Cannot review.","verdict":"unable_to_review","findings":[]}', 0, '2026-06-02 00:00:01', ?)
					`, cleanJob.ID, cleanUUID, unableJob.ID, testUUID("export-stale-unable-rev"))
					require.NoError(t, err)
					return cleanUUID, uuid.Nil(), false
				},
			},
			{
				name: "missing panel member verdict with standalone already repaired",
				seed: func(t *testing.T, db *DB, repoID int64) (uuid.UUID, uuid.UUID, bool) {
					standaloneJob, err := db.EnqueueJob(EnqueueOpts{RepoID: repoID, GitRef: "verdict-repaired-standalone", Agent: "test"})
					require.NoError(t, err)
					runID := testUUID("export-member-only-pending-panel")
					memberJob, err := db.EnqueueJob(EnqueueOpts{
						RepoID:           repoID,
						GitRef:           "panel-head",
						Agent:            "test",
						ReviewType:       "security",
						PanelRunUUID:     &runID,
						PanelRole:        PanelRoleMember,
						PanelMemberName:  "sec",
						PanelMemberIndex: 0,
					})
					require.NoError(t, err)
					synthJob, err := db.EnqueueJob(EnqueueOpts{
						RepoID:       repoID,
						GitRef:       "panel-head",
						Agent:        "test",
						JobType:      JobTypeSynthesis,
						PanelRunUUID: &runID,
						PanelRole:    PanelRoleSynthesis,
					})
					require.NoError(t, err)
					_, err = db.ExecContext(ctx, `UPDATE review_jobs SET status = 'done' WHERE id IN (?, ?, ?)`, standaloneJob.ID, memberJob.ID, synthJob.ID)
					require.NoError(t, err)
					standaloneUUID := testUUID("export-repaired-standalone-rev")
					synthUUID := testUUID("export-repaired-synth-rev")
					// Both standalone and synthesis already have verdict_bool set;
					// only the panel member awaits verdict backfill.
					_, err = db.ExecContext(ctx, `
						INSERT INTO reviews (job_id, agent, output, structured_output, verdict_bool, created_at, uuid)
						VALUES (?, 'test', '', '{"schema_version":4,"summary":"Clean.","verdict":"pass","findings":[]}', 1, '2026-06-02 00:00:00', ?),
						       (?, 'test', '', '{"schema_version":4,"summary":"Clean member.","verdict":"pass","findings":[]}', NULL, '2026-06-02 00:00:01', ?),
						       (?, 'test', '', '{"schema_version":4,"summary":"Clean panel.","verdict":"pass","findings":[]}', 1, '2026-06-02 00:00:02', ?)
					`,
						standaloneJob.ID, standaloneUUID,
						memberJob.ID, testUUID("export-pending-member-only-rev"),
						synthJob.ID, synthUUID,
					)
					require.NoError(t, err)
					return standaloneUUID, synthUUID, true
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				assert := assert.New(t)
				path := filepath.Join(t.TempDir(), "reviews.db")
				db, err := Open(path)
				require.NoError(t, err)
				repo := createRepo(t, db, t.TempDir())
				standaloneUUID, synthUUID, expectMember := tc.seed(t, db, repo.ID)
				_, err = db.ExecContext(ctx, `DELETE FROM sync_state WHERE key = ?`, SyncStateHistoricalReviewsMigrated)
				require.NoError(t, err)
				require.NoError(t, db.Close())

				deferred, err := OpenWithOptions(path, OpenOptions{DeferMaintenance: true})
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, deferred.Close()) })
				assert.False(deferred.historicalMaintenanceComplete.Load())

				for _, profile := range []ExportProfile{ExportProfileContent, ExportProfileMetadata} {
					_, err = deferred.ExportReviews(ExportReviewsOptions{Profile: profile, Limit: 10})
					require.ErrorIs(t, err, ErrHistoricalReviewRestorationPending)
				}

				require.NoError(t, deferred.RunStartupMaintenance(ctx))
				assert.True(deferred.historicalMaintenanceComplete.Load(), "completion marker skips per-page pending-work scans after maintenance finishes")
				assert.True(deferred.allowPendingLegacyReviews, "handle retains legacy snapshot reads after maintenance completes")

				for _, profile := range []ExportProfile{ExportProfileContent, ExportProfileMetadata} {
					page1, err := deferred.ExportReviews(ExportReviewsOptions{Profile: profile, Limit: 1})
					require.NoError(t, err)
					require.Len(t, page1.Reviews, 1)
					assert.Equal(standaloneUUID, page1.Reviews[0].ReviewID)
					if synthUUID == uuid.Nil() {
						assert.False(page1.Truncated)
						continue
					}
					require.NotNil(t, page1.NextCursor)
					page2, err := deferred.ExportReviews(ExportReviewsOptions{Profile: profile, Limit: 10, Cursor: *page1.NextCursor})
					require.NoError(t, err)
					require.Len(t, page2.Reviews, 1)
					assert.Equal(synthUUID, page2.Reviews[0].ReviewID)
					if expectMember {
						require.Len(t, page2.Reviews[0].Subagents, 1)
						assert.Equal(exportReviewVerdictPass, page2.Reviews[0].Subagents[0].Verdict)
					}
				}
			})
		}
	})
}

func TestGetReviewsToSyncCorrectsHistoricalVerdictsBeforeUpload(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	ctx := t.Context()

	db := openTestDB(t)
	t.Cleanup(func() { require.NoError(t, db.Close()) })

	machineID, err := db.GetMachineID()
	require.NoError(t, err)
	repo, err := db.GetOrCreateRepo(t.TempDir(), "https://example.com/team/sync-verdict-fix.git")
	require.NoError(t, err)

	unableJob, err := db.EnqueueJob(EnqueueOpts{RepoID: repo.ID, GitRef: "unable-review", Agent: "test"})
	require.NoError(t, err)
	synthJob, err := db.EnqueueJob(EnqueueOpts{RepoID: repo.ID, GitRef: "synth-unable", Agent: "test", JobType: JobTypeSynthesis})
	require.NoError(t, err)
	missingVerdictJob, err := db.EnqueueJob(EnqueueOpts{RepoID: repo.ID, GitRef: "missing-verdict", Agent: "test"})
	require.NoError(t, err)

	_, err = db.ExecContext(ctx, `
		UPDATE review_jobs
		SET status = 'done', synced_at = datetime('now'), source_machine_id = ?
		WHERE id IN (?, ?, ?)
	`, machineID, unableJob.ID, synthJob.ID, missingVerdictJob.ID)
	require.NoError(t, err)

	unableUUID := testUUID("sync-unable-rev")
	synthUUID := testUUID("sync-synth-unable-rev")
	missingUUID := testUUID("sync-missing-verdict-rev")
	_, err = db.ExecContext(ctx, `
		INSERT INTO reviews (job_id, agent, output, structured_output, verdict_bool, uuid, updated_by_machine_id, updated_at, synced_at)
		VALUES (?, 'test', '', '{"schema_version":4,"summary":"Could not review.","verdict":"unable_to_review","findings":[]}', 0, ?, ?, datetime('now'), NULL),
		       (?, 'test', '', '{"schema_version":4,"summary":"All panel members failed.","verdict":"unable_to_review","findings":[]}', 0, ?, ?, datetime('now'), NULL),
		       (?, 'test', '', '{"schema_version":4,"summary":"No issues.","verdict":"pass","findings":[]}', NULL, ?, ?, datetime('now'), NULL)
	`,
		unableJob.ID, unableUUID, machineID,
		synthJob.ID, synthUUID, machineID,
		missingVerdictJob.ID, missingUUID, machineID,
	)
	require.NoError(t, err)

	toSync, err := db.GetReviewsToSync(machineID, 10)
	require.NoError(t, err)
	require.Len(t, toSync, 3)

	byUUID := make(map[uuid.UUID]SyncableReview, len(toSync))
	for _, r := range toSync {
		byUUID[r.UUID] = r
	}

	unableSync := byUUID[unableUUID]
	assert.Nil(unableSync.VerdictBool, "non-synthesis unable_to_review must clear obsolete failure before upload")
	verdict, noReview := syncedReviewVerdict(unableSync)
	assert.Nil(verdict)
	assert.True(noReview, "syncedReviewVerdict must mark cleared unable_to_review as noReview so Postgres clears stale failures")

	synthSync := byUUID[synthUUID]
	require.NotNil(t, synthSync.VerdictBool)
	assert.False(*synthSync.VerdictBool, "synthesis unable_to_review must preserve failure when all members failed")
	verdict, noReview = syncedReviewVerdict(synthSync)
	require.NotNil(t, verdict)
	assert.False(*verdict)
	assert.False(noReview)

	missingSync := byUUID[missingUUID]
	require.NotNil(t, missingSync.VerdictBool)
	assert.True(*missingSync.VerdictBool, "missing historical verdict must be derived before upload")

	// BackfillVerdictBoolContext must not clear synced_at on already-synced
	// reviews, preserving MetadataOnly protection against overwriting peer edits.
	_, err = db.ExecContext(ctx, `UPDATE reviews SET synced_at = '2026-09-01T12:00:00Z' WHERE uuid = ?`, missingUUID)
	require.NoError(t, err)
	_, err = db.BackfillVerdictBoolContext(ctx)
	require.NoError(t, err)
	var syncedAt sql.NullString
	var repairedVerdict sql.NullInt64
	require.NoError(t, db.QueryRowContext(ctx, `SELECT verdict_bool, synced_at FROM reviews WHERE uuid = ?`, missingUUID).Scan(&repairedVerdict, &syncedAt))
	require.True(t, repairedVerdict.Valid)
	assert.Equal(int64(1), repairedVerdict.Int64)
	assert.Equal("2026-09-01T12:00:00Z", syncedAt.String, "verdict backfill must preserve synced_at on already-synced rows")
}

//nolint:paralleltest // Mutates package-level getRemoteURLContextFn hook.
func TestBackfillRepoIdentitiesRetriesAfterSaveFailureAndContinuesOtherRepos(t *testing.T) {
	assert := assert.New(t)
	ctx := t.Context()

	path := filepath.Join(t.TempDir(), "reviews.db")
	setupDB, err := Open(path)
	require.NoError(t, err)
	repoDir1 := t.TempDir()
	repoDir2 := t.TempDir()
	repo1 := createRepo(t, setupDB, repoDir1)
	repo2 := createRepo(t, setupDB, repoDir2)
	_, err = setupDB.ExecContext(ctx, `UPDATE repos SET identity = NULL WHERE id IN (?, ?)`, repo1.ID, repo2.ID)
	require.NoError(t, err)
	require.NoError(t, setupDB.Close())

	var failFirstSave atomic.Bool
	failFirstSave.Store(true)
	var updateCalls atomic.Int32
	db := openHookedTestDB(t, path, func(execCtx context.Context, query string) error {
		if !strings.Contains(query, "UPDATE repos SET identity = ?") {
			return nil
		}
		if execCtx.Done() == nil {
			return fmt.Errorf("repo identity update dropped caller context")
		}
		if failFirstSave.Load() && updateCalls.Add(1) == 1 {
			return errWriteGateTimeout
		}
		return nil
	})

	origGetRemoteURL := getRemoteURLContextFn
	t.Cleanup(func() { getRemoteURLContextFn = origGetRemoteURL })
	getRemoteURLContextFn = func(_ context.Context, repoPath, _ string) string {
		if filepath.Clean(repoPath) == filepath.Clean(repoDir1) {
			return "https://example.com/team/repo-one.git"
		}
		return "https://example.com/team/repo-two.git"
	}

	worker := NewSyncWorker(db, config.SyncConfig{Enabled: true, Interval: "1h"})

	// First pass: repo1 save fails transiently, repo2 still gets backfilled,
	// and repoIdentitiesBackfilled remains false so retry happens.
	worker.ensureStartupBackfills(ctx)
	assert.False(worker.repoIdentitiesBackfilled.Load(), "failed repo identity write must remain eligible for retry")

	var id1, id2 sql.NullString
	require.NoError(t, db.QueryRowContext(ctx, `SELECT identity FROM repos WHERE id = ?`, repo1.ID).Scan(&id1))
	require.NoError(t, db.QueryRowContext(ctx, `SELECT identity FROM repos WHERE id = ?`, repo2.ID).Scan(&id2))
	assert.False(id1.Valid)
	assert.Equal("https://example.com/team/repo-two.git", id2.String)

	// Second pass: with transient failure cleared, repo1 is backfilled and
	// repoIdentitiesBackfilled flips to true.
	failFirstSave.Store(false)
	worker.ensureStartupBackfills(ctx)
	assert.True(worker.repoIdentitiesBackfilled.Load())
	require.NoError(t, db.QueryRowContext(ctx, `SELECT identity FROM repos WHERE id = ?`, repo1.ID).Scan(&id1))
	assert.Equal("https://example.com/team/repo-one.git", id1.String)
}

func TestLegacyMigrationAndRestorationContextCancelsActiveWork(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	t.Run("migrate legacy reviews cancels active SQL inside batch", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(t.TempDir(), "reviews.db")
		setupDB, err := Open(path)
		require.NoError(t, err)
		repo := createRepo(t, setupDB, t.TempDir())
		job, err := setupDB.EnqueueJob(EnqueueOpts{RepoID: repo.ID, GitRef: "cancel-migrate", Agent: "test"})
		require.NoError(t, err)
		_, err = setupDB.ExecContext(ctx, `UPDATE review_jobs SET status = 'done' WHERE id = ?`, job.ID)
		require.NoError(t, err)
		_, err = setupDB.ExecContext(ctx, `
			INSERT INTO reviews (job_id, agent, output, structured_output, verdict_bool, uuid)
			VALUES (?, 'test', 'Prose awaiting conversion.', NULL, 1, ?)
		`, job.ID, testUUID("cancel-migrate-review"))
		require.NoError(t, err)
		require.NoError(t, setupDB.Close())

		paused := make(chan struct{})
		var once sync.Once
		db := openHookedTestDB(t, path, func(execCtx context.Context, query string) error {
			if !strings.Contains(query, "INSERT INTO legacy_reviews") {
				return nil
			}
			if execCtx.Done() == nil {
				return fmt.Errorf("legacy migration insert dropped caller context")
			}
			once.Do(func() { close(paused) })
			<-execCtx.Done()
			return execCtx.Err()
		})

		migCtx, cancelMig := context.WithCancel(ctx)
		defer cancelMig()
		migErr := make(chan error, 1)
		go func() {
			migErr <- db.migrateLegacyReviewsContext(migCtx, true)
		}()

		entered := false
		select {
		case <-paused:
			entered = true
		case <-time.After(5 * time.Second):
		}
		require.True(t, entered, "migrateLegacyReviewsContext did not reach active INSERT")

		drainDone := make(chan error, 1)
		go func() {
			drainDone <- db.SetShutdownDraining(true)
		}()
		// Wall-clock wait: drain write queues behind active SQLite migration transaction.
		require.Eventually(t, func() bool {
			return db.writeGateWaiters() > 0
		}, 5*time.Second, time.Millisecond)

		cancelMig()
		require.ErrorIs(t, <-migErr, context.Canceled)
		require.NoError(t, <-drainDone)
	})

	t.Run("restore legacy reviews cancels active SQL inside batch", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(t.TempDir(), "reviews.db")
		setupDB, err := Open(path)
		require.NoError(t, err)
		repo := createRepo(t, setupDB, t.TempDir())
		job, err := setupDB.EnqueueJob(EnqueueOpts{RepoID: repo.ID, GitRef: "cancel-restore", Agent: "test"})
		require.NoError(t, err)
		_, err = setupDB.ExecContext(ctx, `UPDATE review_jobs SET status = 'done' WHERE id = ?`, job.ID)
		require.NoError(t, err)
		_, err = setupDB.ExecContext(ctx, `
			INSERT INTO legacy_reviews (job_id, agent, output, created_at, closed, verdict_bool, structured_output, uuid, migration_error, resolved_at)
			VALUES (?, 'test', 'Archived prose awaiting restore.', datetime('now'), 0, 1, NULL, ?, 'unstructured', NULL)
		`, job.ID, testUUID("cancel-restore-review"))
		require.NoError(t, err)
		require.NoError(t, setupDB.Close())

		paused := make(chan struct{})
		var once sync.Once
		db := openHookedTestDB(t, path, func(execCtx context.Context, query string) error {
			if !strings.Contains(query, "INSERT INTO reviews") {
				return nil
			}
			if execCtx.Done() == nil {
				return fmt.Errorf("legacy restore insert dropped caller context")
			}
			once.Do(func() { close(paused) })
			<-execCtx.Done()
			return execCtx.Err()
		})

		restoreCtx, cancelRestore := context.WithCancel(ctx)
		defer cancelRestore()
		restoreErr := make(chan error, 1)
		go func() {
			restoreErr <- db.restoreLegacyReviewsContext(restoreCtx)
		}()

		entered := false
		select {
		case <-paused:
			entered = true
		case <-time.After(5 * time.Second):
		}
		require.True(t, entered, "restoreLegacyReviewsContext did not reach active INSERT")

		drainDone := make(chan error, 1)
		go func() {
			drainDone <- db.SetShutdownDraining(true)
		}()
		// Wall-clock wait: drain write queues behind active SQLite restore transaction.
		require.Eventually(t, func() bool {
			return db.writeGateWaiters() > 0
		}, 5*time.Second, time.Millisecond)

		cancelRestore()
		require.ErrorIs(t, <-restoreErr, context.Canceled)
		require.NoError(t, <-drainDone)
	})
}
