package pgsync

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage/storagetest"
)

func TestConvertedReviewIsNotOverwrittenByAMarkdownOnlyPeer(t *testing.T) {
	t.Parallel()
	env := setupJobEnv(t, "/tmp/legacy-peer", "peer-head")
	fixture := seedLegacyMarkdownReview(t, env.db, env.repo.ID, "peer", legacyFindingsMarkdown, 0, false)
	require.NoError(t, env.db.MigrateLegacyReviews())
	review, err := env.db.GetReviewByJobID(fixture.jobID)
	require.NoError(t, err)
	markReviewSynced(t, env.db, review.ID)
	before := readStoredReview(t, env.db, fixture.jobID)
	job, err := env.db.GetJobByID(fixture.jobID)
	require.NoError(t, err)

	// A machine on an older release still holds the Markdown and syncs it
	// with a newer timestamp.
	require.NoError(t, UpsertPulledReview(env.db, PulledReview{
		JobEnqueuedAt: storedJobEnqueuedAt(t, env.db, job.ID), JobSourceMachineID: storedJobSourceMachineID(t, env.db, job.ID),
		UUID: storagetest.TestUUID("legacy-peer"), JobUUID: *job.UUID, Agent: "test",
		Output: strings.ReplaceAll(legacyFindingsMarkdown, "High", "Low"), UpdatedByMachineID: storagetest.TestUUID("old-peer"),
		CreatedAt: time.Now(), UpdatedAt: time.Now().Add(time.Hour),
	}))

	assert.Equal(t, before, readStoredReview(t, env.db, fixture.jobID))
	var rows int
	require.NoError(t, env.db.QueryRowContext(t.Context(), `SELECT count(*) FROM reviews WHERE job_id = ?`, fixture.jobID).Scan(&rows))
	assert.Equal(t, 1, rows)
}
