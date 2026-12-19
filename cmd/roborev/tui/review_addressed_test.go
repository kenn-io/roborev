package tui

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
)

func TestTUIReviewViewClosedRollbackOnError(t *testing.T) {
	t.Parallel()
	m := newModel(localhostEndpoint, withExternalIODisabled())

	// Initial state with review view showing an open review
	m.currentView = viewReview
	m.currentReview = makeReview(42, &storage.ReviewJob{ID: 100})

	// Simulate optimistic update (what happens when 'a' is pressed in review view)
	m.currentReview.Closed = true
	m.pendingClosed[100] = pendingState{newState: true, seq: 1} // Track pending state

	// Error result from server (reviewID must match currentReview.ID for rollback)
	errMsg := closedResultMsg{
		reviewID:   42,  // Must match currentReview.ID
		jobID:      100, // Must match for isCurrentRequest check
		reviewView: true,
		oldState:   false, // Was false before optimistic update
		newState:   true,  // The requested state (matches pendingClosed)
		seq:        1,     // Must match pending seq to be treated as current
		err:        fmt.Errorf("server error"),
	}

	m, _ = updateModel(t, m, errMsg)

	// Should have rolled back to false
	assert.False(t, m.currentReview.Closed)
	require.Error(t, m.err)
}

func TestTUIReviewViewClosedSuccessNoRollback(t *testing.T) {
	t.Parallel()
	m := newModel(localhostEndpoint, withExternalIODisabled())

	// Initial state with review view
	m.currentView = viewReview
	m.currentReview = makeReview(42, &storage.ReviewJob{})

	// Simulate optimistic update
	m.currentReview.Closed = true

	// Success result (err is nil)
	successMsg := closedResultMsg{
		reviewView: true,
		oldState:   false,
		seq:        1, // Not strictly needed for success but included for consistency
		err:        nil,
	}

	m, _ = updateModel(t, m, successMsg)

	// Should stay true (no rollback on success)
	assert.True(t, m.currentReview.Closed)
	require.NoError(t, m.err)
}

func TestTUIReviewViewNavigateAwayBeforeError(t *testing.T) {
	t.Parallel()
	m := newModel(localhostEndpoint, withExternalIODisabled())

	// Setup: jobs in queue with closed=false
	addrA := false
	addrB := false
	m.jobs = []storage.ReviewJob{
		{ID: 100, Status: storage.JobStatusDone, Closed: &addrA}, // Job for review A
		{ID: 200, Status: storage.JobStatusDone, Closed: &addrB}, // Job for review B
	}

	// User views review A, toggles closed (optimistic update)
	m.currentView = viewReview
	m.currentReview = makeReview(42, &storage.ReviewJob{ID: 100})
	m.currentReview.Closed = true                               // Optimistic update to review
	*m.jobs[0].Closed = true                                    // Optimistic update to job in queue
	m.pendingClosed[100] = pendingState{newState: true, seq: 1} // Track pending state for job A

	// User navigates to review B before error response arrives
	m.currentReview = makeReview(99, &storage.ReviewJob{ID: 200})

	// Error arrives for review A's toggle
	errMsg := closedResultMsg{
		reviewID:   42,  // Review A
		jobID:      100, // Job A
		reviewView: true,
		oldState:   false,
		newState:   true, // The requested state (matches pendingClosed)
		seq:        1,    // Must match pending seq to be treated as current
		err:        fmt.Errorf("server error"),
	}

	m, _ = updateModel(t, m, errMsg)

	// Review B should be unchanged (still false)
	assert.False(t, m.currentReview.Closed)

	// Job A in queue should be rolled back to false
	assert.False(t, *m.jobs[0].Closed)

	// Job B in queue should be unchanged
	assert.False(t, *m.jobs[1].Closed)
}

// Review-view close errors for a review without a job are matched to the
// pending toggle by sequence number, not by target state.
func TestTUIReviewViewErrorWithoutJobID(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		// closed and pending are the state after the user's latest toggle.
		closed  bool
		pending pendingState
		// newState and seq identify the toggle the error belongs to.
		newState bool
		seq      uint64
		wantRoll bool
	}{
		{name: "current toggle rolls back", closed: true, pending: pendingState{newState: true, seq: 1}, newState: true, seq: 1, wantRoll: true},
		{name: "stale toggle to other state ignored", closed: false, pending: pendingState{newState: false, seq: 1}, newState: true, seq: 0},
		// true (seq 1) -> false (seq 2) -> true (seq 3): the first toggle's
		// late error matches the pending state but not its sequence.
		{name: "late error with same state ignored", closed: true, pending: pendingState{newState: true, seq: 3}, newState: true, seq: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			m := newModel(localhostEndpoint, withExternalIODisabled())
			m.currentView = viewReview
			m.currentReview = &storage.Review{ID: 42, Closed: tt.closed}
			m.pendingReviewClosed[42] = tt.pending

			m2, _ := updateModel(t, m, closedResultMsg{
				reviewID:   42,
				reviewView: true,
				oldState:   false,
				newState:   tt.newState,
				seq:        tt.seq,
				err:        fmt.Errorf("server error"),
			})

			_, pending := m2.pendingReviewClosed[42]
			if tt.wantRoll {
				assert.False(t, m2.currentReview.Closed, "rolled back")
				require.Error(t, m2.err)
				assert.False(t, pending, "pending toggle cleared")
				return
			}
			assert.Equal(t, tt.closed, m2.currentReview.Closed, "stale error must not roll back")
			require.NoError(t, m2.err)
			assert.True(t, pending, "stale response must not clear the pending toggle")
		})
	}
}
