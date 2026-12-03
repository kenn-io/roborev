//go:build postgres

package storage

import (
	"path/filepath"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
)

func newUnreadableReviewSyncDB(t *testing.T, env *integrationEnv, name string) (*DB, *Repo, uuid.UUID) {
	t.Helper()
	db := env.openDB(name + ".db")
	repo, err := db.GetOrCreateRepo(filepath.Join(env.TmpDir, name), name+"-repo")
	require.NoError(t, err)
	machineID, err := db.GetMachineID()
	require.NoError(t, err)
	require.NoError(t, env.Pool.RegisterMachine(t.Context(), machineID, name))
	return db, repo, machineID
}

func TestIntegration_UnreadableReviewDoesNotBlockLaterPulls(t *testing.T) { //nolint:paralleltest // owns the PostgreSQL schema
	env := newIntegrationEnv(t)
	localDB, _, localMachine := newUnreadableReviewSyncDB(t, env, "unreadable-local")
	peerDB, peerRepo, _ := newUnreadableReviewSyncDB(t, env, "unreadable-peer")
	firstJob, firstReview := createCompletedReview(t, peerDB, peerRepo.ID,
		"unreadable-first", "author", "first", "prompt", "first output")
	_, err := peerDB.AddCommentToJob(firstJob.ID, "peer", "first comment")
	require.NoError(t, err)
	secondJob, secondReview := createCompletedReview(t, peerDB, peerRepo.ID,
		"unreadable-second", "author", "second", "prompt", "second output")
	_, err = peerDB.AddCommentToJob(secondJob.ID, "peer", "second comment")
	require.NoError(t, err)
	peerWorker := NewSyncWorker(peerDB, config.SyncConfig{})
	_, err = peerWorker.pushChangesWithStats(t.Context(), env.Pool, &pushCursor{})
	require.NoError(t, err)
	require.NoError(t, peerWorker.passError)
	_, err = env.Pool.pool.Exec(t.Context(), `UPDATE roborev.reviews SET
		structured_output = CASE WHEN uuid = $1
			THEN structured_output || '{"risk_score":0.9}'::jsonb ELSE structured_output END,
		updated_at = CASE WHEN uuid = $1 THEN statement_timestamp() - interval '1 second'
			ELSE statement_timestamp() END WHERE uuid IN ($1, $2)`, *firstReview.UUID, *secondReview.UUID)
	require.NoError(t, err)

	worker := NewSyncWorker(localDB, config.SyncConfig{})
	firstPass, err := worker.pullChangesWithStats(t.Context(), env.Pool)
	require.NoError(t, err)
	assert.Equal(t, 2, firstPass.Jobs)
	assert.Equal(t, 1, firstPass.Reviews)
	assert.Equal(t, 2, firstPass.Responses)
	var count int
	require.NoError(t, localDB.QueryRowContext(t.Context(),
		`SELECT count(*) FROM reviews WHERE uuid = ?`, *firstReview.UUID).Scan(&count))
	assert.Zero(t, count, "the unreadable document must stay out of the local review table")
	require.NoError(t, localDB.QueryRowContext(t.Context(),
		`SELECT count(*) FROM reviews WHERE uuid = ?`, *secondReview.UUID).Scan(&count))
	assert.Equal(t, 1, count, "the review after the unreadable one must still arrive")
	require.NoError(t, localDB.QueryRowContext(t.Context(), `SELECT count(*) FROM responses`).Scan(&count))
	assert.Equal(t, 2, count, "comments must still arrive after an unreadable review")
	held, err := localDB.HeldSyncItems(t.Context(), localMachine)
	require.NoError(t, err)
	require.Len(t, held, 1)
	assert.Equal(t, "review", held[0].Kind)
	assert.Contains(t, held[0].Reason, "risk_score")
	firstSince := held[0].Since

	// Retry the unreadable document under an older reader identity so the hold
	// update runs again instead of returning at the matching-reader check.
	_, err = localDB.ExecContext(t.Context(), `UPDATE sync_state
		SET value = json_set(value, '$.reader_version', 'previous-reader') WHERE key = ?`, reviewHoldKey(*firstJob.UUID))
	require.NoError(t, err)
	_, err = worker.pullChangesWithStats(t.Context(), env.Pool)
	require.NoError(t, err)
	held, err = localDB.HeldSyncItems(t.Context(), localMachine)
	require.NoError(t, err)
	require.Len(t, held, 1)
	assert.Equal(t, firstSince, held[0].Since, "overlap replay must preserve the first failure time")

	_, err = env.Pool.pool.Exec(t.Context(), `UPDATE roborev.review_jobs SET
		enqueued_at = clock_timestamp(), started_at = clock_timestamp(),
		finished_at = clock_timestamp(), status = 'failed', updated_at = clock_timestamp()
		WHERE uuid = $1`, *firstJob.UUID)
	require.NoError(t, err)
	_, err = worker.pullChangesWithStats(t.Context(), env.Pool)
	require.NoError(t, err)
	held, err = localDB.HeldSyncItems(t.Context(), localMachine)
	require.NoError(t, err)
	assert.Empty(t, held, "a terminal remote rerun supersedes the unreadable review")
}

