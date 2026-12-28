package daemon

import (
	"context"
	"encoding/json/v2"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gen "go.kenn.io/kata/pkg/client/generated"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon/jobtest"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/kata"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/reports"
	"go.kenn.io/roborev/internal/testutil"
	"go.kenn.io/roborev/pkg/structuredreview"
)

func TestHumaFindingSummaryOptions(t *testing.T) {
	srv, db, _ := newTestServer(t)
	repo := testutil.CreateTestRepo(t, db)
	testutil.CreateCompletedReview(t, db, repo.ID, "finding-sha", "test", "No issues found.")
	plain := serveHuma(t, srv, http.MethodGet, "/api/summary", nil)
	require.Equal(t, http.StatusOK, plain.Code)
	assert.NotContains(t, plain.Body.String(), `"findings"`)
	for _, query := range []string{"by=agent", "min_samples=5"} {
		rr := serveHuma(t, srv, http.MethodGet, "/api/summary?"+query, nil)
		assert.Equal(t, http.StatusBadRequest, rr.Code, query)
	}
	for _, query := range []string{"findings=true&by=unknown", "findings=true&min_samples=-1", "findings=true&min_samples=0", "findings=true&min_samples=bad"} {
		rr := serveHuma(t, srv, http.MethodGet, "/api/summary?"+query, nil)
		assert.Equal(t, http.StatusUnprocessableEntity, rr.Code, query)
	}
	rr := serveHuma(t, srv, http.MethodGet, "/api/summary?findings=true&by=agent&min_samples=1", nil)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	var s reports.Summary
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &s))
	require.NotNil(t, s.Findings)
	assert.Nil(t, s.Findings.Kata, "Kata disabled must omit kata coverage")
	assert.Equal(t, "agent", s.Findings.GroupBy)
	assert.Equal(t, 1, s.Findings.MinSamples)
	assert.Equal(t, 1, s.Findings.LogicalReviews)

	memberResp := serveHuma(t, srv, http.MethodGet, "/api/summary?findings=true&by=member", nil)
	require.Equal(t, http.StatusOK, memberResp.Code, memberResp.Body.String())
	var memberSummary reports.Summary
	require.NoError(t, json.Unmarshal(memberResp.Body.Bytes(), &memberSummary))
	require.NotNil(t, memberSummary.Findings)
	assert.Equal(t, "member", memberSummary.Findings.GroupBy)
	require.NotNil(t, memberSummary.Findings.Members)
	assert.Empty(t, memberSummary.Findings.Members.Rows)
}

