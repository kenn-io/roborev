package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	katagen "go.kenn.io/kata/pkg/client/generated"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/kata/katafake"
	"go.kenn.io/roborev/internal/mcpserver"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
	"go.kenn.io/roborev/pkg/structuredreview"
)

const kataTestRefutation = "Refuted: the handler already checks the input before this call."

type kataDiscussionFixture struct {
	tc     *workerTestContext
	server *Server
	fake   *katafake.Server
	issue  *katafake.Issue
	job    *storage.ReviewJob
	review *storage.Review
	raw    []byte
}

// newKataDiscussionFixture publishes a failing review's single finding to a
// fake Kata and adds a teammate's refutation to it.
func newKataDiscussionFixture(t *testing.T) *kataDiscussionFixture {
	t.Helper()
	fake := katafake.New(t)
	tc := newWorkerTestContext(t, 1)
	job := tc.createAndClaimJob(t, "kata-discussion", "worker")
	doc := structuredreview.Document{SchemaVersion: structuredreview.SchemaVersion, Summary: "summary", Verdict: structuredreview.VerdictFail, Findings: []structuredreview.Finding{{Severity: "high", Problem: "missing input check", Fix: "check the input"}}}
	raw, err := json.Marshal(doc)
	require.NoError(t, err)
	require.NoError(t, tc.DB.CompleteJobResult(job.ID, "test", storage.ReviewCompletion{StructuredOutput: raw, Verdict: storage.VerdictFail}))
	review, err := tc.DB.GetReviewByJobID(job.ID)
	require.NoError(t, err)
	record, err := tc.DB.GetKataPublication(t.Context(), job.ID)
	require.NoError(t, err)
	issue := fake.AddIssue(7, "disc1", "findings", "body", "roborev")
	issue.Out.Metadata = map[string]any{"roborev.version": 1, "roborev.review_uuid": record.ReviewUUID.String(), "roborev.document_hash": record.DocumentHash, "roborev.policy": "summary", "roborev.completed_at": review.CreatedAt.UTC().Format(time.RFC3339Nano), "roborev.finding_count": 1}
	text := "Finding 1 from a roborev review."
	digest := sha256.Sum256([]byte(text))
	root := katagen.CommentOut{UID: "root-uid", Handle: new("c:root"), Body: fmt.Sprintf("%s\n\n<!-- roborev:v1 review=%s position=0 digest=%x -->", text, record.ReviewUUID, digest), Author: "service"}
	reply := katagen.CommentOut{UID: "reply-uid", Handle: new("c:reply"), Body: kataTestRefutation, Author: "teammate", ReplyToUID: &root.UID, ReplyKind: new("refute")}
	issue.Comments = []katagen.CommentOut{root, reply}
	cfg := kataConnectionConfig(fake)
	cfg.FixAgent = "test"
	server := newServerWithLogs(tc.DB, cfg, "", newTestErrorLog(), newTestActivityLog())
	t.Cleanup(func() { _ = server.Close() })
	return &kataDiscussionFixture{tc: tc, server: server, fake: fake, issue: issue, job: job, review: review, raw: raw}
}

func (f *kataDiscussionFixture) get(t *testing.T, query url.Values) *httptest.ResponseRecorder {
	t.Helper()
	return kataGet(t, f.server, "/api/kata/publication", query)
}

