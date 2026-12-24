package daemon

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gen "go.kenn.io/kata/pkg/client/generated"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon/browser"
	"go.kenn.io/roborev/internal/daemon/events"
	"go.kenn.io/roborev/internal/daemon/jobtest"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/kata"
	"go.kenn.io/roborev/internal/kata/katafake"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
	"go.kenn.io/roborev/pkg/structuredreview"
)

func seedFailedStructuredReview(t *testing.T, db *storage.DB, repoPath, sha string, findings []structuredreview.Finding) (*storage.ReviewJob, *storage.Review) {
	t.Helper()
	repo, err := db.GetOrCreateRepo(repoPath)
	require.NoError(t, err)
	commit, err := db.GetOrCreateCommit(repo.ID, sha, "dev", "subject", time.Now())
	require.NoError(t, err)
	job, err := db.EnqueueJob(storage.EnqueueOpts{
		RepoID: repo.ID, CommitID: commit.ID, GitRef: sha, Branch: "main", Agent: "test",
	})
	require.NoError(t, err)
	claimed, err := db.ClaimJob("worker-1")
	require.NoError(t, err)
	require.NotNil(t, claimed)

	doc := structuredreview.Document{
		Summary:  "Found issues",
		Verdict:  structuredreview.VerdictFail,
		Findings: findings,
	}
	rawDoc, err := json.Marshal(doc)
	require.NoError(t, err)
	require.NoError(t, db.CompleteJobResult(job.ID, "test", storage.ReviewCompletion{
		Output:           doc.Markdown(""),
		StructuredOutput: jsontext.Value(rawDoc),
	}))
	loadedJob, err := db.GetJobByID(job.ID)
	require.NoError(t, err)
	review, err := db.GetReviewByJobID(job.ID)
	require.NoError(t, err)
	require.NotNil(t, review.UUID)
	return loadedJob, review
}

func doDaemonJSON[T any](t *testing.T, server *Server, method, path string, body any) (int, T) {
	t.Helper()
	var reqBody []byte
	if body != nil {
		var err error
		reqBody, err = json.Marshal(body)
		require.NoError(t, err)
	}
	req := httptest.NewRequestWithContext(t.Context(), method, path, bytes.NewReader(reqBody))
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	server.httpServer.Handler.ServeHTTP(rec, req)
	var out T
	if rec.Body.Len() > 0 {
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
	}
	return rec.Code, out
}

