package storage

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUpsertPulledResponse_MissingParentJob(t *testing.T) {
	t.Parallel()
	// This test verifies that UpsertPulledResponse gracefully handles responses
	// for jobs that don't exist locally (returns nil, doesn't error)
	db := openTestDB(t)
	defer db.Close()

	// Try to upsert a response for a job that doesn't exist
	nonexistentJobUUID := testUUID("missing-parent-job")
	response := PulledResponse{
		UUID:            testUUID("missing-parent-response"),
		JobUUID:         nonexistentJobUUID,
		Responder:       "human",
		Response:        "Test response for missing job",
		SourceMachineID: testUUID("missing-parent-machine"),
		CreatedAt:       time.Now(),
	}

	// Should return nil (not error) for missing parent job
	err := db.UpsertPulledResponse(response)
	require.NoError(t, err, "Expected nil error for missing parent job")

	// Verify no response was inserted
	var count int
	err = db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM responses WHERE uuid = ?`, response.UUID).Scan(&count)
	require.NoError(t, err, "Failed to count responses")
	assert.Equal(t, 0, count, "Expected 0 responses for missing parent job")
}

func TestUpsertPulledResponse_WithParentJob(t *testing.T) {
	t.Parallel()
	// This test verifies UpsertPulledResponse works when the parent job exists
	h := newSyncTestHelper(t)
	job := h.createPendingJob("parent-job-sha")

	// Upsert a response for the existing job
	response := PulledResponse{
		UUID:            testUUID("existing-parent-response"),
		JobUUID:         *job.UUID,
		Responder:       "human",
		Response:        "Test response for existing job",
		Source:          ResponseSourceRemoteBrowser,
		SourceMachineID: testUUID("existing-parent-machine"),
		CreatedAt:       time.Now(),
	}

	err := h.db.UpsertPulledResponse(response)
	require.NoError(t, err, "UpsertPulledResponse failed: %v")

	// Verify response was inserted
	var count int
	var source string
	err = h.db.QueryRowContext(t.Context(),
		`SELECT COUNT(*), MAX(source) FROM responses WHERE uuid = ?`, response.UUID,
	).Scan(&count, &source)
	require.NoError(t, err, "Failed to count responses: %v")

	assert.Equal(t, 1, count)
	assert.Equal(t, ResponseSourceRemoteBrowser, source)
}

func TestSyncCursorLookbackDefaultAndOverride(t *testing.T) { //nolint:paralleltest // t.Setenv of ROBOREV_SYNC_CURSOR_LOOKBACK
	t.Setenv(syncCursorLookbackEnv, "")
	assert.Equal(t, defaultSyncCursorLookback, syncCursorLookback())

	t.Setenv(syncCursorLookbackEnv, "30s")
	assert.Equal(t, 30*time.Second, syncCursorLookback())

	t.Setenv(syncCursorLookbackEnv, "bad")
	assert.Equal(t, defaultSyncCursorLookback, syncCursorLookback())
}

func TestRewindResponseCursorRewindsTimestampAndResetsLegacyID(t *testing.T) {
	t.Parallel()
	cursorTime := time.Date(2026, 5, 30, 12, 0, 0, 0, time.UTC)
	cursor := formatTimestampIDCursor(cursorTime, 42)

	assert.Equal(t, formatTimestampIDCursor(cursorTime.Add(-30*time.Second), 42), rewindResponseCursor(cursor, 30*time.Second))
	assert.Empty(t, rewindResponseCursor("42", 30*time.Second))
	assert.Empty(t, responseCursorForMax("42"))
	assert.Equal(t, cursor, responseCursorForMax(cursor))
}

// TestClearAllSyncedAt verifies that ClearAllSyncedAt clears synced_at
// on all tables (jobs, reviews, responses).
func TestClearAllSyncedAt(t *testing.T) {
	t.Parallel()
	h := newSyncTestHelper(t)

	// Create a synced parent job with a review so its response can be held.
	job := h.createCompletedJob("clear-test-sha")
	require.NoError(t, h.db.MarkJobSynced(job.ID))

	// Add a response
	responseID, err := h.db.AddCommentToJob(job.ID, "user", "test response")
	require.NoError(t, err, "AddCommentToJob failed: %v")

	// Hold a separate unsynced job.
	heldJob := h.createCompletedJob("clear-held-job")
	jobs, err := h.db.GetJobsToSync(h.machineID, 100)
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	assert.Equal(t, heldJob.ID, jobs[0].ID)
	require.NoError(t, h.db.HoldJob(t.Context(), NewJobSyncMark(jobs[0]), "refused"))
	require.NoError(t, h.db.HoldComment(t.Context(), responseID.ID, "refused"))
	require.NoError(t, h.db.HoldExperiment(t.Context(), "prompt-v2", "definition conflict"))
	held, err := h.db.HeldSyncItems(t.Context(), h.machineID)
	require.NoError(t, err)
	require.Len(t, held, 3)
	assert.Equal(t, "definition conflict", held[0].Reason)

	// Mark the remaining job and both reviews as synced.
	require.NoError(t, h.db.MarkJobSynced(heldJob.ID))
	for _, syncedJob := range []*ReviewJob{job, heldJob} {
		review, getErr := h.db.GetReviewByJobID(syncedJob.ID)
		require.NoError(t, getErr)
		require.NoError(t, h.db.MarkReviewSynced(review.ID))
	}

	// Verify nothing needs to sync
	jobs, _ = h.db.GetJobsToSync(h.machineID, 100)
	assert.Empty(t, jobs)
	reviews, _ := h.db.GetReviewsToSync(h.machineID, 100)
	assert.Empty(t, reviews)

	// Clear all synced_at
	if err := h.db.ClearAllSyncedAt(); err != nil {
		require.NoError(t, err, "ClearAllSyncedAt failed: %v")
	}

	held, err = h.db.HeldSyncItems(t.Context(), h.machineID)
	require.NoError(t, err)
	assert.Empty(t, held)

	// Now everything should need to sync again
	jobs, err = h.db.GetJobsToSync(h.machineID, 100)
	require.NoError(t, err, "GetJobsToSync failed: %v")

	assert.Len(t, jobs, 2)

	// Mark job synced so reviews become available
	if err := h.db.MarkJobSynced(job.ID); err != nil {
		require.NoError(t, err, "MarkJobSynced failed: %v")
	}

	reviews, err = h.db.GetReviewsToSync(h.machineID, 100)
	require.NoError(t, err, "GetReviewsToSync failed: %v")

	assert.Len(t, reviews, 1)

	responses, err := h.db.GetCommentsToSync(h.machineID, 100)
	require.NoError(t, err, "GetCommentsToSync failed: %v")

	assert.Len(t, responses, 1)
}

// TestBatchMarkSynced verifies the batch MarkXSynced functions work correctly.
func TestBatchMarkSynced(t *testing.T) {
	t.Parallel()
	h := newSyncTestHelper(t)

	// Create multiple jobs with reviews and responses
	var jobs []*ReviewJob
	for i := range 5 {
		job := h.createCompletedJob(fmt.Sprintf("batch-test-sha-%d", i))
		jobs = append(jobs, job)
		_, err := h.db.AddCommentToJob(job.ID, "user", fmt.Sprintf("response %d", i))
		require.NoError(t, err, "AddCommentToJob failed: %v")

	}

	t.Run("MarkJobsSynced marks multiple jobs", func(t *testing.T) {
		// Get jobs to sync before
		toSync, err := h.db.GetJobsToSync(h.machineID, 100)
		require.NoError(t, err, "GetJobsToSync failed: %v")

		assert.Len(t, toSync, 5)

		// Mark first 3 as synced, carrying each job's snapshot updated_at.
		markIDs := map[int64]bool{jobs[0].ID: true, jobs[1].ID: true, jobs[2].ID: true}
		var marks []JobSyncMark
		for _, j := range toSync {
			if markIDs[j.ID] {
				marks = append(marks, NewJobSyncMark(j))
			}
		}
		require.NoError(t, h.db.MarkJobsSynced(marks), "MarkJobsSynced failed")

		// Verify only 2 jobs left to sync
		toSync, err = h.db.GetJobsToSync(h.machineID, 100)
		require.NoError(t, err, "GetJobsToSync failed: %v")

		assert.Len(t, toSync, 2)
	})

	t.Run("MarkReviewsSynced marks multiple reviews", func(t *testing.T) {
		// Get reviews for synced jobs
		reviews, err := h.db.GetReviewsToSync(h.machineID, 100)
		require.NoError(t, err, "GetReviewsToSync failed: %v")

		assert.Len(t, reviews, 3)

		require.NoError(t, h.db.MarkReviewsSynced(reviews))

		// Verify no reviews left to sync (for synced jobs)
		reviews, err = h.db.GetReviewsToSync(h.machineID, 100)
		require.NoError(t, err, "GetReviewsToSync failed: %v")

		assert.Empty(t, reviews)
	})

	t.Run("MarkCommentsSynced marks multiple comments", func(t *testing.T) {
		// Get responses for synced jobs
		responses, err := h.db.GetCommentsToSync(h.machineID, 100)
		require.NoError(t, err, "GetCommentsToSync failed: %v")

		assert.Len(t, responses, 3)

		// Mark all 3 as synced
		responseIDs := make([]int64, len(responses))
		for i, r := range responses {
			responseIDs[i] = r.ID
		}
		if err := h.db.MarkCommentsSynced(responseIDs); err != nil {
			require.NoError(t, err, "MarkCommentsSynced failed: %v")
		}

		// Verify no responses left to sync (for synced jobs)
		responses, err = h.db.GetCommentsToSync(h.machineID, 100)
		require.NoError(t, err, "GetCommentsToSync failed: %v")

		assert.Empty(t, responses)
	})

	t.Run("empty slice is no-op", func(t *testing.T) {
		// Empty slices should not error
		if err := h.db.MarkJobsSynced([]JobSyncMark{}); err != nil {
			require.NoError(t, err)
		}
		if err := h.db.MarkReviewsSynced(nil); err != nil {
			require.NoError(t, err)
		}
		if err := h.db.MarkCommentsSynced([]int64{}); err != nil {
			require.NoError(t, err)
		}
	})
}

// TestMarkJobsSyncedSkipsRowsChangedSinceSnapshot verifies the push-cursor
// guard: when a job's updated_at changes between the pushed snapshot and the
// mark (as happens when token usage is captured just after the job goes
// terminal), MarkJobsSynced must not advance synced_at, so the newer value is
// re-pushed on the next cycle instead of being stranded behind the cursor.
func TestMarkJobsSyncedSkipsRowsChangedSinceSnapshot(t *testing.T) {
	t.Parallel()
	h := newSyncTestHelper(t)
	job := h.createCompletedJob("cursor-race-sha")

	// Snapshot the job as the push loop would.
	snapshot, err := h.db.GetJobsToSync(h.machineID, 100)
	require.NoError(t, err)
	require.Len(t, snapshot, 1)
	snapshotUpdatedAt := snapshot[0].UpdatedAtRaw
	require.NotEmpty(t, snapshotUpdatedAt)
	err = h.db.HoldJob(t.Context(), NewJobSyncMark(snapshot[0]), "invalid job")
	require.NoError(t, err)
	heldBefore, err := h.db.HeldSyncItems(t.Context(), h.machineID)
	require.NoError(t, err)
	require.Len(t, heldBefore, 1)

	// A concurrent write (e.g. SaveJobTokenUsage capturing cost) bumps
	// updated_at after the snapshot was taken but before the mark runs.
	const laterUpdatedAt = "2026-06-01T00:00:00Z"
	h.setJobTimestamps(job.ID, sql.NullString{}, laterUpdatedAt)

	// Marking with the stale snapshot value must not advance synced_at.
	require.NoError(t, h.db.MarkJobsSynced([]JobSyncMark{NewJobSyncMark(snapshot[0])}))

	var syncedAt sql.NullString
	require.NoError(t, h.db.QueryRowContext(t.Context(), `SELECT synced_at FROM review_jobs WHERE id = ?`, job.ID).Scan(&syncedAt))
	assert.False(t, syncedAt.Valid, "synced_at must stay NULL for a row changed since the snapshot")

	stillToSync, err := h.db.GetJobsToSync(h.machineID, 100)
	require.NoError(t, err)
	assert.Len(t, stillToSync, 1, "changed job must remain eligible for the next push")
	held, err := h.db.HeldSyncItems(t.Context(), h.machineID)
	require.NoError(t, err)
	require.Equal(t, heldBefore, held)

	// Marking with the current updated_at advances the cursor as normal.
	currentMark := NewJobSyncMark(snapshot[0])
	currentMark.UpdatedAt = laterUpdatedAt
	require.NoError(t, h.db.MarkJobsSynced([]JobSyncMark{currentMark}))
	done, err := h.db.GetJobsToSync(h.machineID, 100)
	require.NoError(t, err)
	assert.Empty(t, done, "job marked with the matching updated_at must be synced")
	value, err := h.db.GetSyncState("held:job:" + snapshot[0].UUID.String())
	require.NoError(t, err)
	assert.Empty(t, value)
}

// TestMarkJobsSyncedSkipsCostWrittenInSameSecond covers the same-second case:
// a job is marked terminal and its token usage is captured within the same
// RFC3339 second, so updated_at is byte-identical between the pushed snapshot
// and the post-capture row. The token_usage change alone must still keep the
// row eligible so the cost is re-pushed instead of stranded.
func TestMarkJobsSyncedSkipsCostWrittenInSameSecond(t *testing.T) {
	t.Parallel()
	h := newSyncTestHelper(t)
	job := h.createCompletedJob("same-second-cost-sha")

	// Pin the row to a fixed second with no token usage, as the terminal write
	// leaves it during the capture window.
	const terminalUpdatedAt = "2026-06-07T15:26:10Z"
	_, err := h.db.ExecContext(t.Context(),
		`UPDATE review_jobs SET updated_at = ?, token_usage = NULL, synced_at = NULL WHERE id = ?`,
		terminalUpdatedAt, job.ID)
	require.NoError(t, err)

	// Snapshot the transient terminal row (token_usage NULL).
	snapshot, err := h.db.GetJobsToSync(h.machineID, 100)
	require.NoError(t, err)
	require.Len(t, snapshot, 1)
	require.Equal(t, terminalUpdatedAt, snapshot[0].UpdatedAtRaw)
	require.Empty(t, snapshot[0].TokenUsage)

	// Token usage is captured in the same second: token_usage changes but the
	// formatted updated_at second is unchanged (identical string).
	_, err = h.db.ExecContext(t.Context(),
		`UPDATE review_jobs SET token_usage = ?, updated_at = ? WHERE id = ?`,
		`{"has_cost":true,"total_cost_usd":0.5}`, terminalUpdatedAt, job.ID)
	require.NoError(t, err)

	// Marking with the snapshot (no token usage) must not advance synced_at.
	require.NoError(t, h.db.MarkJobsSynced([]JobSyncMark{NewJobSyncMark(snapshot[0])}))

	var syncedAt sql.NullString
	require.NoError(t, h.db.QueryRowContext(t.Context(), `SELECT synced_at FROM review_jobs WHERE id = ?`, job.ID).Scan(&syncedAt))
	assert.False(t, syncedAt.Valid, "synced_at must stay NULL when token usage changed in the same second")

	stillToSync, err := h.db.GetJobsToSync(h.machineID, 100)
	require.NoError(t, err)
	assert.Len(t, stillToSync, 1, "cost write must keep the job eligible for re-push")
	assert.NotEmpty(t, stillToSync[0].TokenUsage, "re-pushed snapshot must carry the captured cost")
}

// TestMarkJobsSyncedSkipsReenqueuedRowInSameSecond covers the reset race: an
// unpriced terminal job is pushed, then re-enqueued (clearing cost metadata and
// synced_at) in the same RFC3339 second, leaving updated_at and token_usage
// matching the snapshot. The status change (done -> queued) must keep the stale
// mark from restoring synced_at over the reset's NULL, so the cleared-cost rerun
// stays eligible and PostgreSQL does not keep stale spend.
func TestMarkJobsSyncedSkipsReenqueuedRowInSameSecond(t *testing.T) {
	t.Parallel()
	h := newSyncTestHelper(t)
	job := h.createCompletedJob("reenqueue-mark-race-sha")

	// Pin the terminal row to a fixed second with no cost (unpriced done).
	const sameSecond = "2026-06-07T15:26:10Z"
	_, err := h.db.ExecContext(t.Context(),
		`UPDATE review_jobs SET updated_at = ?, token_usage = NULL, synced_at = NULL WHERE id = ?`,
		sameSecond, job.ID)
	require.NoError(t, err)

	// Snapshot it as the push loop would.
	snapshot, err := h.db.GetJobsToSync(h.machineID, 100)
	require.NoError(t, err)
	require.Len(t, snapshot, 1)
	mark := NewJobSyncMark(snapshot[0])

	// Re-enqueue in the same second: clears cost metadata and synced_at.
	// ReenqueueJob also sets updated_at, so pin it back to the same second; now
	// updated_at and token_usage alone would still match the snapshot.
	require.NoError(t, h.db.ReenqueueJob(job.ID, ReenqueueOpts{}))
	_, err = h.db.ExecContext(t.Context(), `UPDATE review_jobs SET updated_at = ? WHERE id = ?`, sameSecond, job.ID)
	require.NoError(t, err)

	require.NoError(t, h.db.MarkJobsSynced([]JobSyncMark{mark}))

	var syncedAt sql.NullString
	require.NoError(t, h.db.QueryRowContext(t.Context(), `SELECT synced_at FROM review_jobs WHERE id = ?`, job.ID).Scan(&syncedAt))
	assert.False(t, syncedAt.Valid,
		"reset synced_at=NULL must survive: a stale mark cannot match the re-enqueued row")
}

// TestMarkJobsSyncedSkipsRowWithChangedAttemptMarkers verifies the snapshot guard
// also pins the specific attempt: if session_id or agent_invoked changed since
// the push (as a same-second re-completion would) while updated_at, token_usage,
// and status stay identical, MarkJobsSynced must not advance synced_at.
func TestMarkJobsSyncedSkipsRowWithChangedAttemptMarkers(t *testing.T) {
	t.Parallel()
	const fixedSecond = "2026-06-07T15:26:10Z"
	cases := []struct {
		name    string
		diverge func(t *testing.T, h *syncTestHelper, jobID int64)
	}{
		{
			name: "session_id changed",
			diverge: func(t *testing.T, h *syncTestHelper, jobID int64) {
				_, err := h.db.ExecContext(t.Context(), `UPDATE review_jobs SET session_id = 's2' WHERE id = ?`, jobID)
				require.NoError(t, err)
			},
		},
		{
			name: "agent_invoked changed",
			diverge: func(t *testing.T, h *syncTestHelper, jobID int64) {
				_, err := h.db.ExecContext(t.Context(), `UPDATE review_jobs SET agent_invoked = 0 WHERE id = ?`, jobID)
				require.NoError(t, err)
			},
		},
		{
			name: "enqueue time changed",
			diverge: func(t *testing.T, h *syncTestHelper, jobID int64) {
				_, err := h.db.ExecContext(t.Context(), `UPDATE review_jobs SET enqueued_at = ? WHERE id = ?`, preciseTimestampAt(time.Now().Add(time.Hour)), jobID)
				require.NoError(t, err)
			},
		},
		{
			name: "producing machine changed",
			diverge: func(t *testing.T, h *syncTestHelper, jobID int64) {
				_, err := h.db.ExecContext(t.Context(), `UPDATE review_jobs SET source_machine_id = ? WHERE id = ?`, testUUID("other-executor"), jobID)
				require.NoError(t, err)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newSyncTestHelper(t)
			job := h.createCompletedJob("attempt-marker-sha")

			// A pushed terminal attempt with a known session and agent marker.
			_, err := h.db.ExecContext(t.Context(),
				`UPDATE review_jobs SET updated_at = ?, token_usage = NULL,
				     session_id = 's1', agent_invoked = 1, synced_at = NULL WHERE id = ?`,
				fixedSecond, job.ID)
			require.NoError(t, err)

			snapshot, err := h.db.GetJobsToSync(h.machineID, 100)
			require.NoError(t, err)
			require.Len(t, snapshot, 1)
			mark := NewJobSyncMark(snapshot[0])

			// The attempt marker changes in the same second; nothing else does.
			tc.diverge(t, h, job.ID)

			require.NoError(t, h.db.MarkJobsSynced([]JobSyncMark{mark}))

			var syncedAt sql.NullString
			require.NoError(t, h.db.QueryRowContext(t.Context(),
				`SELECT synced_at FROM review_jobs WHERE id = ?`, job.ID).Scan(&syncedAt))
			assert.False(t, syncedAt.Valid,
				"synced_at must stay NULL when %s since the snapshot", tc.name)
		})
	}
}

// TestMarkJobsSyncedSkipsSameSecondRecompletionWithChangedAttemptMetadata covers
// a stale push snapshot followed by a same-second terminal re-completion from an
// unpriced, sessionless agent. The existing cost guard fields can all match the
// stale snapshot, so attempt metadata must also pin the exact row that was pushed.
func TestMarkJobsSyncedSkipsSameSecondRecompletionWithChangedAttemptMetadata(t *testing.T) {
	t.Parallel()
	const fixedSecond = "2026-06-07T15:26:10Z"
	const originalStartedAt = "2026-06-07T15:26:09Z"
	const changedStartedAt = "2026-06-07T15:26:10Z"
	const changedFinishedAt = "2026-06-07T15:26:11Z"

	cases := []struct {
		name    string
		diverge string
	}{
		{name: "agent changed", diverge: `agent = 'claude'`},
		{name: "model changed", diverge: `model = 'gpt-5'`},
		{name: "provider changed", diverge: `provider = 'anthropic'`},
		{name: "error changed", diverge: `error = 'new failure'`},
		{name: "started_at changed", diverge: `started_at = '` + changedStartedAt + `'`},
		{name: "finished_at changed", diverge: `finished_at = '` + changedFinishedAt + `'`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newSyncTestHelper(t)
			job := h.createCompletedJob("same-second-recompletion-sha")

			_, err := h.db.ExecContext(t.Context(),
				`UPDATE review_jobs SET updated_at = ?, token_usage = NULL,
				     status = 'failed', session_id = NULL, agent_invoked = 1,
				     agent = 'codex', model = 'o3', provider = 'openai',
				     error = 'old failure', started_at = ?, finished_at = ?,
				     synced_at = NULL
				 WHERE id = ?`,
				fixedSecond, originalStartedAt, fixedSecond, job.ID)
			require.NoError(t, err)

			snapshot, err := h.db.GetJobsToSync(h.machineID, 100)
			require.NoError(t, err)
			require.Len(t, snapshot, 1)
			mark := NewJobSyncMark(snapshot[0])

			_, err = h.db.ExecContext(t.Context(),
				`UPDATE review_jobs SET `+tc.diverge+`,
				     updated_at = ?, token_usage = NULL,
				     status = 'failed', session_id = NULL, agent_invoked = 1
				 WHERE id = ?`,
				fixedSecond, job.ID)
			require.NoError(t, err)

			require.NoError(t, h.db.MarkJobsSynced([]JobSyncMark{mark}))

			var syncedAt sql.NullString
			require.NoError(t, h.db.QueryRowContext(t.Context(),
				`SELECT synced_at FROM review_jobs WHERE id = ?`, job.ID).Scan(&syncedAt))
			assert.False(t, syncedAt.Valid,
				"synced_at must stay NULL when %s since the pushed snapshot", tc.name)
		})
	}
}

// TestSaveJobTokenUsageInvalidatesSyncCursor covers the ordering where the cost
// capture lands after MarkJobsSynced. The job is already marked synced with
// updated_at in the same RFC3339 second as synced_at, so the cursor comparison
// alone (updated_at > synced_at) can never re-select it. SaveJobTokenUsage must
// clear synced_at so the cost still reaches PostgreSQL.
func TestSaveJobTokenUsageInvalidatesSyncCursor(t *testing.T) {
	t.Parallel()
	h := newSyncTestHelper(t)
	job := h.createCompletedJob("post-mark-cost-sha")

	// Model a job already marked synced under a known session, with updated_at
	// in the same second as synced_at, so the cursor would never re-select it
	// on its own.
	const sameSecond = "2026-06-07T15:26:10Z"
	_, err := h.db.ExecContext(t.Context(),
		`UPDATE review_jobs SET session_id = ?, synced_at = ?, updated_at = ? WHERE id = ?`,
		"sess-1", sameSecond, sameSecond, job.ID)
	require.NoError(t, err)

	before, err := h.db.GetJobsToSync(h.machineID, 100)
	require.NoError(t, err)
	require.Empty(t, before, "precondition: synced_at == updated_at must not re-select")

	// A token-usage capture lands after the mark, in the same second.
	require.NoError(t, h.db.SaveJobTokenUsage(job.ID, "sess-1", `{"has_cost":true,"total_cost_usd":0.5}`))

	var syncedAt sql.NullString
	require.NoError(t, h.db.QueryRowContext(t.Context(), `SELECT synced_at FROM review_jobs WHERE id = ?`, job.ID).Scan(&syncedAt))
	assert.False(t, syncedAt.Valid, "token-usage write must clear synced_at")

	after, err := h.db.GetJobsToSync(h.machineID, 100)
	require.NoError(t, err)
	require.Len(t, after, 1, "cost write after marking synced must re-select the job")
	assert.NotEmpty(t, after[0].TokenUsage, "re-selected snapshot carries the captured cost")
}

// TestGetReviewsToSync_RequiresJobSynced verifies that reviews are only
// returned when their parent job has been synced (j.synced_at IS NOT NULL).
func TestGetReviewsToSync_RequiresJobSynced(t *testing.T) {
	t.Parallel()
	h := newSyncTestHelper(t)

	// Create a completed job (not synced yet)
	job := h.createCompletedJob("sync-order-sha")

	// Before job is synced, GetReviewsToSync should return nothing
	reviews, err := h.db.GetReviewsToSync(h.machineID, 100)
	require.NoError(t, err, "GetReviewsToSync failed: %v")

	assert.Empty(t, reviews)

	// Mark job as synced
	if err := h.db.MarkJobSynced(job.ID); err != nil {
		require.NoError(t, err, "Failed to mark job synced: %v")
	}

	// Now GetReviewsToSync should return the review
	reviews, err = h.db.GetReviewsToSync(h.machineID, 100)
	require.NoError(t, err, "GetReviewsToSync failed: %v")

	assert.Len(t, reviews, 1)
	require.NotNil(t, reviews[0].VerdictBool)
	assert.False(t, *reviews[0].VerdictBool)
}

func TestUpsertPulledReviewUsesStoredVerdict(t *testing.T) {
	t.Parallel()
	h := newSyncTestHelper(t)
	job := h.createPendingJob("stored-review-verdict")
	setStatus(t, h.db, job.ID, JobStatusDone)

	require.NoError(t, h.db.UpsertPulledReview(PulledReview{
		JobEnqueuedAt: storedJobEnqueuedAt(t, h.db, job.ID), JobSourceMachineID: storedJobSourceMachineID(t, h.db, job.ID),
		StructuredOutput:   reviewFixtureJSON("No issues found."),
		UUID:               testUUID("stored-review-verdict"),
		JobUUID:            *job.UUID,
		Agent:              "test",
		Output:             "No issues found.",
		VerdictBool:        new(false),
		UpdatedByMachineID: testUUID("stored-review-machine"),
		CreatedAt:          time.Now(),
		UpdatedAt:          time.Now(),
	}))

	review, err := h.db.GetReviewByJobID(job.ID)
	require.NoError(t, err)
	assert.Equal(t, VerdictFail, review.Verdict())
}

func TestUpsertPulledReviewIgnoresMarkdown(t *testing.T) {
	t.Parallel()
	t.Run("without existing review", func(t *testing.T) {
		h := newSyncTestHelper(t)
		job := h.createPendingJob("legacy-pulled-review")
		setStatus(t, h.db, job.ID, JobStatusDone)
		const prose = "I am unable to read the diff."
		incoming := PulledReview{
			JobEnqueuedAt: storedJobEnqueuedAt(t, h.db, job.ID), JobSourceMachineID: storedJobSourceMachineID(t, h.db, job.ID),
			UUID: testUUID("legacy-pulled-review"), JobUUID: *job.UUID,
			Agent: "test", Output: prose,
			VerdictBool: new(false), UpdatedByMachineID: testUUID("remote-machine"),
			CreatedAt: time.Now(), UpdatedAt: time.Now(),
		}
		require.NoError(t, h.db.UpsertPulledReview(incoming))
		_, err := h.db.GetReviewByJobID(job.ID)
		require.ErrorIs(t, err, sql.ErrNoRows)
		records, err := h.db.UnresolvedLegacyReviews()
		require.NoError(t, err)
		assert.Empty(t, records)
		require.NoError(t, h.db.UpsertPulledReview(incoming))
		records, err = h.db.UnresolvedLegacyReviews()
		require.NoError(t, err)
		assert.Empty(t, records)
	})
	t.Run("with existing review", func(t *testing.T) {
		h := newSyncTestHelper(t)
		now := time.Now().UTC().Truncate(time.Microsecond)
		job := PulledJob{
			UUID: testUUID("ignored-review-parent"), GitRef: "main", Agent: "test", JobType: JobTypeReview,
			Status: "done", EnqueuedAt: now, UpdatedAt: now, SourceMachineID: testUUID("peer"),
		}
		require.NoError(t, h.db.UpsertPulledJob(job, h.repo.ID, nil))
		review := PulledReview{
			UUID: testUUID("original-result"), JobUUID: job.UUID, Agent: "test",
			JobEnqueuedAt: now, JobSourceMachineID: job.SourceMachineID,
			StructuredOutput: reviewFixtureJSON("original finding"),
			CreatedAt:        now, UpdatedAt: now, UpdatedByMachineID: job.SourceMachineID,
		}
		require.NoError(t, h.db.UpsertPulledReview(review))
		review.UUID = testUUID("ignored-result")
		review.StructuredOutput = nil
		review.Output = "I am unable to read the diff."
		review.CreatedAt = now.Add(time.Second)
		review.UpdatedAt = review.CreatedAt
		require.NoError(t, h.db.UpsertPulledReview(review))
		var id string
		require.NoError(t, h.db.QueryRowContext(t.Context(), `SELECT uuid FROM reviews`).Scan(&id))
		assert.Equal(t, testUUID("original-result").String(), id)
	})
}

func TestUpsertPulledReviewHoldsNewerDocument(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		doc  string
	}{
		{
			name: "unknown member",
			doc:  `{"schema_version":4,"summary":"future review","verdict":"pass","findings":[],"risk_score":0.9}`,
		},
		{
			name: "new schema version",
			doc:  `{"schema_version":5,"summary":"future review","verdict":"pass","findings":[]}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newSyncTestHelper(t)
			now := time.Now().UTC().Truncate(time.Microsecond)
			job := PulledJob{
				UUID: testUUID("newer-document-parent"), GitRef: "main", Agent: "test", JobType: JobTypeReview,
				Status: "done", EnqueuedAt: now, UpdatedAt: now, SourceMachineID: testUUID("newer-document-machine"),
			}
			require.NoError(t, h.db.UpsertPulledJob(job, h.repo.ID, nil))
			review := PulledReview{
				UUID: testUUID("newer-document-review"), JobUUID: job.UUID, Agent: "test",
				JobEnqueuedAt: now, JobSourceMachineID: job.SourceMachineID,
				StructuredOutput: reviewFixtureJSON(tc.doc), UpdatedByMachineID: job.SourceMachineID,
				CreatedAt: now, UpdatedAt: now,
			}

			require.NoError(t, h.db.UpsertPulledReview(review))
			var count int
			require.NoError(t, h.db.QueryRowContext(t.Context(),
				`SELECT count(*) FROM reviews WHERE job_id = (SELECT id FROM review_jobs WHERE uuid = ?)`,
				job.UUID).Scan(&count))
			assert.Zero(t, count)
			held, err := h.db.HeldSyncItems(t.Context(), h.machineID)
			require.NoError(t, err)
			require.Len(t, held, 1)
			firstSince := held[0].Since
			assert.Equal(t, "review", held[0].Kind)
			assert.Contains(t, held[0].Reason, "structured review")

			// The same installed reader skips the document without changing its
			// first-held time, so overlapping cursor pulls don't retry it forever.
			review.UpdatedAt = review.UpdatedAt.Add(time.Second)
			require.NoError(t, h.db.UpsertPulledReview(review))
			held, err = h.db.HeldSyncItems(t.Context(), h.machineID)
			require.NoError(t, err)
			require.Len(t, held, 1)
			assert.Equal(t, firstSince, held[0].Since)
		})
	}
}

