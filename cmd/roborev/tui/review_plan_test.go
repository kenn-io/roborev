package tui

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
)

func TestReviewPaneOmitsMetadataOnlyUsage(t *testing.T) {
	t.Parallel()
	job := makeJob(7)
	job.TokenUsage = `{"cost_usd":0,"provider_session_ids":["planner-session","implementation-session"],"expected_provider_sessions":2}`
	m := initTestModel(withReview(&storage.Review{JobID: 7, Job: &job, Output: "Fix completed"}))
	header := m.reviewPaneHeaderLines(200)
	require.Greater(t, len(header), 1)
	assert.NotContains(t, header[1], "[]")
}
