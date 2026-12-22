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
	findings := make([]review.CompactFinding, len(doc.Findings))
	for i, finding := range doc.Findings {
		findings[i] = review.CompactFinding{ID: fmt.Sprintf("F%d", i+1), Finding: finding}
	}
	return job, review.CompactManifest{Version: 1, Sources: []review.CompactSource{{JobID: job.ID, ReviewUUID: *stored.UUID, ContentDigest: digest, Findings: findings}}}
}

func TestCompactWorkerAtomicResult(t *testing.T) {
	setupTestEnv(t)
	tc := newWorkerTestContext(t, 1)
	source, m := compactProtocolSource(t, tc)
	sha := tc.GitRepo.CommitFile("guard.txt", "guard\n", "fixture")
	const name = "compact-protocol-fixture"
	a := &compactProtocolAgent{NameStr: name, ReviewFn: func(_ context.Context, _, _, prompt string, _ io.Writer) (string, error) {
		manifest, err := review.ParseCompactPrompt(prompt)
		require.NoError(t, err)
		require.NotNil(t, manifest)
		assert.Equal(t, m, *manifest)
		return `{"version":1,"summary":"checked","decisions":[{"id":"F1","status":"false_positive","reason":"guard exists","target":"","evidence":[{"file":"guard.txt","start_line":1,"end_line":1,"quote":"guard"}]}]}`, nil
	}}
	agent.RegisterForTest(t, a)
	text, err := review.BuildCompactPrompt(m, "")
	require.NoError(t, err)
	job, err := tc.DB.EnqueueJob(storage.EnqueueOpts{RepoID: tc.Repo.ID, GitRef: sha, Agent: name, JobType: storage.JobTypeCompact, Prompt: text, MinSeverity: "high"})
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
	assert.Nil(t, saved.FileCoverage)
	jobLogBytes, err := os.ReadFile(JobLogPath(job.ID))
	require.NoError(t, err)
	assert.Contains(t, string(jobLogBytes), "retained low")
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
}

func TestCompactWorkerRejectsNewProtocolWithoutInvocation(t *testing.T) {
	setupTestEnv(t)
	tc := newWorkerTestContext(t, 1)
	called := false
	const name = "compact-version-fixture"
	a := &compactProtocolAgent{NameStr: name, ReviewFn: func(context.Context, string, string, string, io.Writer) (string, error) {
		called = true
		return "", nil
	}}
	agent.RegisterForTest(t, a)
	job, err := tc.DB.EnqueueJob(storage.EnqueueOpts{RepoID: tc.Repo.ID, GitRef: "compact-v2", Agent: name, JobType: storage.JobTypeCompact, Prompt: "# roborev compact v2\n{}\n"})
	require.NoError(t, err)
	claimed, err := tc.DB.ClaimJob(testWorkerID)
	require.NoError(t, err)
	tc.Pool.processJob(testWorkerID, claimed)
	got := tc.assertJobStatus(t, job.ID, storage.JobStatusFailed)
	assert.Contains(t, got.Error, "newer roborev")
	assert.False(t, called)
	old, err := tc.DB.EnqueueJob(storage.EnqueueOpts{RepoID: tc.Repo.ID, GitRef: "compact-old", Agent: name, JobType: storage.JobTypeCompact, Prompt: "legacy instructions"})
	require.NoError(t, err)
	claimed, err = tc.DB.ClaimJob(testWorkerID)
	require.NoError(t, err)
	tc.Pool.processJob(testWorkerID, claimed)
	got = tc.assertJobStatus(t, old.ID, storage.JobStatusFailed)
	assert.Contains(t, got.Error, "compact prompt has no manifest")
	assert.False(t, called)
	_, err = tc.DB.GetReviewByJobID(old.ID)
	require.ErrorIs(t, err, sql.ErrNoRows)
}

