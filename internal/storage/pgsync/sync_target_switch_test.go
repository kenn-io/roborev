package pgsync

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/storagetest"
	"go.kenn.io/roborev/internal/testutil"
)

func TestClearAllSyncedAtQueuesImportedHistory(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	h := newSyncTestHelper(t)

	remoteMachine := storagetest.TestUUID("retired-machine")
	t1 := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)

	jobUUID := storagetest.TestUUID("imported-job")
	pulledJob := PulledJob{
		UUID:            jobUUID,
		RepoIdentity:    h.repo.Identity,
		GitRef:          "abc1234",
		Agent:           "test",
		JobType:         "review",
		Status:          "done",
		EnqueuedAt:      t1,
		UpdatedAt:       t1,
		SourceMachineID: remoteMachine,
		Prompt:          "review prompt",
	}
	require.NoError(t, UpsertPulledJob(h.db, pulledJob, h.repo.ID, nil))

	closeAt := t1.Add(time.Minute)
	reviewUUID := storagetest.TestUUID("imported-review")
	pulledReview := PulledReview{
		UUID:                     reviewUUID,
		JobUUID:                  jobUUID,
		JobEnqueuedAt:            t1,
		JobSourceMachineID:       remoteMachine,
		Agent:                    "test",
		Closed:                   true,
		ClosedUpdatedAt:          &closeAt,
		ClosedUpdatedByMachineID: &remoteMachine,
		StructuredOutput:         testutil.ReviewFixtureJSON("Imported finding."),
		UpdatedByMachineID:       remoteMachine,
		CreatedAt:                t1,
		UpdatedAt:                closeAt,
	}
	require.NoError(t, UpsertPulledReview(h.db, pulledReview))

	respUUID := storagetest.TestUUID("imported-comment")
	require.NoError(t, UpsertPulledResponse(h.db, PulledResponse{
		UUID:            respUUID,
		JobUUID:         jobUUID,
		Responder:       "alice",
		Response:        "LGTM",
		Source:          storage.ResponseSourceLocal,
		SourceMachineID: remoteMachine,
		CreatedAt:       closeAt,
	}))

	expDef := storage.SyncableExperimentDefinition{
		ExperimentID:    "exp-v1",
		DefinitionHash:  "hash-1",
		DefinitionJSON:  `{"ratio":0.5}`,
		FirstSeenAt:     t1,
		SourceMachineID: remoteMachine,
	}
	require.NoError(t, h.db.UpsertPulledExperimentDefinition(t.Context(), expDef))

	expAssign := storage.SyncableExperimentAssignment{
		ReviewUnitKind:      storage.ReviewUnitJob,
		ReviewUnitUUID:      jobUUID,
		ExperimentID:        expDef.ExperimentID,
		Arm:                 "experiment",
		SubjectHash:         "subj-1",
		EffectiveConfigHash: "cfg-1",
		EffectiveConfigJSON: `{"agent":"test"}`,
		AssignedAt:          t1,
		SourceMachineID:     remoteMachine,
	}
	s, err := newPullSession(t.Context(), h.db)
	require.NoError(t, err)
	defer s.close()
	require.NoError(t, s.begin(t.Context(), false))
	require.NoError(t, s.upsertPulledExperimentAssignment(t.Context(), expAssign))
	require.NoError(t, s.commit(t.Context()))

	// While synced, imported history is not queued for push.
	jobs, err := GetJobsToSync(h.db, h.machineID, 10)
	require.NoError(t, err)
	assert.Empty(jobs)
	reviews, err := GetReviewsToSync(h.db, h.machineID, 10)
	require.NoError(t, err)
	assert.Empty(reviews)
	comments, err := GetCommentsToSync(h.db, h.machineID, 10)
	require.NoError(t, err)
	assert.Empty(comments)
	defs, err := h.db.GetExperimentDefinitionsToSync(h.machineID)
	require.NoError(t, err)
	assert.Empty(defs)
	assigns, err := h.db.GetExperimentAssignmentsToSync(t.Context(), h.machineID, 10)
	require.NoError(t, err)
	assert.Empty(assigns)

	// Switching sync targets clears synced_at; all imported rows become pushable.
	require.NoError(t, ClearAllSyncedAt(h.db))

	jobs, err = GetJobsToSync(h.db, h.machineID, 10)
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	assert.Equal(jobUUID, jobs[0].UUID)
	assert.Equal(remoteMachine, jobs[0].SourceMachineID)

	// Mark the job synced so dependent review and comment rows become eligible.
	require.NoError(t, MarkJobsSynced(h.db, []JobSyncMark{NewJobSyncMark(jobs[0])}))

	reviews, err = GetReviewsToSync(h.db, h.machineID, 10)
	require.NoError(t, err)
	require.Len(t, reviews, 1)
	assert.Equal(reviewUUID, reviews[0].UUID)
	assert.False(reviews[0].MetadataOnly)

	comments, err = GetCommentsToSync(h.db, h.machineID, 10)
	require.NoError(t, err)
	require.Len(t, comments, 1)
	assert.Equal(respUUID, comments[0].UUID)

	defs, err = h.db.GetExperimentDefinitionsToSync(h.machineID)
	require.NoError(t, err)
	require.Len(t, defs, 1)
	assert.Equal(expDef.ExperimentID, defs[0].ExperimentID)

	assigns, err = h.db.GetExperimentAssignmentsToSync(t.Context(), h.machineID, 10)
	require.NoError(t, err)
	require.Len(t, assigns, 1)
	assert.Equal(expAssign.ReviewUnitUUID, assigns[0].ReviewUnitUUID)

	// After marking synced, a later local updated_at bump on the foreign job
	// does not re-queue it (only owned jobs re-push on updated_at > synced_at).
	require.NoError(t, MarkReviewsSynced(h.db, reviews))
	require.NoError(t, MarkCommentsSynced(h.db, []int64{comments[0].ID}))
	_, err = h.db.ExecContext(t.Context(),
		`UPDATE review_jobs SET updated_at = ? WHERE id = ?`,
		storage.PreciseTimestampAt(time.Now().Add(time.Hour)), jobs[0].ID)
	require.NoError(t, err)
	jobs, err = GetJobsToSync(h.db, h.machineID, 10)
	require.NoError(t, err)
	assert.Empty(jobs)
}