func TestKataPublicationSelectors(t *testing.T) {
	assert := assert.New(t)
	f := newKataDiscussionFixture(t)
	jobID := fmt.Sprint(f.job.ID)
	reviewID := f.review.UUID.String()

	w := f.get(t, url.Values{"job_id": {jobID}})
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	byJob := decodeKata[KataPublicationBody](t, w)
	assert.Equal("complete", byJob.State)
	require.Len(t, byJob.Comments, 2)
	assert.Equal(kataTestRefutation, byJob.Comments[1].Body)
	for _, query := range []url.Values{{"review_uuid": {reviewID}}, {"job_id": {jobID}, "review_uuid": {reviewID}}} {
		w = f.get(t, query)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		assert.Equal(byJob, decodeKata[KataPublicationBody](t, w), query)
	}

	w = f.get(t, url.Values{"issue": {"disc1"}})
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	byIssue := decodeKata[KataPublicationBody](t, w)
	assert.Equal("complete", byIssue.State)
	assert.Equal(reviewID, byIssue.ReviewUUID)
	assert.Equal(byJob.Comments, byIssue.Comments)
	assert.Equal(byJob.IssueUID, byIssue.IssueUID)

	for _, tc := range []struct {
		query  url.Values
		status int
	}{
		{url.Values{}, http.StatusBadRequest},
		{url.Values{"issue": {"disc1"}, "job_id": {jobID}}, http.StatusBadRequest},
		{url.Values{"issue": {"disc1"}, "review_uuid": {reviewID}}, http.StatusBadRequest},
		{url.Values{"job_id": {jobID}, "project": {"reviews"}}, http.StatusBadRequest},
		{url.Values{"review_uuid": {uuid.New().String()}}, http.StatusNotFound},
	} {
		assert.Equal(tc.status, f.get(t, tc.query).Code, tc.query)
	}

	backend := f.server.mcpBackend()
	body, err := backend.GetKataContext(t.Context(), mcpserver.KataContextQuery{JobID: f.job.ID})
	require.NoError(t, err)
	assert.Equal("complete", body["state"])
	_, err = backend.GetKataContext(t.Context(), mcpserver.KataContextQuery{ReviewUUID: "not-a-uuid"})
	var mcpErr *mcpserver.Error
	require.ErrorAs(t, err, &mcpErr)
	assert.Equal(mcpserver.ErrorCodeInvalidArgument, mcpErr.Code)

	// An edited finding leaves the publication partial whichever selector reads it.
	f.issue.Comments[0].Body = strings.Replace(f.issue.Comments[0].Body, "Finding 1", "Edited finding 1", 1)
	for _, query := range []url.Values{{"job_id": {jobID}}, {"issue": {"disc1"}}} {
		w = f.get(t, query)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		assert.Equal("partial", decodeKata[KataPublicationBody](t, w).State, query)
	}

	// Prompt readers recognize a disabled connection by this answer, so every
	// selector gives it before any review or Kata lookup.
	f.server.configWatcher.Config().Integrations.Kata.Enabled = false
	for _, query := range []url.Values{{"job_id": {jobID}}, {"review_uuid": {reviewID}}, {"issue": {"disc1"}}} {
		w = f.get(t, query)
		assert.Equal(http.StatusConflict, w.Code, query)
		assert.Contains(w.Body.String(), `"detail":"`+KataConnectionDisabledDetail+`"`, query)
	}
}

// An issue read whose comment completeness is unknown, as from the plain
// issue fallback, must not look complete.
func TestKataPublicationIssueWithUnknownCompleteness(t *testing.T) {
	f := newKataDiscussionFixture(t)
	moved := f.fake.AddIssue(8, "def5", "Moved", "")
	f.fake.Override = func(w http.ResponseWriter, r *http.Request) bool {
		switch r.URL.Path {
		case "/api/v1/projects/7/issues/abc4":
			f.fake.Reply(w, katagen.ShowIssueResponseBody{Issue: katagen.ShowIssueOut{ProjectID: moved.Out.ProjectID, UID: moved.Out.UID, ShortID: moved.Out.ShortID, Title: moved.Out.Title, Status: moved.Out.Status}})
		case "/api/v1/projects/8":
			f.fake.Reply(w, katagen.ShowProjectResponseBody{Project: f.fake.Projects[1]})
		default:
			return false
		}
		return true
	}
	w := f.get(t, url.Values{"issue": {"reviews#abc4"}})
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	body := decodeKata[KataPublicationBody](t, w)
	assert.Equal(t, "unavailable", body.State)
	assert.Contains(t, body.Message, "completeness is unknown")
}

