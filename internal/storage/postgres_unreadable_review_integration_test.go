//go:build postgres

package storage

import (
	"encoding/json"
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

	_, err = env.Pool.pool.Exec(t.Context(), `
		UPDATE roborev.reviews SET
			structured_output = CASE WHEN uuid = $1
				THEN structured_output || '{"risk_score":0.9}'::jsonb ELSE structured_output END,
			output = CASE WHEN uuid = $2 THEN 'maintenance probe' ELSE output END,
			updated_at = clock_timestamp()
		WHERE uuid IN ($1, $2)`, *firstReview.UUID, *secondReview.UUID)
	require.NoError(t, err)
	_, err = env.Pool.pool.Exec(t.Context(), `DELETE FROM sync_metadata WHERE key = $1`, legacyReviewScanKey)
	require.NoError(t, err)
	var originalDocument, retainedDocument string
	require.NoError(t, env.Pool.pool.QueryRow(t.Context(),
		`SELECT structured_output::text FROM roborev.reviews WHERE uuid = $1`, *firstReview.UUID).Scan(&originalDocument))
	require.NoError(t, env.Pool.maintainLegacyReviews(t.Context(), false))
	require.NoError(t, env.Pool.pool.QueryRow(t.Context(),
		`SELECT structured_output::text FROM roborev.reviews WHERE uuid = $1`, *firstReview.UUID).Scan(&retainedDocument))
	assert.JSONEq(t, originalDocument, retainedDocument, "legacy maintenance must preserve unreadable structured output")
	var maintenanceOutput string
	require.NoError(t, env.Pool.pool.QueryRow(t.Context(),
		`SELECT output FROM roborev.reviews WHERE uuid = $1`, *secondReview.UUID).Scan(&maintenanceOutput))
	assert.Empty(t, maintenanceOutput, "legacy maintenance must process recent rows after its saved scan cursor resets")
	var archived bool
	require.NoError(t, env.Pool.pool.QueryRow(t.Context(),
		`SELECT EXISTS (SELECT 1 FROM roborev.legacy_reviews WHERE uuid = $1)`, *firstReview.UUID).Scan(&archived))
	assert.False(t, archived, "unreadable structured reviews must stay in the active table")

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

	_, err = worker.pullChangesWithStats(t.Context(), env.Pool)
	require.NoError(t, err)
	held, err = localDB.HeldSyncItems(t.Context(), localMachine)
	require.NoError(t, err)
	require.Len(t, held, 1)
	assert.Equal(t, firstSince, held[0].Since, "overlap replay must preserve the first failure time")

	// Model the reader identity changing after an upgrade, then place the normal
	// cursor beyond the held row so only the identity-filtered retry can fetch it.
	state, found, malformed, err := readHeldReview(t.Context(), localDB, *firstJob.UUID)
	require.NoError(t, err)
	require.True(t, found)
	require.False(t, malformed)
	state.ReaderVersion = "previous-reader"
	encoded, err := json.Marshal(state)
	require.NoError(t, err)
	require.NoError(t, localDB.SetSyncState(reviewHoldKey(*firstJob.UUID), string(encoded)))
	_, err = env.Pool.pool.Exec(t.Context(), `UPDATE roborev.reviews SET
		structured_output = structured_output - 'risk_score', updated_at = clock_timestamp()
		WHERE uuid = $1`, *firstReview.UUID)
	require.NoError(t, err)
	futureCursor := formatTimestampIDCursor(time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC), 1_000_000)
	require.NoError(t, localDB.SetSyncState(SyncStateLastReviewCursor, futureCursor))
	retried, err := worker.pullChangesWithStats(t.Context(), env.Pool)
	require.NoError(t, err)
	assert.Equal(t, 1, retried.Reviews)
	held, err = localDB.HeldSyncItems(t.Context(), localMachine)
	require.NoError(t, err)
	assert.Empty(t, held)
	require.NoError(t, localDB.QueryRowContext(t.Context(),
		`SELECT count(*) FROM reviews WHERE uuid = ?`, *firstReview.UUID).Scan(&count))
	assert.Equal(t, 1, count)
}