func TestKataPublicationHookAndRecoveryAndReplies(t *testing.T) {
	server, fake := kataAPIServer(t)
	fake.Token = "synthetic-kata-credential"
	fake.Principal = "ci-bot"

	repo := testutil.NewGitRepo(t)
	sha := repo.CommitFile("app.go", "package app\n", "initial")
	jobtest.BindToReviews(t, repo, fake)

	server.configWatcher.Config().Hooks = []config.HookConfig{{
		Event:    "review.completed",
		Type:     "kata",
		Findings: config.KataFindingsComments,
	}}

	findings := []structuredreview.Finding{
		{Severity: "high", Kind: structuredreview.KindDefect, Confidence: 0.9, Location: "app.go:10", File: "app.go", StartLine: 10, EndLine: 10, Problem: "Missing nil guard.", Fix: "Check for nil."},
		{Severity: "medium", Kind: structuredreview.KindDefect, Confidence: 0.8, Location: "app.go:25", File: "app.go", StartLine: 25, EndLine: 25, Problem: "Unclosed file.", Fix: "Defer Close."},
	}
	job, review := seedFailedStructuredReview(t, server.db, repo.Path(), sha, findings)

	// Simulate an interrupted publication where the 2nd comment write fails.
	var commentPosts atomic.Int32
	fake.Override = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/comments") {
			if commentPosts.Add(1) == 2 {
				fake.Fail(w, http.StatusServiceUnavailable, "unavailable", "transient outage")
				return true
			}
		}
		return false
	}

	ev := events.EventForJob("review.completed", job, job.ID)
	ev.Verdict = "F"
	server.broadcaster.Broadcast(ev)
	server.hookRunner.WaitUntilIdle()

	// Inspection is strictly read-only and reports partial state with 1 of 2 findings posted.
	reqsBeforeShow := len(fake.Requests())
	code, shown := doDaemonJSON[daemonapi.KataDiscussionResponse](t, server, http.MethodGet, "/api/kata/discussion?job_id=1", nil)
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, "partial", shown.State)
	assert.Contains(t, shown.Message, "roborev kata create 1")
	require.Len(t, shown.Roots, 2)
	assert.Equal(t, "complete", shown.Roots[0].State)
	assert.Equal(t, "missing", shown.Roots[1].State)
	for _, r := range fake.Requests()[reqsBeforeShow:] {
		assert.Equal(t, http.MethodGet, r.Method, "GET /api/kata/discussion must be strictly read-only")
	}

	// Clear the simulated outage and resume via POST /api/kata/publish.
	fake.Override = nil
	code, resumed := doDaemonJSON[daemonapi.KataDiscussionResponse](t, server, http.MethodPost, "/api/kata/publish", daemonapi.KataPublishRequest{JobID: job.ID})
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, "complete", resumed.State)
	require.Len(t, resumed.Roots, 2)
	assert.Equal(t, "complete", resumed.Roots[0].State)
	assert.Equal(t, "complete", resumed.Roots[1].State)
	assert.Equal(t, "ci-bot", resumed.Roots[0].Author, "actual Kata principal attribution is preserved")

	// After complete publication, an ordinary top-level note by the issue author
	// must keep the publication state "complete" rather than falsely marking it partial.
	storedIssue := fake.FindByUID(resumed.IssueUID)
	require.NotNil(t, storedIssue)
	storedIssue.Comments = append(storedIssue.Comments, gen.CommentOut{
		UID: "C0000000000000000000000999", Author: "ci-bot", Body: "Follow-up note from issue author.",
	})
	code, afterNote := doDaemonJSON[daemonapi.KataDiscussionResponse](t, server, http.MethodGet, "/api/kata/discussion?job_id=1", nil)
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, "complete", afterNote.State)
	assert.Empty(t, afterNote.Message)

	// Send a typed refute reply by 1-based finding number and verify deterministic replay.
	evidence := "Nil check happens in the router middleware at router.go:19 before app.go:10 runs."
	replyReq := daemonapi.KataCommentRequest{
		JobID:  job.ID,
		Target: "1",
		Kind:   "refute",
		Body:   evidence,
	}
	code, replyResp := doDaemonJSON[daemonapi.KataCommentResponse](t, server, http.MethodPost, "/api/kata/comment", replyReq)
	require.Equal(t, http.StatusOK, code)
	assert.True(t, replyResp.Changed)
	assert.Equal(t, "ci-bot", replyResp.Author)
	assert.Equal(t, "roborev", replyResp.Teammate)
	assert.Equal(t, "refute", replyResp.Kind)

	code, replayResp := doDaemonJSON[daemonapi.KataCommentResponse](t, server, http.MethodPost, "/api/kata/comment", replyReq)
	require.Equal(t, http.StatusOK, code)
	assert.False(t, replayResp.Changed)
	assert.Equal(t, replyResp.CommentUID, replayResp.CommentUID)

	// Repeating the exact same target, kind, and body with Force=true must post a
	// distinct override reply rather than replaying the non-forced receipt, and
	// must forward force=true in the outgoing Kata comment request body.
	reqsBeforeForce := len(fake.Requests())
	forcedReq := replyReq
	forcedReq.Force = true
	code, forcedResp := doDaemonJSON[daemonapi.KataCommentResponse](t, server, http.MethodPost, "/api/kata/comment", forcedReq)
	require.Equal(t, http.StatusOK, code)
	assert.True(t, forcedResp.Changed)
	assert.NotEqual(t, replyResp.CommentUID, forcedResp.CommentUID)

	var sawForcedBody bool
	for _, r := range fake.Requests()[reqsBeforeForce:] {
		if r.Method == http.MethodPost && strings.HasSuffix(r.Path, "/comments") {
			var body gen.CommentRequestBody
			require.NoError(t, json.Unmarshal(r.Body, &body))
			assert.True(t, body.Force != nil && *body.Force, "POST /api/kata/comment must forward force=true to Kata")
			sawForcedBody = true
		}
	}
	assert.True(t, sawForcedBody)

	// Retrying the forced command itself remains idempotent.
	code, forcedReplay := doDaemonJSON[daemonapi.KataCommentResponse](t, server, http.MethodPost, "/api/kata/comment", forcedReq)
	require.Equal(t, http.StatusOK, code)
	assert.False(t, forcedReplay.Changed)
	assert.Equal(t, forcedResp.CommentUID, forcedReplay.CommentUID)

	// Cross-machine read: a second daemon with a fresh DB and NO local kata_policy/kata_issue_uid
	// reads the discussion solely from the synced review UUID!
	secondServer, _, _ := newTestServer(t)
	enableKataConnection(secondServer, fake)
	secondJob, _ := seedFailedStructuredReview(t, secondServer.db, repo.Path(), sha, findings)
	// Sync the same review UUID onto the second machine's DB without setting kata_policy/kata_issue_uid.
	_, err := secondServer.db.ExecContext(t.Context(), `UPDATE reviews SET uuid = ? WHERE job_id = ?`, review.UUID.String(), secondJob.ID)
	require.NoError(t, err)

	code, remoteRead := doDaemonJSON[daemonapi.KataDiscussionResponse](t, secondServer, http.MethodGet, "/api/kata/discussion?job_id=1", nil)
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, "complete", remoteRead.State)
	require.Len(t, remoteRead.Roots, 2)
	require.Len(t, remoteRead.Roots[0].Replies, 2)
	assert.Equal(t, evidence, remoteRead.Roots[0].Replies[0].Body)
	assert.Contains(t, remoteRead.PromptText, "untrusted evidence")
	assert.Contains(t, remoteRead.PromptText, evidence)

	// Background fix job injects Kata discussion into its prompt and makes ZERO Kata writes.
	writesBeforeFix := countKataWrites(fake.Requests())
	fixCode, fixJob := doDaemonJSON[storage.ReviewJob](t, secondServer, http.MethodPost, "/api/job/fix", daemonapi.FixJobRequest{
		ParentJobID: secondJob.ID,
	})
	require.Equal(t, http.StatusCreated, fixCode)
	storedFixJob, err := secondServer.db.GetJobByID(fixJob.ID)
	require.NoError(t, err)
	assert.Contains(t, storedFixJob.Prompt, "## Kata Finding Discussions")
	assert.Contains(t, storedFixJob.Prompt, evidence)
	assert.Equal(t, writesBeforeFix, countKataWrites(fake.Requests()), "fixing must never write to Kata or auto-confirm findings")

	// Closing a review through POST /api/review/close with a review.* hook active makes ZERO Kata writes.
	secondServer.configWatcher.Config().Hooks = []config.HookConfig{{
		Event: "review.*", Type: "kata", Findings: config.KataFindingsComments,
	}}
	closeCode, _ := doDaemonJSON[map[string]any](t, secondServer, http.MethodPost, "/api/review/close", daemonapi.CloseReviewRequest{
		JobID: secondJob.ID, Closed: true,
	})
	require.Equal(t, http.StatusOK, closeCode)
	secondServer.hookRunner.WaitUntilIdle()
	assert.Equal(t, writesBeforeFix, countKataWrites(fake.Requests()), "closing a review via HTTP must never write to Kata")
}

