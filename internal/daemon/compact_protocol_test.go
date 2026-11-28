package daemon

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"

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
	findings := make([]review.CompactFinding, len(doc.Findings))
	for i, finding := range doc.Findings {
		findings[i] = review.CompactFinding{ID: fmt.Sprintf("F%d", i+1), Finding: finding}
	}
	return job, review.CompactManifest{Version: 1, Sources: []review.CompactSource{{JobID: job.ID, ReviewUUID: *stored.UUID, ContentDigest: digest, Findings: findings}}}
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
	a := &compactProtocolAgent{NameStr: name, ReviewFn: func(_ context.Context, _, _, p string, _ io.Writer) (string, error) {
		assert.Contains(t, p, "Read the complete task prompt from")
		return `{"version":1,"summary":"checked","decisions":[{"id":"F1","status":"false_positive","reason":"guard exists","target":"","evidence":[{"file":"guard.txt","start_line":1,"end_line":1,"quote":"guard"}]}]}`, nil
	}}
	agent.RegisterForTest(t, a)
	text, err := review.BuildCompactPrompt(m, strings.Repeat("x", 2000))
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
	var closed Event
	for len(events) > 0 {
		e := <-events
		if e.Type == "review.closed" && e.JobID == source.ID {
			found = true
			closed = e
			assert.True(t, e.SuppressHooks)
		}
	}
	assert.True(t, found)
	synctest.Test(t, func(t *testing.T) {
		reconciler := newRecordingSearchReconciler()
		server := &Server{broadcaster: NewBroadcaster(), searchReconciler: reconciler}
		server.startSearch(t.Context())
		defer server.stopSearch()
		server.broadcaster.Broadcast(closed)
		synctest.Wait()
		require.Len(t, reconciler.jobs, 1)
		assert.Equal(t, source.ID, <-reconciler.jobs)
		assert.Empty(t, reconciler.wakes)
	})
	assert.Contains(t, string(a.schema), "decisions")
	server := NewServer(tc.DB, config.DefaultConfig(), "")
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	req := testutil.MakeJSONRequest(t, http.MethodPost, "/api/job/rerun", RerunJobRequest{JobID: job.ID, Agent: "test"})
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, req)
	assertHandlerStatus(t, response, http.StatusConflict)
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
	source, _ := compactProtocolSource(t, tc)
	old, err := tc.DB.EnqueueJob(storage.EnqueueOpts{RepoID: tc.Repo.ID, GitRef: "compact-old", Agent: name, JobType: storage.JobTypeCompact, Prompt: "legacy instructions"})
	require.NoError(t, err)
	claimed, err = tc.DB.ClaimJob(testWorkerID)
	require.NoError(t, err)
	tc.Pool.processJob(testWorkerID, claimed)
	got = tc.assertJobStatus(t, old.ID, storage.JobStatusFailed)
	assert.Contains(t, got.Error, "compact prompt has no manifest")
	assert.False(t, called)
	_, err = tc.DB.GetReviewByJobID(old.ID)
	assert.ErrorIs(t, err, sql.ErrNoRows)
	saved, err := tc.DB.GetReviewByJobID(source.ID)
	require.NoError(t, err)
	assert.False(t, saved.Closed)
}

func TestCompactWorkerRejectsUnavailableLinkedCheckout(t *testing.T) {
	for _, invalid := range []bool{false, true} {
		t.Run(fmt.Sprintf("invalid=%t", invalid), func(t *testing.T) {
			setupTestEnv(t)
			tc := newWorkerTestContext(t, 1)
			tc.GitRepo.CommitFile("guard.txt", "guard\n", "fixture")
			source1, manifest := compactProtocolSource(t, tc)
			source2, second := compactProtocolSource(t, tc)
			for i := range second.Sources[0].Findings {
				second.Sources[0].Findings[i].ID = fmt.Sprintf("F%d", i+3)
			}
			manifest.Sources = append(manifest.Sources, second.Sources...)
			caller := filepath.Join(t.TempDir(), "linked")
			tc.GitRepo.Run("worktree", "add", "--detach", caller, "HEAD")
			called := false
			const name = "compact-checkout-fixture"
			a := &compactProtocolAgent{FakeAgent: agent.FakeAgent{NameStr: name, ReviewFn: func(context.Context, string, string, string, io.Writer) (string, error) {
				called = true
				return `{"version":1,"summary":"","decisions":[{"id":"F1","status":"fixed","reason":"guard","target":"","evidence":[{"file":"guard.txt","start_line":1,"end_line":1,"quote":"guard"}]}]}`, nil
			}}}
			agent.RegisterForTest(t, a)
			text, err := review.BuildCompactPrompt(manifest, "")
			require.NoError(t, err)
			job, err := tc.DB.EnqueueJob(storage.EnqueueOpts{RepoID: tc.Repo.ID, GitRef: "compact", Agent: name, JobType: storage.JobTypeCompact, WorktreePath: caller, Prompt: text})
			require.NoError(t, err)
			tc.GitRepo.Run("worktree", "remove", caller)
			if invalid {
				require.NoError(t, os.Mkdir(caller, 0o700))
			}
			claimed, err := tc.DB.ClaimJob(testWorkerID)
			require.NoError(t, err)
			tc.Pool.processJob(testWorkerID, claimed)
			got, err := tc.DB.GetJobByID(job.ID)
			require.NoError(t, err)
			assert.Equal(t, storage.JobStatusFailed, got.Status)
			assert.Contains(t, got.Error, "compact checkout is gone")
			assert.False(t, called)
			_, err = tc.DB.GetReviewByJobID(job.ID)
			assert.ErrorIs(t, err, sql.ErrNoRows)
			for _, source := range []*storage.ReviewJob{source1, source2} {
				saved, err := tc.DB.GetReviewByJobID(source.ID)
				require.NoError(t, err)
				assert.False(t, saved.Closed)
			}
		})
	}
}