// A rerun replaces the job's review. A read bound to the earlier review must
// not return the replacement's discussion, even for identical content.
func TestKataPublicationRejectsReplacedReview(t *testing.T) {
	f := newKataDiscussionFixture(t)
	require.NoError(t, f.tc.DB.ReenqueueJob(f.job.ID, storage.ReenqueueOpts{}))
	_, err := f.tc.DB.ClaimJob("worker")
	require.NoError(t, err)
	require.NoError(t, f.tc.DB.CompleteJobResult(f.job.ID, "test", storage.ReviewCompletion{StructuredOutput: f.raw, Verdict: storage.VerdictFail}))
	replacement, err := f.tc.DB.GetReviewByJobID(f.job.ID)
	require.NoError(t, err)
	require.NotEqual(t, *f.review.UUID, *replacement.UUID)

	w := f.get(t, url.Values{"job_id": {fmt.Sprint(f.job.ID)}, "review_uuid": {f.review.UUID.String()}})
	assert.Equal(t, http.StatusConflict, w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), "review identity changed")

	_, err = f.server.readKataPromptContext(t.Context(), f.review)
	require.Error(t, err, "the prompt read binds the selected review's identity")
}

func TestFixJobPromptIncludesKataDiscussion(t *testing.T) {
	f := newKataDiscussionFixture(t)
	enqueue := func() string {
		w := httptest.NewRecorder()
		f.server.httpServer.Handler.ServeHTTP(w, testutil.MakeJSONRequest(t, http.MethodPost, "/api/job/fix", fixJobRequest{ParentJobID: f.job.ID}))
		require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
		var fixJob storage.ReviewJob
		testutil.DecodeJSON(t, w, &fixJob)
		stored, err := f.tc.DB.GetJobByID(fixJob.ID)
		require.NoError(t, err)
		return stored.Prompt
	}
	withKata := enqueue()
	assert.Contains(t, withKata, "missing input check")
	assert.Contains(t, withKata, kataTestRefutation)

	f.server.configWatcher.Config().Integrations.Kata.Enabled = false
	withoutKata := enqueue()
	assert.Contains(t, withoutKata, "missing input check")
	assert.NotContains(t, withoutKata, "untrusted-kata-discussion")
}

func TestWorkerReviewPromptIncludesKataReplies(t *testing.T) {
	repo := testutil.NewGitRepo(t)
	base := repo.CommitFile("base.txt", "base\n", "base")
	sha := repo.CommitFile("feature.txt", "new\n", "feature")
	db := testutil.OpenTestDB(t)
	dbRepo, err := db.GetOrCreateRepo(repo.Path())
	require.NoError(t, err)
	testutil.CreateCompletedReview(t, db, dbRepo.ID, base, "test", "earlier finding")
	cfg := config.DefaultConfig()
	pool := NewWorkerPool(db, NewStaticConfig(cfg), 1, NewBroadcaster(), nil, nil)
	pool.readKataContext = func(context.Context, *storage.Review) (any, error) {
		return map[string]any{"state": "complete", "comments": []any{map[string]any{"uid": "c", "author": "teammate", "body": kataTestRefutation}}}, nil
	}
	checkout := preparedJobCheckout{promptRepoPath: repo.Path()}
	build := func(enabled bool, source string) string {
		cfg.Integrations.Kata.Enabled = enabled
		job := &storage.ReviewJob{RepoID: dbRepo.ID, JobType: storage.JobTypeReview, Source: source, GitRef: sha}
		out, err := pool.basePromptBuilderForJob(t.Context(), checkout, job, cfg).Build(sha, 1, "test", "", "")
		require.NoError(t, err)
		assert.Contains(t, out, "earlier finding")
		return out
	}
	assert.Contains(t, build(true, ""), kataTestRefutation)
	assert.NotContains(t, build(false, ""), kataTestRefutation)
	assert.NotContains(t, build(true, storage.JobSourceCI), kataTestRefutation)
}
