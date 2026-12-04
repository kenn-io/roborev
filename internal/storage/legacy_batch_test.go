package storage

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOpenRetriesInterruptedHistoricalReviewMigration(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "reviews.db")
	db, err := Open(path)
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	repo, err := db.GetOrCreateRepo(t.TempDir())
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `DELETE FROM sync_state WHERE key = ?`, SyncStateHistoricalReviewsMigrated)
	require.NoError(t, err)
	fixture := seedLegacyMarkdownReview(t, db, repo.ID, "retry", "", nil, false)
	_, err = db.ExecContext(t.Context(), `UPDATE reviews SET structured_output = ? WHERE job_id = ?`, string(reviewFixtureJSON("No issues found.")), fixture.jobID)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `CREATE TRIGGER stop_open_backfill BEFORE UPDATE OF verdict_bool ON reviews
 BEGIN SELECT RAISE(ABORT, 'stop verdict backfill'); END`)
	require.NoError(t, err)
	require.NoError(t, db.Close())
	_, err = Open(path)
	require.ErrorContains(t, err, "stop verdict backfill")
	// Inspect the interrupted upgrade without running startup work again.
	raw, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	t.Cleanup(func() { raw.Close() })
	var markers int
	require.NoError(t, raw.QueryRowContext(t.Context(), `SELECT count(*) FROM sync_state WHERE key = ?`, SyncStateHistoricalReviewsMigrated).Scan(&markers))
	assert.Zero(t, markers)
	_, err = raw.ExecContext(t.Context(), `DROP TRIGGER stop_open_backfill`)
	require.NoError(t, err)
	require.NoError(t, raw.Close())
	db, err = Open(path)
	require.NoError(t, err)
	state, err := db.GetSyncState(SyncStateHistoricalReviewsMigrated)
	require.NoError(t, err)
	assert.Equal(t, "done", state)
}

