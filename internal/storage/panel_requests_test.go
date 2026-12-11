package storage

import (
	"testing"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEnqueueJobReceiptQueuesOnce(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	repo := createRepo(t, db, t.TempDir())
	receipt := PanelEnqueueRequest{ID: uuid.New(), Hash: "review"}
	opts := EnqueueOpts{RepoID: repo.ID, Agent: "test", JobType: JobTypeTask, Prompt: "task", Receipt: &receipt}

	job, err := db.EnqueueJob(opts)
	require.NoError(t, err)
	_, err = db.EnqueueJob(opts)
	require.Error(t, err)

	saved, found, err := db.GetPanelEnqueueRequest(t.Context(), receipt)
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, job.ID, saved.ID)
	jobs, err := db.ListJobs("", "", 0, 0)
	require.NoError(t, err)
	assert.Len(t, jobs, 1)
}
