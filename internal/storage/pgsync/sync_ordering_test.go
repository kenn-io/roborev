package pgsync

import (
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/listing"
	"go.kenn.io/roborev/internal/storage/storagetest"
	"go.kenn.io/roborev/internal/testutil"
	"go.kenn.io/roborev/pkg/structuredreview"
)

func TestUpsertPulledResponse_MissingParentJob(t *testing.T) {
	t.Parallel()
	// This test verifies that UpsertPulledResponse gracefully handles responses
	// for jobs that don't exist locally (returns nil, doesn't error)
	db := testutil.OpenTestDB(t)

	// Try to upsert a response for a job that doesn't exist
	nonexistentJobUUID := storagetest.TestUUID("missing-parent-job")
	response := PulledResponse{
		UUID:            storagetest.TestUUID("missing-parent-response"),
		JobUUID:         nonexistentJobUUID,
		Responder:       "human",
		Response:        "Test response for missing job",
		SourceMachineID: storagetest.TestUUID("missing-parent-machine"),
		CreatedAt:       time.Now(),
	}

	// Should return nil (not error) for missing parent job
	err := UpsertPulledResponse(db, response)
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
		UUID:            storagetest.TestUUID("existing-parent-response"),
		JobUUID:         *job.UUID,
		Responder:       "human",
		Response:        "Test response for existing job",
		Source:          storage.ResponseSourceRemoteBrowser,
		SourceMachineID: storagetest.TestUUID("existing-parent-machine"),
		CreatedAt:       time.Now(),
	}

	err := UpsertPulledResponse(h.db, response)
	require.NoError(t, err, "UpsertPulledResponse failed: %v")

	// Verify response was inserted
	var count int
	var source string
	err = h.db.QueryRowContext(t.Context(),
		`SELECT COUNT(*), MAX(source) FROM responses WHERE uuid = ?`, response.UUID,
	).Scan(&count, &source)
	require.NoError(t, err, "Failed to count responses: %v")

	assert.Equal(t, 1, count)
	assert.Equal(t, storage.ResponseSourceRemoteBrowser, source)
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