func TestIntegration_HistoricalJSONReviewOutputRemainsSyncable(t *testing.T) { //nolint:paralleltest // owns the PostgreSQL schema
	assert := assert.New(t)
	env := newIntegrationEnv(t)
	localDB, _, _ := newUnreadableReviewSyncDB(t, env, "legacy-json-local")
	peerDB, peerRepo, _ := newUnreadableReviewSyncDB(t, env, "legacy-json-peer")
	_, review := createCompletedReview(t, peerDB, peerRepo.ID,
		"legacy-json-review", "author", "subject", "prompt", "initial output")
	_, futureReview := createCompletedReview(t, peerDB, peerRepo.ID,
		"future-json-review", "author", "subject", "prompt", "initial output")
	peerWorker := NewSyncWorker(peerDB, config.SyncConfig{})
	_, err := peerWorker.pushChangesWithStats(t.Context(), env.Pool, &pushCursor{})
	require.NoError(t, err)
	require.NoError(t, peerWorker.passError)

	const historicalJSON = `{"result":"No issues found."}`
	_, err = env.Pool.pool.Exec(t.Context(), `UPDATE roborev.reviews SET
		output = $2, structured_output = NULL, updated_at = clock_timestamp()
		WHERE uuid = $1`, *review.UUID, historicalJSON)
	require.NoError(t, err)
	const futureJSON = `{"schema_version":5,"summary":{"text":"future summary"},"verdict":"pass","findings":[]}`
	_, err = env.Pool.pool.Exec(t.Context(), `UPDATE roborev.reviews SET
		output = $2, structured_output = NULL, updated_at = clock_timestamp()
		WHERE uuid = $1`, *futureReview.UUID, futureJSON)
	require.NoError(t, err)
	_, err = env.Pool.pool.Exec(t.Context(), `DELETE FROM sync_metadata WHERE key = $1`, legacyReviewScanKey)
	require.NoError(t, err)
	require.NoError(t, env.Pool.maintainLegacyReviews(t.Context(), false))

	var output, raw string
	require.NoError(t, env.Pool.pool.QueryRow(t.Context(), `SELECT output, structured_output::text
		FROM roborev.reviews WHERE uuid = $1`, *review.UUID).Scan(&output, &raw))
	assert.Empty(output)
	var document map[string]any
	require.NoError(t, json.Unmarshal([]byte(raw), &document))
	legacy, ok := document["legacy"].(map[string]any)
	require.True(t, ok)
	assert.Equal(historicalJSON, legacy["markdown"])
	var futureOutput string
	var futureStructuredOutputIsNull bool
	require.NoError(t, env.Pool.pool.QueryRow(t.Context(), `SELECT output, structured_output IS NULL
		FROM roborev.reviews WHERE uuid = $1`, *futureReview.UUID).Scan(&futureOutput, &futureStructuredOutputIsNull))
	assert.Equal(futureJSON, futureOutput)
	assert.True(futureStructuredOutputIsNull, "maintenance must leave newer output-only JSON untouched")

	worker := NewSyncWorker(localDB, config.SyncConfig{})
	stats, err := worker.pullChangesWithStats(t.Context(), env.Pool)
	require.NoError(t, err)
	assert.Equal(1, stats.Reviews)
	var imported string
	require.NoError(t, localDB.QueryRowContext(t.Context(), `SELECT json_extract(structured_output, '$.legacy.markdown')
		FROM reviews WHERE uuid = ?`, *review.UUID).Scan(&imported))
	assert.Equal(historicalJSON, imported)
}