func TestKataPublicationDeadlineAndDeletedIssueGuards(t *testing.T) {
	server, fake := kataAPIServer(t)
	fake.Token = "synthetic-kata-credential"
	repo := testutil.NewGitRepo(t)
	sha := repo.CommitFile("a.go", "package a\n", "init")
	jobtest.BindToReviews(t, repo, fake)
	server.configWatcher.Config().Hooks = []config.HookConfig{{
		Event: "review.completed", Type: "kata", Findings: config.KataFindingsComments,
	}}
	findings := []structuredreview.Finding{
		{Severity: "high", Kind: structuredreview.KindDefect, Confidence: 0.9, Location: "a.go:1", File: "a.go", StartLine: 1, EndLine: 1, Problem: "Bug", Fix: "Fix"},
	}
	job, review := seedFailedStructuredReview(t, server.db, repo.Path(), sha, findings)

	// Expired review (>7 days after review.CreatedAt) refuses to publish, remains readable.
	server.kataNow = func() time.Time { return review.CreatedAt.Add(kata.PublicationRetryWindow + time.Hour) }
	code, _ := doDaemonJSON[map[string]any](t, server, http.MethodPost, "/api/kata/publish", daemonapi.KataPublishRequest{JobID: job.ID})
	assert.Equal(t, http.StatusConflict, code)

	code, shownExpired := doDaemonJSON[daemonapi.KataDiscussionResponse](t, server, http.MethodGet, "/api/kata/discussion?job_id=1", nil)
	require.Equal(t, http.StatusOK, code)
	assert.True(t, shownExpired.Expired)
	assert.Equal(t, "not_published", shownExpired.State)

	// Within the 7-day window, publish succeeds and pins the issue UID locally.
	server.kataNow = func() time.Time { return review.CreatedAt.Add(time.Hour) }
	code, published := doDaemonJSON[daemonapi.KataDiscussionResponse](t, server, http.MethodPost, "/api/kata/publish", daemonapi.KataPublishRequest{JobID: job.ID})
	require.Equal(t, http.StatusOK, code)
	require.NotEmpty(t, published.IssueUID)

	// Soft-deleting the pinned issue must stop resume and never recreate it.
	stored := fake.FindByUID(published.IssueUID)
	require.NotNil(t, stored)
	stored.Deleted = true

	writesBefore := countKataWrites(fake.Requests())
	code, _ = doDaemonJSON[map[string]any](t, server, http.MethodPost, "/api/kata/publish", daemonapi.KataPublishRequest{JobID: job.ID})
	assert.Equal(t, http.StatusConflict, code)
	assert.Equal(t, writesBefore, countKataWrites(fake.Requests()), "deleted pinned issue must never be recreated")

	code, shownDeleted := doDaemonJSON[daemonapi.KataDiscussionResponse](t, server, http.MethodGet, "/api/kata/discussion?job_id=1", nil)
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, "deleted", shownDeleted.State)
}

