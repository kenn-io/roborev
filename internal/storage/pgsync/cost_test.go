package pgsync

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/jobcost"
	"go.kenn.io/roborev/internal/storage/storagetest"
	"go.kenn.io/roborev/internal/testutil"
)

// TestGetCostAggregateCountsPulledUnpricedJob verifies the agent_invoked marker
// survives a pull from another machine and that a pulled terminal row which ran
// an agent but reported no cost still counts toward the denominator. command_line
// is not synced, so without the synced marker such a row (no usage locally) would
// be invisible to cost coverage. A pulled row that never ran an agent stays out.
func TestGetCostAggregateCountsPulledUnpricedJob(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	db := testutil.OpenTestDB(t)

	repo, err := db.GetOrCreateRepo("/test/repo-pulled-unpriced")
	require.NoError(t, err)

	ran := time.Now().UTC()

	// A terminal row pulled from another machine that ran an agent but reported
	// no cost. UpsertPulledJob writes the synced agent_invoked marker.
	invoked := PulledJob{
		UUID:            storagetest.TestUUID("pulled-invoked-uuid"),
		RepoIdentity:    "/test/repo-pulled-unpriced",
		GitRef:          "HEAD",
		Agent:           "codex",
		Status:          string(storage.JobStatusDone),
		AgentInvoked:    true,
		StartedAt:       &ran,
		FinishedAt:      &ran,
		SourceMachineID: storagetest.TestUUID("machine-a"),
		EnqueuedAt:      ran,
		UpdatedAt:       ran,
	}
	require.NoError(t, UpsertPulledJob(db, invoked, repo.ID, nil))

	// A terminal row that never ran an agent (no marker, no usage) stays out of
	// the denominator even though it synced from the same machine.
	noAgent := invoked
	noAgent.UUID = storagetest.TestUUID("pulled-no-agent-uuid")
	noAgent.AgentInvoked = false
	require.NoError(t, UpsertPulledJob(db, noAgent, repo.ID, nil))

	got, err := jobcost.GetCostAggregate(db, jobcost.CostOptions{RepoPaths: []string{repo.RootPath}})
	require.NoError(t, err)
	assert.Equal(1, got.JobsTotal, "pulled agent-invoked row counts; no-agent row excluded")
	assert.Equal(0, got.JobsWithCost, "row ran an agent but reported no cost")
	assert.InDelta(0.0, got.TotalUSD, 0.0001)
	assert.False(got.Complete, "coverage is incomplete with an unpriced eligible row")
}