func TestFindingSummaryAndInsightsLiveKata(t *testing.T) {
	server, fake := kataAPIServer(t)
	fake.Principal = "reviewer"

	repo := testutil.NewGitRepo(t)
	sha := repo.CommitFile("retry.go", "package retry\n", "init")
	jobtest.BindToReviews(t, repo, fake)
	server.configWatcher.Config().Hooks = []config.HookConfig{{
		Event: "review.completed", Type: "kata", Findings: config.KataFindingsComments,
	}}
	findings := []structuredreview.Finding{
		{Severity: "high", Location: "retry.go:12", Problem: "Optional operation may need a retry", Fix: "Add retry"},
	}
	job, _ := seedFailedStructuredReview(t, server.db, repo.Path(), sha, findings)
	_, err := server.db.ExecContext(t.Context(), `UPDATE review_jobs SET branch = 'main' WHERE id = ?`, job.ID)
	require.NoError(t, err)

	// An unpublished failing review must not trigger remote FindReviewIssue searches.
	unpublishedSha := repo.CommitFile("other.go", "package retry\n", "second")
	_, _ = seedFailedStructuredReview(t, server.db, repo.Path(), unpublishedSha, findings)

	code, pub := doDaemonJSON[daemonapi.KataDiscussionResponse](t, server, http.MethodPost, "/api/kata/publish", daemonapi.KataPublishRequest{JobID: job.ID})
	require.Equal(t, http.StatusOK, code)
	require.Equal(t, "complete", pub.State)

	evidence := "Accepted tradeoff: adding retries breaks strict caller timeout budget in retry.go."
	code, _ = doDaemonJSON[daemonapi.KataCommentResponse](t, server, http.MethodPost, "/api/kata/comment", daemonapi.KataCommentRequest{
		JobID: job.ID, Target: "1", Kind: "refute", Reason: new(kata.RefuteReasonRiskAccepted), Body: evidence,
	})
	require.Equal(t, http.StatusOK, code)

	reqsBeforeSummary := len(fake.Requests())
	resp := serveHuma(t, server, http.MethodGet, "/api/summary?findings=true&all=true", nil)
	require.Equal(t, http.StatusOK, resp.Code, resp.Body.String())
	var summary reports.Summary
	require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &summary))
	require.NotNil(t, summary.Findings)
	require.NotNil(t, summary.Findings.Kata)
	assert.Equal(t, "available", summary.Findings.Kata.State)
	assert.Equal(t, 1, summary.Findings.Kata.Labeled)
	assert.Equal(t, 1, summary.Findings.Kata.Unmapped, "unpublished review counts as unmapped without remote search")
	assert.Equal(t, 1, summary.Findings.Kata.ExplicitReasons)
	assert.Equal(t, 1, summary.Findings.Total.RefuteReasons.RiskAccepted)
	for _, r := range fake.Requests()[reqsBeforeSummary:] {
		assert.NotEqual(t, "/api/v1/issues", r.Path, "summary must not run global FindReviewIssue on unpublished reviews")
	}

	// Insights prompt includes live Kata refute reason counts and attribution.
	promptText, count, err := server.buildInsightsPrompt(t.Context(), repo.Path(), repo.Path(), "main", time.Now().Add(-time.Hour))
	require.NoError(t, err)
	assert.Equal(t, 2, count)
	assert.Contains(t, promptText, "**Refute reasons:** false-positive: 0, spurious: 0, risk-accepted: 1, unspecified: 0")
	assert.Contains(t, promptText, `refuted (risk-accepted)`)
	assert.Contains(t, promptText, `Kata refute (risk-accepted) by reviewer/roborev:`)

	// Remote summary callers never probe local Kata and omit kata coverage.
	remoteReq := httptest.NewRequestWithContext(withRemoteBrowserPrincipal(t.Context()), http.MethodGet, "/api/summary?findings=true&all=true", nil)
	remoteW := httptest.NewRecorder()
	server.Handler().ServeHTTP(remoteW, remoteReq)
	require.Equal(t, http.StatusOK, remoteW.Code, remoteW.Body.String())
	var remoteSummary reports.Summary
	require.NoError(t, json.Unmarshal(remoteW.Body.Bytes(), &remoteSummary))
	require.NotNil(t, remoteSummary.Findings)
	assert.Nil(t, remoteSummary.Findings.Kata)
	assert.Zero(t, remoteSummary.Findings.Total.Refuted)

	// Missing Kata API key degrades gracefully: unpublished review stays unmapped,
	// published review becomes unavailable (HTTP 200, never 403).
	server.configWatcher.Config().Integrations.Kata.APIKey = ""
	server.configWatcher.Config().Integrations.Kata.APIKeyFile = filepath.Join(t.TempDir(), "missing-kata-key")
	missingResp := serveHuma(t, server, http.MethodGet, "/api/summary?findings=true&all=true", nil)
	require.Equal(t, http.StatusOK, missingResp.Code, missingResp.Body.String())
	var degraded reports.Summary
	require.NoError(t, json.Unmarshal(missingResp.Body.Bytes(), &degraded))
	require.NotNil(t, degraded.Findings.Kata)
	assert.Equal(t, "partial", degraded.Findings.Kata.State)
	assert.Equal(t, 1, degraded.Findings.Kata.Unmapped)
	assert.Equal(t, 1, degraded.Findings.Kata.Unavailable)
}

func TestFindingSummarySkipsKataProbeWhenOnlyUnpublishedReviewsExist(t *testing.T) {
	server, fake := kataAPIServer(t)
	repo := testutil.NewGitRepo(t)
	sha := repo.CommitFile("only.go", "package only\n", "init")
	findings := []structuredreview.Finding{
		{Severity: "medium", Location: "only.go:5", Problem: "Unchecked error", Fix: "Handle error"},
	}
	_, _ = seedFailedStructuredReview(t, server.db, repo.Path(), sha, findings)

	// Keep valid credentials and compare AllRequests (including /api/v1/health)
	// so any unnecessary schema probe or Kata request fails the test.
	reqsBefore := len(fake.AllRequests())

	resp := serveHuma(t, server, http.MethodGet, "/api/summary?findings=true&all=true", nil)
	require.Equal(t, http.StatusOK, resp.Code, resp.Body.String())
	var summary reports.Summary
	require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &summary))
	require.NotNil(t, summary.Findings)
	require.NotNil(t, summary.Findings.Kata)
	assert.Equal(t, "available", summary.Findings.Kata.State)
	assert.Equal(t, 1, summary.Findings.Kata.Unmapped)
	assert.Zero(t, summary.Findings.Kata.Unavailable)
	assert.Len(t, fake.AllRequests(), reqsBefore, "unpublished reviews must not probe Kata")
}