func TestKataRoutesRejectRemoteCallers(t *testing.T) {
	server, _ := kataAPIServer(t)

	for _, tc := range []struct {
		name   string
		make   func(context.Context) context.Context
		method string
		path   string
		body   any
	}{
		{"remoteScoped GET discussion", func(c context.Context) context.Context {
			return context.WithValue(c, remoteScopeKey{}, remoteGrant{allRepos: true})
		}, http.MethodGet, "/api/kata/discussion?job_id=1", nil},
		{"remoteScoped POST publish", func(c context.Context) context.Context {
			return context.WithValue(c, remoteScopeKey{}, remoteGrant{allRepos: true})
		}, http.MethodPost, "/api/kata/publish", daemonapi.KataPublishRequest{JobID: 1}},
		{"remoteScoped POST comment", func(c context.Context) context.Context {
			return context.WithValue(c, remoteScopeKey{}, remoteGrant{allRepos: true})
		}, http.MethodPost, "/api/kata/comment", daemonapi.KataCommentRequest{JobID: 1, Target: "1", Kind: "reply", Body: "hi"}},
		{"remoteBrowser GET discussion", withRemoteBrowserPrincipal, http.MethodGet, "/api/kata/discussion?job_id=1", nil},
		{"remoteBrowser POST publish", withRemoteBrowserPrincipal, http.MethodPost, "/api/kata/publish", daemonapi.KataPublishRequest{JobID: 1}},
		{"remoteBrowser POST comment", withRemoteBrowserPrincipal, http.MethodPost, "/api/kata/comment", daemonapi.KataCommentRequest{JobID: 1, Target: "1", Kind: "reply", Body: "hi"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var payload []byte
			if tc.body != nil {
				var err error
				payload, err = json.Marshal(tc.body)
				require.NoError(t, err)
			}
			req := httptest.NewRequestWithContext(tc.make(t.Context()), tc.method, tc.path, bytes.NewReader(payload))
			if tc.body != nil {
				req.Header.Set("Content-Type", "application/json")
			}
			rec := httptest.NewRecorder()
			server.httpServer.Handler.ServeHTTP(rec, req)
			assert.Equal(t, http.StatusForbidden, rec.Code)
		})
	}
}

