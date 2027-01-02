package pgsync

import (
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage/storagetest"
	"go.kenn.io/roborev/internal/testutil"
)

func TestReviewCloseStateTimestampMonotonicOnLaggingClock(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	h := newSyncTestHelper(t)

	job := h.createCompletedJob("lagging-clock-sha")
	review, err := h.db.GetReviewByJobID(job.ID)
	require.NoError(t, err)
	require.NoError(t, MarkJobSynced(h.db, job.ID))

	// Pull a close from another machine whose clock is 1 hour ahead.
	futureClose := time.Now().UTC().Add(time.Hour).Truncate(time.Microsecond)
	peerID := storagetest.TestUUID("fast-clock-peer")
	changed, err := upsertPulledReview(h.db, PulledReview{
		UUID:                     *review.UUID,
		JobUUID:                  *job.UUID,
		Agent:                    "test",
		JobEnqueuedAt:            storedJobEnqueuedAt(t, h.db, job.ID),
		JobSourceMachineID:       storedJobSourceMachineID(t, h.db, job.ID),
		Closed:                   true,
		ClosedUpdatedAt:          &futureClose,
		ClosedUpdatedByMachineID: &peerID,
		StructuredOutput:         testutil.ReviewFixtureJSON("No issues found."),
		UpdatedByMachineID:       peerID,
		CreatedAt:                review.CreatedAt,
		UpdatedAt:                futureClose,
	})
	require.NoError(t, err)
	assert.True(changed)

	// Reopening locally on a behind clock must advance closed_updated_at past
	// the pulled future timestamp so the local reopen wins on sync.
	require.NoError(t, h.db.MarkReviewClosedByJobID(job.ID, false))

	pending, err := GetReviewsToSync(h.db, h.machineID, 10)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	assert.False(pending[0].Closed)
	require.NotNil(t, pending[0].ClosedUpdatedAt)
	assert.True(pending[0].ClosedUpdatedAt.After(futureClose),
		"expected %v > %v", pending[0].ClosedUpdatedAt, futureClose)
	require.NotNil(t, pending[0].ClosedUpdatedByMachineID)
	assert.Equal(h.machineID, *pending[0].ClosedUpdatedByMachineID)
}

func TestUpsertPulledReviewOrdersCloseStateByTimestampAndMachineID(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	h := newSyncTestHelper(t)

	job := h.createCompletedJob("close-lww-sha")
	review, err := h.db.GetReviewByJobID(job.ID)
	require.NoError(t, err)
	require.NoError(t, MarkJobSynced(h.db, job.ID))

	t1 := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	t2 := t1.Add(time.Minute)
	peerLow := uuid.MustParse("00000000-0000-4000-8000-000000000001")
	peerHigh := uuid.MustParse("00000000-0000-4000-8000-000000000002")

	// Start with a synced reopen at t2.
	changed, err := upsertPulledReview(h.db, PulledReview{
		UUID:                     *review.UUID,
		JobUUID:                  *job.UUID,
		Agent:                    "test",
		JobEnqueuedAt:            storedJobEnqueuedAt(t, h.db, job.ID),
		JobSourceMachineID:       storedJobSourceMachineID(t, h.db, job.ID),
		Closed:                   false,
		ClosedUpdatedAt:          &t2,
		ClosedUpdatedByMachineID: &peerLow,
		StructuredOutput:         testutil.ReviewFixtureJSON("No issues found."),
		UpdatedByMachineID:       peerLow,
		CreatedAt:                review.CreatedAt,
		UpdatedAt:                t2,
	})
	require.NoError(t, err)
	assert.True(changed)

	// A late-arriving older close at t1 must NOT revert the t2 reopen, even if
	// its server updated_at is later; and because local holds a strictly newer
	// close version with a different closed state, it queues a convergence push.
	_, err = upsertPulledReview(h.db, PulledReview{
		UUID:                     *review.UUID,
		JobUUID:                  *job.UUID,
		Agent:                    "test",
		JobEnqueuedAt:            storedJobEnqueuedAt(t, h.db, job.ID),
		JobSourceMachineID:       storedJobSourceMachineID(t, h.db, job.ID),
		Closed:                   true,
		ClosedUpdatedAt:          &t1,
		ClosedUpdatedByMachineID: &peerHigh,
		StructuredOutput:         testutil.ReviewFixtureJSON("No issues found."),
		UpdatedByMachineID:       peerHigh,
		CreatedAt:                review.CreatedAt,
		UpdatedAt:                t2.Add(5 * time.Minute),
	})
	require.NoError(t, err)
	stored, err := h.db.GetReviewByJobID(job.ID)
	require.NoError(t, err)
	assert.False(stored.Closed, "older close must not undo newer reopen")
	pendingAfterStalePull, err := GetReviewsToSync(h.db, h.machineID, 10)
	require.NoError(t, err)
	require.Len(t, pendingAfterStalePull, 1, "locally winning close must queue a convergence push to PostgreSQL")
	require.NoError(t, MarkReviewsSynced(h.db, pendingAfterStalePull))

	// At the exact same microsecond t2, the higher machine ID deterministically wins.
	changed, err = upsertPulledReview(h.db, PulledReview{
		UUID:                     *review.UUID,
		JobUUID:                  *job.UUID,
		Agent:                    "test",
		JobEnqueuedAt:            storedJobEnqueuedAt(t, h.db, job.ID),
		JobSourceMachineID:       storedJobSourceMachineID(t, h.db, job.ID),
		Closed:                   true,
		ClosedUpdatedAt:          &t2,
		ClosedUpdatedByMachineID: &peerHigh,
		StructuredOutput:         testutil.ReviewFixtureJSON("No issues found."),
		UpdatedByMachineID:       peerHigh,
		CreatedAt:                review.CreatedAt,
		UpdatedAt:                t2,
	})
	require.NoError(t, err)
	assert.True(changed)
	stored, err = h.db.GetReviewByJobID(job.ID)
	require.NoError(t, err)
	assert.True(stored.Closed, "tie at same microsecond must break by machine ID")
}