func TestFindingSummaryDiscoversSyncedCrossMachineKataReviews(t *testing.T) {
	originServer, fake := kataAPIServer(t)
	fake.Principal = "reviewer"

	repo := testutil.NewGitRepo(t)
	sha := repo.CommitFile("sync.go", "package sync\n", "init")
	jobtest.BindToReviews(t, repo, fake)
	originServer.configWatcher.Config().Hooks = []config.HookConfig{{
		Event: "review.completed", Type: "kata", Findings: config.KataFindingsComments,
	}}
	findings := []structuredreview.Finding{
		{Severity: "high", Location: "sync.go:10", Problem: "Missing nil guard", Fix: "Check nil"},
	}
	originJob, originReview := seedFailedStructuredReview(t, originServer.db, repo.Path(), sha, findings)
	code, pub := doDaemonJSON[daemonapi.KataDiscussionResponse](t, originServer, http.MethodPost, "/api/kata/publish", daemonapi.KataPublishRequest{JobID: originJob.ID})
	require.Equal(t, http.StatusOK, code)
	require.Equal(t, "complete", pub.State)

	evidence := "Confirmed false positive after tracing caller precondition in sync.go."
	code, _ = doDaemonJSON[daemonapi.KataCommentResponse](t, originServer, http.MethodPost, "/api/kata/comment", daemonapi.KataCommentRequest{
		JobID: originJob.ID, Target: "1", Kind: "refute", Reason: new(kata.RefuteReasonFalsePositive), Body: evidence,
	})
	require.Equal(t, http.StatusOK, code)

	// Second machine receives the synced review without local kata_policy/kata_issue_uid,
	// plus has its own local-only unpublished failing review.
	secondServer, _, _ := newTestServer(t)
	enableKataConnection(secondServer, fake)
	syncedJob, _ := seedFailedStructuredReview(t, secondServer.db, repo.Path(), sha, findings)
	_, err := secondServer.db.ExecContext(t.Context(),
		`UPDATE review_jobs SET branch = 'main', source_machine_id = '11111111-1111-4111-8111-111111111111', synced_at = '2026-10-20T00:00:00Z' WHERE id = ?`,
		syncedJob.ID)
	require.NoError(t, err)
	_, err = secondServer.db.ExecContext(t.Context(),
		`UPDATE reviews SET uuid = ?, updated_by_machine_id = '11111111-1111-4111-8111-111111111111', synced_at = '2026-10-20T00:00:00Z' WHERE job_id = ?`,
		originReview.UUID.String(), syncedJob.ID)
	require.NoError(t, err)

	localUnpubSha := repo.CommitFile("local.go", "package sync\n", "local")
	_, localUnpubReview := seedFailedStructuredReview(t, secondServer.db, repo.Path(), localUnpubSha, findings)

	reqsBefore := len(fake.Requests())
	resp := serveHuma(t, secondServer, http.MethodGet, "/api/summary?findings=true&all=true", nil)
	require.Equal(t, http.StatusOK, resp.Code, resp.Body.String())
	var summary reports.Summary
	require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &summary))
	require.NotNil(t, summary.Findings)
	require.NotNil(t, summary.Findings.Kata)
	a := assert.New(t)
	a.Equal("available", summary.Findings.Kata.State)
	a.Equal(1, summary.Findings.Kata.Mapped)
	a.Equal(1, summary.Findings.Kata.Labeled)
	a.Equal(1, summary.Findings.Kata.Unmapped)
	a.Equal(reports.RefuteReasonCounts{FalsePositive: 1}, summary.Findings.Total.RefuteReasons)

	var issueSearches []string
	for _, r := range fake.Requests()[reqsBefore:] {
		if r.Path == "/api/v1/issues" {
			issueSearches = append(issueSearches, r.Query.Encode())
		}
	}
	a.Len(issueSearches, 1, "only synced review should trigger FindReviewIssue discovery")
	a.Contains(issueSearches[0], originReview.UUID.String())
	a.NotContains(issueSearches[0], localUnpubReview.UUID.String())

	promptText, _, err := secondServer.buildInsightsPrompt(t.Context(), repo.Path(), repo.Path(), "main", time.Now().Add(-time.Hour))
	require.NoError(t, err)
	a.Contains(promptText, "**Refute reasons:** false-positive: 1, spurious: 0, risk-accepted: 0, unspecified: 0")
	a.Contains(promptText, `Kata refute (false-positive) by reviewer/roborev:`)
}