func TestUpsertPulledReviewPreservesPendingImportedClose(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	h := newSyncTestHelper(t)

	owner := storagetest.TestUUID("owner-machine")
	t1 := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	tClose := t1.Add(10 * time.Minute)

	jobUUID := storagetest.TestUUID("pending-imported-close-job")
	require.NoError(t, UpsertPulledJob(h.db, PulledJob{
		UUID:            jobUUID,
		RepoIdentity:    h.repo.Identity,
		GitRef:          "def5678",
		Agent:           "test",
		JobType:         "review",
		Status:          "done",
		EnqueuedAt:      t1,
		UpdatedAt:       t1,
		SourceMachineID: owner,
	}, h.repo.ID, nil))

	reviewUUID := storagetest.TestUUID("pending-imported-close-review")
	require.NoError(t, UpsertPulledReview(h.db, PulledReview{
		UUID:                     reviewUUID,
		JobUUID:                  jobUUID,
		JobEnqueuedAt:            t1,
		JobSourceMachineID:       owner,
		Agent:                    "test",
		Closed:                   true,
		ClosedUpdatedAt:          &tClose,
		ClosedUpdatedByMachineID: &owner,
		StructuredOutput:         testutil.ReviewFixtureJSON("Closed by owner."),
		UpdatedByMachineID:       owner,
		CreatedAt:                t1,
		UpdatedAt:                tClose,
	}))

	// Simulate switching sync targets: synced_at is cleared, and a partial sync
	// pulls an older open state (with newer owner content) from the new server
	// before this review's push batch runs.
	require.NoError(t, ClearAllSyncedAt(h.db))
	var jobID int64
	require.NoError(t, h.db.QueryRowContext(t.Context(), `SELECT id FROM review_jobs WHERE uuid = ?`, jobUUID).Scan(&jobID))
	require.NoError(t, MarkJobSynced(h.db, jobID))

	// A repaired parent job arriving without CurrentReviewUUID must defer
	// instead of deleting the unsynced imported close.
	_, err := upsertPulledJob(h.db, PulledJob{
		UUID:            jobUUID,
		RepoIdentity:    h.repo.Identity,
		GitRef:          "def5678",
		Agent:           "test",
		JobType:         "review",
		Status:          "done",
		EnqueuedAt:      t1.Add(time.Minute),
		UpdatedAt:       tClose.Add(time.Minute),
		SourceMachineID: owner,
	}, h.repo.ID, nil)
	require.ErrorIs(t, err, errReviewAttemptPending)

	// Pulling newer owner content with an older open state must adopt the
	// newer content while keeping the imported close state and synced_at = NULL.
	changed, err := upsertPulledReview(h.db, PulledReview{
		UUID:                     reviewUUID,
		JobUUID:                  jobUUID,
		JobEnqueuedAt:            t1,
		JobSourceMachineID:       owner,
		Agent:                    "test",
		Closed:                   false,
		ClosedUpdatedAt:          &t1,
		ClosedUpdatedByMachineID: &owner,
		StructuredOutput:         testutil.ReviewFixtureJSON("Newer owner summary."),
		UpdatedByMachineID:       owner,
		CreatedAt:                t1,
		UpdatedAt:                tClose.Add(time.Minute),
	})
	require.NoError(t, err)
	assert.True(changed)

	rev, err := h.db.GetReviewByJobID(jobID)
	require.NoError(t, err)
	assert.True(rev.Closed, "newer imported close must survive an older pull")
	assert.Contains(rev.Output, "Newer owner summary.", "non-owner must still adopt newer owner content while keeping pending close")

	pending, err := GetReviewsToSync(h.db, h.machineID, 10)
	require.NoError(t, err)
	require.Len(t, pending, 1, "unsynced imported close must stay queued for push")
	assert.True(pending[0].Closed)
}

