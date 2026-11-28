package storage

import (
	"database/sql"
	"encoding/json/jsontext"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/roborev/pkg/structuredreview"
)

func TestBlindCompactRejectsMigratedSource(t *testing.T) {
	db := openTestDB(t)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	repo := createRepo(t, db, t.TempDir())
	source, err := db.EnqueueJob(EnqueueOpts{RepoID: repo.ID, GitRef: "source", Agent: "test"})
	require.NoError(t, err)
	claimJob(t, db, "worker")
	old := jsontext.Value(`{"schema_version":3,"summary":"old","verdict":"fail","findings":[{"severity":"high","problem":"old issue","fix":"old fix"}]}`)
	require.NoError(t, db.CompleteJobResult(source.ID, "test", ReviewCompletion{StructuredOutput: old}))
	markdown := "## Review Findings\n\n- **Severity**: High\n- **Problem**: old issue\n- **Fix**: old fix\n\n## Summary\n\nold"
	_, err = structuredreview.ParseMarkdown(markdown, structuredreview.ParseMarkdownOptions{})
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `UPDATE reviews SET structured_output = ? WHERE job_id = ?`, `{"schema_version":0,"legacy":{"markdown":"## Review Findings\n\n- **Severity**: High\n- **Problem**: old issue\n- **Fix**: old fix\n\n## Summary\n\nold","recorded_verdict":false}}`, source.ID)
	require.NoError(t, err)
	snapshot, err := db.GetReviewByJobID(source.ID)
	require.NoError(t, err)
	other, err := db.EnqueueJob(EnqueueOpts{RepoID: repo.ID, GitRef: "other", Agent: "test"})
	require.NoError(t, err)
	claimJob(t, db, "worker")
	require.NoError(t, db.CompleteJobResult(other.ID, "test", ReviewCompletion{StructuredOutput: old}))
	otherRow, err := db.GetReviewByJobID(other.ID)
	require.NoError(t, err)
	otherDigest, err := StructuredOutputDigest(otherRow.StructuredOutput)
	require.NoError(t, err)
	compact, err := db.EnqueueJob(EnqueueOpts{RepoID: repo.ID, GitRef: "compact", Agent: "test", JobType: JobTypeCompact})
	require.NoError(t, err)
	claimJob(t, db, "worker")
	digest, err := StructuredOutputDigest(snapshot.StructuredOutput)
	require.NoError(t, err)
	updated := jsontext.Value(`{"schema_version":3,"summary":"migrated","verdict":"fail","findings":[{"severity":"high","problem":"old issue","fix":"old fix"},{"severity":"high","problem":"new issue","fix":"new fix"}]}`)
	require.NoError(t, db.MigrateReview(snapshot.ID, updated))
	err = db.CompleteCompactJobResult(t.Context(), compact.ID, "test", ReviewCompletion{StructuredOutput: old}, []CompactSourceIdentity{{JobID: other.ID, ReviewUUID: *otherRow.UUID, ContentDigest: otherDigest}, {JobID: source.ID, ReviewUUID: *snapshot.UUID, ContentDigest: digest}})
	assert.Error(t, err, "a same-UUID content change must abort replacement")
	current, err := db.GetReviewByJobID(source.ID)
	require.NoError(t, err)
	assert.False(t, current.Closed, "changed source must remain actionable")
	untouched, err := db.GetReviewByJobID(other.ID)
	require.NoError(t, err)
	assert.False(t, untouched.Closed)
	_, err = db.GetReviewByJobID(compact.ID)
	require.ErrorIs(t, err, sql.ErrNoRows)
}

func TestCompactRejectsSyncedSourceChange(t *testing.T) {
	db := openTestDB(t)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	repo := createRepo(t, db, t.TempDir())
	source, err := db.EnqueueJob(EnqueueOpts{RepoID: repo.ID, GitRef: "source", Agent: "test"})
	require.NoError(t, err)
	claimJob(t, db, "worker")
	old := jsontext.Value(`{"schema_version":3,"summary":"old","verdict":"fail","findings":[{"severity":"high","problem":"old","fix":"fix"}]}`)
	require.NoError(t, db.CompleteJobResult(source.ID, "test", ReviewCompletion{StructuredOutput: old}))
	source, err = db.GetJobByID(source.ID)
	require.NoError(t, err)
	row, err := db.GetReviewByJobID(source.ID)
	require.NoError(t, err)
	digest, err := StructuredOutputDigest(row.StructuredOutput)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `UPDATE reviews SET synced_at=updated_at WHERE job_id=?`, source.ID)
	require.NoError(t, err)
	updated := jsontext.Value(`{"schema_version":3,"summary":"changed","verdict":"fail","findings":[{"severity":"high","problem":"changed","fix":"fix"}]}`)
	changed, err := db.upsertPulledReview(PulledReview{UUID: *row.UUID, JobUUID: *source.UUID, Agent: "test", JobEnqueuedAt: source.EnqueuedAt, JobSourceMachineID: *source.SourceMachineID, StructuredOutput: updated, CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC().Add(time.Hour), UpdatedByMachineID: uuid.New()})
	require.NoError(t, err)
	require.True(t, changed)
	compact, err := db.EnqueueJob(EnqueueOpts{RepoID: repo.ID, GitRef: "compact", Agent: "test", JobType: JobTypeCompact})
	require.NoError(t, err)
	claimJob(t, db, "worker")
	err = db.CompleteCompactJobResult(t.Context(), compact.ID, "test", ReviewCompletion{StructuredOutput: old}, []CompactSourceIdentity{{JobID: source.ID, ReviewUUID: *row.UUID, ContentDigest: digest}})
	require.ErrorContains(t, err, "changed or was closed")
	current, err := db.GetReviewByJobID(source.ID)
	require.NoError(t, err)
	assert.False(t, current.Closed)
	_, err = db.GetReviewByJobID(compact.ID)
	require.ErrorIs(t, err, sql.ErrNoRows)
}
