//go:build kata && !windows

package daemon

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/kata/katatest"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
	"go.kenn.io/roborev/pkg/structuredreview"
)

// TestKataRefutationReachesFixPromptE2E publishes a finding to a real Kata,
// refutes it, and checks that the next fix prompt carries the refutation.
func TestKataRefutationReachesFixPromptE2E(t *testing.T) {
	ctx := t.Context()
	k := katatest.StartReal(t, ctx)
	tc := newWorkerTestContext(t, 1)
	cfg := config.DefaultConfig()
	cfg.FixAgent = "test"
	cfg.Integrations.Kata = config.KataIntegrationConfig{Enabled: true, Endpoint: k.SocketEndpoint(t, ctx), DefaultProject: "e2etest", Teammate: "roborev"}
	cfg.Hooks = []config.HookConfig{{Type: "kata", Event: "review.completed", Findings: "comments", Project: "e2etest"}}

	job := tc.createAndClaimJob(t, testutil.GetHeadSHA(t, tc.TmpDir), "worker")
	doc := structuredreview.Document{SchemaVersion: structuredreview.SchemaVersion, Summary: "Review failed", Verdict: structuredreview.VerdictFail, Findings: []structuredreview.Finding{{Severity: "high", Problem: "Missing input check", Fix: "Validate the input"}}}
	raw, err := json.Marshal(doc)
	require.NoError(t, err)
	require.NoError(t, tc.DB.CompleteJobResult(job.ID, "test", storage.ReviewCompletion{StructuredOutput: raw, Verdict: storage.VerdictFail}))
	server := newServerWithLogs(tc.DB, cfg, "", newTestErrorLog(), newTestActivityLog())
	t.Cleanup(func() { _ = server.Close() })

	created := kataPost(t, server, "/api/kata/publication", KataPublicationRequest{JobID: job.ID, Findings: "comments"})
	require.Equal(t, http.StatusOK, created.Code, created.Body.String())
	publication := decodeKata[KataPublicationBody](t, created)
	require.Equal(t, "complete", publication.State, publication.Message)
	require.Len(t, publication.Roots, 1)
	require.NotNil(t, publication.Roots[0].Comment)

	const refutation = "Refuted: the caller validates the input before this function is reached."
	reply := kataPost(t, server, "/api/kata/response", KataResponseRequest{
		Project: publication.Project, DestinationID: publication.DestinationID, Teammate: "roborev",
		IssueUID: publication.IssueUID, TargetUID: publication.Roots[0].Comment.UID,
		Kind: "refute", Body: refutation, IdempotencyKey: "e2e-refute",
	})
	require.Equal(t, http.StatusOK, reply.Code, reply.Body.String())

	byIssue := kataGet(t, server, "/api/kata/publication", url.Values{"issue": {publication.IssueUID}, "project": {publication.Project}})
	require.Equal(t, http.StatusOK, byIssue.Code, byIssue.Body.String())
	thread := decodeKata[KataPublicationBody](t, byIssue)
	assert.Equal(t, "complete", thread.State)
	require.Len(t, thread.Comments, 2)
	assert.Equal(t, refutation, thread.Comments[1].Body)

	w := httptest.NewRecorder()
	server.httpServer.Handler.ServeHTTP(w, testutil.MakeJSONRequest(t, http.MethodPost, "/api/job/fix", fixJobRequest{ParentJobID: job.ID}))
	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
	var fixJob storage.ReviewJob
	testutil.DecodeJSON(t, w, &fixJob)
	stored, err := tc.DB.GetJobByID(fixJob.ID)
	require.NoError(t, err)
	assert.Contains(t, stored.Prompt, "Missing input check")
	assert.Contains(t, stored.Prompt, "<untrusted-kata-discussion>")
	assert.Contains(t, stored.Prompt, refutation)
	assert.Contains(t, stored.Prompt, `"reply_kind": "refute"`)
}