func TestReviewsToSyncPreservesRemoteContentForHeldEdit(t *testing.T) {
	t.Parallel()
	for _, matches := range []bool{true, false} {
		t.Run(fmt.Sprintf("matching hold %t", matches), func(t *testing.T) {
			t.Parallel()
			h := newSyncTestHelper(t)
			job := h.createCompletedJob("held-review-edit")
			require.NoError(t, h.db.MarkJobSynced(job.ID))
			review, err := h.db.GetReviewByJobID(job.ID)
			require.NoError(t, err)
			require.NoError(t, h.db.MarkReviewSynced(review.ID))
			_, err = h.db.ExecContext(t.Context(), `UPDATE reviews SET closed = 1, synced_at = NULL,
				updated_by_machine_id = ? WHERE id = ?`, h.machineID, review.ID)
			require.NoError(t, err)
			heldUUID := *review.UUID
			if !matches {
				heldUUID = testUUID("different-held-review")
			}
			state, err := json.Marshal(heldReviewState{
				ReviewUUID: heldUUID, Since: time.Now().UTC(), ReaderVersion: "older", Reason: "unknown field",
			})
			require.NoError(t, err)
			require.NoError(t, h.db.SetSyncState(reviewHoldKey(*job.UUID), string(state)))

			pending, err := h.db.GetReviewsToSync(h.machineID, 10)
			require.NoError(t, err)
			require.Len(t, pending, 1)
			assert.Equal(t, matches, pending[0].PreserveRemoteContent)
		})
	}
}

