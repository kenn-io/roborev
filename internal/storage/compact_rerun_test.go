package storage

import (
	"encoding/json/jsontext"
	"testing"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAccountableCompactRerunGuardIsAtomic(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	repo, err := db.GetOrCreateRepo("/tmp/compact-rerun-fixture")
	require.NoError(t, err)
	source, err := db.EnqueueJob(EnqueueOpts{RepoID: repo.ID, GitRef: "source", Agent: "test"})
	require.NoError(t, err)
	_, err = db.ClaimJob("worker")
	require.NoError(t, err)
	raw := jsontext.Value(`{"schema_version":3,"summary":"Source","verdict":"pass","findings":[]}`)
	require.NoError(t, db.CompleteJobResult(source.ID, "test", ReviewCompletion{StructuredOutput: raw}))
	require.NoError(t, db.MarkReviewClosedByJobID(source.ID, true))
	job, err := db.EnqueueJob(EnqueueOpts{RepoID: repo.ID, GitRef: "compact", Agent: "test", JobType: JobTypeCompact, Prompt: "compact source snapshot"})
	require.NoError(t, err)
	_, err = db.ClaimJob("worker")
	require.NoError(t, err)
	raw = jsontext.Value(`{"schema_version":3,"summary":"1 original findings; historical decisions","verdict":"fail","findings":[{"severity":"low","problem":"Retained original","fix":"Preserve legitimate behavior"}]}`)
	require.NoError(t, db.CompleteJobResult(job.ID, "test", ReviewCompletion{StructuredOutput: raw}))
	before, err := db.GetReviewByJobID(job.ID)
	require.NoError(t, err)
	beforeJob, err := db.GetJobByID(job.ID)
	require.NoError(t, err)
	beforeSource, err := db.GetReviewByJobID(source.ID)
	require.NoError(t, err)
	requestID := uuid.New()
	_, _, err = db.EnqueueRerunJob(t.Context(), job.ID, EnqueueOpts{RepoID: repo.ID, GitRef: "compact", Agent: "test", JobType: JobTypeCompact, Prompt: "compact source snapshot"}, requestID, nil)
	require.ErrorIs(t, err, ErrAccountableCompactRerun)
	require.EqualError(t, err, "this completed compact review cannot be rerun; run roborev compact again")
	_, _, err = db.EnqueueRerunJob(t.Context(), job.ID, EnqueueOpts{RepoID: repo.ID, GitRef: "compact", Agent: "test", JobType: JobTypeCompact, Prompt: "compact source snapshot"}, uuid.Nil(), nil)
	require.ErrorIs(t, err, ErrAccountableCompactRerun)
	after, err := db.GetReviewByJobID(job.ID)
	require.NoError(t, err)
	afterJob, err := db.GetJobByID(job.ID)
	require.NoError(t, err)
	afterSource, err := db.GetReviewByJobID(source.ID)
	require.NoError(t, err)
	a := assert.New(t)
	a.Equal(before, after)
	a.Equal(beforeJob, afterJob)
	a.Equal(beforeSource, afterSource)
	_, found, err := db.GetRerunRequest(requestID, job.ID)
	require.NoError(t, err)
	a.False(found)
}

func TestOrdinaryReviewWithCompactPromptStillReruns(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	repo, err := db.GetOrCreateRepo("/tmp/rerun-compatibility-fixture")
	require.NoError(t, err)
	job, err := db.EnqueueJob(EnqueueOpts{RepoID: repo.ID, GitRef: "subject", Agent: "test", JobType: JobTypeReview, Prompt: "# roborev compact v1\nordinary prompt with similar text"})
	require.NoError(t, err)
	_, err = db.ClaimJob("worker")
	require.NoError(t, err)
	require.NoError(t, db.CompleteJobResult(job.ID, "test", ReviewCompletion{StructuredOutput: jsontext.Value(`{"schema_version":3,"summary":"Historical custom content","verdict":"pass","findings":[]}`)}))
	rerun, replayed, err := db.EnqueueRerunJob(t.Context(), job.ID, EnqueueOpts{RepoID: repo.ID, GitRef: "subject", Agent: "test", JobType: JobTypeReview}, uuid.Nil(), nil)
	require.NoError(t, err)
	assert.False(t, replayed)
	assert.NotEqual(t, job.ID, rerun.ID)
	assert.Equal(t, JobStatusQueued, rerun.Status)
	original, err := db.GetJobByID(job.ID)
	require.NoError(t, err)
	assert.Equal(t, JobStatusDone, original.Status)
	review, err := db.GetReviewByJobID(job.ID)
	require.NoError(t, err)
	assert.False(t, review.Closed)
}
