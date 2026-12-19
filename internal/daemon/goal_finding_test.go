package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/goalreview"
	"go.kenn.io/roborev/internal/prompt"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

func TestGoalFindingPreviewAndSubmit(t *testing.T) {
	server, fake := kataAPIServer(t)
	repo := testutil.NewGitRepo(t)
	goalArtifacts(t, repo.Path())
	bindToReviews(t, repo, fake)
	cfg := *server.configWatcher.Config()
	registerGoalReviewPi(t, &cfg)
	cfg.Hooks = []config.HookConfig{{Event: "review.completed", Type: "kata", Findings: config.KataFindingsComments}}
	server.configWatcher.cfgMu.Lock()
	server.configWatcher.cfg = &cfg
	server.configWatcher.cfgMu.Unlock()
	original := enqueueViaHTTP(t, server, EnqueueRequest{RepoPath: repo.Path(), ReviewType: "goal", Agent: "pi"})
	claimed, err := server.db.ClaimJob("worker")
	require.NoError(t, err)
	require.Equal(t, original.ID, claimed.ID)
	doc := goalreview.Document([]goalreview.Finding{{Severity: "high", Message: "Missing checkpoint", Fix: "Add checkpoint", Location: goalreview.Location{File: "docs/superpowers/specs/feature-design.md", Line: 1}}, {Severity: "medium", Message: "Sibling finding", Fix: "Sibling remedy", Location: goalreview.Location{File: "docs/superpowers/specs/feature-design.md", Line: 2}}})
	raw, err := doc.MarshalJSON()
	require.NoError(t, err)
	require.NoError(t, server.db.CompleteJobResult(original.ID, "pi", storage.ReviewCompletion{Output: doc.Markdown(""), Verdict: storage.VerdictFromPassed(false), StructuredOutput: raw}))
	ev := eventForJob("goal_review.completed", &original, original.ID)
	ev.Verdict = "F"
	server.broadcaster.Broadcast(ev)
	server.hookRunner.WaitUntilIdle()
	assert.Zero(t, countKataWrites(fake.Requests()))
	code, published := doDaemonJSON[KataDiscussionResponse](t, server, http.MethodPost, "/api/kata/publish", KataPublishRequest{JobID: original.ID})
	require.Equal(t, http.StatusOK, code)
	code, again := doDaemonJSON[KataDiscussionResponse](t, server, http.MethodPost, "/api/kata/publish", KataPublishRequest{JobID: original.ID})
	require.Equal(t, http.StatusOK, code)
	require.Len(t, again.Roots, 2)
	assert.Equal(t, published.IssueUID, again.IssueUID)
	code, _ = doDaemonJSON[KataCommentResponse](t, server, http.MethodPost, "/api/kata/comment", KataCommentRequest{JobID: original.ID, Target: "1", Kind: "refute", Body: "A concrete counterexample demonstrates that this checkpoint is already required."})
	require.Equal(t, http.StatusOK, code)
	selector := "reviews#" + published.IssueShortID + "/1"
	req := GoalFindingRequest{EnqueueRequest: EnqueueRequest{RepoPath: repo.Path(), ReviewType: "goal", Agent: "pi"}, KataFinding: &selector}
	writes := countKataWrites(fake.Requests())
	code, preview := doDaemonJSON[KataFindingPreviewResponse](t, server, http.MethodPost, "/api/goal-finding/preview", req)
	require.Equal(t, http.StatusOK, code)
	require.Len(t, preview.Finding.Root.Replies, 1)
	assert.Contains(t, preview.Finding.Root.Replies[0].Body, "counterexample")
	assert.Equal(t, writes, countKataWrites(fake.Requests()))
	req.KataFindingSnapshotID = "stale"
	code, _ = doDaemonJSON[ErrorResponse](t, server, http.MethodPost, "/api/goal-finding/submit", req)
	assert.Equal(t, http.StatusConflict, code)
	req.KataFindingSnapshotID = preview.SnapshotID
	code, job := doDaemonJSON[storage.ReviewJob](t, server, http.MethodPost, "/api/goal-finding/submit", req)
	require.Equal(t, http.StatusCreated, code)
	snapshot, err := goalreview.ParseSnapshot(job.Prompt)
	require.NoError(t, err)
	assert.Equal(t, preview.SnapshotID, snapshot.ID())
	assert.NotEqual(t, original.GitRef, job.GitRef)
	assert.Empty(t, original.Source)
	assert.Equal(t, storage.JobSourceGoalEvidence, job.Source)
	assert.Contains(t, job.Prompt, "counterexample")
	assert.NotContains(t, job.Prompt, "Sibling finding")
	assert.NotContains(t, original.Prompt, "counterexample")
	previous := preview.SnapshotID
	for _, kind := range []string{"confirm", "supersede"} {
		code, _ = doDaemonJSON[KataCommentResponse](t, server, http.MethodPost, "/api/kata/comment", KataCommentRequest{JobID: original.ID, Target: "1", Kind: kind, Body: "Synthetic evidence supporting the updated design and its explicit checkpoint."})
		require.Equal(t, http.StatusOK, code)
		req.KataFindingSnapshotID = ""
		code, next := doDaemonJSON[KataFindingPreviewResponse](t, server, http.MethodPost, "/api/goal-finding/preview", req)
		require.Equal(t, http.StatusOK, code)
		assert.NotEqual(t, previous, next.SnapshotID)
		previous = next.SnapshotID
	}
	issue := fake.FindByUID(published.IssueUID)
	require.NotNil(t, issue)
	require.GreaterOrEqual(t, len(issue.Comments), 3)
	edited := time.Unix(100, 0)
	issue.Comments[2].Body = "Edited synthetic counterexample"
	issue.Comments[2].EditedAt = &edited
	code, next := doDaemonJSON[KataFindingPreviewResponse](t, server, http.MethodPost, "/api/goal-finding/preview", req)
	require.Equal(t, http.StatusOK, code)
	assert.NotEqual(t, previous, next.SnapshotID)
	assert.Contains(t, next.Finding.Root.Replies[0].Body, "Edited")
	assert.Equal(t, preview.SnapshotID, snapshot.ID())
	stored, err := server.db.GetJobByID(job.ID)
	require.NoError(t, err)
	assert.Equal(t, job.Prompt, stored.Prompt)
	assert.NotContains(t, stored.Prompt, "Edited synthetic")
	updatedCfg := *server.configWatcher.Config()
	updatedCfg.Hooks = []config.HookConfig{{Event: "review.completed", Type: "kata", Findings: config.KataFindingsComments, Sources: []string{storage.JobSourceGoalEvidence}}}
	server.configWatcher.cfgMu.Lock()
	server.configWatcher.cfg = &updatedCfg
	server.configWatcher.cfgMu.Unlock()
	code, _ = doDaemonJSON[ErrorResponse](t, server, http.MethodPost, "/api/kata/publish", KataPublishRequest{JobID: original.ID})
	assert.Equal(t, http.StatusBadRequest, code)
	claimed, err = server.db.ClaimJob("worker")
	require.NoError(t, err)
	require.Equal(t, job.ID, claimed.ID)

	var agentPrompts []string
	server.workerPool.goalReviewRunner = goalReviewTestRunner(func(_ context.Context, captured goalreview.Snapshot, prepared prompt.SnapshotResult) ([]goalreview.Finding, error) {
		assert.Equal(t, preview.SnapshotID, captured.ID())
		agentPrompts = append(agentPrompts, prepared.Prompt)
		return []goalreview.Finding{{Severity: "high", Message: "Synthetic finding", Fix: "Synthetic remedy", Location: goalreview.Location{File: "spec.md", Line: 1}}}, nil
	})
	subscriber, events := server.broadcaster.Subscribe("")
	defer server.broadcaster.Unsubscribe(subscriber)
	server.workerPool.processGoalReview(t.Context(), "worker", claimed, server.configWatcher.Config())
	require.Len(t, agentPrompts, 1)
	assert.Contains(t, agentPrompts[0], "counterexample")
	assert.NotContains(t, agentPrompts[0], "Edited synthetic")
	assert.NotContains(t, agentPrompts[0], "Sibling finding")
	require.Len(t, events, 2)
	for range 2 {
		event := <-events
		assert.Equal(t, storage.JobSourceGoalEvidence, event.Source)
	}

	code, _ = doDaemonJSON[KataDiscussionResponse](t, server, http.MethodPost, "/api/kata/publish", KataPublishRequest{JobID: job.ID})
	assert.Equal(t, http.StatusOK, code)
	require.NoError(t, server.db.ReenqueueJob(job.ID, storage.ReenqueueOpts{}))
	replay, err := server.db.GetJobByID(job.ID)
	require.NoError(t, err)
	assert.Equal(t, job.Prompt, replay.Prompt)
	replaySnapshot, err := goalreview.ParseSnapshot(replay.Prompt)
	require.NoError(t, err)
	assert.Equal(t, replay.GitRef, replaySnapshot.ID())
	claimed, err = server.db.ClaimJob("worker")
	require.NoError(t, err)
	require.Equal(t, job.ID, claimed.ID)
	server.workerPool.processGoalReview(t.Context(), "worker", claimed, server.configWatcher.Config())
	require.Len(t, agentPrompts, 2)
	assert.Equal(t, agentPrompts[0], agentPrompts[1])
}

