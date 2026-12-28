package reviewplan

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/review"
	"go.kenn.io/roborev/internal/storage"
)

func TestToReviewResults(t *testing.T) {
	brs := []storage.BatchReviewResult{
		{JobID: 1, Agent: "codex", ReviewType: "security", Output: "All clear.", Status: "done", Error: ""},
		{
			JobID:                 2,
			Agent:                 "gemini",
			ReviewType:            "review",
			Output:                "",
			Status:                "failed",
			Error:                 review.QuotaErrorPrefix + "limit reached",
			PanelMemberConfigJSON: `{"allow_failure":true}`,
		},
	}

	rrs := ToReviewResults(brs)
	require.Len(t, rrs, 2, "len=%d, want 2", len(rrs))

	// First result
	assert.False(t, rrs[0].Agent != "codex" || rrs[0].Status != "done" ||
		rrs[0].Output != "All clear.", "rrs[0] mismatch: %+v", rrs[0])

	// Second result — quota failure should be detected
	assert.True(t, review.IsQuotaFailure(rrs[1]), "expected quota failure for converted result")
	assert.Equal(t, "gemini", rrs[1].Agent, "rrs[1].Agent=%q, want gemini", rrs[1].Agent)
	assert.True(t, rrs[1].AllowFailure)
}