// TestClearOwnSyncedAt verifies that ClearOwnSyncedAt clears synced_at only on
// rows owned by this machine and leaves cached peer rows (including a peer
// review closed locally) untouched.
func TestClearOwnSyncedAt(t *testing.T) {
	t.Parallel()
	h := newSyncTestHelper(t)
	peerID := storagetest.TestUUID("peer-machine")
	now := time.Now().UTC()

	// Create a completed local job with a review and comment, then mark synced.
	job := h.createCompletedJob("clear-test-sha")
	_, err := h.db.AddCommentToJob(job.ID, "user", "test response")
	require.NoError(t, err)
	require.NoError(t, MarkJobSynced(h.db, job.ID))
	review, err := h.db.GetReviewByJobID(job.ID)
	require.NoError(t, err)
	markReviewSynced(t, h.db, review.ID)
	_, err = h.db.ExecContext(t.Context(), `UPDATE responses SET synced_at = datetime('now') WHERE job_id = ?`, job.ID)
	require.NoError(t, err)

	// Insert a cached peer job, review (closed by this machine and already
	// synced), and comment.
	peerJobUUID := storagetest.TestUUID("peer-clear-job")
	peerRevUUID := storagetest.TestUUID("peer-clear-rev")
	peerRespUUID := storagetest.TestUUID("peer-clear-resp")
	require.NoError(t, UpsertPulledJob(h.db, PulledJob{
		UUID: peerJobUUID, RepoIdentity: h.repo.Identity, GitRef: "peer-sha", Agent: "test",
		JobType: "review", Status: "done", EnqueuedAt: now, SourceMachineID: peerID, UpdatedAt: now,
	}, h.repo.ID, nil))
	docRaw, err := (structuredreview.Document{Summary: "ok", Verdict: structuredreview.VerdictPass}).MarshalJSON()
	require.NoError(t, err)
	require.NoError(t, UpsertPulledReview(h.db, PulledReview{
		UUID: peerRevUUID, JobUUID: peerJobUUID, Agent: "test", Output: "ok", Closed: true,
		StructuredOutput:   docRaw,
		UpdatedByMachineID: h.machineID, CreatedAt: now, UpdatedAt: now,
		JobEnqueuedAt: now, JobSourceMachineID: peerID,
	}))
	require.NoError(t, UpsertPulledResponse(h.db, PulledResponse{
		UUID: peerRespUUID, JobUUID: peerJobUUID, Responder: "peer", Response: "note",
		SourceMachineID: peerID, CreatedAt: now, InsertedAt: now,
	}))

	require.NoError(t, ClearOwnSyncedAt(t.Context(), h.db, h.machineID))

	// Own rows need to sync again.
	jobs, err := GetJobsToSync(h.db, h.machineID, 100)
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	assert.Equal(t, job.ID, jobs[0].ID)

	require.NoError(t, MarkJobSynced(h.db, job.ID))
	reviews, err := GetReviewsToSync(h.db, h.machineID, 100)
	require.NoError(t, err)
	require.Len(t, reviews, 1)
	assert.Equal(t, review.ID, reviews[0].ID)

	responses, err := GetCommentsToSync(h.db, h.machineID, 100)
	require.NoError(t, err)
	require.Len(t, responses, 1)

	// Peer rows keep their synced_at markers untouched (including the closed review).
	var peerJobSynced, peerRevSynced, peerRespSynced *string
	require.NoError(t, h.db.QueryRowContext(t.Context(), `SELECT synced_at FROM review_jobs WHERE uuid = ?`, peerJobUUID).Scan(&peerJobSynced))
	require.NoError(t, h.db.QueryRowContext(t.Context(), `SELECT synced_at FROM reviews WHERE uuid = ?`, peerRevUUID).Scan(&peerRevSynced))
	require.NoError(t, h.db.QueryRowContext(t.Context(), `SELECT synced_at FROM responses WHERE uuid = ?`, peerRespUUID).Scan(&peerRespSynced))
	assert.NotNil(t, peerJobSynced)
	assert.NotNil(t, peerRevSynced)
	assert.NotNil(t, peerRespSynced)
}

// TestBatchMarkSynced verifies the batch MarkXSynced functions work correctly.
func TestBatchMarkSynced(t *testing.T) {
	t.Parallel()
	h := newSyncTestHelper(t)

	// Create multiple jobs with reviews and responses
	var jobs []*storage.ReviewJob
	for i := range 5 {
		job := h.createCompletedJob(fmt.Sprintf("batch-test-sha-%d", i))
		jobs = append(jobs, job)
		_, err := h.db.AddCommentToJob(job.ID, "user", fmt.Sprintf("response %d", i))
		require.NoError(t, err, "AddCommentToJob failed: %v")

	}

	t.Run("MarkJobsSynced marks multiple jobs", func(t *testing.T) {
		// Get jobs to sync before
		toSync, err := GetJobsToSync(h.db, h.machineID, 100)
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
		require.NoError(t, MarkJobsSynced(h.db, marks), "MarkJobsSynced failed")

		// Verify only 2 jobs left to sync
		toSync, err = GetJobsToSync(h.db, h.machineID, 100)
		require.NoError(t, err, "GetJobsToSync failed: %v")

		assert.Len(t, toSync, 2)
	})

	t.Run("MarkReviewsSynced marks multiple reviews", func(t *testing.T) {
		// Get reviews for synced jobs
		reviews, err := GetReviewsToSync(h.db, h.machineID, 100)
		require.NoError(t, err, "GetReviewsToSync failed: %v")

		assert.Len(t, reviews, 3)

		require.NoError(t, MarkReviewsSynced(h.db, reviews))

		// Verify no reviews left to sync (for synced jobs)
		reviews, err = GetReviewsToSync(h.db, h.machineID, 100)
		require.NoError(t, err, "GetReviewsToSync failed: %v")

		assert.Empty(t, reviews)
	})

	t.Run("MarkCommentsSynced marks multiple comments", func(t *testing.T) {
		// Get responses for synced jobs
		responses, err := GetCommentsToSync(h.db, h.machineID, 100)
		require.NoError(t, err, "GetCommentsToSync failed: %v")

		assert.Len(t, responses, 3)

		// Mark all 3 as synced
		require.NoError(t, MarkCommentsSynced(h.db, responses), "MarkCommentsSynced failed")

		// Verify no responses left to sync (for synced jobs)
		responses, err = GetCommentsToSync(h.db, h.machineID, 100)
		require.NoError(t, err, "GetCommentsToSync failed: %v")

		assert.Empty(t, responses)
	})

	t.Run("empty slice is no-op", func(t *testing.T) {
		// Empty slices should not error
		require.NoError(t, MarkJobsSynced(h.db, []JobSyncMark{}))
		require.NoError(t, MarkReviewsSynced(h.db, nil))
		require.NoError(t, MarkCommentsSynced(h.db, nil))
	})
}

