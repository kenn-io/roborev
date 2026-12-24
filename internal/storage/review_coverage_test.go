package storage

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReviewFileCoverageContract(t *testing.T) {
	t.Parallel()
	zero, one, twentySeven, four := 0, 1, 27, 4
	assert.Equal(t, "0 files reviewed, 27 excluded",
		(&ReviewFileCoverage{Reviewed: &zero, Excluded: &twentySeven}).FormatSummary())
	assert.Equal(t, "4 files reviewed", (&ReviewFileCoverage{Reviewed: &four}).FormatSummary())
	assert.Equal(t, "27 files excluded", (&ReviewFileCoverage{Excluded: &twentySeven}).FormatSummary())
	assert.Equal(t, "1 file reviewed, 1 excluded",
		(&ReviewFileCoverage{Reviewed: &one, Excluded: &one}).FormatSummary())
	assert.Empty(t, (*ReviewFileCoverage)(nil).FormatSummary())
	assert.Nil(t, NormalizeReviewFileCoverage(&ReviewFileCoverage{}))

	data, err := json.Marshal(Review{FileCoverage: &ReviewFileCoverage{Reviewed: &zero, Excluded: &twentySeven}})
	require.NoError(t, err)
	assert.Contains(t, string(data), `"reviewed":0`)
	assert.Contains(t, string(data), `"excluded":27`)

	data, err = json.Marshal(Review{})
	require.NoError(t, err)
	assert.NotContains(t, string(data), "file_coverage")
}

func TestReviewFileCoveragePersistenceMigrationAndCancellation(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)

	repo, commit, job := createJobChain(t, db, "/tmp/coverage-roundtrip", "coverage-sha")
	setJobStatus(t, db, job.ID, JobStatusRunning)
	zero, excluded := 0, 27
	require.NoError(t, db.CompleteJobResult(job.ID, "test", ReviewCompletion{
		StructuredOutput: reviewFixtureJSON("PASS"),
		Output:           "PASS",
		FileCoverage:     &ReviewFileCoverage{Reviewed: &zero, Excluded: &excluded},
	}))
	review, err := db.GetReviewByJobID(job.ID)
	require.NoError(t, err)
	require.NotNil(t, review.FileCoverage)
	assert.Equal(t, 0, *review.FileCoverage.Reviewed)
	assert.Equal(t, 27, *review.FileCoverage.Excluded)

	data, err := json.Marshal(review)
	require.NoError(t, err)
	assert.Contains(t, string(data), `"reviewed":0`)

	unknown := enqueueJob(t, db, repo.ID, commit.ID, "unknown-sha")
	setJobStatus(t, db, unknown.ID, JobStatusRunning)
	require.NoError(t, db.CompleteJobResult(unknown.ID, "test", ReviewCompletion{
		StructuredOutput: reviewFixtureJSON("PASS"), Output: "PASS",
	}))
	unknownReview, err := db.GetReviewByJobID(unknown.ID)
	require.NoError(t, err)
	assert.Nil(t, unknownReview.FileCoverage)
	unknownJSON, err := json.Marshal(unknownReview)
	require.NoError(t, err)
	assert.NotContains(t, string(unknownJSON), "file_coverage")

	canceled := enqueueJob(t, db, repo.ID, commit.ID, "canceled-sha")
	setJobStatus(t, db, canceled.ID, JobStatusCanceled)
	require.NoError(t, db.CompleteJobResult(canceled.ID, "test", ReviewCompletion{
		StructuredOutput: reviewFixtureJSON("PASS"),
		Output:           "PASS",
		FileCoverage:     &ReviewFileCoverage{Reviewed: &zero},
	}))
	_, err = db.GetReviewByJobID(canceled.ID)
	require.Error(t, err)

	legacy := prepareMigratedDB(t, "coverage-legacy.db", legacyReviewJobSchema, legacyReviewJobSeed)
	var columns int
	require.NoError(t, legacy.QueryRowContext(t.Context(), `
		SELECT COUNT(*) FROM pragma_table_info('reviews')
		WHERE name IN ('reviewed_file_count', 'excluded_file_count')
	`).Scan(&columns))
	assert.Equal(t, 2, columns)
	records, err := legacy.UnresolvedLegacyReviews()
	require.NoError(t, err)
	require.Len(t, records, 1)
}