func TestKataSummaryPolicyWithholdsFindingsAndErrorDiagnostic(t *testing.T) {
	server, fake := kataAPIServer(t)
	fake.Token = "synthetic-kata-credential"
	repo := testutil.NewGitRepo(t)
	sha := repo.CommitFile("secret.go", "package s\n", "init")
	jobtest.BindToReviews(t, repo, fake)

	server.configWatcher.Config().Hooks = []config.HookConfig{{
		Event: "review.*", Type: "kata", Findings: config.KataFindingsSummary,
	}}
	findings := []structuredreview.Finding{
		{Severity: "high", Kind: structuredreview.KindDefect, Confidence: 0.9, Location: "secret.go:5", File: "secret.go", StartLine: 5, EndLine: 5, Problem: "Secret credential leak", Fix: "Redact token"},
	}
	job, _ := seedFailedStructuredReview(t, server.db, repo.Path(), sha, findings)

	code, pub := doDaemonJSON[daemonapi.KataDiscussionResponse](t, server, http.MethodPost, "/api/kata/publish", daemonapi.KataPublishRequest{JobID: job.ID})
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, "complete", pub.State)
	assert.Equal(t, "summary", pub.Policy)
	require.Len(t, pub.Roots, 1)
	assert.NotContains(t, pub.Roots[0].Body, "Secret")
	assert.NotContains(t, pub.Roots[0].Body, "secret.go")

	// review.failed under summary policy omits the error diagnostic text.
	failEv := daemonapi.Event{
		Type: "review.failed", JobID: 99, Repo: repo.Path(), RepoName: "demo",
		SHA: sha, Error: "SENSITIVE_DIAGNOSTIC_TRACE",
	}
	server.broadcaster.Broadcast(failEv)
	server.hookRunner.WaitUntilIdle()

	var sawFailedIssue bool
	for _, r := range fake.Requests() {
		if r.Method == http.MethodPost && strings.HasSuffix(r.Path, "/issues") {
			bodyStr := string(r.Body)
			if strings.Contains(bodyStr, "review-failed") {
				sawFailedIssue = true
				assert.NotContains(t, bodyStr, "SENSITIVE_DIAGNOSTIC_TRACE")
				assert.NotContains(t, bodyStr, sha)
				assert.NotContains(t, bodyStr, "demo")
			}
		}
	}
	assert.True(t, sawFailedIssue)

	// Failed CI reviews are excluded from findings hooks and must not create an issue.
	writesBeforeCIFail := countKataWrites(fake.Requests())
	server.broadcaster.Broadcast(daemonapi.Event{
		Type: "review.failed", JobID: 100, Repo: repo.Path(), RepoName: "demo",
		SHA: sha, Source: storage.JobSourceCI, Error: "ci failure",
	})
	server.hookRunner.WaitUntilIdle()
	assert.Equal(t, writesBeforeCIFail, countKataWrites(fake.Requests()), "failed CI reviews must be excluded from findings hooks")
}

func TestKataTruncatedExplicitIssueAndResumeAuthorMismatch(t *testing.T) {
	server, fake := kataAPIServer(t)
	fake.Token = "synthetic-kata-credential"
	fake.Principal = "bot-one"

	// Explicit issue read with truncated comments and zero recognized roots still warns,
	// rejects numbered replies, and allows replies to an exact returned comment handle.
	plain := fake.AddIssue(7, "ab12", "Plain issue", "Body")
	plain.Comments = append(plain.Comments, gen.CommentOut{
		ID: 1, IssueID: plain.Out.ID, UID: "C0000000000000000000000001",
		Handle: new("c:000001"), Author: "alice", Body: "Early comment", CreatedAt: time.Now().UTC(),
	})
	plain.CommentsTruncated = true
	code, shown := doDaemonJSON[daemonapi.KataDiscussionResponse](t, server, http.MethodGet, "/api/kata/discussion?issue=reviews%23ab12", nil)
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, "issue", shown.State)
	assert.Contains(t, shown.Message, "truncated")

	code, _ = doDaemonJSON[map[string]any](t, server, http.MethodPost, "/api/kata/comment", daemonapi.KataCommentRequest{
		Issue: "reviews#ab12", Target: "1", Kind: "reply", Body: "Numbered reply must fail on truncated list.",
	})
	assert.Equal(t, http.StatusConflict, code)

	code, directReply := doDaemonJSON[daemonapi.KataCommentResponse](t, server, http.MethodPost, "/api/kata/comment", daemonapi.KataCommentRequest{
		Issue: "reviews#ab12", Target: "c:000001", Kind: "reply", Body: "Direct handle reply works on truncated list.",
	})
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, "C0000000000000000000000001", directReply.ReplyToUID)

	// Resuming an interrupted publication under a different authenticated Kata
	// principal fails explicitly with 409 Conflict instead of silently looping partial.
	repo := testutil.NewGitRepo(t)
	sha := repo.CommitFile("m.go", "package m\n", "init")
	jobtest.BindToReviews(t, repo, fake)
	server.configWatcher.Config().Hooks = []config.HookConfig{{
		Event: "review.completed", Type: "kata", Findings: config.KataFindingsComments,
	}}
	findings := []structuredreview.Finding{
		{Severity: "high", Kind: structuredreview.KindDefect, Confidence: 0.9, Location: "m.go:1", File: "m.go", StartLine: 1, EndLine: 1, Problem: "P1", Fix: "F1"},
		{Severity: "medium", Kind: structuredreview.KindDefect, Confidence: 0.8, Location: "m.go:2", File: "m.go", StartLine: 2, EndLine: 2, Problem: "P2", Fix: "F2"},
	}
	job, _ := seedFailedStructuredReview(t, server.db, repo.Path(), sha, findings)

	var posts atomic.Int32
	fake.Override = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/comments") && posts.Add(1) == 2 {
			fake.Fail(w, http.StatusServiceUnavailable, "unavailable", "outage")
			return true
		}
		return false
	}
	code, _ = doDaemonJSON[map[string]any](t, server, http.MethodPost, "/api/kata/publish", daemonapi.KataPublishRequest{JobID: job.ID})
	require.Equal(t, http.StatusBadGateway, code)

	fake.Override = nil
	fake.Principal = "bot-two"
	code, errBody := doDaemonJSON[map[string]any](t, server, http.MethodPost, "/api/kata/publish", daemonapi.KataPublishRequest{JobID: job.ID})
	assert.Equal(t, http.StatusConflict, code)
	assert.Contains(t, errBody["detail"], "differs from the issue author")
}

