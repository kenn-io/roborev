package reports

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
)

func TestExportReviewIncludesExperimentAndResumeLineage(t *testing.T) {
	t.Parallel()
	db, repo := setupDBAndRepo(t, "experiment-export")
	assignment := &storage.ExperimentAssignmentInput{
		ExperimentID:        "session-v1",
		DefinitionHash:      "definition-hash",
		DefinitionJSON:      `{"ratio":1}`,
		Arm:                 "experiment",
		SubjectHash:         "subject-hash",
		EffectiveConfigHash: "config-hash",
		EffectiveConfigJSON: `{"agent":"codex"}`,
	}
	job, err := db.EnqueueJob(storage.EnqueueOpts{
		RepoID: repo.ID, GitRef: "review-sha", Agent: "codex",
		ResumeSourceJobUUID: testUUIDPtr("source-job-uuid"),
		Experiment:          assignment,
	})
	require.NoError(t, err)
	claimed, err := db.ClaimJob("export-worker")
	require.NoError(t, err)
	require.Equal(t, job.ID, claimed.ID)
	require.NoError(t, completeReviewFixture(db, job.ID, "codex", "prompt", "No issues found."))

	page, err := ExportReviews(db, ExportReviewsOptions{
		Profile: ExportProfileMetadata, Limit: 10,
	})
	require.NoError(t, err)
	require.Len(t, page.Reviews, 1)
	require.Len(t, page.Reviews[0].Experiments, 1)
	assert.Equal(t, job.Experiments, page.Reviews[0].Experiments)
	require.NotNil(t, page.Reviews[0].ResumeSourceJobUUID)
	assert.Equal(t, testUUID("source-job-uuid"), *page.Reviews[0].ResumeSourceJobUUID)
}
