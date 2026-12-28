package listing

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/storagetest"
)

func TestAnalysisMetadata(t *testing.T) {
	t.Parallel()
	db, repo := storagetest.SetupDBAndRepo(t, "analysis-metadata")

	recorded, err := db.EnqueueJob(storage.EnqueueOpts{
		RepoID:            repo.ID,
		GitRef:            "refactor",
		Label:             "refactor",
		Prompt:            "analyze this",
		Agent:             "test",
		AnalysisType:      "refactor",
		AnalysisFiles:     []string{"pkg/a.go", "pkg/b.go"},
		AnalysisCommitSHA: "abc123",
	})
	require.NoError(t, err)
	legacy, err := db.EnqueueJob(storage.EnqueueOpts{
		RepoID: repo.ID,
		GitRef: "refactor",
		Prompt: "ordinary task",
		Agent:  "test",
	})
	require.NoError(t, err)

	got, err := db.GetJobByID(recorded.ID)
	require.NoError(t, err)
	assert.Equal(t, "refactor", got.AnalysisType)
	assert.Equal(t, []string{"pkg/a.go", "pkg/b.go"}, got.AnalysisFiles)
	assert.Equal(t, "abc123", got.AnalysisCommitSHA)

	old, err := db.GetJobByID(legacy.ID)
	require.NoError(t, err)
	assert.Empty(t, old.AnalysisType)
	assert.Nil(t, old.AnalysisFiles)
	assert.Empty(t, old.AnalysisCommitSHA)

	byType, err := ListJobs(db, "", "", 0, 0, storage.WithAnalysisType("refactor"))
	require.NoError(t, err)
	require.Len(t, byType, 1)
	assert.Equal(t, recorded.ID, byType[0].ID)

	byFile, err := ListJobs(db, "", "", 0, 0, storage.WithAnalysisFile("pkg/a.go"))
	require.NoError(t, err)
	require.Len(t, byFile, 1)
	assert.Equal(t, recorded.ID, byFile[0].ID)

	boundary, err := ListJobs(db, "", "", 0, 0, storage.WithAnalysisFile("pkg"))
	require.NoError(t, err)
	assert.Empty(t, boundary)

	stats, err := CountJobStats(db, "", "", storage.WithAnalysisType("refactor"), storage.WithAnalysisFile("pkg/a.go"))
	require.NoError(t, err)
	assert.Equal(t, 1, stats.Queued)

	invalidName := "invalid-\xff.go"
	invalidJob, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: repo.ID, GitRef: "refactor", Prompt: "analyze", Agent: "test", AnalysisType: "refactor", AnalysisFiles: []string{invalidName}})
	require.NoError(t, err)
	invalidResults, err := ListJobs(db, "", "", 0, 0, storage.WithAnalysisFile(invalidName))
	require.NoError(t, err)
	require.Len(t, invalidResults, 1)
	assert.Equal(t, invalidJob.ID, invalidResults[0].ID)
	assert.Equal(t, []string{invalidName}, invalidResults[0].AnalysisFiles)

	for _, value := range []string{
		"not-json",
		`"pkg/a.go"`,
		`{"file":"pkg/a.go"}`,
		`["pkg/a.go", 1]`,
		`[null]`,
		`["pkg/a.go", null]`,
	} {
		job, enqueueErr := db.EnqueueJob(storage.EnqueueOpts{RepoID: repo.ID, Prompt: "invalid files", Agent: "test"})
		require.NoError(t, enqueueErr)
		_, updateErr := db.ExecContext(t.Context(), "UPDATE review_jobs SET analysis_files = ? WHERE id = ?", value, job.ID)
		require.NoError(t, updateErr)

		hydrated, getErr := db.GetJobByID(job.ID)
		require.NoError(t, getErr)
		assert.Nil(t, hydrated.AnalysisFiles, value)

		listed, listErr := ListJobs(db, "", "", 0, 0, storage.WithAnalysisFile("pkg/a.go"))
		require.NoError(t, listErr, value)
		assert.NotContains(t, jobIDs(listed), job.ID, value)
		_, statsErr := CountJobStats(db, "", "", storage.WithAnalysisFile("pkg/a.go"))
		require.NoError(t, statsErr, value)
	}
}

func jobIDs(jobs []storage.ReviewJob) []int64 {
	ids := make([]int64, 0, len(jobs))
	for _, job := range jobs {
		ids = append(ids, job.ID)
	}
	return ids
}