func TestReconcilePushedReviewsRespectsConcurrentLocalEdit(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	h := newSyncTestHelper(t)

	job := h.createCompletedJob("reconcile-concurrent-sha")
	require.NoError(t, MarkJobSynced(h.db, job.ID))
	require.NoError(t, h.db.MarkReviewClosedByJobID(job.ID, true))

	pending, err := GetReviewsToSync(h.db, h.machineID, 10)
	require.NoError(t, err)
	require.Len(t, pending, 1)

	// User reopens locally while the earlier close push is still in flight.
	require.NoError(t, h.db.MarkReviewClosedByJobID(job.ID, false))

	peerID := storagetest.TestUUID("server-winner")
	serverAt := time.Now().UTC().Add(time.Minute).Truncate(time.Microsecond)
	reconciled, err := reconcilePushedReviews(h.db, pending, []*ReviewCloseState{{
		Closed:    true,
		UpdatedAt: &serverAt,
		UpdatedBy: &peerID,
	}})
	require.NoError(t, err)
	assert.False(reconciled, "in-flight push reconciliation must not overwrite a newer local edit")

	stored, err := h.db.GetReviewByJobID(job.ID)
	require.NoError(t, err)
	assert.False(stored.Closed)
	stillPending, err := GetReviewsToSync(h.db, h.machineID, 10)
	require.NoError(t, err)
	assert.Len(stillPending, 1)
}

func TestUpsertPulledReviewPreservesPendingOwnerConversionOnNewerClose(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	h := newSyncTestHelper(t)

	job := h.createCompletedJob("pending-owner-conv-sha")
	review, err := h.db.GetReviewByJobID(job.ID)
	require.NoError(t, err)
	require.NoError(t, MarkJobSynced(h.db, job.ID))

	// Owner has a locally converted structured review still pending upload.
	ownerDoc := testutil.ReviewFixtureJSON("Owner converted summary.")
	tOld := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	_, err = h.db.ExecContext(t.Context(), `
		UPDATE reviews
		SET structured_output = ?, closed = 0, closed_updated_at = ?, closed_updated_by_machine_id = ?,
		    updated_by_machine_id = ?, updated_at = ?, synced_at = NULL
		WHERE id = ?`,
		string(ownerDoc), tOld.Format(time.RFC3339Nano), h.machineID, h.machineID, tOld.Format(time.RFC3339Nano), review.ID)
	require.NoError(t, err)

	// Peer converted the same review independently and closed it later.
	peerID := storagetest.TestUUID("peer-converter")
	peerDoc := testutil.ReviewFixtureJSON("Peer converted summary.")
	tClose := tOld.Add(time.Minute)
	changed, err := upsertPulledReview(h.db, PulledReview{
		UUID:                     *review.UUID,
		JobUUID:                  *job.UUID,
		Agent:                    "test",
		JobEnqueuedAt:            storedJobEnqueuedAt(t, h.db, job.ID),
		JobSourceMachineID:       storedJobSourceMachineID(t, h.db, job.ID),
		Closed:                   true,
		ClosedUpdatedAt:          &tClose,
		ClosedUpdatedByMachineID: &peerID,
		StructuredOutput:         peerDoc,
		UpdatedByMachineID:       peerID,
		CreatedAt:                review.CreatedAt,
		UpdatedAt:                tClose,
	})
	require.NoError(t, err)
	assert.True(changed)

	stored, err := h.db.GetReviewByJobID(job.ID)
	require.NoError(t, err)
	assert.True(stored.Closed, "newer peer close must be applied")
	var storedJSON string
	require.NoError(t, h.db.QueryRowContext(t.Context(), `SELECT structured_output FROM reviews WHERE id = ?`, review.ID).Scan(&storedJSON))
	assert.JSONEq(string(ownerDoc), storedJSON, "owner's pending conversion must not be overwritten")

	pending, err := GetReviewsToSync(h.db, h.machineID, 10)
	require.NoError(t, err)
	require.Len(t, pending, 1, "owner's pending conversion must remain queued for upload")
	assert.JSONEq(string(ownerDoc), string(pending[0].StructuredOutput))
}
