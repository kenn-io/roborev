package daemon

import (
	"encoding/json/v2"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/daemon/jobtest"
	"go.kenn.io/roborev/internal/review"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
	"go.kenn.io/roborev/pkg/structuredreview"
)

func compactProtocolSource(t *testing.T, tc *workerTestContext) (*storage.ReviewJob, review.CompactManifest) {
	t.Helper()
	sha := testutil.GetHeadSHA(t, tc.TmpDir)
	job := tc.createAndClaimJobWithAgent(t, sha, jobtest.TestWorkerID, "test")
	doc := structuredreview.Document{SchemaVersion: structuredreview.SchemaVersion, Summary: "source", Verdict: "fail", Findings: []structuredreview.Finding{{Severity: "high", Problem: "dismissed high", Fix: "high fix"}, {Severity: "low", Problem: "retained low", Fix: "low fix"}}}
	raw, err := json.Marshal(doc)
	require.NoError(t, err)
	require.NoError(t, tc.DB.CompleteJobResult(job.ID, "test", storage.ReviewCompletion{StructuredOutput: raw}))
	stored, err := tc.DB.GetReviewByJobID(job.ID)
	require.NoError(t, err)
	digest, err := storage.StructuredOutputDigest(stored.StructuredOutput)
	require.NoError(t, err)
	findings := make([]review.CompactFinding, len(doc.Findings))
	for i, finding := range doc.Findings {
		findings[i] = review.CompactFinding{ID: fmt.Sprintf("F%d", i+1), Finding: finding}
	}
	return job, review.CompactManifest{Version: 1, Sources: []review.CompactSource{{JobID: job.ID, ReviewUUID: *stored.UUID, ContentDigest: digest, Findings: findings}}}
}