// Deleting a repository during an upload frees its newest comment's numeric ID,
// and SQLite gives that ID to the next comment in any repository. Finishing the
// upload must leave the new comment pending.
func TestMarkCommentsSyncedSkipsReusedID(t *testing.T) {
	t.Parallel()
	h := newSyncTestHelper(t)
	deletedRepo := h.repo
	deletedJob := h.createCompletedJob("deleted-repo-sha")
	keptRepo, err := h.db.GetOrCreateRepo(t.TempDir())
	require.NoError(t, err)
	h.repo = keptRepo
	keptJob := h.createCompletedJob("kept-repo-sha")
	require.NoError(t, MarkJobSynced(h.db, deletedJob.ID))
	require.NoError(t, MarkJobSynced(h.db, keptJob.ID))

	_, err = h.db.AddCommentToJob(deletedJob.ID, "user", "uploading")
	require.NoError(t, err)
	uploaded, err := GetCommentsToSync(h.db, h.machineID, 100)
	require.NoError(t, err)
	require.Len(t, uploaded, 1)

	require.NoError(t, h.db.DeleteRepo(deletedRepo.ID, true))
	added, err := h.db.AddCommentToJob(keptJob.ID, "user", "not uploaded yet")
	require.NoError(t, err)
	require.Equal(t, uploaded[0].ID, added.ID, "the new comment must reuse the deleted comment's ID")

	require.NoError(t, MarkCommentsSynced(h.db, uploaded))
	pending, err := GetCommentsToSync(h.db, h.machineID, 100)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	assert.Equal(t, "not uploaded yet", pending[0].Response)
}

