package pgsync

import (
	"encoding/json/jsontext"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/storagetest"
)

func TestLegacySyncCannotReplaceConvertedReview(t *testing.T) {
	t.Parallel()
	env := setupJobEnv(t, t.TempDir(), "sync-head")
	storagetest.SetStatus(t, env.db, env.job.ID, storage.JobStatusDone)
	incoming := PulledReview{
		JobEnqueuedAt: storedJobEnqueuedAt(t, env.db, env.job.ID), JobSourceMachineID: storedJobSourceMachineID(t, env.db, env.job.ID),
		UUID: storagetest.TestUUID("legacy-sync-document"), JobUUID: *env.job.UUID, Agent: "test", CreatedAt: time.Now(), UpdatedAt: time.Now(),
		StructuredOutput: jsontext.Value(`{"schema_version":0,"legacy":{"markdown":"The write loses data.","recorded_verdict":null}}`),
	}
	require.NoError(t, UpsertPulledReview(env.db, incoming))
	review, err := env.db.GetReviewByJobID(env.job.ID)
	require.NoError(t, err)
	assert.Equal(t, storage.VerdictUnknown, review.Verdict())
	records, err := env.db.UnresolvedLegacyReviews()
	require.NoError(t, err)
	require.Len(t, records, 1)
	raw := jsontext.Value(`{"schema_version":1,"summary":"Converted.","findings":[]}`)
	require.NoError(t, env.db.ResolveLegacyReview(records[0].ID, raw))
	markReviewSynced(t, env.db, review.ID)
	incoming.UpdatedAt = incoming.UpdatedAt.Add(time.Hour)
	require.NoError(t, UpsertPulledReview(env.db, incoming))
	converted, err := env.db.GetReviewByJobID(env.job.ID)
	require.NoError(t, err)
	assert.Equal(t, "Converted.", converted.StructuredOutput["summary"])
	assert.Equal(t, review.ID, converted.ID)
}