func TestFindingSummaryHistoricalCutoffRootDuplicatesAndEdits(t *testing.T) {
	server, fake := kataAPIServer(t)
	fake.Principal = "reviewer"

	repo := testutil.NewGitRepo(t)
	sha := repo.CommitFile("cutoff.go", "package cutoff\n", "init")
	jobtest.BindToReviews(t, repo, fake)
	server.configWatcher.Config().Hooks = []config.HookConfig{{
		Event: "review.completed", Type: "kata", Findings: config.KataFindingsComments,
	}}
	findings := []structuredreview.Finding{
		{Severity: "high", Location: "cutoff.go:10", Problem: "First finding", Fix: "Fix first"},
		{Severity: "medium", Location: "cutoff.go:20", Problem: "Second finding", Fix: "Fix second"},
	}
	job, review := seedFailedStructuredReview(t, server.db, repo.Path(), sha, findings)
	cutoff := time.Now().Add(-time.Hour).UTC()
	reviewFinished := cutoff.Add(-30 * time.Minute).Format(time.RFC3339Nano)
	_, err := server.db.ExecContext(t.Context(), `UPDATE review_jobs SET finished_at = ?, enqueued_at = ? WHERE id = ?`, reviewFinished, reviewFinished, job.ID)
	require.NoError(t, err)

	code, pub := doDaemonJSON[daemonapi.KataDiscussionResponse](t, server, http.MethodPost, "/api/kata/publish", daemonapi.KataPublishRequest{JobID: job.ID})
	require.Equal(t, http.StatusOK, code)
	require.Equal(t, "complete", pub.State)

	evidence := "Confirmed spurious noise because cutoff.go intentionally omits the branch."
	code, _ = doDaemonJSON[daemonapi.KataCommentResponse](t, server, http.MethodPost, "/api/kata/comment", daemonapi.KataCommentRequest{
		JobID: job.ID, Target: "1", Kind: "refute", Reason: new(kata.RefuteReasonSpurious), Body: evidence,
	})
	require.Equal(t, http.StatusOK, code)

	// Set pre-cutoff timestamps on original roots and reply, then append a
	// post-cutoff duplicate root comment for finding 0 by the issue author.
	issue := fake.FindByUID(pub.IssueUID)
	require.NotNil(t, issue)
	issue.Comments[0].CreatedAt = cutoff.Add(-20 * time.Minute)
	issue.Comments[1].CreatedAt = cutoff.Add(-19 * time.Minute)
	issue.Comments[2].CreatedAt = cutoff.Add(-10 * time.Minute)
	dupRoot := gen.CommentOut{
		UID:       "dup-root-post-cutoff",
		Author:    issue.Out.Author,
		Body:      issue.Comments[0].Body,
		CreatedAt: cutoff.Add(10 * time.Minute),
	}
	issue.Comments = append(issue.Comments, dupRoot)

	stats, err := server.findingStatsWithBudget(t.Context(), t.Context(), &findingKataProbe{}, reports.SummaryOptions{Since: cutoff.Add(-2 * time.Hour), AsOf: cutoff}, "severity")
	require.NoError(t, err)
	require.NotNil(t, stats.Kata)
	a := assert.New(t)
	a.Equal("available", stats.Kata.State)
	a.Equal(2, stats.Kata.Mapped)
	a.Equal(2, stats.Kata.Readable)
	a.Zero(stats.Kata.Stale)
	a.Equal(reports.RefuteReasonCounts{Spurious: 1}, stats.Total.RefuteReasons)

	// Now remove the post-cutoff duplicate and simulate the issue author editing
	// finding 0's original root comment after cutoff to carry finding 1's marker
	// (replacing finding 1's root), which must mark both affected findings unavailable.
	editedAfter := cutoff.Add(15 * time.Minute)
	issue.Comments = issue.Comments[:3]
	issue.Comments[0].Body = kata.BuildFindingCommentBody(*review.UUID, 1, findings[1], config.KataFindingsComments)
	issue.Comments[0].EditedAt = &editedAfter
	issue.Comments = append(issue.Comments[:1], issue.Comments[2]) // root 0 (edited to :1) + reply targeting root 0

	editedStats, err := server.findingStatsWithBudget(t.Context(), t.Context(), &findingKataProbe{}, reports.SummaryOptions{Since: cutoff.Add(-2 * time.Hour), AsOf: cutoff}, "severity")
	require.NoError(t, err)
	require.NotNil(t, editedStats.Kata)
	a.Equal("unavailable", editedStats.Kata.State)
	a.Equal(2, editedStats.Kata.Unavailable)
	a.Equal(2, editedStats.Kata.Edited)
	a.Zero(editedStats.Kata.Readable)
	a.Zero(editedStats.Total.Refuted, "replies on a post-cutoff edited finding root must not be misattributed")
}