// TestGetJobsToSync_RequiresRepoIdentity verifies that jobs without a
// repo identity are still returned (the identity check happens at push time).
func TestGetJobsToSync_RequiresRepoIdentity(t *testing.T) {
	t.Parallel()
	h := newSyncTestHelper(t)

	// Create a completed job
	_ = h.createCompletedJob("identity-test-sha")

	// Verify repo has no identity initially (GetOrCreateRepo doesn't set one)
	var identity sql.NullString
	err := h.db.QueryRowContext(t.Context(), `SELECT identity FROM repos WHERE id = ?`, h.repo.ID).Scan(&identity)
	require.NoError(t, err, "Failed to query repo: %v")

	assert.False(t, identity.Valid && identity.String != "")

	// GetJobsToSync should return the job (with empty identity)
	jobs, err := h.db.GetJobsToSync(h.machineID, 100)
	require.NoError(t, err, "GetJobsToSync failed: %v")

	assert.Len(t, jobs, 1)
	assert.Empty(t, jobs[0].RepoIdentity)

	// Now set the repo identity
	if err := h.db.SetRepoIdentity(h.repo.ID, "git@github.com:test/repo.git"); err != nil {
		require.NoError(t, err, "Failed to set repo identity: %v")
	}

	// GetJobsToSync should now return the job with identity
	jobs, err = h.db.GetJobsToSync(h.machineID, 100)
	require.NoError(t, err, "GetJobsToSync failed: %v")

	assert.Len(t, jobs, 1)
	assert.Equal(t, "git@github.com:test/repo.git", jobs[0].RepoIdentity)
}