func TestUpsertPulledReviewPreservesPendingOwnerContentOnNewerPeerClose(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	h := newSyncTestHelper(t)

	peer := storagetest.TestUUID("peer-closer-machine")
	job := h.createCompletedJob("owner-pending-sha")
	require.NoError(t, MarkJobSynced(h.db, job.ID))

	localRev, err := h.db.GetReviewByJobID(job.ID)
	require.NoError(t, err)
	require.NotNil(t, localRev.UUID)
	require.NotNil(t, job.UUID)
	var enqueuedAt string
	require.NoError(t, h.db.QueryRowContext(t.Context(), `SELECT enqueued_at FROM review_jobs WHERE id = ?`, job.ID).Scan(&enqueuedAt))
	jobEnqueued := storage.ParseSQLiteTime(enqueuedAt)

	// Confirm the owner's review is pending upload (synced_at IS NULL).
	pending, err := GetReviewsToSync(h.db, h.machineID, 10)
	require.NoError(t, err)
	require.Len(t, pending, 1)

	// A peer sends a strictly newer close carrying a stale copy of the review
	// before the owner's pending upload has run.
	peerCloseAt := time.Now().UTC().Add(time.Hour)
	changed, err := upsertPulledReview(h.db, PulledReview{
		UUID:                     *localRev.UUID,
		JobUUID:                  *job.UUID,
		JobEnqueuedAt:            jobEnqueued,
		JobSourceMachineID:       h.machineID,
		Agent:                    "test",
		Closed:                   true,
		ClosedUpdatedAt:          &peerCloseAt,
		ClosedUpdatedByMachineID: &peer,
		StructuredOutput:         testutil.ReviewFixtureJSON("Stale peer copy."),
		UpdatedByMachineID:       peer,
		CreatedAt:                jobEnqueued,
		UpdatedAt:                peerCloseAt,
	})
	require.NoError(t, err)
	assert.True(changed)

	// The owner adopts the peer's newer close state, keeps its own review
	// content, and leaves the review queued so its content still uploads.
	after, err := h.db.GetReviewByJobID(job.ID)
	require.NoError(t, err)
	assert.True(after.Closed, "strictly newer peer close should apply")
	assert.Equal(localRev.Output, after.Output)
	assert.NotContains(after.Output, "Stale peer copy.")

	pending, err = GetReviewsToSync(h.db, h.machineID, 10)
	require.NoError(t, err)
	require.Len(t, pending, 1, "pending owner review must remain queued after applying newer peer close")
	assert.True(pending[0].Closed)
	assert.NotContains(string(pending[0].StructuredOutput), "Stale peer copy.")
}