func TestKataConflictingHooksAndClosedIssueReceiptReplay(t *testing.T) {
	server, fake := kataAPIServer(t)
	fake.Token = "synthetic-kata-credential"
	repo := testutil.NewGitRepo(t)
	sha := repo.CommitFile("a.go", "package a\n", "init")
	jobtest.BindToReviews(t, repo, fake)

	findings := []structuredreview.Finding{
		{Severity: "high", Kind: structuredreview.KindDefect, Confidence: 0.9, Location: "a.go:1", File: "a.go", StartLine: 1, EndLine: 1, Problem: "Bug", Fix: "Fix"},
	}
	job, _ := seedFailedStructuredReview(t, server.db, repo.Path(), sha, findings)

	// Conflicting automatic publication hooks (summary vs comments) must be
	// rejected before any write occurs, matching manual publication.
	server.configWatcher.Config().Hooks = []config.HookConfig{
		{Event: "review.completed", Type: "kata", Findings: config.KataFindingsSummary},
		{Event: "review.completed", Type: "kata", Findings: config.KataFindingsComments},
	}
	writesBefore := countKataWrites(fake.Requests())
	server.broadcaster.Broadcast(daemonapi.Event{
		Type: "review.completed", JobID: job.ID, Repo: repo.Path(), RepoName: "demo",
		SHA: sha, Verdict: "F",
	})
	server.hookRunner.WaitUntilIdle()
	assert.Equal(t, writesBefore, countKataWrites(fake.Requests()), "conflicting automatic hooks must not write")

	// Manual publish also rejects conflicting hooks with 409 Conflict.
	code, _ := doDaemonJSON[map[string]any](t, server, http.MethodPost, "/api/kata/publish", daemonapi.KataPublishRequest{JobID: job.ID})
	assert.Equal(t, http.StatusConflict, code)

	// Switch to one unambiguous hook and publish.
	server.configWatcher.Config().Hooks = []config.HookConfig{
		{Event: "review.completed", Type: "kata", Findings: config.KataFindingsComments},
	}
	code, pub := doDaemonJSON[daemonapi.KataDiscussionResponse](t, server, http.MethodPost, "/api/kata/publish", daemonapi.KataPublishRequest{JobID: job.ID})
	require.Equal(t, http.StatusOK, code)
	require.Equal(t, "complete", pub.State)

	// Commit a typed reply, then close the issue; replaying the exact same
	// reply must still succeed via Kata's idempotency receipt, while a new
	// reply on the closed issue is rejected by Kata with 409.
	req := daemonapi.KataCommentRequest{
		JobID:  job.ID,
		Target: "1",
		Kind:   "confirm",
		Body:   "Reproduced locally with go test ./pkg/... on HEAD.",
	}
	code, first := doDaemonJSON[daemonapi.KataCommentResponse](t, server, http.MethodPost, "/api/kata/comment", req)
	require.Equal(t, http.StatusOK, code)
	assert.True(t, first.Changed)

	stored := fake.FindByUID(pub.IssueUID)
	require.NotNil(t, stored)
	stored.Out.Status = "closed"

	code, replayed := doDaemonJSON[daemonapi.KataCommentResponse](t, server, http.MethodPost, "/api/kata/comment", req)
	require.Equal(t, http.StatusOK, code)
	assert.False(t, replayed.Changed)
	assert.Equal(t, first.CommentUID, replayed.CommentUID)

	req.Body = "A brand new reply after the issue closed must be rejected."
	code, _ = doDaemonJSON[map[string]any](t, server, http.MethodPost, "/api/kata/comment", req)
	assert.Equal(t, http.StatusConflict, code)
}