func TestIntegration_CloseBeforePullPreservesUnreadableRemoteReview(t *testing.T) { //nolint:paralleltest // owns the PostgreSQL schema
	for _, writePath := range []string{"single", "batch"} {
		t.Run(writePath, func(t *testing.T) {
			assert := assert.New(t)
			env := newIntegrationEnv(t)
			localDB, _, localMachine := newUnreadableReviewSyncDB(t, env, "close-before-pull-local")
			peerDB, peerRepo, _ := newUnreadableReviewSyncDB(t, env, "close-before-pull-peer")
			_, peerReview := createCompletedReview(t, peerDB, peerRepo.ID,
				"close-before-pull", "author", "subject", "prompt", "initial output")
			peerWorker := NewSyncWorker(peerDB, config.SyncConfig{})
			_, err := peerWorker.pushChangesWithStats(t.Context(), env.Pool, &pushCursor{})
			require.NoError(t, err)
			require.NoError(t, peerWorker.passError)
			worker := NewSyncWorker(localDB, config.SyncConfig{})
			_, err = worker.pullChangesWithStats(t.Context(), env.Pool)
			require.NoError(t, err)

			_, err = env.Pool.pool.Exec(t.Context(), `UPDATE roborev.reviews SET
				structured_output = structured_output || '{"risk_score":0.9}'::jsonb,
				output = '', verdict_bool = true, reviewed_file_count = 42, excluded_file_count = 7,
				updated_at = clock_timestamp() WHERE uuid = $1`, *peerReview.UUID)
			require.NoError(t, err)
			_, err = env.Pool.pool.Exec(t.Context(), `DELETE FROM sync_metadata WHERE key = $1`, legacyReviewScanKey)
			require.NoError(t, err)
			var remoteDocument string
			require.NoError(t, env.Pool.pool.QueryRow(t.Context(),
				`SELECT structured_output::text FROM roborev.reviews WHERE uuid = $1`, *peerReview.UUID).Scan(&remoteDocument))
			require.NoError(t, env.Pool.maintainLegacyReviews(t.Context(), false))
			var retainedDocument string
			require.NoError(t, env.Pool.pool.QueryRow(t.Context(),
				`SELECT structured_output::text FROM roborev.reviews WHERE uuid = $1`, *peerReview.UUID).Scan(&retainedDocument))
			assert.JSONEq(remoteDocument, retainedDocument)

			now := time.Now().UTC()
			_, err = localDB.ExecContext(t.Context(), `UPDATE reviews SET closed = 1,
				reviewed_file_count = 11, excluded_file_count = 13, synced_at = NULL,
				updated_by_machine_id = ?, updated_at = ? WHERE uuid = ?`,
				localMachine, now.Format(time.RFC3339Nano), *peerReview.UUID)
			require.NoError(t, err)
			pending, err := localDB.GetReviewsToSync(localMachine, 10)
			require.NoError(t, err)
			require.Len(t, pending, 1)
			assert.False(pending[0].PreserveRemoteContent, "the local client has not downloaded or held the remote document")

			if writePath == "single" {
				err = env.Pool.UpsertReview(t.Context(), pending[0])
				require.NoError(t, err)
			} else {
				success, err := env.Pool.BatchUpsertReviews(t.Context(), pending)
				require.NoError(t, err)
				require.Equal(t, []bool{true}, success)
			}
			require.NoError(t, localDB.MarkReviewsSynced(pending))

			var gotDocument, gotOutput string
			var gotClosed bool
			var gotReviewed, gotExcluded int
			var updatedBy uuid.UUID
			require.NoError(t, env.Pool.pool.QueryRow(t.Context(), `SELECT structured_output::text, output,
				closed, reviewed_file_count, excluded_file_count, updated_by_machine_id
				FROM roborev.reviews WHERE uuid = $1`, *peerReview.UUID).Scan(
				&gotDocument, &gotOutput, &gotClosed, &gotReviewed, &gotExcluded, &updatedBy))
			assert.JSONEq(remoteDocument, gotDocument)
			assert.Empty(gotOutput)
			assert.True(gotClosed)
			assert.Equal(42, gotReviewed)
			assert.Equal(7, gotExcluded)
			assert.NotEqual(localMachine, updatedBy)
		})
	}
}