func TestGoalFindingRejectsIncompleteRequests(t *testing.T) {
	server, fake := kataAPIServer(t)
	repo := testutil.NewGitRepo(t)
	goalArtifacts(t, repo.Path())
	bindToReviews(t, repo, fake)
	selector := "other#abc/1"
	for _, tc := range []struct {
		path string
		req  GoalFindingRequest
		want string
	}{
		{"/api/goal-finding/preview", GoalFindingRequest{EnqueueRequest: EnqueueRequest{RepoPath: repo.Path(), ReviewType: "goal"}}, "preview requires a goal review and kata_finding"},
		{"/api/goal-finding/submit", GoalFindingRequest{EnqueueRequest: EnqueueRequest{RepoPath: repo.Path(), ReviewType: "goal"}, KataFinding: &selector}, "submission requires a goal review, kata_finding and snapshot ID"},
		{"/api/goal-finding/preview", GoalFindingRequest{EnqueueRequest: EnqueueRequest{RepoPath: repo.Path(), ReviewType: "goal"}, KataFinding: &selector, KataFindingSnapshotID: "digest"}, "preview requires a goal review and kata_finding"},
		{"/api/goal-finding/preview", GoalFindingRequest{EnqueueRequest: EnqueueRequest{RepoPath: repo.Path(), ReviewType: "goal"}, KataFinding: &selector}, "finding project must match the bound Kata project"},
		{"/api/goal-finding/preview", GoalFindingRequest{EnqueueRequest: EnqueueRequest{RepoPath: repo.Path(), ReviewType: "goal", AnalysisType: "security"}, KataFinding: &selector}, "goal review rejects analysis inputs"},
		{"/api/goal-finding/preview", GoalFindingRequest{EnqueueRequest: EnqueueRequest{RepoPath: repo.Path(), ReviewType: "goal", AnalysisFiles: []string{"file.go"}}, KataFinding: &selector}, "goal review rejects analysis inputs"},
		{"/api/goal-finding/preview", GoalFindingRequest{EnqueueRequest: EnqueueRequest{RepoPath: repo.Path(), ReviewType: "goal", AnalysisCommitSHA: "abc"}, KataFinding: &selector}, "goal review rejects analysis inputs"},
		{"/api/goal-finding/submit", GoalFindingRequest{EnqueueRequest: EnqueueRequest{RepoPath: repo.Path(), ReviewType: "goal", AnalysisType: "security"}, KataFinding: &selector, KataFindingSnapshotID: "digest"}, "goal review rejects analysis inputs"},
	} {
		code, result := doDaemonJSON[ErrorResponse](t, server, http.MethodPost, tc.path, tc.req)
		assert.Equal(t, http.StatusBadRequest, code)
		assert.Equal(t, tc.want, result.Error)
	}
	for _, req := range fake.Requests() {
		assert.NotContains(t, req.Path, "/issues/abc")
	}
}

