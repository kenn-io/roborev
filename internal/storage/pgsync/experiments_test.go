package pgsync

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/storagetest"
)

func TestGetExperimentDefinitionsToSyncIncludesForeignDefinitionForLocalAssignment(t *testing.T) {
	t.Parallel()
	db, repo := storagetest.SetupDBAndRepo(t, "experiment-definition-dependency")
	machineID, err := db.GetMachineID()
	require.NoError(t, err)
	definition := storage.SyncableExperimentDefinition{
		ExperimentID: "session-v1", DefinitionHash: "definition-a",
		DefinitionJSON:  `{"ratio":0.5}`,
		FirstSeenAt:     time.Date(2026, 8, 19, 12, 0, 0, 0, time.UTC),
		SourceMachineID: storagetest.TestUUID("machine-a"),
	}
	require.NoError(t, db.UpsertPulledExperimentDefinition(definition))

	_, err = db.EnqueueJob(storage.EnqueueOpts{
		RepoID: repo.ID, GitRef: "review-sha", Agent: "codex",
		Experiment: &storage.ExperimentAssignmentInput{
			ExperimentID: definition.ExperimentID, DefinitionHash: definition.DefinitionHash,
			DefinitionJSON: definition.DefinitionJSON, Arm: "experiment",
			SubjectHash: "subject-a", EffectiveConfigHash: "config-a",
			EffectiveConfigJSON: `{"agent":"codex"}`,
		},
	})
	require.NoError(t, err)
	require.NoError(t, ClearAllSyncedAt(db))

	definitions, err := db.GetExperimentDefinitionsToSync(machineID)
	require.NoError(t, err)
	require.Len(t, definitions, 1)
	assert.Equal(t, definition, definitions[0])
}
