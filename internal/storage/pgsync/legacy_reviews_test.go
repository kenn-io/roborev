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

func TestLegacyReviewResolvedBySync(t *testing.T) {
	t.Parallel()
	env := setupJobEnv(t, "/tmp/legacy-sync", "sync-head")
	storagetest.SetStatus(t, env.db, env.job.ID, storage.JobStatusDone)
	incoming := PulledReview{
		JobEnqueuedAt: storedJobEnqueuedAt(t, env.db, env.job.ID), JobSourceMachineID: storedJobSourceMachineID(t, env.db, env.job.ID),
		UUID: storagetest.TestUUID("legacy-sync-review"), JobUUID: *env.job.UUID,
		Agent: "test", Output: "Unstructured review.",
		UpdatedByMachineID: storagetest.TestUUID("remote-machine"), CreatedAt: time.Now(), UpdatedAt: time.Now(),
	}
	_, seedErr := env.db.ExecContext(t.Context(), `INSERT INTO reviews (job_id, agent, output, uuid) VALUES (?, 'test', ?, ?)`, env.job.ID, incoming.Output, incoming.UUID)
	require.NoError(t, seedErr)
	require.NoError(t, env.db.MigrateLegacyReviews())
	_, err := env.db.GetReviewByJobID(env.job.ID)
	require.ErrorIs(t, err, storage.ErrLegacyReviewMigration)
	incoming.StructuredOutput = jsontext.Value(`{"schema_version":2,"summary":"Converted elsewhere.","verdict":"pass","findings":[]}`)
	require.NoError(t, UpsertPulledReview(env.db, incoming))
	got, err := env.db.GetReviewByJobID(env.job.ID)
	require.NoError(t, err)
	assert.Contains(t, got.Output, "Converted elsewhere.")
	remaining, err := env.db.UnresolvedLegacyReviews()
	require.NoError(t, err)
	assert.Empty(t, remaining)
	var original string
	require.NoError(t, env.db.QueryRowContext(t.Context(), `SELECT output FROM legacy_reviews WHERE uuid = ?`, incoming.UUID).Scan(&original))
	assert.Equal(t, "Unstructured review.", original)
}

func TestStaleMarkdownSyncKeepsCanonicalReview(t *testing.T) {
	t.Parallel()
	env := setupJobEnv(t, "/tmp/canonical-sync", "canonical-head")
	storagetest.SetStatus(t, env.db, env.job.ID, storage.JobStatusDone)
	raw := jsontext.Value(`{"schema_version":2,"summary":"Canonical review.","verdict":"pass","findings":[]}`)
	incoming := PulledReview{JobEnqueuedAt: storedJobEnqueuedAt(t, env.db, env.job.ID), JobSourceMachineID: storedJobSourceMachineID(t, env.db, env.job.ID), UUID: storagetest.TestUUID("canonical-sync-review"), JobUUID: *env.job.UUID, Agent: "test", StructuredOutput: raw, UpdatedByMachineID: storagetest.TestUUID("remote-machine"), CreatedAt: time.Now(), UpdatedAt: time.Now()}
	require.NoError(t, UpsertPulledReview(env.db, incoming))
	incoming.StructuredOutput = nil
	incoming.Output = "Stale Markdown"
	incoming.UpdatedAt = incoming.UpdatedAt.Add(time.Second)
	require.NoError(t, UpsertPulledReview(env.db, incoming))
	got, err := env.db.GetReviewByJobID(env.job.ID)
	require.NoError(t, err)
	assert.Equal(t, "Canonical review.", got.StructuredOutput["summary"])
	remaining, err := env.db.UnresolvedLegacyReviews()
	require.NoError(t, err)
	assert.Empty(t, remaining)
}
