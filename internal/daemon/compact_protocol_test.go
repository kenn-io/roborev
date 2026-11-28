package daemon

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/review"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
	"go.kenn.io/roborev/pkg/structuredreview"
)

type compactProtocolAgent struct {
	agent.FakeAgent
	schema jsontext.Value
}

func (a *compactProtocolAgent) WithAgentic(bool) agent.Agent                   { return a }
func (a *compactProtocolAgent) WithModel(string) agent.Agent                   { return a }
func (a *compactProtocolAgent) WithReasoning(agent.ReasoningLevel) agent.Agent { return a }
func (a *compactProtocolAgent) ReviewWithSchema(ctx context.Context, repo, ref, prompt string, schema jsontext.Value, out io.Writer) (jsontext.Value, error) {
	a.schema = schema
	raw, err := a.Review(ctx, repo, ref, prompt, out)
	return jsontext.Value(raw), err
}
func compactProtocolSource(t *testing.T, tc *workerTestContext) (*storage.ReviewJob, review.CompactManifest) {
	t.Helper()
	sha := testutil.GetHeadSHA(t, tc.TmpDir)
	job := tc.createAndClaimJobWithAgent(t, sha, testWorkerID, "test")
	doc := structuredreview.Document{SchemaVersion: structuredreview.SchemaVersion, Summary: "source", Verdict: "fail", Findings: []structuredreview.Finding{{Severity: "high", Problem: "dismissed high", Fix: "high fix"}, {Severity: "low", Problem: "retained low", Fix: "low fix"}}}
	raw, err := json.Marshal(doc)
	require.NoError(t, err)
	require.NoError(t, tc.DB.CompleteJobResult(job.ID, "test", storage.ReviewCompletion{StructuredOutput: raw}))
	stored, err := tc.DB.GetReviewByJobID(job.ID)
	require.NoError(t, err)
	digest, err := storage.StructuredOutputDigest(stored.StructuredOutput)
	require.NoError(t, err)
	return job, review.CompactManifest{Version: 1, Sources: []review.CompactSource{{JobID: job.ID, ReviewUUID: *stored.UUID, ContentDigest: digest, Findings: doc.Findings}}}
}
func TestCompactWorkerAtomicResultAndFileHandoff(t *testing.T) {
	setupTestEnv(t)
	tc := newWorkerTestContext(t, 1)
	source, m := compactProtocolSource(t, tc)
	tc.GitRepo.CommitFile("guard.txt", "guard\n", "fixture")
	cfg := config.DefaultConfig()
	cfg.DefaultMaxPromptSize = 1024
	tc.reconfigurePool(cfg)
	const name = "compact-protocol-fixture"
	a := &compactProtocolAgent{FakeAgent: agent.FakeAgent{NameStr: name, ReviewFn: func(_ context.Context, _, _, p string, _ io.Writer) (string, error) {
		assert.Contains(t, p, "Read the complete task prompt from")
		return `{"version":1,"summary":"checked","decisions":[{"id":"F1","status":"false_positive","reason":"guard exists","target":"","evidence":[{"file":"guard.txt","start_line":1,"end_line":1,"quote":"guard"}]}]}`, nil
	}}}
	agent.RegisterForTest(t, a)
	m.Sources[0].Findings[1].Problem += strings.Repeat("x", 2000)
	text, err := review.BuildCompactPrompt(m, "")
	require.NoError(t, err)
	job, err := tc.DB.EnqueueJob(storage.EnqueueOpts{RepoID: tc.Repo.ID, GitRef: "compact", Agent: name, JobType: storage.JobTypeCompact, Prompt: text, MinSeverity: "high"})
	require.NoError(t, err)
	subscriber, events := tc.Pool.broadcaster.Subscribe("")
	defer tc.Pool.broadcaster.Unsubscribe(subscriber)
	claimed, err := tc.DB.ClaimJob(testWorkerID)
	require.NoError(t, err)
	tc.Pool.processJob(testWorkerID, claimed)
	tc.assertJobStatus(t, job.ID, storage.JobStatusDone)
	saved, err := tc.DB.GetReviewByJobID(job.ID)
	require.NoError(t, err)
	assert.NotContains(t, saved.Output, "dismissed high")
	assert.Contains(t, saved.Output, "retained low")
	assert.Equal(t, storage.VerdictFail, saved.Verdict())
	sourceReview, err := tc.DB.GetReviewByJobID(source.ID)
	require.NoError(t, err)
	assert.True(t, sourceReview.Closed)
	found := false
	for len(events) > 0 {
		e := <-events
		if e.Type == "review.closed" && e.JobID == source.ID {
			found = true
			assert.True(t, e.SuppressHooks)
		}
	}
	assert.True(t, found)
	assert.Contains(t, string(a.schema), "decisions")
	server := NewServer(tc.DB, config.DefaultConfig(), "")
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	req := testutil.MakeJSONRequest(t, http.MethodPost, "/api/job/rerun", RerunJobRequest{JobID: job.ID, Agent: "test"})
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, req)
	assertHandlerStatus(t, response, http.StatusConflict)
	after, err := tc.DB.GetReviewByJobID(job.ID)
	require.NoError(t, err)
	assert.Equal(t, saved.UUID, after.UUID)
	// Rerunning an ordinary source removes its review; the compact keeps its originals.
	require.NoError(t, tc.DB.ReenqueueJob(source.ID, storage.ReenqueueOpts{}))
	after, err = tc.DB.GetReviewByJobID(job.ID)
	require.NoError(t, err)
	raw, err := json.Marshal(after.StructuredOutput)
	require.NoError(t, err)
	doc, err := structuredreview.Decode(raw)
	require.NoError(t, err)
	require.NotNil(t, doc.Check)
	require.Len(t, doc.Check.Findings, 2)
	first, second := m.Sources[0].Findings[0], m.Sources[0].Findings[1]
	first.Sources, second.Sources = []int{1}, []int{1}
	assert.Equal(t, first, doc.Check.Findings[0].Finding)
	assert.Equal(t, second, doc.Check.Findings[1].Finding)
	assert.Equal(t, structuredreview.CheckDropped, doc.Check.Findings[0].Outcome)
	assert.Equal(t, structuredreview.CheckKept, doc.Check.Findings[1].Outcome)
	assert.NotContains(t, doc.Markdown("low"), "dismissed high")
}
func TestCompactWorkerRejectsNewProtocolWithoutInvocation(t *testing.T) {
	setupTestEnv(t)
	tc := newWorkerTestContext(t, 1)
	called := false
	const name = "compact-version-fixture"
	a := &compactProtocolAgent{FakeAgent: agent.FakeAgent{NameStr: name, ReviewFn: func(context.Context, string, string, string, io.Writer) (string, error) {
		called = true
		return "", nil
	}}}
	agent.RegisterForTest(t, a)
	job, err := tc.DB.EnqueueJob(storage.EnqueueOpts{RepoID: tc.Repo.ID, GitRef: "compact-v2", Agent: name, JobType: storage.JobTypeCompact, Prompt: "# roborev compact v2\n{}\n"})
	require.NoError(t, err)
	claimed, err := tc.DB.ClaimJob(testWorkerID)
	require.NoError(t, err)
	tc.Pool.processJob(testWorkerID, claimed)
	got := tc.assertJobStatus(t, job.ID, storage.JobStatusFailed)
	assert.Contains(t, got.Error, "newer roborev")
	assert.False(t, called)
}

