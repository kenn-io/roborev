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

func TestIntegration_MaintenancePreservesUnreadableAndHistoricalReviews(t *testing.T) { //nolint:paralleltest // owns the PostgreSQL schema
	assert := assert.New(t)
	env := newIntegrationEnv(t)
	localDB, _, localMachine := newUnreadableReviewSyncDB(t, env, "legacy-json-local")
	peerDB, peerRepo, _ := newUnreadableReviewSyncDB(t, env, "legacy-json-peer")
	_, review := createCompletedReview(t, peerDB, peerRepo.ID,
		"legacy-json-review", "author", "subject", "prompt", "initial output")
	futureJob, futureReview := createCompletedReview(t, peerDB, peerRepo.ID,
		"future-json-review", "author", "subject", "prompt", "initial output")
	unreadableJob, unreadableReview := createCompletedReview(t, peerDB, peerRepo.ID,
		"unreadable-maintenance-review", "author", "subject", "prompt", "initial output")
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
	_, err = env.Pool.pool.Exec(t.Context(), `UPDATE roborev.reviews SET
		structured_output = structured_output || '{"risk_score":0.9}'::jsonb,
		updated_at = clock_timestamp() WHERE uuid = $1`, *unreadableReview.UUID)
	require.NoError(t, err)
	_, err = env.Pool.pool.Exec(t.Context(), `DELETE FROM sync_metadata WHERE key = $1`, legacyReviewScanKey)
	require.NoError(t, err)
	var originalUnreadableDocument string
	require.NoError(t, env.Pool.pool.QueryRow(t.Context(),
		`SELECT structured_output::text FROM roborev.reviews WHERE uuid = $1`, *unreadableReview.UUID).Scan(&originalUnreadableDocument))
	require.NoError(t, env.Pool.maintainLegacyReviews(t.Context(), false))

	var output, raw string
	require.NoError(t, env.Pool.pool.QueryRow(t.Context(), `SELECT output, structured_output::text
		FROM roborev.reviews WHERE uuid = $1`, *review.UUID).Scan(&output, &raw))
	assert.Empty(output)
	var document map[string]any
	require.NoError(t, json.Unmarshal([]byte(raw), &document))
	legacy, ok := document["legacy"].(map[string]any)
	require.True(t, ok)
	markdown, ok := legacy["markdown"].(string)
	require.True(t, ok)
	assert.JSONEq(historicalJSON, markdown)
	var futureOutput, futureStructuredOutput string
	var futureStructuredOutputIsNull bool
	require.NoError(t, env.Pool.pool.QueryRow(t.Context(), `SELECT output, structured_output IS NULL, structured_output::text
		FROM roborev.reviews WHERE uuid = $1`, *futureReview.UUID).Scan(
		&futureOutput, &futureStructuredOutputIsNull, &futureStructuredOutput))
	assert.Empty(futureOutput)
	assert.False(futureStructuredOutputIsNull)
	assert.JSONEq(futureJSON, futureStructuredOutput,
		"maintenance must preserve newer output-only JSON as a structured document")
	var retainedUnreadableDocument string
	require.NoError(t, env.Pool.pool.QueryRow(t.Context(),
		`SELECT structured_output::text FROM roborev.reviews WHERE uuid = $1`, *unreadableReview.UUID).Scan(&retainedUnreadableDocument))
	assert.JSONEq(originalUnreadableDocument, retainedUnreadableDocument,
		"maintenance must preserve unreadable structured output")

	worker := NewSyncWorker(localDB, config.SyncConfig{})
	firstPass, err := worker.pullChangesWithStats(t.Context(), env.Pool)
	require.NoError(t, err)
	assert.Equal(1, firstPass.Reviews, "only the historical review should import before upgrading")
	held, err := localDB.HeldSyncItems(t.Context(), localMachine)
	require.NoError(t, err)
	heldIDs := make([]int64, len(held))
	for i := range held {
		heldIDs[i] = held[i].ID
	}
	assert.ElementsMatch([]int64{futureJob.ID, unreadableJob.ID}, heldIDs)

	_, err = env.Pool.pool.Exec(t.Context(), `UPDATE roborev.reviews SET
		structured_output = jsonb_set(
			jsonb_set(structured_output, '{schema_version}', '4'::jsonb, true),
			'{summary}', to_jsonb('upgraded future summary'::text)),
		updated_at = clock_timestamp() WHERE uuid = $1`, *futureReview.UUID)
	require.NoError(t, err)
	_, err = env.Pool.pool.Exec(t.Context(), `UPDATE roborev.reviews SET
		structured_output = structured_output - 'risk_score', updated_at = clock_timestamp()
		WHERE uuid = $1`, *unreadableReview.UUID)
	require.NoError(t, err)
	for _, jobUUID := range []uuid.UUID{*futureJob.UUID, *unreadableJob.UUID} {
		_, err = localDB.ExecContext(t.Context(), `UPDATE sync_state
			SET value = json_set(value, '$.reader_version', 'previous-reader') WHERE key = ?`, reviewHoldKey(jobUUID))
		require.NoError(t, err)
	}
	require.NoError(t, localDB.SetSyncState(SyncStateLastReviewCursor,
		formatTimestampIDCursor(time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC), 1_000_000)))
	retried, err := worker.pullChangesWithStats(t.Context(), env.Pool)
	require.NoError(t, err)
	assert.Equal(2, retried.Reviews, "held reviews must retry after the upgrade even when the cursor is past them")
	held, err = localDB.HeldSyncItems(t.Context(), localMachine)
	require.NoError(t, err)
	assert.Empty(held)
	localReview, err := localDB.GetReviewByJobID(futureJob.ID)
	require.NoError(t, err)
	require.NotNil(t, localReview)
	assert.Equal("upgraded future summary", localReview.StructuredOutput["summary"])
}

