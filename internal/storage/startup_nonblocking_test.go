package storage

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"fmt"
	"path/filepath"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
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
	commit := createCommit(t, db, repo.ID, "beef")
	// Reset historical migration marker and narrow the auto-design dedup index.
	_, err = db.ExecContext(t.Context(), `DELETE FROM sync_state WHERE key = ?`, SyncStateHistoricalReviewsMigrated)
	require.NoError(t, err)
	fixture := seedLegacyMarkdownReview(t, db, repo.ID, "deferred", legacyNoIssuesMarkdown, nil, false)
	_, err = db.ExecContext(t.Context(), `DROP INDEX idx_review_jobs_auto_design_dedup_ref`)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `
		CREATE UNIQUE INDEX idx_review_jobs_auto_design_dedup_ref
		ON review_jobs(repo_id, git_ref, review_type)
		WHERE source = 'auto_design' AND commit_id IS NULL
	`)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	deferred, err := OpenWithOptions(path, OpenOptions{DeferMaintenance: true})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, deferred.Close()) })

	// Post-schema backfills and index widening must not have run during Open.
	state, err := deferred.GetSyncState(SyncStateHistoricalReviewsMigrated)
	require.NoError(t, err)
	assert.Empty(state)
	assert.Empty(readStoredReview(t, deferred, fixture.jobID).document)

	var indexSQL string
	require.NoError(t, deferred.QueryRowContext(t.Context(),
		`SELECT sql FROM sqlite_master WHERE type = 'index' AND name = 'idx_review_jobs_auto_design_dedup_ref'`).Scan(&indexSQL))
	assert.Contains(indexSQL, "commit_id IS NULL")

	// Running startup maintenance completes both the historical review migration
	// and auto-design index widening.
	require.NoError(t, deferred.RunStartupMaintenance(t.Context()))
	state, err = deferred.GetSyncState(SyncStateHistoricalReviewsMigrated)
	require.NoError(t, err)
	assert.Equal("done", state)
	assert.NotEmpty(readStoredReview(t, deferred, fixture.jobID).document)

	_, err = deferred.ExecContext(t.Context(), `
		INSERT INTO review_jobs (repo_id, commit_id, git_ref, status, review_type, source)
		VALUES (?, NULL, 'beef', 'queued', 'design', 'auto_design')
	`, repo.ID)
	require.NoError(t, err)
	_, err = deferred.ExecContext(t.Context(), `
		INSERT INTO review_jobs (repo_id, commit_id, git_ref, status, review_type, source)
		VALUES (?, ?, 'beef', 'queued', 'design', 'auto_design')
	`, repo.ID, commit.ID)
	require.Error(t, err, "widened unique index must reject duplicate auto_design git_ref")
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
	for i := range totalLegacy {
		fixture := seedLegacyMarkdownReview(
			t, db, repo.ID, fmt.Sprintf("legacy-%03d", i),
			fmt.Sprintf("Unstructured finding %d without severity or fix.", i),
			nil, false,
		)
		seededJobIDs = append(seededJobIDs, fixture.jobID)
	}
	require.NoError(t, db.Close())

	deferred, err := OpenWithOptions(path, OpenOptions{DeferMaintenance: true})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, deferred.Close()) })

	// Run one batch directly to simulate in-progress deferred maintenance.
	machineID, err := deferred.GetMachineID()
	require.NoError(t, err)
	require.NoError(t, deferred.ensureLegacyReviewsTable(ctx))
	_, scanned, err := deferred.migrateLegacyReviewsBatch(ctx, 0, machineID, true)
	require.NoError(t, err)
	assert.Equal(legacyReviewBatchSize, scanned)

	// Reviews archived in batch 1 must remain readable via GetReviewByJobID
	// (no transient 409 ErrLegacyReviewMigration window) while still recorded as
	// unresolved in legacy_reviews.
	firstReview, err := deferred.GetReviewByJobID(seededJobIDs[0])
	require.NoError(t, err)
	assert.Contains(firstReview.Output, "Unstructured finding 0")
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

	// Resuming RunStartupMaintenance finishes the remaining reviews and sets "done".
	require.NoError(t, deferred.RunStartupMaintenance(ctx))
	state, err = deferred.GetSyncState(SyncStateHistoricalReviewsMigrated)
	require.NoError(t, err)
	assert.Equal("done", state)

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

	// Part 2: when a background repo backfill is blocked on a hung remote,
	// tryRepoIdentitiesBackfill returns immediately without stalling SyncNow.
	h.clearRepoIdentity(job.RepoID)
	worker.repoIdentitiesBackfilled.Store(false)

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

	// Clear source_machine_id now that the background goroutine is blocked in git.
	h.clearSourceMachineID(job.ID)
	worker.sourceMachineIDBackfilled.Store(false)

	// Non-blocking try must return while the background lookup holds backfillSem.
	worker.tryRepoIdentitiesBackfill(t.Context())
	// Source machine ID backfill remains independent and succeeds immediately.
	worker.ensureSourceMachineIDBackfill(t.Context())
	assert.True(worker.sourceMachineIDBackfilled.Load())

	close(release)
	<-bgDone
	assert.True(worker.repoIdentitiesBackfilled.Load())
}
