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
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

func TestGoalFindingPreviewAndSubmit(t *testing.T) {
	server, fake := kataAPIServer(t)
	repo := testutil.NewGitRepo(t)
	goalArtifacts(t, repo.Path())
	bindToReviews(t, repo, fake)
	registerGoalReviewPi(t, server.configWatcher.Config())
	server.configWatcher.Config().Hooks = []config.HookConfig{{Event: "review.completed", Type: "kata", Findings: config.KataFindingsComments}}
	original := enqueueViaHTTP(t, server, EnqueueRequest{RepoPath: repo.Path(), ReviewType: "goal", Agent: "pi"})
	claimed, err := server.db.ClaimJob("worker")
	require.NoError(t, err)
	require.Equal(t, original.ID, claimed.ID)
	doc := goalreview.Document([]goalreview.Finding{{Severity: "high", Message: "Missing checkpoint", Fix: "Add checkpoint", Location: goalreview.Location{File: "docs/superpowers/specs/feature-design.md", Line: 1}}})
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
	require.Len(t, again.Roots, 1)
	assert.Equal(t, published.IssueUID, again.IssueUID)
	code, _ = doDaemonJSON[KataCommentResponse](t, server, http.MethodPost, "/api/kata/comment", KataCommentRequest{JobID: original.ID, Target: "1", Kind: "refute", Body: "A concrete counterexample demonstrates that this checkpoint is already required."})
	require.Equal(t, http.StatusOK, code)
	selector := "reviews#" + published.IssueShortID + "/1"
	req := EnqueueRequest{RepoPath: repo.Path(), ReviewType: "goal", Agent: "pi", KataFinding: &selector}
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
	require.GreaterOrEqual(t, len(issue.Comments), 2)
	edited := time.Unix(100, 0)
	issue.Comments[1].Body = "Edited synthetic counterexample"
	issue.Comments[1].EditedAt = &edited
	code, next := doDaemonJSON[KataFindingPreviewResponse](t, server, http.MethodPost, "/api/goal-finding/preview", req)
	require.Equal(t, http.StatusOK, code)
	assert.NotEqual(t, previous, next.SnapshotID)
	assert.Contains(t, next.Finding.Root.Replies[0].Body, "Edited")
	assert.Equal(t, preview.SnapshotID, snapshot.ID())
	stored, err := server.db.GetJobByID(job.ID)
	require.NoError(t, err)
	assert.Equal(t, job.Prompt, stored.Prompt)
	assert.NotContains(t, stored.Prompt, "Edited synthetic")
	server.configWatcher.Config().Hooks[0].Sources = []string{storage.JobSourceGoalEvidence}
	code, _ = doDaemonJSON[ErrorResponse](t, server, http.MethodPost, "/api/kata/publish", KataPublishRequest{JobID: original.ID})
	assert.Equal(t, http.StatusBadRequest, code)
	claimed, err = server.db.ClaimJob("worker")
	require.NoError(t, err)
	require.Equal(t, job.ID, claimed.ID)
	require.NoError(t, server.db.CompleteJobResult(job.ID, "pi", storage.ReviewCompletion{Output: doc.Markdown(""), Verdict: storage.VerdictFromPassed(false), StructuredOutput: raw}))
	code, _ = doDaemonJSON[KataDiscussionResponse](t, server, http.MethodPost, "/api/kata/publish", KataPublishRequest{JobID: job.ID})
	assert.Equal(t, http.StatusOK, code)
	require.NoError(t, server.db.ReenqueueJob(original.ID, storage.ReenqueueOpts{}))
	replay, err := server.db.GetJobByID(original.ID)
	require.NoError(t, err)
	assert.Equal(t, original.Prompt, replay.Prompt)
	replaySnapshot, err := goalreview.ParseSnapshot(replay.Prompt)
	require.NoError(t, err)
	assert.Equal(t, replay.GitRef, replaySnapshot.ID())

}

func TestGoalFindingRejectsIncompleteRequests(t *testing.T) {
	server, fake := kataAPIServer(t)
	repo := testutil.NewGitRepo(t)
	goalArtifacts(t, repo.Path())
	bindToReviews(t, repo, fake)
	selector := "other#abc/1"
	for _, tc := range []struct {
		path string
		req  EnqueueRequest
	}{
		{"/api/goal-finding/preview", EnqueueRequest{RepoPath: repo.Path(), ReviewType: "goal"}},
		{"/api/goal-finding/submit", EnqueueRequest{RepoPath: repo.Path(), ReviewType: "goal", KataFinding: &selector}},
		{"/api/enqueue", EnqueueRequest{RepoPath: repo.Path(), ReviewType: "goal", KataFinding: &selector}},
		{"/api/goal-finding/preview", EnqueueRequest{RepoPath: repo.Path(), ReviewType: "goal", KataFinding: &selector, KataFindingSnapshotID: "digest"}},
		{"/api/goal-finding/preview", EnqueueRequest{RepoPath: repo.Path(), ReviewType: "goal", KataFinding: &selector}},
	} {
		code, _ := doDaemonJSON[ErrorResponse](t, server, http.MethodPost, tc.path, tc.req)
		assert.Equal(t, http.StatusBadRequest, code)
	}
	assert.Zero(t, countKataWrites(fake.Requests()))
	for _, req := range fake.Requests() {
		assert.NotContains(t, req.Path, "/issues/abc")
	}
}

func TestGoalFindingRejectsRemoteCallers(t *testing.T) {
	server, fake := kataAPIServer(t)
	selector := "reviews#abc/1"
	for _, ctx := range []context.Context{context.WithValue(t.Context(), remoteScopeKey{}, remoteGrant{allRepos: true}), withRemoteBrowserPrincipal(t.Context())} {
		for _, path := range []string{"/api/goal-finding/preview", "/api/goal-finding/submit"} {
			request := EnqueueRequest{RepoPath: "/missing", ReviewType: "goal", KataFinding: &selector}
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
	registerGoalReviewPi(t, server.configWatcher.Config())
	server.configWatcher.Config().Hooks = []config.HookConfig{{Event: "review.completed", Type: "kata", Findings: config.KataFindingsSummary}}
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
	req := EnqueueRequest{RepoPath: repo.Path(), ReviewType: "goal", Agent: "pi", KataFinding: &selector}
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

func TestGoalFindingDoesNotMatchWatcher(t *testing.T) {
	root := t.TempDir()
	for _, source := range []string{"goal_gate", storage.JobSourceGoalEvidence} {
		assert.False(t, goalJobMatches(storage.ReviewJob{RepoPath: root, Source: source}, root))
	}
	assert.True(t, goalJobMatches(storage.ReviewJob{RepoPath: root}, root))
}
