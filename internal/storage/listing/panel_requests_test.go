package listing

import (
	"testing"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/storagetest"
	"go.kenn.io/roborev/internal/testutil"
)

func TestEnqueueJobReceiptQueuesOnce(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)
	repo := storagetest.CreateRepo(t, db, t.TempDir())
	receipt := storage.PanelEnqueueRequest{ID: uuid.New(), Hash: "review"}
	opts := storage.EnqueueOpts{RepoID: repo.ID, Agent: "test", JobType: storage.JobTypeTask, Prompt: "task", Receipt: &receipt}

	job, err := db.EnqueueJob(opts)
	require.NoError(t, err)
	_, err = db.EnqueueJob(opts)
	require.Error(t, err)

	saved, found, err := db.GetPanelEnqueueRequest(t.Context(), receipt)
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, job.ID, saved.ID)
	jobs, err := ListJobs(db, "", "", 0, 0)
	require.NoError(t, err)
	assert.Len(t, jobs, 1)
}