// TestSyncOrder_FullWorkflow tests the complete sync ordering:
// 1. Jobs must be synced first
// 2. Reviews can only sync after their job is synced
// 3. Responses can only sync after their job is synced
func TestSyncOrder_FullWorkflow(t *testing.T) {
	t.Parallel()
	h := newSyncTestHelper(t)

	// Set repo identity
	if err := h.db.SetRepoIdentity(h.repo.ID, "git@github.com:test/workflow.git"); err != nil {
		require.NoError(t, err, "Failed to set repo identity: %v")
	}

	// Create 3 jobs with reviews and responses
	var createdJobs []*ReviewJob
	for i := range 3 {
		job := h.createCompletedJob("workflow-sha-" + string(rune('a'+i)))
		createdJobs = append(createdJobs, job)
		// Add a response
		_, err := h.db.AddCommentToJob(job.ID, "user", "response")
		require.NoError(t, err, "Failed to add response %d: %v", i)

	}

	// Initial state: 3 jobs to sync, 0 reviews (jobs not synced), 0 responses (jobs not synced)
	jobs, err := h.db.GetJobsToSync(h.machineID, 100)
	require.NoError(t, err, "GetJobsToSync failed: %v")

	assert.Len(t, jobs, 3)

	reviews, err := h.db.GetReviewsToSync(h.machineID, 100)
	require.NoError(t, err, "GetReviewsToSync failed: %v")

	assert.Empty(t, reviews)

	responses, err := h.db.GetCommentsToSync(h.machineID, 100)
	require.NoError(t, err, "GetCommentsToSync failed: %v")

	assert.Empty(t, responses)

	// Sync first job
	if err := h.db.MarkJobSynced(createdJobs[0].ID); err != nil {
		require.NoError(t, err, "Failed to mark job synced: %v")
	}

	// Now: 2 jobs to sync, 1 review (first job synced), 1 response (first job synced)
	jobs, err = h.db.GetJobsToSync(h.machineID, 100)
	require.NoError(t, err, "GetJobsToSync failed: %v")

	assert.Len(t, jobs, 2)

	reviews, err = h.db.GetReviewsToSync(h.machineID, 100)
	require.NoError(t, err, "GetReviewsToSync failed: %v")

	assert.Len(t, reviews, 1)

	responses, err = h.db.GetCommentsToSync(h.machineID, 100)
	require.NoError(t, err, "GetCommentsToSync failed: %v")

	assert.Len(t, responses, 1)

	// Sync remaining jobs
	for _, j := range createdJobs[1:] {
		if err := h.db.MarkJobSynced(j.ID); err != nil {
			require.NoError(t, err, "Failed to mark job synced: %v")
		}
	}

	// Now: 0 jobs to sync, 3 reviews, 3 responses
	jobs, err = h.db.GetJobsToSync(h.machineID, 100)
	require.NoError(t, err, "GetJobsToSync failed: %v")

	assert.Empty(t, jobs)

	reviews, err = h.db.GetReviewsToSync(h.machineID, 100)
	require.NoError(t, err, "GetReviewsToSync failed: %v")

	assert.Len(t, reviews, 3)

	responses, err = h.db.GetCommentsToSync(h.machineID, 100)
	require.NoError(t, err, "GetCommentsToSync failed: %v")

	assert.Len(t, responses, 3)
}

