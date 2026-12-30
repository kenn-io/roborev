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
	require.NoError(t, db.UpsertPulledExperimentDefinition(t.Context(), definition))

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

func TestUpsertPulledExperimentAssignmentConflictLeavesOriginalRow(t *testing.T) {
	t.Parallel()
	db, _ := storagetest.SetupDBAndRepo(t, "experiment-pull-conflict")
	assignedAt := time.Date(2026, 8, 18, 12, 0, 0, 0, time.UTC)
	for _, definition := range []storage.SyncableExperimentDefinition{
		{
			ExperimentID: "session-v1", DefinitionHash: "definition-a",
			DefinitionJSON: `{"ratio":0.5}`, FirstSeenAt: assignedAt,
			SourceMachineID: storagetest.TestUUID("machine-a"),
		},
		{
			ExperimentID: "model-v1", DefinitionHash: "definition-b",
			DefinitionJSON: `{"ratio":0.5}`, FirstSeenAt: assignedAt,
			SourceMachineID: storagetest.TestUUID("machine-a"),
		},
	} {
		require.NoError(t, db.UpsertPulledExperimentDefinition(t.Context(), definition))
	}

	original := storage.SyncableExperimentAssignment{
		ReviewUnitKind: storage.ReviewUnitJob, ReviewUnitUUID: storagetest.TestUUID("job-unit-1"),
		ExperimentID: "session-v1", Arm: "experiment",
		SubjectHash: "subject-a", EffectiveConfigHash: "config-a",
		EffectiveConfigJSON: `{"agent":"codex"}`,
		AssignedAt:          assignedAt, SourceMachineID: storagetest.TestUUID("machine-a"),
	}
	ctx := t.Context()
	s, err := newPullSession(ctx, db)
	require.NoError(t, err)
	defer s.close()
	require.NoError(t, s.begin(ctx, false))
	require.NoError(t, s.upsertPulledExperimentAssignment(ctx, original))
	require.NoError(t, s.upsertPulledExperimentAssignment(ctx, original))
	require.NoError(t, s.commit(ctx))

	conflicting := original
	conflicting.ExperimentID = "model-v1"
	conflicting.SubjectHash = "subject-b"
	conflicting.EffectiveConfigHash = "config-b"
	require.NoError(t, s.begin(ctx, false))
	require.Error(t, s.upsertPulledExperimentAssignment(ctx, conflicting))
	s.rollback()

	assignments, err := db.GetExperimentAssignments(storage.ReviewUnitJob, original.ReviewUnitUUID)
	require.NoError(t, err)
	require.Len(t, assignments, 1)
	assert.Equal(t, original.ExperimentID, assignments[0].ID)
	assert.Equal(t, original.Arm, assignments[0].Arm)
	assert.Equal(t, original.SubjectHash, assignments[0].SubjectHash)
	assert.Equal(t, original.EffectiveConfigHash, assignments[0].EffectiveConfigHash)
}