func TestOpenSkipsHistoricalReviewStepsAfterCompletion(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "reviews.db")
	db, err := Open(path)
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	repo, err := db.GetOrCreateRepo(t.TempDir())
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `DELETE FROM sync_state WHERE key = ?`, SyncStateHistoricalReviewsMigrated)
	require.NoError(t, err)
	first := seedLegacyMarkdownReview(t, db, repo.ID, "first", legacyProseMarkdown, 0, false)
	require.NoError(t, db.Close())
	db, err = Open(path)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `DELETE FROM reviews WHERE job_id = ?`, first.jobID)
	require.NoError(t, err)
	// Synthetic probes make each skipped step observable after completion.
	second := seedLegacyMarkdownReview(t, db, repo.ID, "second", legacyNoIssuesMarkdown, nil, false)
	third := seedLegacyMarkdownReview(t, db, repo.ID, "third", "", nil, false)
	_, err = db.ExecContext(t.Context(), `UPDATE reviews SET structured_output = ? WHERE job_id = ?`, string(reviewFixtureJSON("No issues found.")), third.jobID)
	require.NoError(t, err)
	require.NoError(t, db.Close())
	db, err = Open(path)
	require.NoError(t, err)
	var restored int
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT count(*) FROM reviews WHERE job_id = ?`, first.jobID).Scan(&restored))
	assert.Zero(t, restored)
	assert.Empty(t, readStoredReview(t, db, second.jobID).document)
	assert.Nil(t, readStoredReview(t, db, third.jobID).verdict)
}

func TestLegacyMigrationCommitsBatchesAndResumes(t *testing.T) {
	t.Parallel()
	env := setupJobEnv(t, t.TempDir(), "batch-migration")
	machineID, err := env.db.GetMachineID()
	require.NoError(t, err)
	tx := beginSeedTx(t, env.db)
	// More than two batches, including a partial final batch.
	const count = 205
	var blockedJob int64
	for i := range count {
		fixture := seedLegacyMarkdownReviewTx(t, env.db, tx, machineID, env.repo.ID, fmt.Sprintf("batch-%d", i), "Keep this original historical text.", 0, true)
		if i == 100 {
			blockedJob = fixture.jobID
		}
	}
	require.NoError(t, tx.Commit())
	// Fail a write in the second batch. The first batch must already be
	// committed, while the failing batch must retain its original prose rows.
	_, err = env.db.ExecContext(t.Context(), fmt.Sprintf(`CREATE TRIGGER stop_archive_batch BEFORE UPDATE OF structured_output ON reviews
 WHEN OLD.job_id = %d BEGIN SELECT RAISE(ABORT, 'stop second batch'); END`, blockedJob))
	require.NoError(t, err)
	require.ErrorContains(t, env.db.migrateLegacyReviews(), "stop second batch")
	var archived, active, prose int
	require.NoError(t, env.db.QueryRowContext(t.Context(), `SELECT count(*) FROM legacy_reviews`).Scan(&archived))
	require.NoError(t, env.db.QueryRowContext(t.Context(), `SELECT count(*) FROM reviews WHERE structured_output IS NULL`).Scan(&prose))
	assert.Equal(t, 100, archived)
	assert.Equal(t, 105, prose)
	_, err = env.db.ExecContext(t.Context(), `DROP TRIGGER stop_archive_batch`)
	require.NoError(t, err)
	// Finish the migration, then remove the unstructured reviews as older
	// releases did so restoration below has every archive to page through.
	migrateLegacyReviewsAsOlderRelease(t, env.db)
	require.NoError(t, env.db.QueryRowContext(t.Context(), `SELECT count(*) FROM legacy_reviews`).Scan(&archived))
	assert.Equal(t, count, archived)

	first, err := env.db.unresolvedLegacyReviews(0, 100, true)
	require.NoError(t, err)
	require.Len(t, first, 100)
	second, err := env.db.unresolvedLegacyReviews(first[99].ID, 100, true)
	require.NoError(t, err)
	require.Len(t, second, 100)
	assert.Greater(t, second[0].ID, first[99].ID)
	last, err := env.db.unresolvedLegacyReviews(second[99].ID, 100, true)
	require.NoError(t, err)
	require.Len(t, last, 5)

	_, err = env.db.ExecContext(t.Context(), fmt.Sprintf(`CREATE TRIGGER stop_restore_batch BEFORE INSERT ON reviews
 WHEN NEW.job_id = %d BEGIN SELECT RAISE(ABORT, 'stop restoration'); END`, blockedJob))
	require.NoError(t, err)
	require.ErrorContains(t, env.db.restoreLegacyReviews(), "stop restoration")
	require.NoError(t, env.db.QueryRowContext(t.Context(), `SELECT count(*) FROM reviews`).Scan(&active))
	assert.Equal(t, 100, active)
	missing, err := env.db.unresolvedLegacyReviews(0, 100, true)
	require.NoError(t, err)
	require.NotEmpty(t, missing)
	assert.Equal(t, blockedJob, missing[0].JobID)
	_, err = env.db.ExecContext(t.Context(), `DROP TRIGGER stop_restore_batch`)
	require.NoError(t, err)
	require.NoError(t, env.db.restoreLegacyReviews())
	require.NoError(t, env.db.restoreLegacyReviews())
	require.NoError(t, env.db.QueryRowContext(t.Context(), `SELECT count(*) FROM reviews r JOIN legacy_reviews l ON r.uuid = l.uuid
 WHERE r.id = l.id AND r.job_id = l.job_id AND r.closed = l.closed
 AND json_extract(r.structured_output, '$.legacy.markdown') = l.output`).Scan(&active))
	assert.Equal(t, count, active)
	missing, err = env.db.unresolvedLegacyReviews(0, 100, true)
	require.NoError(t, err)
	assert.Empty(t, missing)
	// Paging startup restoration must not truncate the public conversion export.
	exported, err := env.db.UnresolvedLegacyReviews()
	require.NoError(t, err)
	assert.Len(t, exported, count)
}

func TestVerdictBackfillContinuesPastUnchangedBatch(t *testing.T) {
	t.Parallel()
	env := setupJobEnv(t, t.TempDir(), "verdict-batches")
	for i := range 105 {
		fixture := seedLegacyMarkdownReview(t, env.db, env.repo.ID, fmt.Sprintf("unknown-%d", i), "Unknown historical verdict.", nil, false)
		_, err := env.db.ExecContext(t.Context(), `UPDATE reviews SET output = '', structured_output = '{"schema_version":0,"legacy":{"markdown":"Unknown historical verdict.","recorded_verdict":null}}' WHERE job_id = ?`, fixture.jobID)
		require.NoError(t, err)
	}
	last := seedLegacyMarkdownReview(t, env.db, env.repo.ID, "structured-last", "", nil, false)
	_, err := env.db.ExecContext(t.Context(), `UPDATE reviews SET structured_output = '{"schema_version":2,"summary":"Clean review.","verdict":"pass","findings":[]}' WHERE job_id = ?`, last.jobID)
	require.NoError(t, err)
	updated, err := env.db.BackfillVerdictBool()
	require.NoError(t, err)
	assert.Equal(t, 1, updated)
	var passed bool
	require.NoError(t, env.db.QueryRowContext(t.Context(), `SELECT verdict_bool FROM reviews WHERE job_id = ?`, last.jobID).Scan(&passed))
	assert.True(t, passed)
	updated, err = env.db.BackfillVerdictBool()
	require.NoError(t, err)
	assert.Zero(t, updated)
}