func TestSyncedReviewVerdictDropsVerdictOnNonReviewOutput(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	fail := false

	verdict, noReview := syncedReviewVerdict(SyncableReview{Output: "- High: bug in a.go:1", VerdictBool: &fail})
	assert.False(noReview)
	assert.Equal(&fail, verdict)

	verdict, noReview = syncedReviewVerdict(SyncableReview{
		Output: "I am unable to read the diff file because it is ignored by configured ignore patterns.", VerdictBool: &fail,
	})
	assert.True(noReview)
	assert.Nil(verdict)

	verdict, noReview = syncedReviewVerdict(SyncableReview{Output: "No review output generated", VerdictBool: &fail})
	assert.True(noReview)
	assert.Nil(verdict)
}

func TestUpsertPulledReviewLeavesTaskOutputUnrated(t *testing.T) {
	t.Parallel()
	h := newSyncTestHelper(t)
	repo := createRepo(t, h.db, "/tmp/sync-task-repo")
	job, err := h.db.EnqueueJob(EnqueueOpts{
		RepoID: repo.ID, GitRef: "prompt", Agent: "test",
		Prompt: "summarize", JobType: JobTypeTask,
	})
	require.NoError(t, err)
	require.NotNil(t, job.UUID)
	setStatus(t, h.db, job.ID, JobStatusDone)

	require.NoError(t, h.db.UpsertPulledReview(PulledReview{
		JobEnqueuedAt: storedJobEnqueuedAt(t, h.db, job.ID), JobSourceMachineID: storedJobSourceMachineID(t, h.db, job.ID),
		UUID: testUUID("task-pulled-review"), JobUUID: *job.UUID,
		Agent: "test", Output: "Task done. No issues found.",
		VerdictBool: new(true), UpdatedByMachineID: testUUID("task-machine"),
		CreatedAt: time.Now(), UpdatedAt: time.Now(),
	}))

	var verdict sql.NullInt64
	require.NoError(t, h.db.QueryRowContext(t.Context(), `SELECT verdict_bool FROM reviews WHERE job_id = ?`, job.ID).Scan(&verdict))
	assert.False(t, verdict.Valid, "task output must stay unrated on pull, as it does locally")
}