func TestIntegration_RemoteJobRerunClearsUnreadableReviewHold(t *testing.T) { //nolint:paralleltest // owns the PostgreSQL schema
	env := newIntegrationEnv(t)
	localDB, _, localMachine := newUnreadableReviewSyncDB(t, env, "unreadable-rerun-local")
	peerDB, peerRepo, _ := newUnreadableReviewSyncDB(t, env, "unreadable-rerun-peer")
	job, review := createCompletedReview(t, peerDB, peerRepo.ID,
		"unreadable-rerun", "author", "subject", "prompt", "remote summary")
	peerWorker := NewSyncWorker(peerDB, config.SyncConfig{})
	_, err := peerWorker.pushChangesWithStats(t.Context(), env.Pool, &pushCursor{})
	require.NoError(t, err)
	require.NoError(t, peerWorker.passError)
	_, err = env.Pool.pool.Exec(t.Context(), `UPDATE roborev.reviews SET
		structured_output = structured_output || '{"risk_score":0.9}'::jsonb,
		updated_at = clock_timestamp() WHERE uuid = $1`, *review.UUID)
	require.NoError(t, err)

	worker := NewSyncWorker(localDB, config.SyncConfig{})
	_, err = worker.pullChangesWithStats(t.Context(), env.Pool)
	require.NoError(t, err)
	held, err := localDB.HeldSyncItems(t.Context(), localMachine)
	require.NoError(t, err)
	require.Len(t, held, 1)

	_, err = env.Pool.pool.Exec(t.Context(), `DELETE FROM roborev.reviews WHERE uuid = $1`, *review.UUID)
	require.NoError(t, err)
	_, err = env.Pool.pool.Exec(t.Context(), `UPDATE roborev.review_jobs SET
		enqueued_at = clock_timestamp(), started_at = NULL, finished_at = NULL,
		status = 'queued', updated_at = clock_timestamp() WHERE uuid = $1`, *job.UUID)
	require.NoError(t, err)

	stats, err := worker.pullChangesWithStats(t.Context(), env.Pool)
	require.NoError(t, err)
	assert.Equal(t, 1, stats.Jobs)
	held, err = localDB.HeldSyncItems(t.Context(), localMachine)
	require.NoError(t, err)
	assert.Empty(t, held, "a remote rerun supersedes the unreadable review")
	var count int
	require.NoError(t, localDB.QueryRowContext(t.Context(),
		`SELECT count(*) FROM reviews WHERE job_id = ?`, job.ID).Scan(&count))
	assert.Zero(t, count)
}