// TestMarkJobsSyncedSkipsRowsChangedSinceSnapshot verifies the push-cursor
// guard: when the row changed between the pushed snapshot and the mark,
// MarkJobsSynced must not advance synced_at, so the newer row is pushed again
// instead of stranded behind the cursor. Except for the first case, each change
// lands in the snapshot's RFC3339 second, so updated_at alone cannot reveal it:
// token usage captured just after the terminal write, a re-enqueue that clears
// cost, or a same-second re-completion with different attempt metadata.
func TestMarkJobsSyncedSkipsRowsChangedSinceSnapshot(t *testing.T) {
	t.Parallel()
	const second = "2026-06-07T15:26:10Z"
	set := func(assignments string, args ...any) func(*testing.T, *syncTestHelper, int64) {
		return func(t *testing.T, h *syncTestHelper, jobID int64) {
			_, err := h.db.ExecContext(t.Context(), `UPDATE review_jobs SET `+assignments+` WHERE id = ?`, append(args, jobID)...)
			require.NoError(t, err)
		}
	}
	cases := []struct {
		name    string
		diverge func(*testing.T, *syncTestHelper, int64)
		// unpushed changes take the row out of what GetJobsToSync pushes,
		// terminal jobs this machine produced.
		unpushed bool
	}{
		{name: "updated_at changed", diverge: set(`updated_at = '2026-06-08T00:00:00Z'`)},
		{name: "cost captured", diverge: set(`token_usage = '{"has_cost":true,"total_cost_usd":0.5}'`)},
		{name: "re-enqueued", unpushed: true, diverge: func(t *testing.T, h *syncTestHelper, jobID int64) {
			// ReenqueueJob also sets updated_at; pin it back to the same second.
			require.NoError(t, h.db.ReenqueueJob(jobID, storage.ReenqueueOpts{}))
			set(`updated_at = ?`, second)(t, h, jobID)
		}},
		{name: "session_id changed", diverge: set(`session_id = 's2'`)},
		{name: "attempt dropped", diverge: set(`attempt_dropped = 1`)},
		{name: "moved to a rebased commit", diverge: set(`git_ref = 'rebased-sha'`)},
		{name: "agent_invoked changed", diverge: set(`agent_invoked = 0`)},
		{name: "enqueue time changed", diverge: set(`enqueued_at = ?`, storage.PreciseTimestampAt(time.Now().Add(time.Hour)))},
		{name: "producing machine changed", unpushed: true, diverge: set(`source_machine_id = ?`, storagetest.TestUUID("other-executor"))},
		{name: "agent changed", diverge: set(`agent = 'claude'`)},
		{name: "model changed", diverge: set(`model = 'gpt-5'`)},
		{name: "provider changed", diverge: set(`provider = 'anthropic'`)},
		{name: "error changed", diverge: set(`error = 'new failure'`)},
		{name: "started_at changed", diverge: set(`started_at = '2026-06-07T15:26:10Z'`)},
		{name: "finished_at changed", diverge: set(`finished_at = '2026-06-07T15:26:11Z'`)},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newSyncTestHelper(t)
			job := h.createCompletedJob("snapshot-guard-sha")
			// A pushed terminal attempt with no cost, pinned to one second.
			set(`updated_at = ?, token_usage = NULL, session_id = 's1', agent_invoked = 1,
				agent = 'codex', model = 'o3', provider = 'openai', error = 'old failure',
				started_at = '2026-06-07T15:26:09Z', finished_at = ?, synced_at = NULL`,
				second, second)(t, h, job.ID)

			snapshot, err := GetJobsToSync(h.db, h.machineID, 100)
			require.NoError(t, err)
			require.Len(t, snapshot, 1)
			mark := NewJobSyncMark(snapshot[0])

			tc.diverge(t, h, job.ID)
			require.NoError(t, MarkJobsSynced(h.db, []JobSyncMark{mark}))

			var syncedAt sql.NullString
			require.NoError(t, h.db.QueryRowContext(t.Context(),
				`SELECT synced_at FROM review_jobs WHERE id = ?`, job.ID).Scan(&syncedAt))
			assert.False(t, syncedAt.Valid, "synced_at must stay NULL when %s since the snapshot", tc.name)
			if tc.unpushed {
				return
			}
			next, err := GetJobsToSync(h.db, h.machineID, 100)
			require.NoError(t, err)
			require.Len(t, next, 1, "the changed job must stay eligible for the next push")
			assert.NotEqual(t, mark, NewJobSyncMark(next[0]), "the next push must carry the change")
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

	before, err := GetJobsToSync(h.db, h.machineID, 100)
	require.NoError(t, err)
	require.Empty(t, before, "precondition: synced_at == updated_at must not re-select")

	// A token-usage capture lands after the mark, in the same second.
	require.NoError(t, h.db.SaveJobTokenUsage(job.ID, "sess-1", `{"has_cost":true,"total_cost_usd":0.5}`))

	var syncedAt sql.NullString
	require.NoError(t, h.db.QueryRowContext(t.Context(), `SELECT synced_at FROM review_jobs WHERE id = ?`, job.ID).Scan(&syncedAt))
	assert.False(t, syncedAt.Valid, "token-usage write must clear synced_at")

	after, err := GetJobsToSync(h.db, h.machineID, 100)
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
	reviews, err := GetReviewsToSync(h.db, h.machineID, 100)
	require.NoError(t, err, "GetReviewsToSync failed: %v")

	assert.Empty(t, reviews)

	// Mark job as synced
	require.NoError(t, MarkJobSynced(h.db, job.ID), "Failed to mark job synced")

	// Now GetReviewsToSync should return the review
	reviews, err = GetReviewsToSync(h.db, h.machineID, 100)
	require.NoError(t, err, "GetReviewsToSync failed: %v")

	assert.Len(t, reviews, 1)
	require.NotNil(t, reviews[0].VerdictBool)
	assert.False(t, *reviews[0].VerdictBool)
}

func TestUpsertPulledReviewUsesStoredVerdict(t *testing.T) {
	t.Parallel()
	h := newSyncTestHelper(t)
	job := h.createPendingJob("stored-review-verdict")
	storagetest.SetStatus(t, h.db, job.ID, storage.JobStatusDone)

	require.NoError(t, UpsertPulledReview(h.db, PulledReview{
		JobEnqueuedAt: storedJobEnqueuedAt(t, h.db, job.ID), JobSourceMachineID: storedJobSourceMachineID(t, h.db, job.ID),
		StructuredOutput:   testutil.ReviewFixtureJSON("No issues found."),
		UUID:               storagetest.TestUUID("stored-review-verdict"),
		JobUUID:            *job.UUID,
		Agent:              "test",
		Output:             "No issues found.",
		VerdictBool:        new(false),
		UpdatedByMachineID: storagetest.TestUUID("stored-review-machine"),
		CreatedAt:          time.Now(),
		UpdatedAt:          time.Now(),
	}))

	review, err := h.db.GetReviewByJobID(job.ID)
	require.NoError(t, err)
	assert.Equal(t, storage.VerdictFail, review.Verdict())
}

func TestUpsertPulledReviewIgnoresMarkdown(t *testing.T) {
	t.Parallel()
	t.Run("without existing review", func(t *testing.T) {
		h := newSyncTestHelper(t)
		job := h.createPendingJob("legacy-pulled-review")
		storagetest.SetStatus(t, h.db, job.ID, storage.JobStatusDone)
		const prose = "I am unable to read the diff."
		incoming := PulledReview{
			JobEnqueuedAt: storedJobEnqueuedAt(t, h.db, job.ID), JobSourceMachineID: storedJobSourceMachineID(t, h.db, job.ID),
			UUID: storagetest.TestUUID("legacy-pulled-review"), JobUUID: *job.UUID,
			Agent: "test", Output: prose,
			VerdictBool: new(false), UpdatedByMachineID: storagetest.TestUUID("remote-machine"),
			CreatedAt: time.Now(), UpdatedAt: time.Now(),
		}
		require.NoError(t, UpsertPulledReview(h.db, incoming))
		_, err := h.db.GetReviewByJobID(job.ID)
		require.ErrorIs(t, err, sql.ErrNoRows)
		records, err := h.db.UnresolvedLegacyReviews()
		require.NoError(t, err)
		assert.Empty(t, records)
		require.NoError(t, UpsertPulledReview(h.db, incoming))
		records, err = h.db.UnresolvedLegacyReviews()
		require.NoError(t, err)
		assert.Empty(t, records)
	})
	t.Run("with existing review", func(t *testing.T) {
		h := newSyncTestHelper(t)
		now := time.Now().UTC().Truncate(time.Microsecond)
		job := PulledJob{
			UUID: storagetest.TestUUID("ignored-review-parent"), GitRef: "main", Agent: "test", JobType: storage.JobTypeReview,
			Status: "done", EnqueuedAt: now, UpdatedAt: now, SourceMachineID: storagetest.TestUUID("peer"),
		}
		require.NoError(t, UpsertPulledJob(h.db, job, h.repo.ID, nil))
		review := PulledReview{
			UUID: storagetest.TestUUID("original-result"), JobUUID: job.UUID, Agent: "test",
			JobEnqueuedAt: now, JobSourceMachineID: job.SourceMachineID,
			StructuredOutput: testutil.ReviewFixtureJSON("original finding"),
			CreatedAt:        now, UpdatedAt: now, UpdatedByMachineID: job.SourceMachineID,
		}
		require.NoError(t, UpsertPulledReview(h.db, review))
		review.UUID = storagetest.TestUUID("ignored-result")
		review.StructuredOutput = nil
		review.Output = "I am unable to read the diff."
		review.CreatedAt = now.Add(time.Second)
		review.UpdatedAt = review.CreatedAt
		require.NoError(t, UpsertPulledReview(h.db, review))
		var id string
		require.NoError(t, h.db.QueryRowContext(t.Context(), `SELECT uuid FROM reviews`).Scan(&id))
		assert.Equal(t, storagetest.TestUUID("original-result").String(), id)
	})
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
	jobs, err := GetJobsToSync(h.db, h.machineID, 100)
	require.NoError(t, err, "GetJobsToSync failed: %v")

	assert.Len(t, jobs, 1)
	assert.Empty(t, jobs[0].RepoIdentity)

	// Now set the repo identity
	require.NoError(t, SetRepoIdentity(h.db, h.repo.ID, "git@github.com:test/repo.git"), "Failed to set repo identity")

	// GetJobsToSync should now return the job with identity
	jobs, err = GetJobsToSync(h.db, h.machineID, 100)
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
	require.NoError(t, SetRepoIdentity(h.db, h.repo.ID, "git@github.com:test/workflow.git"), "Failed to set repo identity")

	// Create 3 jobs with reviews and responses
	var createdJobs []*storage.ReviewJob
	for i := range 3 {
		job := h.createCompletedJob("workflow-sha-" + string(rune('a'+i)))
		createdJobs = append(createdJobs, job)
		// Add a response
		_, err := h.db.AddCommentToJob(job.ID, "user", "response")
		require.NoError(t, err, "Failed to add response %d: %v", i)

	}

	// Initial state: 3 jobs to sync, 0 reviews (jobs not synced), 0 responses (jobs not synced)
	jobs, err := GetJobsToSync(h.db, h.machineID, 100)
	require.NoError(t, err, "GetJobsToSync failed: %v")

	assert.Len(t, jobs, 3)

	reviews, err := GetReviewsToSync(h.db, h.machineID, 100)
	require.NoError(t, err, "GetReviewsToSync failed: %v")

	assert.Empty(t, reviews)

	responses, err := GetCommentsToSync(h.db, h.machineID, 100)
	require.NoError(t, err, "GetCommentsToSync failed: %v")

	assert.Empty(t, responses)

	// Sync first job
	require.NoError(t, MarkJobSynced(h.db, createdJobs[0].ID), "Failed to mark job synced")

	// Now: 2 jobs to sync, 1 review (first job synced), 1 response (first job synced)
	jobs, err = GetJobsToSync(h.db, h.machineID, 100)
	require.NoError(t, err, "GetJobsToSync failed: %v")

	assert.Len(t, jobs, 2)

	reviews, err = GetReviewsToSync(h.db, h.machineID, 100)
	require.NoError(t, err, "GetReviewsToSync failed: %v")

	assert.Len(t, reviews, 1)

	responses, err = GetCommentsToSync(h.db, h.machineID, 100)
	require.NoError(t, err, "GetCommentsToSync failed: %v")

	assert.Len(t, responses, 1)

	// Sync remaining jobs
	for _, j := range createdJobs[1:] {
		require.NoError(t, MarkJobSynced(h.db, j.ID), "Failed to mark job synced")
	}

	// Now: 0 jobs to sync, 3 reviews, 3 responses
	jobs, err = GetJobsToSync(h.db, h.machineID, 100)
	require.NoError(t, err, "GetJobsToSync failed: %v")

	assert.Empty(t, jobs)

	reviews, err = GetReviewsToSync(h.db, h.machineID, 100)
	require.NoError(t, err, "GetReviewsToSync failed: %v")

	assert.Len(t, reviews, 3)

	responses, err = GetCommentsToSync(h.db, h.machineID, 100)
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
	repo := storagetest.CreateRepo(t, h.db, "/tmp/sync-task-repo")
	job, err := h.db.EnqueueJob(storage.EnqueueOpts{
		RepoID: repo.ID, GitRef: "prompt", Agent: "test",
		Prompt: "summarize", JobType: storage.JobTypeTask,
	})
	require.NoError(t, err)
	require.NotNil(t, job.UUID)
	storagetest.SetStatus(t, h.db, job.ID, storage.JobStatusDone)

	require.NoError(t, UpsertPulledReview(h.db, PulledReview{
		JobEnqueuedAt: storedJobEnqueuedAt(t, h.db, job.ID), JobSourceMachineID: storedJobSourceMachineID(t, h.db, job.ID),
		UUID: storagetest.TestUUID("task-pulled-review"), JobUUID: *job.UUID,
		Agent: "test", Output: "Task done. No issues found.",
		VerdictBool: new(true), UpdatedByMachineID: storagetest.TestUUID("task-machine"),
		CreatedAt: time.Now(), UpdatedAt: time.Now(),
	}))

	var verdict sql.NullInt64
	require.NoError(t, h.db.QueryRowContext(t.Context(), `SELECT verdict_bool FROM reviews WHERE job_id = ?`, job.ID).Scan(&verdict))
	assert.False(t, verdict.Valid, "task output must stay unrated on pull, as it does locally")
}

func TestGetReviewsToSyncSkipsMarkdown(t *testing.T) {
	t.Parallel()
	for _, jobType := range []string{storage.JobTypeReview, storage.JobTypeGoalReview} {
		t.Run(jobType, func(t *testing.T) {
			t.Parallel()
			h := newSyncTestHelper(t)
			job := h.createCompletedJob("markdown-sync")
			require.NoError(t, MarkJobSynced(h.db, job.ID))
			_, err := h.db.ExecContext(t.Context(), `UPDATE review_jobs SET job_type = ? WHERE id = ?`, jobType, job.ID)
			require.NoError(t, err)
			_, err = h.db.ExecContext(t.Context(), `UPDATE reviews SET structured_output = NULL, output = 'Legacy Markdown' WHERE job_id = ?`, job.ID)
			require.NoError(t, err)
			reviews, err := GetReviewsToSync(h.db, h.machineID, 10)
			require.NoError(t, err)
			assert.Empty(t, reviews)
		})
	}
}

func TestUpsertPulledReviewRefreshesSortKeys(t *testing.T) {
	t.Parallel()
	h := newSyncTestHelper(t)
	job := h.createPendingJob("pulled-review-sort")
	storagetest.SetStatus(t, h.db, job.ID, storage.JobStatusDone)

	check := func(verdict string, closed, findings int64) {
		t.Helper()
		for _, tc := range []struct {
			column storage.JobSortColumn
			want   any
		}{
			{storage.JobSortVerdict, verdict},
			{storage.JobSortClosed, closed},
			{storage.JobSortFindings, findings},
		} {
			jobs, err := listing.ListJobs(h.db, "", "", 50, 0, storage.WithFindingCounts(), storage.WithSort(storage.JobSort{Column: tc.column}))
			require.NoError(t, err)
			require.Len(t, jobs, 1)
			assert.Equal(t, job.ID, jobs[0].ID)
			assert.Equal(t, []any{tc.want}, jobs[0].SortKey, string(tc.column))
		}
	}
	check("", -1, -1)

	now := time.Now().UTC().Truncate(time.Microsecond)
	review := PulledReview{
		UUID: storagetest.TestUUID("pulled-review-sort"), JobUUID: *job.UUID, Agent: "test",
		JobEnqueuedAt: storedJobEnqueuedAt(t, h.db, job.ID), JobSourceMachineID: storedJobSourceMachineID(t, h.db, job.ID),
		StructuredOutput: []byte(storagetest.SortDoc("high")), VerdictBool: new(false), Closed: true,
		CreatedAt: now, UpdatedAt: now, UpdatedByMachineID: storagetest.TestUUID("pulled-review-sort-peer"),
	}
	require.NoError(t, UpsertPulledReview(h.db, review))
	check("F", 1, 100_000_000)

	review.StructuredOutput = []byte(storagetest.SortDoc("low"))
	review.VerdictBool = new(true)
	review.Closed = false
	review.UpdatedAt = now.Add(time.Second)
	require.NoError(t, UpsertPulledReview(h.db, review))
	check("P", 0, 1)
}