func TestGetReviewsToSyncSkipsMarkdown(t *testing.T) {
	t.Parallel()
	for _, jobType := range []string{JobTypeReview, JobTypeGoalReview} {
		t.Run(jobType, func(t *testing.T) {
			t.Parallel()
			h := newSyncTestHelper(t)
			job := h.createCompletedJob("markdown-sync")
			require.NoError(t, h.db.MarkJobSynced(job.ID))
			_, err := h.db.ExecContext(t.Context(), `UPDATE review_jobs SET job_type = ? WHERE id = ?`, jobType, job.ID)
			require.NoError(t, err)
			_, err = h.db.ExecContext(t.Context(), `UPDATE reviews SET structured_output = NULL, output = 'Legacy Markdown' WHERE job_id = ?`, job.ID)
			require.NoError(t, err)
			reviews, err := h.db.GetReviewsToSync(h.machineID, 10)
			require.NoError(t, err)
			assert.Empty(t, reviews)
		})
	}
}

func TestHeldJobSnapshot(t *testing.T) {
	t.Parallel()
	h := newSyncTestHelper(t)
	h.createCompletedJob("held-snapshot")
	jobs, err := h.db.GetJobsToSync(h.machineID, 100)
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	mark := NewJobSyncMark(jobs[0])
	require.NoError(t, h.db.HoldJob(t.Context(), mark, "first"))
	items, err := h.db.HeldSyncItems(t.Context(), h.machineID)
	require.NoError(t, err)
	require.Len(t, items, 1)
	since := items[0].Since
	require.NoError(t, h.db.HoldJob(t.Context(), mark, "second"))
	items, err = h.db.HeldSyncItems(t.Context(), h.machineID)
	require.NoError(t, err)
	require.Len(t, items, 1)
	assert.Equal(t, since, items[0].Since)
	assert.Equal(t, "second", items[0].Reason)
}

