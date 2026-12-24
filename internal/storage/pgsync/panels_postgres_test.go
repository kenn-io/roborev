//go:build postgres

package pgsync

import (
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
)

// TestPostgresJobColumnRoundTrip verifies the panel and backup columns survive
// a push to PostgreSQL and a pull back.
func TestPostgresJobColumnRoundTrip(t *testing.T) { //nolint:paralleltest // shares the roborev schema in the PostgreSQL database at TEST_POSTGRES_URL
	assert := assert.New(t)
	ctx := t.Context()
	pool := openTestPgPool(t)

	repoID, err := pool.GetOrCreateRepo(ctx, "job-columns-sync-test-identity")
	require.NoError(t, err)
	panelRunUUID := uuid.New()

	job := SyncableJob{
		UUID:                  uuid.New(),
		Agent:                 "test",
		Reasoning:             "thorough",
		JobType:               storage.JobTypeReview,
		ReviewType:            "security",
		Status:                "done",
		EnqueuedAt:            time.Now(),
		UpdatedAt:             time.Now(),
		GitRef:                "abc..def",
		SourceMachineID:       uuid.New(),
		PanelRunUUID:          &panelRunUUID,
		PanelRole:             "member",
		PanelName:             "branch_final",
		PanelMemberName:       "security",
		PanelMemberIndex:      2,
		PanelMemberConfigJSON: `{"agent":"test","review_type":"security"}`,
		BackupAgent:           "claude-code",
		BackupModel:           "opus",
	}
	require.NoError(t, upsertJob(ctx, pool, job, repoID, nil))

	// Pull it back from a different machine ID to bypass the echo filter.
	pulled, _, err := pool.PullJobs(ctx, uuid.New(), "", 100)
	require.NoError(t, err)
	var found *PulledJob
	for i := range pulled {
		if pulled[i].UUID == job.UUID {
			found = &pulled[i]
			break
		}
	}
	require.NotNil(t, found, "job not pulled back")
	assert.Equal(&panelRunUUID, found.PanelRunUUID)
	assert.Equal("member", found.PanelRole)
	assert.Equal("branch_final", found.PanelName)
	assert.Equal("security", found.PanelMemberName)
	assert.Equal(2, found.PanelMemberIndex)
	assert.JSONEq(`{"agent":"test","review_type":"security"}`, found.PanelMemberConfigJSON)
	assert.Equal("claude-code", found.BackupAgent)
	assert.Equal("opus", found.BackupModel)
}