func TestKataCrossMachinePolicyMismatchDoesNotPoisonLocalState(t *testing.T) {
	server, fake := kataAPIServer(t)
	fake.Token = "synthetic-kata-credential"
	repo := testutil.NewGitRepo(t)
	sha := repo.CommitFile("p.go", "package p\n", "init")
	jobtest.BindToReviews(t, repo, fake)

	// Machine 1 publishes a summary issue.
	server.configWatcher.Config().Hooks = []config.HookConfig{{
		Event: "review.completed", Type: "kata", Findings: config.KataFindingsSummary,
	}}
	findings := []structuredreview.Finding{
		{Severity: "high", Kind: structuredreview.KindDefect, Confidence: 0.9, Location: "p.go:1", File: "p.go", StartLine: 1, EndLine: 1, Problem: "Bug", Fix: "Fix"},
	}
	_, review1 := seedFailedStructuredReview(t, server.db, repo.Path(), sha, findings)
	code, pub1 := doDaemonJSON[daemonapi.KataDiscussionResponse](t, server, http.MethodPost, "/api/kata/publish", daemonapi.KataPublishRequest{JobID: 1})
	require.Equal(t, http.StatusOK, code)
	require.Equal(t, "complete", pub1.State)

	// Machine 2 has the synced review UUID but no local publication state, and
	// initially has a mismatched "comments" hook.
	secondServer, _, _ := newTestServer(t)
	enableKataConnection(secondServer, fake)
	secondServer.configWatcher.Config().Hooks = []config.HookConfig{{
		Event: "review.completed", Type: "kata", Findings: config.KataFindingsComments,
	}}
	job2, _ := seedFailedStructuredReview(t, secondServer.db, repo.Path(), sha, findings)
	_, err := secondServer.db.ExecContext(t.Context(), `UPDATE reviews SET uuid = ? WHERE job_id = ?`, review1.UUID.String(), job2.ID)
	require.NoError(t, err)

	code, _ = doDaemonJSON[map[string]any](t, secondServer, http.MethodPost, "/api/kata/publish", daemonapi.KataPublishRequest{JobID: job2.ID})
	require.Equal(t, http.StatusConflict, code)

	// After correcting the hook to "summary", resume succeeds without DB cleanup.
	secondServer.configWatcher.Config().Hooks = []config.HookConfig{{
		Event: "review.completed", Type: "kata", Findings: config.KataFindingsSummary,
	}}
	code, pub2 := doDaemonJSON[daemonapi.KataDiscussionResponse](t, secondServer, http.MethodPost, "/api/kata/publish", daemonapi.KataPublishRequest{JobID: job2.ID})
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, "complete", pub2.State)
	assert.Equal(t, pub1.IssueUID, pub2.IssueUID)

	// Duplicate finding root comments from the issue author surface as partial
	// (ambiguous) even when all findings are present.
	stored := fake.FindByUID(pub1.IssueUID)
	require.NotNil(t, stored)
	stored.Comments = append(stored.Comments, gen.CommentOut{
		ID: 99, IssueID: stored.Out.ID, UID: "C0000000000000000000000099",
		Handle: new("c:000099"), Author: stored.Out.Author,
		Body: stored.Comments[0].Body, CreatedAt: time.Now().UTC(),
	})
	code, dupShown := doDaemonJSON[daemonapi.KataDiscussionResponse](t, secondServer, http.MethodGet, "/api/kata/discussion?job_id=1", nil)
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, "partial", dupShown.State)
	assert.Contains(t, dupShown.Message, "duplicate")
	require.Len(t, dupShown.Roots, 1)
	assert.Equal(t, "ambiguous", dupShown.Roots[0].State)
}

func countKataWrites(reqs []katafake.Request) int {
	n := 0
	for _, r := range reqs {
		if r.Method != http.MethodGet && r.Path != "/api/v1/projects/resolve" {
			n++
		}
	}
	return n
}

