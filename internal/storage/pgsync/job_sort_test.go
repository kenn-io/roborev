package pgsync

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/listing"
	"go.kenn.io/roborev/internal/storage/storagetest"
	"go.kenn.io/roborev/internal/testutil"
)

func TestJobSortKeysOnPanelInserts(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)
	repo := storagetest.CreateRepo(t, db, "/tmp/sort/panel-inserts")
	for _, parentFirst := range []bool{true, false} {
		run := storagetest.TestUUID(fmt.Sprintf("panel-%t", parentFirst))
		started := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		parent := PulledJob{UUID: storagetest.TestUUID(fmt.Sprintf("parent-%t", parentFirst)), GitRef: "main", Agent: "test", Status: "queued", PanelRole: storage.PanelRoleSynthesis, PanelRunUUID: &run, EnqueuedAt: started, UpdatedAt: started, SourceMachineID: storagetest.TestUUID("panel-peer")}
		member := PulledJob{UUID: storagetest.TestUUID(fmt.Sprintf("member-%t", parentFirst)), GitRef: "main", Agent: "test", Status: "done", PanelRole: storage.PanelRoleMember, PanelRunUUID: &run, StartedAt: &started, TokenUsage: `{"has_cost":true,"cost_usd":1.5}`, EnqueuedAt: started, UpdatedAt: started, SourceMachineID: storagetest.TestUUID("panel-peer")}
		first, second := member, parent
		if parentFirst {
			first, second = parent, member
		}
		require.NoError(t, UpsertPulledJob(db, first, repo.ID, nil))
		_, err := listing.ListJobs(db, "", "", 1, 0, storage.WithSort(storage.JobSort{Column: storage.JobSortCost}))
		require.NoError(t, err)
		require.NoError(t, UpsertPulledJob(db, second, repo.ID, nil))
		_, err = listing.ListJobs(db, "", "", 1, 0, storage.WithSort(storage.JobSort{Column: storage.JobSortCost}))
		require.NoError(t, err)
		var cost float64
		var elapsed int
		err = db.QueryRowContext(t.Context(), `SELECT sort_cost, sort_elapsed FROM review_jobs WHERE panel_role='synthesis' AND panel_run_uuid=?`, run).Scan(&cost, &elapsed)
		require.NoError(t, err)
		assert.InDelta(t, 1.5, cost, 0.00001)
		assert.GreaterOrEqual(t, elapsed, 0)
	}
}

func TestPulledJobSortKeysOnFirstRead(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)
	repo := storagetest.CreateRepo(t, db, "/tmp/sort/pulled")
	started := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	finished := started.Add(time.Minute)
	job := PulledJob{UUID: storagetest.TestUUID("pulled-sort"), GitRef: "main", Agent: "test", Status: "done", EnqueuedAt: started, UpdatedAt: finished, StartedAt: &started, FinishedAt: &finished, TokenUsage: `{"has_cost":true,"cost_usd":1.5}`, SourceMachineID: storagetest.TestUUID("pulled-sort-peer")}
	require.NoError(t, UpsertPulledJob(db, job, repo.ID, nil))
	for _, tc := range []struct {
		column storage.JobSortColumn
		want   float64
	}{{storage.JobSortCost, 1.5}, {storage.JobSortElapsed, 60}} {
		jobs, err := listing.ListJobs(db, "", "", 1, 0, storage.WithSort(storage.JobSort{Column: tc.column, AsOf: finished}))
		require.NoError(t, err)
		require.Len(t, jobs, 1)
		assert.InDelta(t, tc.want, jobs[0].SortKey[0], 0.00001)
	}
}