func TestGoalFindingRejectsRemoteCallers(t *testing.T) {
	server, fake := kataAPIServer(t)
	selector := "reviews#abc/1"
	for _, ctx := range []context.Context{context.WithValue(t.Context(), remoteScopeKey{}, remoteGrant{allRepos: true}), withRemoteBrowserPrincipal(t.Context())} {
		for _, path := range []string{"/api/goal-finding/preview", "/api/goal-finding/submit"} {
			request := GoalFindingRequest{EnqueueRequest: EnqueueRequest{RepoPath: "/missing", ReviewType: "goal"}, KataFinding: &selector}
			if path == "/api/goal-finding/submit" {
				request.KataFindingSnapshotID = "digest"
			}
			payload, err := json.Marshal(request)
			require.NoError(t, err)
			req := httptest.NewRequestWithContext(ctx, http.MethodPost, path, bytes.NewReader(payload))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			server.httpServer.Handler.ServeHTTP(rec, req)
			assert.Equal(t, http.StatusForbidden, rec.Code)
		}
	}
	assert.Empty(t, fake.Requests())
}

func TestGoalFindingSummaryPublicationDoesNotDiscloseDetails(t *testing.T) {
	server, fake := kataAPIServer(t)
	repo := testutil.NewGitRepo(t)
	goalArtifacts(t, repo.Path())
	bindToReviews(t, repo, fake)
	cfg := *server.configWatcher.Config()
	registerGoalReviewPi(t, &cfg)
	cfg.Hooks = []config.HookConfig{{Event: "review.completed", Type: "kata", Findings: config.KataFindingsSummary}}
	server.configWatcher.cfgMu.Lock()
	server.configWatcher.cfg = &cfg
	server.configWatcher.cfgMu.Unlock()
	original := enqueueViaHTTP(t, server, EnqueueRequest{RepoPath: repo.Path(), ReviewType: "goal", Agent: "pi"})
	_, err := server.db.ClaimJob("worker")
	require.NoError(t, err)
	doc := goalreview.Document([]goalreview.Finding{{Severity: "high", Message: "Synthetic confidential observation", Fix: "Synthetic confidential remedy", Location: goalreview.Location{File: "private-example.md", Line: 1}}})
	raw, err := doc.MarshalJSON()
	require.NoError(t, err)
	require.NoError(t, server.db.CompleteJobResult(original.ID, "pi", storage.ReviewCompletion{Output: doc.Markdown(""), Verdict: storage.VerdictFromPassed(false), StructuredOutput: raw}))
	code, published := doDaemonJSON[KataDiscussionResponse](t, server, http.MethodPost, "/api/kata/publish", KataPublishRequest{JobID: original.ID})
	require.Equal(t, http.StatusOK, code)
	selector := "reviews#" + published.IssueShortID + "/1"
	req := GoalFindingRequest{EnqueueRequest: EnqueueRequest{RepoPath: repo.Path(), ReviewType: "goal", Agent: "pi"}, KataFinding: &selector}
	code, preview := doDaemonJSON[KataFindingPreviewResponse](t, server, http.MethodPost, "/api/goal-finding/preview", req)
	require.Equal(t, http.StatusOK, code)
	rendered, err := json.Marshal(preview)
	require.NoError(t, err)
	for _, secret := range []string{"Synthetic confidential observation", "Synthetic confidential remedy", "private-example.md"} {
		assert.NotContains(t, string(rendered), secret)
	}
	req.KataFindingSnapshotID = preview.SnapshotID
	code, job := doDaemonJSON[storage.ReviewJob](t, server, http.MethodPost, "/api/goal-finding/submit", req)
	require.Equal(t, http.StatusCreated, code)
	for _, secret := range []string{"Synthetic confidential observation", "Synthetic confidential remedy", "private-example.md"} {
		assert.NotContains(t, job.Prompt, secret)
	}
}

func TestGoalFindingRejectsUnknownFields(t *testing.T) {
	server, _ := kataAPIServer(t)
	repo := testutil.NewGitRepo(t)
	for _, path := range []string{"/api/goal-finding/preview", "/api/goal-finding/submit"} {
		payload, err := json.Marshal(map[string]any{"repo_path": repo.Path(), "review_type": "goal", "kata_finding": "reviews#abc/1", "spec_flie": "wrong.md"})
		require.NoError(t, err)
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		server.httpServer.Handler.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusUnprocessableEntity, rec.Code)
	}
}