func TestIntegration_ReviewEditPreservesUnreadableRemoteDocument(t *testing.T) { //nolint:paralleltest // owns the PostgreSQL schema
	const outputOnlyFutureDocument = `{"schema_version":5,"summary":{"text":"future summary"},"verdict":"pass","findings":[]}`
	for _, tc := range []struct {
		name           string
		holdReview     bool
		holdAfterClose bool
		outputOnly     bool
	}{
		{name: "unknown member without local hold"},
		{name: "newer schema after hold", holdReview: true},
		{name: "newer schema after clock-ahead close", holdAfterClose: true},
		{name: "output-only newer schema without local hold", outputOnly: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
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

			if tc.outputOnly {
				_, err = env.Pool.pool.Exec(t.Context(), `UPDATE roborev.reviews SET
					structured_output = NULL, output = $2, verdict_bool = true,
					reviewed_file_count = 42, excluded_file_count = 7,
					updated_at = clock_timestamp() WHERE uuid = $1`, *peerReview.UUID, outputOnlyFutureDocument)
			} else if tc.holdReview || tc.holdAfterClose {
				_, err = env.Pool.pool.Exec(t.Context(), `UPDATE roborev.reviews SET
					structured_output = jsonb_set(
						structured_output || '{"risk_score":0.9}'::jsonb,
						'{schema_version}', '5'::jsonb, true),
					output = 'remote content', verdict_bool = true,
					reviewed_file_count = 42, excluded_file_count = 7,
					updated_at = clock_timestamp() WHERE uuid = $1`, *peerReview.UUID)
			} else {
				_, err = env.Pool.pool.Exec(t.Context(), `UPDATE roborev.reviews SET
					structured_output = structured_output || '{"risk_score":0.9}'::jsonb,
					reviewed_file_count = 42, excluded_file_count = 7,
					updated_at = clock_timestamp() WHERE uuid = $1`, *peerReview.UUID)
			}
			require.NoError(t, err)
			var remoteDocument, remoteOutput string
			var remoteStructuredOutputIsNull bool
			require.NoError(t, env.Pool.pool.QueryRow(t.Context(),
				`SELECT COALESCE(structured_output::text, ''), structured_output IS NULL, output
				FROM roborev.reviews WHERE uuid = $1`, *peerReview.UUID).Scan(
				&remoteDocument, &remoteStructuredOutputIsNull, &remoteOutput))
			assert.Equal(t, tc.outputOnly, remoteStructuredOutputIsNull)
			if tc.holdReview {
				_, err = worker.pullChangesWithStats(t.Context(), env.Pool)
				require.NoError(t, err)
				held, err := localDB.HeldSyncItems(t.Context(), localMachine)
				require.NoError(t, err)
				require.Len(t, held, 1)
			}

			now := time.Now().UTC()
			if tc.holdAfterClose {
				now = time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC)
			}
			_, err = localDB.ExecContext(t.Context(), `UPDATE reviews SET closed = 1,
				reviewed_file_count = 11, excluded_file_count = 13, synced_at = NULL,
				updated_by_machine_id = ?, updated_at = ? WHERE uuid = ?`,
				localMachine, now.Format(time.RFC3339Nano), *peerReview.UUID)
			require.NoError(t, err)
			pending, err := localDB.GetReviewsToSync(localMachine, 10)
			require.NoError(t, err)
			require.Len(t, pending, 1)
			if !tc.holdReview {
				assert.False(t, pending[0].PreserveRemoteContent,
					"the client has no local hold for this remote document")
			}
			success, err := env.Pool.BatchUpsertReviews(t.Context(), pending)
			require.NoError(t, err)
			require.Equal(t, []bool{true}, success)
			if tc.holdReview || tc.holdAfterClose {
				require.NoError(t, localDB.MarkReviewsSynced(pending))
			}

			var gotDocument, gotOutput string
			var gotClosed bool
			var gotStructuredOutputIsNull bool
			var gotReviewed, gotExcluded int
			var updatedBy uuid.UUID
			require.NoError(t, env.Pool.pool.QueryRow(t.Context(), `SELECT COALESCE(structured_output::text, ''),
				structured_output IS NULL, output, closed, reviewed_file_count, excluded_file_count,
				updated_by_machine_id
				FROM roborev.reviews WHERE uuid = $1`, *peerReview.UUID).Scan(
				&gotDocument, &gotStructuredOutputIsNull, &gotOutput, &gotClosed, &gotReviewed, &gotExcluded, &updatedBy))
			if tc.outputOnly {
				assert.Empty(t, gotDocument)
				assert.True(t, gotStructuredOutputIsNull)
				assert.Equal(t, remoteOutput, gotOutput)
			} else {
				assert.JSONEq(t, remoteDocument, gotDocument)
				assert.False(t, gotStructuredOutputIsNull)
			}
			if tc.holdReview || tc.holdAfterClose {
				assert.Equal(t, "remote content", gotOutput)
			}
			assert.True(t, gotClosed)
			assert.Equal(t, 42, gotReviewed)
			assert.Equal(t, 7, gotExcluded)
			assert.NotEqual(t, localMachine, updatedBy)

			if tc.holdAfterClose {
				pulled, err := worker.pullChangesWithStats(t.Context(), env.Pool)
				require.NoError(t, err)
				assert.Zero(t, pulled.Reviews)
				held, err := localDB.HeldSyncItems(t.Context(), localMachine)
				require.NoError(t, err)
				require.Len(t, held, 1)
				localReview, err := localDB.GetReviewByJobID(job.ID)
				require.NoError(t, err)
				require.NotNil(t, localReview)
				assert.True(t, localReview.Closed, "the pending close must remain local while the review is held")
			}

			if tc.holdReview || tc.holdAfterClose {
				_, err = localDB.ExecContext(t.Context(), `UPDATE sync_state
					SET value = json_set(value, '$.reader_version', 'previous-reader') WHERE key = ?`, reviewHoldKey(*job.UUID))
				require.NoError(t, err)
				_, err = env.Pool.pool.Exec(t.Context(), `UPDATE roborev.reviews SET
					structured_output = jsonb_set(
						jsonb_set(structured_output - 'risk_score', '{schema_version}', '3'::jsonb, true),
						'{summary}', to_jsonb('upgraded remote summary'::text)),
					updated_at = clock_timestamp()
					WHERE uuid = $1`, *peerReview.UUID)
				require.NoError(t, err)
				if !tc.holdAfterClose {
					_, err = localDB.ExecContext(t.Context(), `UPDATE reviews SET updated_at = ? WHERE uuid = ?`,
						"2099-01-01T00:00:00Z", *peerReview.UUID)
					require.NoError(t, err)
				}
				require.NoError(t, localDB.SetSyncState(SyncStateLastReviewCursor,
					formatTimestampIDCursor(time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC), 1_000_000)))
				retried, err := worker.pullChangesWithStats(t.Context(), env.Pool)
				require.NoError(t, err)
				assert.Equal(t, 1, retried.Reviews)
				held, err := localDB.HeldSyncItems(t.Context(), localMachine)
				require.NoError(t, err)
				assert.Empty(t, held)
				localReview, err := localDB.GetReviewByJobID(job.ID)
				require.NoError(t, err)
				assert.True(t, localReview.Closed)
				assert.NotContains(t, localReview.StructuredOutput, "risk_score")
				assert.Equal(t, "upgraded remote summary", localReview.StructuredOutput["summary"])
			}
		})
	}
}