func TestIntegration_HeldReviewEditPreservesRemoteDocument(t *testing.T) { //nolint:paralleltest // owns the PostgreSQL schema
	for _, writePath := range []string{"single", "batch"} {
		t.Run(writePath, func(t *testing.T) {
			env := newIntegrationEnv(t)
			localDB, _, localMachine := newUnreadableReviewSyncDB(t, env, "held-edit-local")
			peerDB, peerRepo, _ := newUnreadableReviewSyncDB(t, env, "held-edit-peer")
			job, peerReview := createCompletedReview(t, peerDB, peerRepo.ID,
				"held-edit-review", "author", "subject", "prompt", "remote summary")
			peerWorker := NewSyncWorker(peerDB, config.SyncConfig{})
			_, err := peerWorker.pushChangesWithStats(t.Context(), env.Pool, &pushCursor{})
			require.NoError(t, err)
			require.NoError(t, peerWorker.passError)
			worker := NewSyncWorker(localDB, config.SyncConfig{})
			_, err = worker.pullChangesWithStats(t.Context(), env.Pool)
			require.NoError(t, err)

			_, err = env.Pool.pool.Exec(t.Context(), `UPDATE roborev.reviews SET
				structured_output = jsonb_set(
					structured_output || '{"risk_score":0.9}'::jsonb,
					'{schema_version}', '5'::jsonb, true),
				output = 'remote content', verdict_bool = true,
				reviewed_file_count = 42, excluded_file_count = 7,
				updated_at = clock_timestamp() WHERE uuid = $1`, *peerReview.UUID)
			require.NoError(t, err)
			var remoteDocument string
			require.NoError(t, env.Pool.pool.QueryRow(t.Context(),
				`SELECT structured_output::text FROM roborev.reviews WHERE uuid = $1`, *peerReview.UUID).Scan(&remoteDocument))
			require.NoError(t, env.Pool.maintainLegacyReviews(t.Context(), false))
			var retainedDocument string
			require.NoError(t, env.Pool.pool.QueryRow(t.Context(),
				`SELECT structured_output::text FROM roborev.reviews WHERE uuid = $1`, *peerReview.UUID).Scan(&retainedDocument))
			assert.JSONEq(t, remoteDocument, retainedDocument, "legacy maintenance must preserve documents from newer readers")
			_, err = worker.pullChangesWithStats(t.Context(), env.Pool)
			require.NoError(t, err)
			held, err := localDB.HeldSyncItems(t.Context(), localMachine)
			require.NoError(t, err)
			require.Len(t, held, 1)

			now := time.Now().UTC()
			_, err = localDB.ExecContext(t.Context(), `UPDATE reviews SET closed = 1,
				reviewed_file_count = 11, excluded_file_count = 13, synced_at = NULL,
				updated_by_machine_id = ?, updated_at = ? WHERE uuid = ?`,
				localMachine, now.Format(time.RFC3339Nano), *peerReview.UUID)
			require.NoError(t, err)
			pending, err := localDB.GetReviewsToSync(localMachine, 10)
			require.NoError(t, err)
			require.Len(t, pending, 1)
			assert.True(t, pending[0].PreserveRemoteContent)
			if writePath == "single" {
				require.NoError(t, env.Pool.UpsertReview(t.Context(), pending[0]))
			} else {
				success, err := env.Pool.BatchUpsertReviews(t.Context(), pending)
				require.NoError(t, err)
				require.Equal(t, []bool{true}, success)
			}
			require.NoError(t, localDB.MarkReviewsSynced(pending))
			held, err = localDB.HeldSyncItems(t.Context(), localMachine)
			require.NoError(t, err)
			require.Len(t, held, 1, "acknowledging a close must keep the unreadable review held")

			var gotDocument, gotOutput string
			var gotClosed, gotVerdict bool
			var gotReviewed, gotExcluded int
			var updatedBy uuid.UUID
			require.NoError(t, env.Pool.pool.QueryRow(t.Context(), `SELECT structured_output::text, output,
				closed, verdict_bool, reviewed_file_count, excluded_file_count, updated_by_machine_id
				FROM roborev.reviews WHERE uuid = $1`, *peerReview.UUID).Scan(
				&gotDocument, &gotOutput, &gotClosed, &gotVerdict, &gotReviewed, &gotExcluded, &updatedBy))
			assert.Equal(t, remoteDocument, gotDocument)
			assert.Equal(t, "remote content", gotOutput)
			assert.True(t, gotClosed)
			assert.True(t, gotVerdict)
			assert.Equal(t, 42, gotReviewed)
			assert.Equal(t, 7, gotExcluded)
			assert.NotEqual(t, localMachine, updatedBy)

			state, found, malformed, err := readHeldReview(t.Context(), localDB, *job.UUID)
			require.NoError(t, err)
			require.True(t, found)
			require.False(t, malformed)
			state.ReaderVersion = "previous-reader"
			encoded, err := json.Marshal(state)
			require.NoError(t, err)
			require.NoError(t, localDB.SetSyncState(reviewHoldKey(*job.UUID), string(encoded)))
			_, err = env.Pool.pool.Exec(t.Context(), `UPDATE roborev.reviews SET
				structured_output = jsonb_set(
					jsonb_set(structured_output - 'risk_score', '{schema_version}', '3'::jsonb, true),
					'{summary}', to_jsonb('upgraded remote summary'::text)),
				updated_at = clock_timestamp()
				WHERE uuid = $1`, *peerReview.UUID)
			require.NoError(t, err)
			_, err = localDB.ExecContext(t.Context(), `UPDATE reviews SET updated_at = ? WHERE uuid = ?`,
				"2099-01-01T00:00:00Z", *peerReview.UUID)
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
			assert.True(t, localReview.Closed)
			assert.NotContains(t, localReview.StructuredOutput, "risk_score")
			assert.Equal(t, "upgraded remote summary", localReview.StructuredOutput["summary"])
		})
	}
}
