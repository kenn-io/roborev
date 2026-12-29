package storage

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseSQLiteTime(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		input    string
		wantYear int
		wantZero bool
	}{
		{
			name:     "RFC3339 with Z",
			input:    "2024-06-15T10:30:00Z",
			wantYear: 2024,
		},
		{
			name:     "RFC3339 with offset",
			input:    "2024-06-15T10:30:00-05:00",
			wantYear: 2024,
		},
		{
			name:     "RFC3339 with positive offset",
			input:    "2024-06-15T10:30:00+02:00",
			wantYear: 2024,
		},
		{
			name:     "SQLite datetime format",
			input:    "2024-06-15 10:30:00",
			wantYear: 2024,
		},
		{
			name:     "empty string",
			input:    "",
			wantZero: true,
		},
		{
			name:     "invalid format",
			input:    "not-a-date",
			wantZero: true,
		},
		{
			name:     "partial date",
			input:    "2024-06-15",
			wantZero: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ParseSQLiteTime(tt.input)
			if tt.wantZero {
				assert.True(t, got.IsZero())
				return
			}
			assert.False(t, got.IsZero())
			assert.Equal(t, tt.wantYear, got.Year())
		})
	}
}

// TestResetPathsClearSyncedAt guards the invariant for every attempt reset that
// clears cost metadata: clearing token_usage/agent_invoked must also clear
// synced_at, or a same-second rerun can leave stale spend in PostgreSQL (see
// TestReenqueueClearsSyncedAtForSameSecondRerun for the end-to-end behavior).
func TestResetPathsClearSyncedAt(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		setup func(t *testing.T, db *DB) int64
		reset func(t *testing.T, db *DB, jobID int64)
	}{
		{
			name: "reenqueue",
			setup: func(t *testing.T, db *DB) int64 {
				_, _, job := createJobChain(t, db, "/tmp/reset-reenqueue", "sha")
				setJobStatus(t, db, job.ID, JobStatusDone)
				return job.ID
			},
			reset: func(t *testing.T, db *DB, jobID int64) {
				require.NoError(t, db.ReenqueueJob(jobID, ReenqueueOpts{}))
			},
		},
		{
			name: "retry-scoped",
			setup: func(t *testing.T, db *DB) int64 {
				_, _, job := createJobChain(t, db, "/tmp/reset-retry-scoped", "sha")
				claimJob(t, db, "worker-1")
				return job.ID
			},
			reset: func(t *testing.T, db *DB, jobID int64) {
				ok, err := db.RetryJob(jobID, "worker-1", 3, 0)
				require.NoError(t, err)
				require.True(t, ok)
			},
		},
		{
			// RetryJob has a separate unscoped SQL branch (empty workerID) that
			// must clear synced_at too.
			name: "retry-unscoped",
			setup: func(t *testing.T, db *DB) int64 {
				_, _, job := createJobChain(t, db, "/tmp/reset-retry-unscoped", "sha")
				claimJob(t, db, "worker-1")
				return job.ID
			},
			reset: func(t *testing.T, db *DB, jobID int64) {
				ok, err := db.RetryJob(jobID, "", 3, 0)
				require.NoError(t, err)
				require.True(t, ok)
			},
		},
		{
			name: "failover",
			setup: func(t *testing.T, db *DB) int64 {
				_, _, job := createJobChain(t, db, "/tmp/reset-failover", "sha")
				claimJob(t, db, "worker-1")
				return job.ID
			},
			reset: func(t *testing.T, db *DB, jobID int64) {
				ok, err := db.FailoverJobToTarget(t.Context(), jobID, "worker-1", "backup", "", "", "", "")
				require.NoError(t, err)
				require.True(t, ok)
			},
		},
		{
			name: "promote-classify",
			setup: func(t *testing.T, db *DB) int64 {
				return seedRunningClassify(t, db, "/tmp/reset-promote", "sha", "w1")
			},
			reset: func(t *testing.T, db *DB, jobID int64) {
				require.NoError(t, db.PromoteClassifyToDesignReview(jobID, "w1", "claude-code", ""))
			},
		},
		{
			name: "reset-stale",
			setup: func(t *testing.T, db *DB) int64 {
				_, _, job := createJobChain(t, db, "/tmp/reset-stale", "sha")
				claimJob(t, db, "worker-1")
				return job.ID
			},
			reset: func(t *testing.T, db *DB, jobID int64) {
				require.NoError(t, db.ResetStaleJobs())
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db := openTestDB(t)

			jobID := tc.setup(t, db)
			_, err := db.ExecContext(t.Context(), `UPDATE review_jobs SET synced_at = ? WHERE id = ?`,
				"2024-01-01T00:00:00Z", jobID)
			require.NoError(t, err)

			tc.reset(t, db, jobID)

			var syncedAt sql.NullString
			require.NoError(t, db.QueryRowContext(t.Context(),
				`SELECT synced_at FROM review_jobs WHERE id = ?`, jobID).Scan(&syncedAt))
			assert.False(t, syncedAt.Valid,
				"%s must clear synced_at when it clears cost metadata", tc.name)
		})
	}
}