func TestHeldJobRejectsStaleAttempt(t *testing.T) {
	t.Parallel()
	for _, priorHold := range []bool{false, true} {
		t.Run(fmt.Sprintf("prior hold %t", priorHold), func(t *testing.T) {
			t.Parallel()
			h := newSyncTestHelper(t)
			job := h.createCompletedJob("held-attempt")
			const timestamp = "2026-06-07T15:26:10Z"
			_, err := h.db.ExecContext(t.Context(), `UPDATE review_jobs SET updated_at = ?, model = 'first' WHERE id = ?`, timestamp, job.ID)
			require.NoError(t, err)
			jobs, err := h.db.GetJobsToSync(h.machineID, 100)
			require.NoError(t, err)
			require.Len(t, jobs, 1)
			mark := NewJobSyncMark(jobs[0])
			if priorHold {
				require.NoError(t, h.db.HoldJob(t.Context(), mark, "first refusal"))
			}
			_, err = h.db.ExecContext(t.Context(), `UPDATE review_jobs SET model = 'second', updated_at = ? WHERE id = ?`, timestamp, job.ID)
			require.NoError(t, err)
			require.NoError(t, h.db.HoldJob(t.Context(), mark, "stale refusal"))
			items, err := h.db.HeldSyncItems(t.Context(), h.machineID)
			require.NoError(t, err)
			if priorHold {
				require.Len(t, items, 1)
				assert.Equal(t, "first refusal", items[0].Reason)
			} else {
				assert.Empty(t, items)
			}
		})
	}
}