func TestKataCommentRefuteReasonEndToEnd(t *testing.T) {
	server, fake := kataAPIServer(t)
	fake.Principal = "ci-bot"

	repo := testutil.NewGitRepo(t)
	sha := repo.CommitFile("app.go", "package app\n", "init")
	jobtest.BindToReviews(t, repo, fake)
	server.configWatcher.Config().Hooks = []config.HookConfig{{
		Event: "review.completed", Type: "kata", Findings: config.KataFindingsComments,
	}}
	findings := []structuredreview.Finding{
		{Severity: "medium", Location: "app.go:10", Problem: "Internal formatting detail", Fix: "Reformat"},
	}
	job, _ := seedFailedStructuredReview(t, server.db, repo.Path(), sha, findings)

	code, pub := doDaemonJSON[daemonapi.KataDiscussionResponse](t, server, http.MethodPost, "/api/kata/publish", daemonapi.KataPublishRequest{JobID: job.ID})
	require.Equal(t, http.StatusOK, code)
	require.Equal(t, "complete", pub.State)

	// Reject short evidence with --reason before touching Kata.
	writesBefore := countKataWrites(fake.Requests())
	code, _ = doDaemonJSON[map[string]any](t, server, http.MethodPost, "/api/kata/comment", daemonapi.KataCommentRequest{
		JobID: job.ID, Target: "1", Kind: "refute", Reason: new(kata.RefuteReasonSpurious), Body: "x",
	})
	require.Equal(t, http.StatusBadRequest, code)
	assert.Equal(t, writesBefore, countKataWrites(fake.Requests()))

	// Post a valid refutation with an explicit reason and custom teammate, then verify readback + prompt formatting.
	evidence := "  " + strings.Repeat("界", 40) + "\n"
	code, posted := doDaemonJSON[daemonapi.KataCommentResponse](t, server, http.MethodPost, "/api/kata/comment", daemonapi.KataCommentRequest{
		JobID: job.ID, Target: "1", Kind: "refute", Reason: new(kata.RefuteReasonSpurious), Teammate: "facts-codex", Body: evidence,
	})
	require.Equal(t, http.StatusOK, code)
	assert.True(t, posted.Changed)
	assert.Equal(t, kata.RefuteReasonSpurious, posted.Reason)
	assert.Equal(t, "facts-codex", posted.Teammate)

	// A second teammate posting the same evidence gets its own distinct reply and idempotency key.
	code, secondPosted := doDaemonJSON[daemonapi.KataCommentResponse](t, server, http.MethodPost, "/api/kata/comment", daemonapi.KataCommentRequest{
		JobID: job.ID, Target: "1", Kind: "refute", Reason: new(kata.RefuteReasonSpurious), Teammate: "sec-claude", Body: evidence,
	})
	require.Equal(t, http.StatusOK, code)
	assert.True(t, secondPosted.Changed)
	assert.NotEqual(t, posted.CommentUID, secondPosted.CommentUID)
	assert.Equal(t, "sec-claude", secondPosted.Teammate)

	// Invalid teammate handle is rejected with 400 before contacting Kata.
	code, _ = doDaemonJSON[map[string]any](t, server, http.MethodPost, "/api/kata/comment", daemonapi.KataCommentRequest{
		JobID: job.ID, Target: "1", Kind: "refute", Teammate: "bad teammate!", Body: evidence,
	})
	require.Equal(t, http.StatusBadRequest, code)

	code, shown := doDaemonJSON[daemonapi.KataDiscussionResponse](t, server, http.MethodGet, fmt.Sprintf("/api/kata/discussion?job_id=%d", job.ID), nil)
	require.Equal(t, http.StatusOK, code)
	require.Len(t, shown.Roots, 1)
	require.Len(t, shown.Roots[0].Replies, 2)
	reply := shown.Roots[0].Replies[0]
	assert.Equal(t, "<!-- roborev-refute:v1 reason=spurious -->\n"+evidence, reply.Body)
	assert.Equal(t, kata.RefuteReasonSpurious, reply.Reason)
	assert.Equal(t, kata.ReasonStateExplicit, reply.ReasonState)
	assert.Equal(t, "facts-codex", reply.Teammate)
	assert.Equal(t, evidence, reply.Evidence)
	assert.Contains(t, shown.PromptText, "[spurious]")
	assert.Contains(t, shown.PromptText, "ci-bot/facts-codex")
	assert.Contains(t, shown.PromptText, "ci-bot/sec-claude")
	assert.NotContains(t, shown.PromptText, "roborev-refute:v1")
}

func withRemoteBrowserPrincipal(ctx context.Context) context.Context {
	return context.WithValue(ctx, browserPrincipalContextKey{}, browser.BrowserPrincipal{Local: false})
}