func TestCompactWorkerRejectsUnavailableLinkedCheckout(t *testing.T) {
	previous := agent.AllowUnsafeAgents()
	t.Cleanup(func() { agent.SetAllowUnsafeAgents(previous) })
	agent.SetAllowUnsafeAgents(true)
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
			a := &compactProtocolAgent{NameStr: name, ReviewFn: func(context.Context, string, string, string, io.Writer) (string, error) {
				called = true
				return `{"version":1,"summary":"","decisions":[{"id":"F1","status":"fixed","reason":"guard","target":"","evidence":[{"file":"guard.txt","start_line":1,"end_line":1,"quote":"guard"}]}]}`, nil
			}}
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
			require.ErrorIs(t, err, sql.ErrNoRows)
			for _, source := range []*storage.ReviewJob{source1, source2} {
				saved, err := tc.DB.GetReviewByJobID(source.ID)
				require.NoError(t, err)
				assert.False(t, saved.Closed)
			}
		})
	}
}

func TestCompactWorkerChecksNamedBranch(t *testing.T) {
	for _, state := range []string{"unlinked", "linked", "replaced"} {
		t.Run(state, func(t *testing.T) {
			setupTestEnv(t)
			tc := newWorkerTestContext(t, 1)
			tc.GitRepo.Run("branch", "-M", "main")
			tc.GitRepo.CommitFile("guard.txt", "main guard", "add guard")
			tc.GitRepo.Run("checkout", "-b", "feature")
			tc.GitRepo.CommitFile("guard.txt", "unchecked", "remove guard")
			_, manifest := compactProtocolSource(t, tc)
			tc.GitRepo.Run("checkout", "main")
			want := "unchecked"
			if state != "unlinked" {
				path := filepath.Join(t.TempDir(), "feature")
				tc.GitRepo.Run("worktree", "add", path, "feature")
				if state == "replaced" {
					require.NoError(t, os.Rename(path, path+"-moved"))
					tc.GitRepo.Run("clone", "--branch", "main", ".", path)
				} else {
					want = "pending guard"
					require.NoError(t, os.WriteFile(filepath.Join(path, "guard.txt"), []byte(want), 0o600))
				}
			}

			const name = "compact-branch-fixture"
			a := &compactProtocolAgent{NameStr: name, ReviewFn: func(_ context.Context, repo, _, _ string, _ io.Writer) (string, error) {
				data, err := os.ReadFile(filepath.Join(repo, "guard.txt"))
				require.NoError(t, err)
				assert.Equal(t, want, string(data))
				status, evidence := "valid", "[]"
				if string(data) != "unchecked" {
					status = "fixed"
					evidence = fmt.Sprintf(`[{"file":"guard.txt","start_line":1,"end_line":1,"quote":%q}]`, data)
				}
				decision := func(id string) string {
					return fmt.Sprintf(`{"id":%q,"status":%q,"reason":"checked","target":"","evidence":%s}`, id, status, evidence)
				}
				return fmt.Sprintf(`{"version":1,"summary":"checked","decisions":[%s,%s]}`, decision("F1"), decision("F2")), nil
			}}
			agent.RegisterForTest(t, a)
			prompt, err := review.BuildCompactPrompt(manifest, "")
			require.NoError(t, err)
			job, err := tc.DB.EnqueueJob(storage.EnqueueOpts{RepoID: tc.Repo.ID, GitRef: "compact", Branch: "feature", Agent: name, JobType: storage.JobTypeCompact, Prompt: prompt})
			require.NoError(t, err)
			claimed, err := tc.DB.ClaimJob(testWorkerID)
			require.NoError(t, err)
			tc.Pool.processJob(testWorkerID, claimed)
			tc.assertJobStatus(t, job.ID, storage.JobStatusDone)
			saved, err := tc.DB.GetReviewByJobID(job.ID)
			require.NoError(t, err)
			raw, err := json.Marshal(saved.StructuredOutput)
			require.NoError(t, err)
			var doc structuredreview.Document
			require.NoError(t, json.Unmarshal(raw, &doc))
			require.NotNil(t, doc.Check)
			require.Len(t, doc.Check.Findings, 2)
			for _, finding := range doc.Check.Findings {
				require.Len(t, finding.Verdicts, 1)
				if state == "linked" {
					assert.Equal(t, "fixed: checked", finding.Verdicts[0].Reason)
				} else {
					assert.Equal(t, "valid: checked", finding.Verdicts[0].Reason)
				}
			}
		})
	}
}