func TestIntegration_MaintenancePreservesUnreadableReview(t *testing.T) { //nolint:paralleltest // owns the PostgreSQL schema
	env := newIntegrationEnv(t)
	localDB, _, localMachine := newUnreadableReviewSyncDB(t, env, "unreadable-local")
	peerDB, peerRepo, _ := newUnreadableReviewSyncDB(t, env, "unreadable-peer")
	job, review := createCompletedReview(t, peerDB, peerRepo.ID,
		"unreadable-maintenance-review", "author", "subject", "prompt", "initial output")
	peerWorker := NewSyncWorker(peerDB, config.SyncConfig{})
	_, err := peerWorker.pushChangesWithStats(t.Context(), env.Pool, &pushCursor{})
	require.NoError(t, err)
	require.NoError(t, peerWorker.passError)
	_, err = env.Pool.pool.Exec(t.Context(), `UPDATE roborev.reviews SET
		structured_output = structured_output || '{"risk_score":0.9}'::jsonb,
		updated_at = clock_timestamp() WHERE uuid = $1`, *review.UUID)
	require.NoError(t, err)
	_, err = env.Pool.pool.Exec(t.Context(), `DELETE FROM sync_metadata WHERE key = $1`, legacyReviewScanKey)
	require.NoError(t, err)
	var original string
	require.NoError(t, env.Pool.pool.QueryRow(t.Context(),
		`SELECT structured_output::text FROM roborev.reviews WHERE uuid = $1`, *review.UUID).Scan(&original))
	require.NoError(t, env.Pool.maintainLegacyReviews(t.Context(), false))
	var retained string
	require.NoError(t, env.Pool.pool.QueryRow(t.Context(),
		`SELECT structured_output::text FROM roborev.reviews WHERE uuid = $1`, *review.UUID).Scan(&retained))
	assert.JSONEq(t, original, retained)

	worker := NewSyncWorker(localDB, config.SyncConfig{})
	firstPass, err := worker.pullChangesWithStats(t.Context(), env.Pool)
	require.NoError(t, err)
	assert.Zero(t, firstPass.Reviews)
	held, err := localDB.HeldSyncItems(t.Context(), localMachine)
	require.NoError(t, err)
	require.Len(t, held, 1)
	assert.Equal(t, job.ID, held[0].ID)

	_, err = env.Pool.pool.Exec(t.Context(), `UPDATE roborev.reviews SET
		structured_output = structured_output - 'risk_score', updated_at = clock_timestamp()
		WHERE uuid = $1`, *review.UUID)
	require.NoError(t, err)
	_, err = localDB.ExecContext(t.Context(), `UPDATE sync_state
		SET value = json_set(value, '$.reader_version', 'previous-reader') WHERE key = ?`, reviewHoldKey(*job.UUID))
	require.NoError(t, err)
	require.NoError(t, localDB.SetSyncState(SyncStateLastReviewCursor,
		formatTimestampIDCursor(time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC), 1_000_000)))
	retried, err := worker.pullChangesWithStats(t.Context(), env.Pool)
	require.NoError(t, err)
	assert.Equal(t, 1, retried.Reviews)
	held, err = localDB.HeldSyncItems(t.Context(), localMachine)
	require.NoError(t, err)
	assert.Empty(t, held)
	localReview, err := localDB.GetReviewByJobID(job.ID)
	require.NoError(t, err)
	require.NotNil(t, localReview)
	assert.NotContains(t, localReview.StructuredOutput, "risk_score")
}

func TestIntegration_LegacyClosePreservesUnreadableConversion(t *testing.T) { //nolint:paralleltest // owns the PostgreSQL schema
	env := newIntegrationEnv(t)
	producer := env.setupNode("producer", "conversion-repository", "1h")
	closer := env.setupNode("closer", "conversion-repository", "1h")
	job, review := createCompletedReview(t, producer.DB, producer.Repo.ID,
		"legacy-review", "author", "subject", "prompt", "historical output")
	_, err := producer.DB.ExecContext(t.Context(), `UPDATE reviews SET structured_output =
		'{"schema_version":0,"legacy":{"markdown":"Historical finding.","recorded_verdict":null}}' WHERE id = ?`, review.ID)
	require.NoError(t, err)
	_, err = producer.Worker.SyncNow()
	require.NoError(t, err)
	_, err = closer.Worker.SyncNow()
	require.NoError(t, err)

	// Model a newer peer's guarded conversion of the existing legacy document.
	const converted = `{"schema_version":5,"summary":{"text":"future summary"},"verdict":"pass","findings":[]}`
	tag, err := env.Pool.pool.Exec(t.Context(), `UPDATE reviews SET structured_output = $2::jsonb,
		output = '', updated_at = clock_timestamp()
		WHERE uuid = $1 AND structured_output->'legacy' IS NOT NULL`, *review.UUID, converted)
	require.NoError(t, err)
	require.Equal(t, int64(1), tag.RowsAffected())

	var localJobID int64
	require.NoError(t, closer.DB.QueryRowContext(t.Context(),
		`SELECT id FROM review_jobs WHERE uuid = ?`, *job.UUID).Scan(&localJobID))
	require.NoError(t, closer.DB.MarkReviewClosedByJobID(localJobID, true))
	_, err = closer.Worker.SyncNow()
	require.NoError(t, err)
	var gotDocument, gotOutput string
	var closed bool
	require.NoError(t, env.Pool.pool.QueryRow(t.Context(), `SELECT structured_output::text, output, closed
		FROM reviews WHERE uuid = $1`, *review.UUID).Scan(&gotDocument, &gotOutput, &closed))
	assert.JSONEq(t, converted, gotDocument)
	assert.Empty(t, gotOutput)
	assert.True(t, closed)
}
