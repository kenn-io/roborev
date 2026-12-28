package pgsync

import (
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/storagetest"
)

func TestAnalysisMetadataLocalOnlySyncBoundary(t *testing.T) {
	t.Parallel()
	db, repo := storagetest.SetupDBAndRepo(t, "analysis-metadata-sync")

	pulledUUID := uuid.New()
	pulledMachine := uuid.New()
	now := time.Now().UTC()
	require.NoError(t, UpsertPulledJob(db, PulledJob{
		UUID:            pulledUUID,
		GitRef:          "remote-refactor",
		Agent:           "test",
		Reasoning:       "thorough",
		JobType:         storage.JobTypeTask,
		Status:          string(storage.JobStatusDone),
		EnqueuedAt:      now,
		UpdatedAt:       now,
		SourceMachineID: pulledMachine,
	}, repo.ID, nil))

	var id int64
	require.NoError(t, db.QueryRowContext(t.Context(), "SELECT id FROM review_jobs WHERE uuid = ?", pulledUUID).Scan(&id))
	pulled, err := db.GetJobByID(id)
	require.NoError(t, err)
	assert.Empty(t, pulled.AnalysisType)
	assert.Nil(t, pulled.AnalysisFiles)
	assert.Empty(t, pulled.AnalysisCommitSHA)
}