func TestFindingSummaryKataCancellationAndDegradation(t *testing.T) {
	s, db, dir := newTestServer(t)
	repo, err := db.GetOrCreateRepo(dir)
	require.NoError(t, err)
	enqueueCompletedInsightsReviewJob(t, db, repo.ID, "base..head", "main", storage.JobTypeReview, failingInsightsOutput("Optional operation may need a retry"))

	t.Run("disabled kata leaves coverage nil", func(t *testing.T) {
		stats, err := s.findingStatsWithBudget(t.Context(), t.Context(), &findingKataProbe{}, reports.SummaryOptions{}, "severity")
		require.NoError(t, err)
		assert.Nil(t, stats.Kata)
	})

	t.Run("outage degrades to unavailable coverage", func(t *testing.T) {
		s.findingKataReader = func(ctx context.Context, got reports.FindingKataSource) (reports.FindingKataReview, error) {
			return reports.FindingKataReview{}, errors.New("provider unavailable")
		}
		t.Cleanup(func() { s.findingKataReader = nil })
		stats, err := s.findingStatsWithBudget(t.Context(), t.Context(), &findingKataProbe{}, reports.SummaryOptions{}, "severity")
		require.NoError(t, err)
		require.NotNil(t, stats.Kata)
		assert.Equal(t, "unavailable", stats.Kata.State)
		assert.Equal(t, 1, stats.Kata.Unavailable)
	})

	t.Run("in-flight caller cancellation stops reader and returns error", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		calls := 0
		var readerCtxErr error
		s.findingKataReader = func(readCtx context.Context, got reports.FindingKataSource) (reports.FindingKataReview, error) {
			calls++
			cancel()
			<-readCtx.Done()
			readerCtxErr = readCtx.Err()
			return reports.FindingKataReview{}, readerCtxErr
		}
		t.Cleanup(func() { s.findingKataReader = nil })
		_, err := s.findingStatsWithBudget(ctx, ctx, &findingKataProbe{}, reports.SummaryOptions{}, "severity")
		require.ErrorIs(t, err, context.Canceled)
		require.ErrorIs(t, readerCtxErr, context.Canceled)
		assert.Equal(t, 1, calls)
	})
}

func TestFindingKataReadBudgetAndSharedDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var active, peak, calls atomic.Int32
		sources := []reports.FindingKataSource{{ReviewUUID: "a"}, {ReviewUUID: "b"}, {ReviewUUID: "c"}}
		started := time.Now()
		budgetCtx, cancel := context.WithTimeout(t.Context(), findingKataReadBudget)
		defer cancel()

		first, err := readFindingKata(t.Context(), budgetCtx, sources, func(ctx context.Context, source reports.FindingKataSource) (reports.FindingKataReview, error) {
			calls.Add(1)
			n := active.Add(1)
			defer active.Add(-1)
			for old := peak.Load(); n > old; old = peak.Load() {
				if peak.CompareAndSwap(old, n) {
					break
				}
			}
			<-ctx.Done()
			return reports.FindingKataReview{}, ctx.Err()
		})
		require.NoError(t, err)
		a := assert.New(t)
		a.Equal(findingKataReadBudget, time.Since(started))
		a.Len(first, 3)
		a.EqualValues(findingKataMaxConcurrency, peak.Load())
		a.EqualValues(findingKataMaxConcurrency, calls.Load())
		a.Zero(active.Load())

		// Subsequent period sharing the expired budget returns immediately without another 2s wait.
		var secondCalls atomic.Int32
		second, err := readFindingKata(t.Context(), budgetCtx, []reports.FindingKataSource{{ReviewUUID: "d"}}, func(ctx context.Context, source reports.FindingKataSource) (reports.FindingKataReview, error) {
			secondCalls.Add(1)
			return reports.FindingKataReview{Source: source, Complete: true}, nil
		})
		require.NoError(t, err)
		a.Len(second, 1)
		a.True(second[0].Unavailable)
		a.Zero(secondCalls.Load())
		a.Equal(findingKataReadBudget, time.Since(started))
	})
}