func TestCompactLegacyWorkerStillClosesSources(t *testing.T) {
	setupTestEnv(t)
	tc := newWorkerTestContext(t, 1)
	source, _ := compactProtocolSource(t, tc)
	const name = "legacy-compact-fixture"
	a := &compactProtocolAgent{FakeAgent: agent.FakeAgent{NameStr: name, ReviewFn: func(context.Context, string, string, string, io.Writer) (string, error) {
		return `{"schema_version":4,"summary":"legacy result","verdict":"pass","findings":[]}`, nil
	}}}
	agent.RegisterForTest(t, a)
	job, err := tc.DB.EnqueueJob(storage.EnqueueOpts{RepoID: tc.Repo.ID, GitRef: "legacy", Agent: name, JobType: storage.JobTypeCompact, Prompt: "legacy prompt"})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(compactMetadataPath(job.ID), []byte(fmt.Sprintf(`{"source_job_ids":[%d]}`, source.ID)), 0600))
	claimed, err := tc.DB.ClaimJob(testWorkerID)
	require.NoError(t, err)
	tc.Pool.processJob(testWorkerID, claimed)
	tc.assertJobStatus(t, job.ID, storage.JobStatusDone)
	saved, err := tc.DB.GetReviewByJobID(source.ID)
	require.NoError(t, err)
	assert.True(t, saved.Closed)
}