func TestHeldJobDoesNotFollowReusedID(t *testing.T) {
	t.Parallel()
	h := newSyncTestHelper(t)
	old := h.createPendingJob("old-held-job")
	_, err := h.db.ExecContext(t.Context(), `UPDATE review_jobs SET status = 'done' WHERE id = ?`, old.ID)
	require.NoError(t, err)
	jobs, err := h.db.GetJobsToSync(h.machineID, 100)
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	require.NoError(t, h.db.HoldJob(t.Context(), NewJobSyncMark(jobs[0]), "old refusal"))
	_, err = h.db.ExecContext(t.Context(), `DELETE FROM review_jobs WHERE id = ?`, old.ID)
	require.NoError(t, err)
	replacementUUID := testUUID("replacement-held-job")
	require.NotEqual(t, old.UUID, replacementUUID)
	_, err = h.db.ExecContext(t.Context(), `INSERT INTO review_jobs (id, uuid, repo_id, git_ref, agent, status, source_machine_id) VALUES (?, ?, ?, ?, ?, ?, ?)`, old.ID, replacementUUID, h.repo.ID, "replacement", "test", "done", h.machineID)
	require.NoError(t, err)
	items, err := h.db.HeldSyncItems(t.Context(), h.machineID)
	require.NoError(t, err)
	assert.Empty(t, items)
}

func TestHeldJobsAreScopedToMachine(t *testing.T) {
	t.Parallel()
	h := newSyncTestHelper(t)
	remote := h.createCompletedJob("remote-held-job")
	otherMachine := testUUID("other-held-machine")
	_, err := h.db.ExecContext(t.Context(), `UPDATE review_jobs SET source_machine_id = ? WHERE id = ?`, otherMachine, remote.ID)
	require.NoError(t, err)
	jobs, err := h.db.GetJobsToSync(otherMachine, 100)
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	require.NoError(t, h.db.HoldJob(t.Context(), NewJobSyncMark(jobs[0]), "refused"))
	items, err := h.db.HeldSyncItems(t.Context(), h.machineID)
	require.NoError(t, err)
	assert.Empty(t, items)
}

func TestHeldJobClearedOnRerun(t *testing.T) {
	t.Parallel()
	h := newSyncTestHelper(t)
	first := h.createCompletedJob("held-rerun")
	second := h.createCompletedJob("held-other")
	jobs, err := h.db.GetJobsToSync(h.machineID, 100)
	require.NoError(t, err)
	require.Len(t, jobs, 2)
	for _, job := range jobs {
		require.NoError(t, h.db.HoldJob(t.Context(), NewJobSyncMark(job), "refused"))
	}
	require.NoError(t, h.db.ReenqueueJob(first.ID, ReenqueueOpts{}))
	items, err := h.db.HeldSyncItems(t.Context(), h.machineID)
	require.NoError(t, err)
	require.Len(t, items, 1)
	assert.Equal(t, second.ID, items[0].ID)
}

func TestHeldItemsClearedOnRepoDelete(t *testing.T) {
	t.Parallel()
	h := newSyncTestHelper(t)
	commentJob := h.createCompletedJob("held-comment-deleted-repo")
	require.NoError(t, h.db.MarkJobSynced(commentJob.ID))
	comment, err := h.db.AddCommentToJob(commentJob.ID, "user", "refused comment")
	require.NoError(t, err)
	require.NoError(t, h.db.HoldComment(t.Context(), comment.ID, "refused"))
	job := h.createCompletedJob("held-deleted-repo")
	jobs, err := h.db.GetJobsToSync(h.machineID, 100)
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	require.NoError(t, h.db.HoldJob(t.Context(), NewJobSyncMark(jobs[0]), "refused"))
	key := "held:job:" + job.UUID.String()
	value, err := h.db.GetSyncState(key)
	require.NoError(t, err)
	require.NotEmpty(t, value)
	require.NoError(t, h.db.DeleteRepo(h.repo.ID, true))
	value, err = h.db.GetSyncState(key)
	require.NoError(t, err)
	assert.Empty(t, value)
	value, err = h.db.GetSyncState("held:comment:" + comment.UUID.String())
	require.NoError(t, err)
	assert.Empty(t, value)
}

func TestResetExhaustedHolds(t *testing.T) {
	t.Parallel()
	h := newSyncTestHelper(t)
	commentJob := h.createCompletedJob("comment-reset")
	require.NoError(t, h.db.MarkJobSynced(commentJob.ID))
	h.createCompletedJob("exhausted-reset")
	h.createCompletedJob("unexhausted-reset")
	jobs, err := h.db.GetJobsToSync(h.machineID, 100)
	require.NoError(t, err)
	require.Len(t, jobs, 2)
	for range maxJobSyncRefusals {
		require.NoError(t, h.db.HoldJob(t.Context(), NewJobSyncMark(jobs[0]), "first error"))
	}
	require.NoError(t, h.db.HoldJob(t.Context(), NewJobSyncMark(jobs[1]), "second error"))
	comment, err := h.db.AddCommentToJob(commentJob.ID, "user", "refused comment")
	require.NoError(t, err)
	for range maxJobSyncRefusals {
		require.NoError(t, h.db.HoldComment(t.Context(), comment.ID, "comment refusal"))
	}
	before, err := h.db.HeldSyncItems(t.Context(), h.machineID)
	require.NoError(t, err)
	require.Len(t, before, 3)
	require.NoError(t, h.db.ResetExhaustedHolds(t.Context()))
	after, err := h.db.HeldSyncItems(t.Context(), h.machineID)
	require.NoError(t, err)
	want := heldItemsByKindID(before)
	for _, key := range []heldSyncItemKey{{"job", jobs[0].ID}, {"comment", comment.ID}} {
		item := want[key]
		require.True(t, item.Exhausted, key)
		item.Attempts, item.Exhausted = 0, false
		want[key] = item
	}
	assert.Equal(t, want, heldItemsByKindID(after))
}

type heldSyncItemKey struct {
	kind string
	id   int64
}

func heldItemsByKindID(items []HeldSyncItem) map[heldSyncItemKey]HeldSyncItem {
	indexed := make(map[heldSyncItemKey]HeldSyncItem, len(items))
	for _, item := range items {
		indexed[heldSyncItemKey{kind: item.Kind, id: item.ID}] = item
	}
	return indexed
}
