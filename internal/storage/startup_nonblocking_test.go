package storage

import (
	"context"
	"database/sql"
	"path/filepath"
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
