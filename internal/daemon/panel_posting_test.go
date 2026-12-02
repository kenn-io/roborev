package daemon

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	googlegithub "github.com/google/go-github/v93/github"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/git"
	reviewpkg "go.kenn.io/roborev/internal/review"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

func TestPanelPRCommentFiltersStructuredFindingsWithoutChangingReview(t *testing.T) {
	raw := []byte(`{"schema_version":2,"summary":"Includes a minor naming issue.","verdict":"fail","findings":[{"severity":"high","problem":"State is lost.","fix":"Persist it.","location":"worker.go:10","sources":[1]},{"severity":"low","problem":"Minor naming issue.","fix":"Rename it.","location":null,"sources":[1]}]}`)
	var structured storage.StructuredOutput
	require.NoError(t, json.Unmarshal(raw, &structured))
	rev := &storage.Review{
		VerdictBool:      testutil.ReviewFixtureVerdict("Original complete review."),
		Output:           "Original complete review.",
		StructuredOutput: structured,
		Job:              &storage.ReviewJob{MinSeverity: "low"},
	}
	members := []storage.BatchReviewResult{
		{Agent: "gemini", Status: "failed"},
		{Agent: "codex", Status: "done", Output: "Found issues."},
	}
	comment := formatPanelPRCommentWithHead(reviewpkg.CommentConfig{MinSeverity: "medium"}, rev, "F", members, false, "abc1234")
	assert := assert.New(t)
	assert.Contains(comment, "### High\n\n- `worker.go:10`: State is lost.\n\n  **Fix:** Persist it.")
	assert.NotContains(comment, "Reported by")
	assert.Contains(comment, "Reviewers: codex; 1 failed")
	assert.NotContains(comment, "Minor naming issue.")
	assert.Equal("Original complete review.", rev.Output)
	stored, err := json.Marshal(rev.StructuredOutput)
	require.NoError(t, err)
	assert.JSONEq(string(raw), string(stored))
}

func TestPanelPRCommentFiltersProseWithoutChangingReview(t *testing.T) {
	prose := "### Low\nMinor naming issue.\n\n---\n\n### High\nState is lost. Persist it."
	rev := &storage.Review{
		VerdictBool: testutil.ReviewFixtureVerdict(prose),
		Output:      prose,
		Job:         &storage.ReviewJob{MinSeverity: "low"},
	}
	comment := formatPanelPRCommentWithHead(reviewpkg.CommentConfig{MinSeverity: "high"}, rev, "F", nil, false, "abc1234")
	assert.NotContains(t, comment, "Minor naming issue.")
	assert.Contains(t, comment, "State is lost. Persist it.")
	assert.Equal(t, prose, rev.Output)
}

func TestPanelCommentLookupErrorDoesNotPostFallback(t *testing.T) {
	h := newCIPollerHarness(t, "https://github.com/acme/api.git")
	comments := h.CaptureComments()
	h.CaptureCommitStatuses()
	panel, _, _ := h.seedCIPanelRun(t, "acme/api", 1, "lookup-test", "base..lookup-test", []jobSpec{
		{Agent: "test", Status: "done", Output: "### Low\nMinor naming issue."},
	})
	members, err := h.DB.GetPanelMemberReviews(panel.PanelRunUUID)
	require.NoError(t, err)
	won, err := h.DB.ClaimPanelForPosting(panel.ID, panelPostingStaleWindow)
	require.NoError(t, err)
	require.True(t, won)
	// Make the synthesis query fail while the posting-claim table stays usable.
	_, err = h.DB.ExecContext(t.Context(), "ALTER TABLE review_jobs RENAME COLUMN min_severity TO unavailable_severity")
	require.NoError(t, err)
	_, err = h.DB.GetSynthesisJob(panel.PanelRunUUID)
	require.Error(t, err)
	h.Poller.postPanelComment(panel, members)
	assert.Empty(t, *comments)
	assert.False(t, h.panelPostedAt(t, panel.ID))
	won, err = h.DB.ClaimPanelForPosting(panel.ID, panelPostingStaleWindow)
	require.NoError(t, err)
	assert.True(t, won, "lookup errors release the claim for retry")
}

// ciEvent builds a review.completed/failed Event for a synthesis or member job.
func ciEvent(jobID int64, eventType string) Event {
	return Event{Type: eventType, JobID: jobID}
}

// seedCIPanelRun creates a ci_pr_panels mapping with a member + synthesis run
// (via CreateCIPanelRun) and drives each member to its spec'd terminal state.
// The synthesis job is left blocked/queued; callers complete or fail it to pick
// the posting body source. Returns the panel row, synthesis job, and members.
func (h *ciPollerHarness) seedCIPanelRun(
	t *testing.T, ghRepo string, pr int, headSHA, gitRef string, specs []jobSpec,
) (*storage.CIPanel, *storage.ReviewJob, []*storage.ReviewJob) {
	t.Helper()
	members := make([]storage.EnqueueOpts, 0, len(specs))
	for i, s := range specs {
		members = append(members, storage.EnqueueOpts{
			RepoID: h.Repo.ID, GitRef: gitRef, Agent: s.Agent, ReviewType: s.ReviewType,
			JobType: storage.JobTypeReview, PanelName: "ci", PanelMemberName: s.Agent,
			PanelMemberIndex: i, PanelMemberConfigJSON: s.PanelMemberConfigJSON,
			NonVoting: s.NonVoting,
		})
	}
	synthesis := storage.EnqueueOpts{
		RepoID: h.Repo.ID, GitRef: gitRef, Agent: "test", PanelName: "ci",
	}
	created, memberJobs, synthJob, err := h.DB.CreateCIPanelRun(ghRepo, pr, headSHA, members, synthesis)
	require.NoError(t, err)
	require.True(t, created, "panel run should be created")

	for i, s := range specs {
		switch s.Status {
		case "done":
			h.markJobDoneWithReview(t, memberJobs[i].ID, s.Agent, s.Output)
		case "failed":
			h.markJobFailed(t, memberJobs[i].ID, s.Error)
		case "canceled":
			h.markJobCanceled(t, memberJobs[i].ID, s.Error)
		}
	}

	panel, err := h.DB.GetCIPanelByPRSHA(ghRepo, pr, headSHA)
	require.NoError(t, err)
	return panel, synthJob, memberJobs
}

// completeSynthesisWithReview drives the synthesis job to done with a stored
// review output (the verify-dedupe / passthrough success path).
func (h *ciPollerHarness) completeSynthesisWithReview(t *testing.T, jobID int64, output string) {
	t.Helper()
	h.markJobDoneWithReview(t, jobID, "test", output)
}

func setJobTiming(t *testing.T, db *storage.DB, jobID int64, startedAt, finishedAt string) {
	t.Helper()
	_, err := db.ExecContext(t.Context(), `UPDATE review_jobs SET started_at = ?, finished_at = ? WHERE id = ?`, startedAt, finishedAt, jobID)
	require.NoError(t, err)
}

// seedJobCost prices a job the way the worker does — token usage scoped to the
// job's captured session — by assigning a session id and storing the usage
// blob against it.
func seedJobCost(t *testing.T, db *storage.DB, jobID int64, tokenUsageJSON string) {
	t.Helper()
	sessionID := fmt.Sprintf("sess-%d", jobID)
	_, err := db.ExecContext(t.Context(), `UPDATE review_jobs SET session_id = ? WHERE id = ?`, sessionID, jobID)
	require.NoError(t, err)
	require.NoError(t, db.SaveJobTokenUsage(jobID, sessionID, tokenUsageJSON))
}

// panelPostedAt reports whether the panel row's posted_at is set.
func (h *ciPollerHarness) panelPostedAt(t *testing.T, id int64) bool {
	t.Helper()
	var postedAt *string
	err := h.DB.QueryRowContext(t.Context(), `SELECT posted_at FROM ci_pr_panels WHERE id = ?`, id).Scan(&postedAt)
	require.NoError(t, err)
	return postedAt != nil
}

// member builds a panel member BatchReviewResult row for status tests.
func member(agent, reviewType, status, errText string) storage.BatchReviewResult {
	return storage.BatchReviewResult{
		Agent:      agent,
		ReviewType: reviewType,
		Status:     status,
		Error:      errText,
	}
}

// TestPanelCommitStatus covers member outcomes when at least one review exists.
// Status reflects whether the review process ran, never the synthesis verdict:
// a Fail verdict still posts success; quota/timeout skips are success-with-note.
func TestPanelCommitStatus(t *testing.T) {
	quotaErr := reviewpkg.QuotaErrorPrefix + "agent quota exhausted"
	timeoutErr := reviewpkg.TimeoutErrorPrefix + "posted early"

	cases := []struct {
		name      string
		members   []storage.BatchReviewResult
		wantState string
		wantDesc  string
	}{
		{
			name: "clean all done",
			members: []storage.BatchReviewResult{
				member("codex", "review", "done", ""),
				member("gemini", "security", "done", ""),
			},
			wantState: "success",
			wantDesc:  "Review complete",
		},
		{
			name: "mixed real failures",
			members: []storage.BatchReviewResult{
				member("codex", "review", "done", ""),
				member("gemini", "security", "failed", "boom"),
				member("droid", "review", "failed", quotaErr),
			},
			wantState: "failure",
			wantDesc:  "Review complete (1/3 jobs failed)",
		},
		{
			name: "allowed failure with successful sibling is success",
			members: []storage.BatchReviewResult{
				member("codex", "review", "done", ""),
				{
					Agent:                 "pi",
					ReviewType:            "security",
					Status:                "failed",
					Error:                 "pi host disappeared",
					PanelMemberConfigJSON: `{"allow_failure":true}`,
				},
			},
			wantState: "success",
			wantDesc:  "Review complete",
		},
		{
			name: "done plus skip is success with note",
			members: []storage.BatchReviewResult{
				member("codex", "review", "done", ""),
				member("gemini", "security", "failed", quotaErr),
				member("test", "review", "canceled", timeoutErr),
			},
			wantState: "success",
			wantDesc:  "Review complete (2 agent(s) skipped)",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			state, desc := panelCommitStatus(tc.members)
			assert.Equal(tc.wantState, state, "state")
			assert.Equal(tc.wantDesc, desc, "desc")
		})
	}
}

func TestPanelTotalCostExcludesFlagWithoutAmount(t *testing.T) {
	synth := &storage.ReviewJob{
		TokenUsage: `{"total_output_tokens":200,"has_cost":true}`,
	}
	members := []storage.BatchReviewResult{
		{TokenUsage: `{"cost_usd":0.11,"has_cost":true}`},
		{TokenUsage: `{"peak_context_tokens":100,"has_cost":true}`},
	}

	cost, priced, total := panelTotalCost(synth, members)
	assert.InDelta(t, 0.11, cost, 1e-9)
	assert.Equal(t, 1, priced,
		"amount-less flags must not make panel pricing look complete")
	assert.Equal(t, 3, total)
}

func TestPanelTotalCostPartialSessionCoverage(t *testing.T) {
	t.Run("priced synthesis with missing session", func(t *testing.T) {
		assert := assert.New(t)
		synth := &storage.ReviewJob{TokenUsage: `{"cost_usd":0.03,"has_cost":true,"expected_provider_sessions":2,"provider_session_ids":["synthesis-session"]}`}
		members := []storage.BatchReviewResult{
			{TokenUsage: `{"cost_usd":0.11,"has_cost":true}`},
		}
		cost, priced, total := panelTotalCost(synth, members)
		assert.InDelta(0.14, cost, 1e-9, "known synthesis dollars count toward the total")
		assert.Equal(1, priced, "a missing provider session leaves synthesis cost coverage partial")
		assert.Equal(2, total)
	})
	t.Run("partial synthesis with unpriced member", func(t *testing.T) {
		synth := &storage.ReviewJob{TokenUsage: `{"cost_usd":0.03,"has_cost":true,"expected_provider_sessions":2,"provider_session_ids":["synthesis-session"]}`}
		members := []storage.BatchReviewResult{{}}
		assert.Equal(t, "cost partial ~$0.03", formatPanelTotal(synth, members, true))
	})
}

// TestSynthesisCompletedPostsOnce verifies a synthesis review.completed posts
// the persisted review exactly once even under duplicate event delivery (the
// posting CAS is idempotent) and finalizes the panel row (posted_at set).
func TestSynthesisCompletedPostsOnce(t *testing.T) {
	assert := assert.New(t)
	h := newCIPollerHarness(t, "https://github.com/acme/api.git")
	comments := h.CaptureComments()
	statuses := h.CaptureCommitStatuses()

	panel, synth, _ := h.seedCIPanelRun(t, "acme/api", 5, "headsha111", "base..headsha111",
		[]jobSpec{{Agent: "test", ReviewType: "review", Status: "done", Output: "Finding A"}})
	h.completeSynthesisWithReview(t, synth.ID, "## Combined findings\nVerified finding A.")

	h.Poller.handleReviewCompleted(ciEvent(synth.ID, "review.completed"))
	h.Poller.handleReviewCompleted(ciEvent(synth.ID, "review.completed")) // duplicate delivery

	assert.Len(*comments, 1, "exactly one PR comment despite duplicate delivery")
	assert.True(h.panelPostedAt(t, panel.ID), "panel finalized (posted_at set)")
	assert.NotEmpty(*statuses, "commit status set")

	got, err := h.DB.GetCIPanelByPRSHA("acme/api", 5, "headsha111")
	require.NoError(t, err)
	require.NotNil(t, got.Outcome)
	assert.Equal(storage.PanelOutcomeReviewPosted, *got.Outcome)
}

func TestSynthesisCompletedReportsMemberExecutionStatus(t *testing.T) {
	quotaErr := reviewpkg.QuotaErrorPrefix + "agent quota exhausted"
	timeoutErr := reviewpkg.TimeoutErrorPrefix + "review deadline reached"
	outageErr := reviewpkg.OutageErrorPrefix + "provider unavailable"

	cases := []struct {
		name      string
		members   []jobSpec
		wantState string
		wantDesc  string
	}{
		{
			name: "completed member",
			members: []jobSpec{
				{Agent: "codex", ReviewType: "review", Status: "done", Output: "Member finding"},
			},
			wantState: "success",
			wantDesc:  "Review complete",
		},
		{
			name: "allowed failure with completed sibling",
			members: []jobSpec{
				{Agent: "codex", ReviewType: "review", Status: "done", Output: "Member finding"},
				{Agent: "pi", ReviewType: "security", Status: "failed", Error: "agent failed", PanelMemberConfigJSON: `{"allow_failure":true}`},
			},
			wantState: "success",
			wantDesc:  "Review complete",
		},
		{
			name: "required failure with completed sibling",
			members: []jobSpec{
				{Agent: "codex", ReviewType: "review", Status: "done", Output: "Member finding"},
				{Agent: "pi", ReviewType: "security", Status: "failed", Error: "agent failed"},
			},
			wantState: "failure",
			wantDesc:  "Review complete (1/2 jobs failed)",
		},
		{
			name: "quota skip with completed sibling",
			members: []jobSpec{
				{Agent: "codex", ReviewType: "review", Status: "done", Output: "Member finding"},
				{Agent: "pi", ReviewType: "security", Status: "failed", Error: quotaErr},
			},
			wantState: "success",
			wantDesc:  "Review complete (1 agent(s) skipped)",
		},
		{
			name: "timeout skip with completed sibling",
			members: []jobSpec{
				{Agent: "codex", ReviewType: "review", Status: "done", Output: "Member finding"},
				{Agent: "pi", ReviewType: "security", Status: "canceled", Error: timeoutErr},
			},
			wantState: "success",
			wantDesc:  "Review complete (1 agent(s) skipped)",
		},
		{
			name: "outage skip with completed sibling",
			members: []jobSpec{
				{Agent: "codex", ReviewType: "review", Status: "done", Output: "Member finding"},
				{Agent: "pi", ReviewType: "security", Status: "failed", Error: outageErr},
			},
			wantState: "success",
			wantDesc:  "Review complete (1 agent(s) skipped)",
		},
	}

	h := newCIPollerHarness(t, "https://github.com/acme/api.git")
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			comments := h.CaptureComments()
			statuses := h.CaptureCommitStatuses()
			headSHA := fmt.Sprintf("status-%d", i)

			_, synth, _ := h.seedCIPanelRun(t, "acme/api", 100+i, headSHA, "base.."+headSHA, tc.members)
			h.completeSynthesisWithReview(t, synth.ID, "## Combined findings\nMember finding")

			h.Poller.handleReviewCompleted(ciEvent(synth.ID, "review.completed"))

			require.Len(t, *comments, 1, "synthesis result posts once")
			assert.Contains(t, (*comments)[0].Body, "Member finding")
			require.Len(t, *statuses, 1, "posting sets one commit status")
			assert.Equal(t, headSHA, (*statuses)[0].SHA)
			assert.Equal(t, tc.wantState, (*statuses)[0].State)
			assert.Equal(t, tc.wantDesc, (*statuses)[0].Desc)
		})
	}
}

// TestSynthesisFailedPostsRawFallback covers F4: when the synthesis agent fails
// (no persisted review), the member findings still reach the PR via
// FormatRawBatchComment, status is set, and the row is finalized.
func TestSynthesisFailedPostsRawFallback(t *testing.T) {
	assert := assert.New(t)
	h := newCIPollerHarness(t, "https://github.com/acme/api.git")
	comments := h.CaptureComments()
	statuses := h.CaptureCommitStatuses()

	panel, synth, _ := h.seedCIPanelRun(t, "acme/api", 6, "headsha222", "base..headsha222",
		[]jobSpec{{Agent: "test", ReviewType: "review", Status: "done", Output: "Member finding X"}})
	h.markJobFailed(t, synth.ID, "synthesis agent crashed")

	h.Poller.handleReviewFailed(ciEvent(synth.ID, "review.failed"))

	require.Len(t, *comments, 1, "raw fallback posts one comment")
	body := (*comments)[0].Body
	assertContainsAll(t, body, "raw fallback",
		"## roborev: Combined Review", "Member finding X")
	assert.True(h.panelPostedAt(t, panel.ID), "panel finalized")
	assert.NotEmpty(*statuses, "commit status set")

	got, err := h.DB.GetCIPanelByPRSHA("acme/api", 6, "headsha222")
	require.NoError(t, err)
	require.NotNil(t, got.Outcome)
	assert.Equal(storage.PanelOutcomeReviewPosted, *got.Outcome)
}

// TestSynthesisRecoverableFailureDefersInsteadOfRawFallback covers synthesis
// failures that can recover on a later attempt. The members produced real
// review output, but quota exhaustion or a provider outage prevented
// consolidation. The run defers instead of publishing a degraded raw fallback.
func TestSynthesisRecoverableFailureDefersInsteadOfRawFallback(t *testing.T) {
	cases := []struct {
		name    string
		errText string
	}{
		{name: "quota", errText: reviewpkg.QuotaErrorPrefix + "agent test quota exhausted"},
		{name: "provider outage", errText: reviewpkg.OutageErrorPrefix + "provider unavailable"},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			h := newCIPollerHarness(t, "https://github.com/acme/api.git")
			comments := h.CaptureComments()
			statuses := h.CaptureCommitStatuses()
			pr := 90 + i
			headSHA := fmt.Sprintf("synth-recoverable-%d", i)

			created, err := h.DB.ReserveReviewAttempt("acme/api", pr, headSHA, time.Now())
			require.NoError(t, err)
			require.True(t, created, "attempt row reserved")

			panel, synth, _ := h.seedCIPanelRun(t, "acme/api", pr, headSHA, "base.."+headSHA,
				[]jobSpec{{Agent: "test", ReviewType: "review", Status: "done", Output: "Member finding X"}})
			h.markJobFailed(t, synth.ID, tc.errText)

			h.Poller.handleReviewFailed(ciEvent(synth.ID, "review.failed"))

			assert.Empty(*comments, "recoverable synthesis failure must not post the degraded raw fallback")
			require.Len(t, *statuses, 1, "recoverable synthesis defer sets exactly one status")
			assert.Equal("pending", (*statuses)[0].State, "recoverable synthesis defer status is pending")
			assert.False(h.panelPostedAt(t, panel.ID), "deferred panel is not marked posted")
			assert.True(h.panelRetiredAt(t, panel.ID), "deferred panel is retired")
			assertPanelRetireReason(t, h.DB, panel.ID, "deferred_retry")

			attempt, err := h.DB.GetReviewAttempt("acme/api", pr, headSHA)
			require.NoError(t, err)
			require.NotNil(t, attempt)
			assert.Equal("deferred", attempt.State, "attempt deferred for retry")
			assert.Equal("transient", attempt.LastErrorClass, "defer records the retryable class")
			assert.NotNil(attempt.NextAttemptAt, "defer schedules a next attempt")
		})
	}
}

func TestSynthesisCanceledDoesNotPostRawFallback(t *testing.T) {
	assert := assert.New(t)
	h := newCIPollerHarness(t, "https://github.com/acme/api.git")
	comments := h.CaptureComments()
	statuses := h.CaptureCommitStatuses()

	panel, synth, _ := h.seedCIPanelRun(t, "acme/api", 16, "headsha-canceled", "base..headsha-canceled",
		[]jobSpec{{Agent: "test", ReviewType: "review", Status: "done", Output: "Stale member finding"}})
	h.markJobCanceled(t, synth.ID, "superseded by newer PR head")

	eventCh := make(chan Event, 1)
	eventCh <- ciEvent(synth.ID, "review.canceled")
	close(eventCh)
	doneCh := make(chan struct{})
	h.Poller.listenForEvents(eventCh, doneCh)
	assertPanelRetireReason(t, h.DB, panel.ID, "canceled")

	assert.Empty(*comments, "canceled synthesis must not post stale raw fallback")
	assert.Empty(*statuses, "canceled synthesis must not set commit status")
	assert.False(h.panelPostedAt(t, panel.ID), "canceled panel is not marked posted")
	_, err := h.DB.GetActiveCIPanelByPRSHA("acme/api", 16, "headsha-canceled")
	require.ErrorIs(t, err, sql.ErrNoRows, "canceled synthesis retires active panel mapping")
	row, err := h.DB.GetCIPanelByPRSHA("acme/api", 16, "headsha-canceled")
	require.NoError(t, err)
	assert.NotNil(row.RetiredAt, "canceled synthesis records retirement for throttle memory")
	attempt, err := h.DB.GetReviewAttempt("acme/api", 16, "headsha-canceled")
	require.NoError(t, err)
	assert.Nil(attempt, "canceled synthesis deletes the reserved retry attempt")
}

// TestPanelClosedPRPostsNothing covers F13: a closed/merged PR is abandoned
// without a comment and without suppressing a same-HEAD reopen.
func TestPanelClosedPRPostsNothing(t *testing.T) {
	assert := assert.New(t)
	h := newCIPollerHarness(t, "https://github.com/acme/api.git")
	h.Poller.isPROpenFn = func(string, int) bool { return false }
	comments := h.CaptureComments()

	_, synth, _ := h.seedCIPanelRun(t, "acme/api", 7, "headsha333", "base..headsha333",
		[]jobSpec{{Agent: "test", ReviewType: "review", Status: "done", Output: "F"}})
	h.completeSynthesisWithReview(t, synth.ID, "## Combined\nfindings")

	h.Poller.handleReviewCompleted(ciEvent(synth.ID, "review.completed"))

	assert.Empty(*comments, "no comment on a closed PR")
	panel, err := h.DB.GetCIPanelByPRSHA("acme/api", 7, "headsha333")
	require.NoError(t, err)
	assert.NotNil(panel.RetiredAt, "closed PR retains a non-postable delivery target")
	assertPanelRetireReason(t, h.DB, panel.ID, "closed_pr")
	reviewed, _, err := h.Poller.alreadyReviewedPR("acme/api", ghPR{Number: 7, HeadRefOid: "headsha333"})
	require.NoError(t, err)
	assert.False(reviewed, "same-HEAD reopen must be reviewable")
}

func TestPanelStalePRHeadPostsNothing(t *testing.T) {
	assert := assert.New(t)
	h := newCIPollerHarness(t, "https://github.com/acme/api.git")
	comments := h.CaptureComments()
	statuses := h.CaptureCommitStatuses()

	const reviewedHead = "headsha-stale"
	h.Poller.prPostTargetFn = func(context.Context, string, int) (panelPostTarget, error) {
		return panelPostTarget{Open: true, HeadSHA: "new-headsha"}, nil
	}
	panel, synth, _ := h.seedCIPanelRun(t, "acme/api", 18, reviewedHead, "base.."+reviewedHead,
		[]jobSpec{{Agent: "test", ReviewType: "review", Status: "done", Output: "Stale finding"}})
	h.completeSynthesisWithReview(t, synth.ID, "## Combined\nstale finding")

	h.Poller.handleReviewCompleted(ciEvent(synth.ID, "review.completed"))
	assertPanelRetireReason(t, h.DB, panel.ID, "stale_head")

	assert.Empty(*comments, "stale-head panel must not post a PR comment")
	assert.Empty(*statuses, "stale-head panel must not set commit status")
	assert.False(h.panelPostedAt(t, panel.ID), "stale-head panel is not marked posted")
	assert.True(h.panelRetiredAt(t, panel.ID), "stale-head panel is retired")
	attempt, err := h.DB.GetReviewAttempt("acme/api", 18, reviewedHead)
	require.NoError(t, err)
	assert.Nil(attempt, "stale-head panel deletes its attempt row")
}

func TestPanelRepoIdentityMismatchPostsNothing(t *testing.T) {
	assert := assert.New(t)
	h := newCIPollerHarness(t, "https://github.com/acme/api.git")
	comments := h.CaptureComments()
	statuses := h.CaptureCommitStatuses()

	const headSHA = "headsha-mismatch"
	h.Poller.prPostTargetFn = func(context.Context, string, int) (panelPostTarget, error) {
		return panelPostTarget{Open: true, HeadSHA: headSHA}, nil
	}
	panel, synth, _ := h.seedCIPanelRun(t, "acme/api", 19, headSHA, "base.."+headSHA,
		[]jobSpec{{Agent: "test", ReviewType: "review", Status: "done", Output: "Private finding"}})
	require.NoError(t, h.DB.SetRepoIdentity(h.Repo.ID, "https://github.com/other/private.git"))
	h.completeSynthesisWithReview(t, synth.ID, "## Combined\nprivate finding")

	h.Poller.handleReviewCompleted(ciEvent(synth.ID, "review.completed"))
	assertPanelRetireReason(t, h.DB, panel.ID, "repo_mismatch")

	assert.Empty(*comments, "repo mismatch must not post a PR comment")
	assert.Empty(*statuses, "repo mismatch must not set commit status")
	assert.False(h.panelPostedAt(t, panel.ID), "repo mismatch panel is not marked posted")
	assert.True(h.panelRetiredAt(t, panel.ID), "repo mismatch panel is retired")
	attempt, err := h.DB.GetReviewAttempt("acme/api", 19, headSHA)
	require.NoError(t, err)
	assert.Nil(attempt, "repo mismatch deletes its attempt row")
}

func TestPanelRefusedCommentAbandons(t *testing.T) {
	for _, failFinalization := range []bool{false, true} {
		t.Run(fmt.Sprintf("fail finalization=%t", failFinalization), func(t *testing.T) {
			h := newCIPollerHarness(t, "https://github.com/example-org/example-repo.git")
			statuses := h.CaptureCommitStatuses()
			sends := map[int]int{}
			h.Poller.postPRCommentFn = func(_ string, pr int, _ string) error {
				sends[pr]++
				if pr == 20 {
					return fmt.Errorf("posting comment: %w", &googlegithub.ErrorResponse{
						Response: &http.Response{StatusCode: http.StatusUnprocessableEntity, Request: &http.Request{Method: http.MethodPost}},
						Message:  "Validation Failed", Errors: []googlegithub.Error{{Message: "body is too long"}},
					})
				}
				return nil
			}
			for _, pr := range []int{20, 21} {
				head := fmt.Sprintf("head-%d", pr)
				_, synth, _ := h.seedCIPanelRun(t, "example-org/example-repo", pr, head, "base.."+head,
					[]jobSpec{{Agent: "test", ReviewType: "review", Status: "done", Output: "F"}})
				h.completeSynthesisWithReview(t, synth.ID, "## Combined\nfindings")
			}
			if failFinalization {
				_, err := h.DB.ExecContext(t.Context(), `CREATE TRIGGER fail_refusal BEFORE UPDATE OF posted_at ON ci_pr_panels
		WHEN NEW.pr_number = 20 AND NEW.posted_at IS NOT NULL BEGIN SELECT RAISE(FAIL, 'temporary failure'); END`)
				require.NoError(t, err)
			}
			h.Poller.reconcilePanelPosting(t.Context(), "example-org/example-repo")
			if failFinalization {
				assert.Contains(t, *statuses, capturedStatus{Repo: "example-org/example-repo", SHA: "head-20", State: "error", Desc: "Review failed to post"})
				_, err := h.DB.ExecContext(t.Context(), "DROP TRIGGER fail_refusal")
				require.NoError(t, err)
			}
			h.Poller.reconcilePanelPosting(t.Context(), "example-org/example-repo")
			h.Poller.reconcilePanelPosting(t.Context(), "example-org/example-repo")
			assert.Equal(t, map[int]int{20: 1, 21: 1}, sends)
			var finalStatus capturedStatus
			for _, status := range *statuses {
				if status.SHA == "head-20" {
					finalStatus = status
				}
			}
			assert.Equal(t, capturedStatus{Repo: "example-org/example-repo", SHA: "head-20", State: "error", Desc: "Review failed to post"}, finalStatus)
			panel, err := h.DB.GetCIPanelByPRSHA("example-org/example-repo", 21, "head-21")
			require.NoError(t, err)
			require.NotNil(t, panel.Outcome)
			assert.Equal(t, storage.PanelOutcomeReviewPosted, *panel.Outcome)
			panel, err = h.DB.GetCIPanelByPRSHA("example-org/example-repo", 20, "head-20")
			require.NoError(t, err)
			require.NotNil(t, panel.Outcome)
			assert.Equal(t, storage.PanelOutcomeAbandoned, *panel.Outcome)
		})
	}
}

func TestPanelRefusalFallbackHoldsClaimDuringStatus(t *testing.T) {
	h := newCIPollerHarness(t, "https://github.com/example-org/example-repo.git")
	_, synth, _ := h.seedCIPanelRun(t, "example-org/example-repo", 20, "head-20", "base..head-20",
		[]jobSpec{{Agent: "test", ReviewType: "review", Status: "done", Output: "F"}})
	h.completeSynthesisWithReview(t, synth.ID, "## Combined\nfindings")
	h.Poller.postPRCommentFn = func(string, int, string) error {
		return &googlegithub.ErrorResponse{Response: &http.Response{StatusCode: http.StatusUnprocessableEntity, Request: &http.Request{Method: http.MethodPost}}}
	}
	_, err := h.DB.ExecContext(t.Context(), `CREATE TRIGGER fail_refusal BEFORE UPDATE OF posted_at ON ci_pr_panels
		WHEN NEW.posted_at IS NOT NULL BEGIN SELECT RAISE(FAIL, 'temporary failure'); END`)
	require.NoError(t, err)
	started, unblock, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	h.Poller.setCommitStatusFn = func(_, _, _, _ string) error {
		close(started)
		<-unblock
		return nil
	}
	go func() {
		defer close(done)
		h.Poller.handleReviewCompleted(ciEvent(synth.ID, "review.completed"))
	}()
	<-started
	server := newServerWithLogs(h.DB, h.Cfg, "", newTestErrorLog(), newTestActivityLog())
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	_, rerunErr := server.humaRerunJob(t.Context(), &RerunJobInput{Body: RerunJobRequest{JobID: synth.ID}})
	close(unblock)
	<-done
	require.Error(t, rerunErr, "rerun must wait until the fallback status finishes")
	_, err = server.humaRerunJob(t.Context(), &RerunJobInput{Body: RerunJobRequest{JobID: synth.ID}})
	require.NoError(t, err)
}

func TestPanelTransientPostErrorReleasesClaim(t *testing.T) {
	for name, postErr := range map[string]error{
		"timeout":      context.DeadlineExceeded,
		"spam":         &googlegithub.ErrorResponse{Response: &http.Response{StatusCode: http.StatusUnprocessableEntity, Request: &http.Request{Method: http.MethodPost}}, Errors: []googlegithub.Error{{Message: "was submitted too quickly"}}},
		"spam message": &googlegithub.ErrorResponse{Response: &http.Response{StatusCode: http.StatusUnprocessableEntity, Request: &http.Request{Method: http.MethodPost}}, Message: "was submitted too quickly"},
		"lookup":       &googlegithub.ErrorResponse{Response: &http.Response{StatusCode: http.StatusUnprocessableEntity, Request: &http.Request{Method: http.MethodGet}}},
	} {
		t.Run(name, func(t *testing.T) {
			h := newCIPollerHarness(t, "https://github.com/example-org/example-repo.git")
			h.CaptureCommitStatuses()
			h.Poller.postPRCommentFn = func(string, int, string) error { return postErr }
			panel, synth, _ := h.seedCIPanelRun(t, "example-org/example-repo", 20, "head-20", "base..head-20",
				[]jobSpec{{Agent: "test", ReviewType: "review", Status: "done", Output: "F"}})
			h.completeSynthesisWithReview(t, synth.ID, "## Combined\nfindings")
			h.Poller.reconcilePanelPosting(t.Context(), "example-org/example-repo")
			got, err := h.DB.GetCIPanelByPRSHA("example-org/example-repo", 20, "head-20")
			require.NoError(t, err)
			assert.Nil(t, got.Outcome)
			won, err := h.DB.ClaimPanelForPosting(panel.ID, panelPostingStaleWindow)
			require.NoError(t, err)
			assert.True(t, won)
		})
	}
}

// TestPanelPermanentPostErrorAbandons covers inaccessible repos and PRs.
func TestPanelPermanentPostErrorAbandons(t *testing.T) {
	assert := assert.New(t)
	h := newCIPollerHarness(t, "https://github.com/acme/api.git")
	statuses := h.CaptureCommitStatuses()
	h.Poller.postPRCommentFn = func(string, int, string) error {
		return &googlegithub.ErrorResponse{
			Response: &http.Response{StatusCode: http.StatusNotFound},
			Message:  "Not Found",
		}
	}

	panel, synth, _ := h.seedCIPanelRun(t, "acme/api", 8, "headsha444", "base..headsha444",
		[]jobSpec{{Agent: "test", ReviewType: "review", Status: "done", Output: "F"}})
	h.completeSynthesisWithReview(t, synth.ID, "## Combined\nfindings")

	h.Poller.handleReviewCompleted(ciEvent(synth.ID, "review.completed"))

	require.NotEmpty(t, *statuses, "error status set on permanent failure")
	assert.Equal("error", (*statuses)[len(*statuses)-1].State, "permanent error status")
	assert.True(h.panelPostedAt(t, panel.ID), "permanent error abandons (posted_at set)")
	attempt, err := h.DB.GetReviewAttempt("acme/api", 8, "headsha444")
	require.NoError(t, err)
	require.NotNil(t, attempt)
	assert.Equal("done", attempt.State, "permanent error marks attempt terminal")

	got, err := h.DB.GetCIPanelByPRSHA("acme/api", 8, "headsha444")
	require.NoError(t, err)
	require.NotNil(t, got.Outcome)
	assert.Equal(storage.PanelOutcomeAbandoned, *got.Outcome)

	// posted_at is set, so the CAS (posted_at IS NULL) bars any retry even though
	// the claim is intentionally left in place.
	won, err := h.DB.ClaimPanelForPosting(panel.ID, panelPostingStaleWindow)
	require.NoError(t, err)
	assert.False(won, "abandoned panel cannot be reclaimed for posting")
}

// TestPanelPermanentPreflightErrorAbandons covers the permanent-GitHub-error
// path before posting: an inaccessible repo/PR during target validation must
// abandon the panel instead of releasing the claim for endless retry.
func TestPanelPermanentPreflightErrorAbandons(t *testing.T) {
	assert := assert.New(t)
	h := newCIPollerHarness(t, "https://github.com/acme/api.git")
	comments := h.CaptureComments()
	statuses := h.CaptureCommitStatuses()
	h.Poller.prPostTargetFn = func(context.Context, string, int) (panelPostTarget, error) {
		return panelPostTarget{}, &googlegithub.ErrorResponse{
			Response: &http.Response{StatusCode: http.StatusForbidden},
			Message:  "Resource not accessible by integration",
		}
	}

	const headSHA = "headsha-preflight"
	panel, synth, _ := h.seedCIPanelRun(t, "acme/api", 20, headSHA, "base.."+headSHA,
		[]jobSpec{{Agent: "test", ReviewType: "review", Status: "done", Output: "private finding"}})
	h.completeSynthesisWithReview(t, synth.ID, "## Combined\nprivate finding")

	h.Poller.handleReviewCompleted(ciEvent(synth.ID, "review.completed"))

	assert.Empty(*comments, "permanent preflight failure must not post a PR comment")
	require.NotEmpty(t, *statuses, "error status set on permanent preflight failure")
	assert.Equal("error", (*statuses)[len(*statuses)-1].State, "permanent preflight status")
	assert.True(h.panelPostedAt(t, panel.ID), "permanent preflight error abandons (posted_at set)")

	attempt, err := h.DB.GetReviewAttempt("acme/api", 20, headSHA)
	require.NoError(t, err)
	require.NotNil(t, attempt)
	assert.Equal("done", attempt.State, "permanent preflight error marks attempt terminal")

	got, err := h.DB.GetCIPanelByPRSHA("acme/api", 20, headSHA)
	require.NoError(t, err)
	require.NotNil(t, got.Outcome)
	assert.Equal(storage.PanelOutcomeAbandoned, *got.Outcome)

	won, err := h.DB.ClaimPanelForPosting(panel.ID, panelPostingStaleWindow)
	require.NoError(t, err)
	assert.False(won, "abandoned panel cannot be reclaimed for posting")
}

// TestPanelWrapperNoDoubleHeader checks that JSON-backed synthesis output
// gets one comment header and retains findings and reviewer metadata.
func TestPanelWrapperNoDoubleHeader(t *testing.T) {
	h := newCIPollerHarness(t, "https://github.com/acme/api.git")

	t.Run("plain output gets one header", func(t *testing.T) {
		h.Cfg.CI.IncludeCosts = false
		comments := h.CaptureComments()
		_, synth, _ := h.seedCIPanelRun(t, "acme/api", 9, "headsha555", "base..headsha555",
			[]jobSpec{{Agent: "test", ReviewType: "review", Status: "done", Output: "x"}})
		h.completeSynthesisWithReview(t, synth.ID, "Consolidated review body without a header.")

		h.Poller.handleReviewCompleted(ciEvent(synth.ID, "review.completed"))

		require.Len(t, *comments, 1)
		body := (*comments)[0].Body
		assert.Equal(t, 1, strings.Count(body, "## roborev:"), "exactly one roborev header")
	})

	t.Run("plain output is not collapsed", func(t *testing.T) {
		h.Cfg.CI.IncludeCosts = false
		comments := h.CaptureComments()
		_, synth, _ := h.seedCIPanelRun(t, "acme/api", 13, "headsha888", "base..headsha888",
			[]jobSpec{{Agent: "test", ReviewType: "review", Status: "done", Output: "x"}})
		h.completeSynthesisWithReview(t, synth.ID, "Panel review fanout needs fixes before merge.\n\n## Review Findings\n\n- Medium finding")

		h.Poller.handleReviewCompleted(ciEvent(synth.ID, "review.completed"))

		require.Len(t, *comments, 1)
		body := (*comments)[0].Body
		assert.NotContains(t, body, "<details>", "panel synthesis findings should be visible by default")
		assert.NotContains(t, body, "<summary>Review findings</summary>", "panel synthesis findings should not be hidden behind a disclosure")
		assert.Contains(t, body, "Panel review fanout needs fixes before merge.")
		assert.Contains(t, body, "- Medium finding")
	})

	t.Run("stored verdict controls plain output", func(t *testing.T) {
		h.Cfg.CI.IncludeCosts = false
		comments := h.CaptureComments()
		_, synth, _ := h.seedCIPanelRun(t, "acme/api", 24, "headsha999", "base..headsha999",
			[]jobSpec{{Agent: "test", ReviewType: "review", Status: "done", Output: "x"}})
		h.completeSynthesisWithReview(t, synth.ID, `{"schema_version":2,"summary":"No issues found in the summary.","verdict":"fail","findings":[{"severity":"high","problem":"- High finding","fix":"Correct the issue.","location":null,"sources":[1]}],"source_labels":["test"]}`)
		_, err := h.DB.ExecContext(t.Context(), `UPDATE reviews SET verdict_bool = 0 WHERE job_id = ?`, synth.ID)
		require.NoError(t, err)

		h.Poller.handleReviewCompleted(ciEvent(synth.ID, "review.completed"))

		require.Len(t, *comments, 1)
		assert.Contains(t, (*comments)[0].Body, "- High finding")
	})

	t.Run("plain output footer includes reviewer summary", func(t *testing.T) {
		h.Cfg.CI.IncludeCosts = false
		comments := h.CaptureComments()
		const headSHA = "9999999cccccc"
		_, synth, _ := h.seedCIPanelRun(t, "acme/api", 14, headSHA, "base.."+headSHA,
			[]jobSpec{
				{Agent: "codex", ReviewType: "default", Status: "done", Output: "x"},
				{Agent: "codex", ReviewType: "security", Status: "done", Output: "y"},
			})
		h.completeSynthesisWithReview(t, synth.ID, "Medium issue found.")

		h.Poller.handleReviewCompleted(ciEvent(synth.ID, "review.completed"))

		require.Len(t, *comments, 1)
		body := (*comments)[0].Body
		assert.Contains(t, body, "## roborev: Combined Review (`"+git.ShortSHA(headSHA)+"`)")
		assert.Contains(t, body, "Reviewers: codex, codex (security)")
		assert.Contains(t, body, "Synthesis: test")
		assert.NotContains(t, body, "Total: unknown")
		assert.NotContains(t, body, "Panel:")
		assert.NotContains(t, body, "Members:")
		assert.NotContains(t, body, "Job:", "synthesis footer must not leak a job ID that confuses local fixing agents")
		assert.NotContains(t, body, "Head:", "reviewed head belongs in the title, not the footer")
		assert.NotContains(t, body, "base", "footer must show reviewed head, not merge base")
		assert.NotContains(t, body, "Review type:  | Agent:", "panel comments should not use the empty synthesis review_type footer")
	})

	t.Run("clean synthesis body gets one panel footer", func(t *testing.T) {
		h.Cfg.CI.IncludeCosts = false
		comments := h.CaptureComments()
		const headSHA = "b00cdbf1234567"
		_, synth, _ := h.seedCIPanelRun(t, "acme/api", 22, headSHA, "base.."+headSHA,
			[]jobSpec{
				{Agent: "codex", ReviewType: "default", Status: "done", Output: "No issues found."},
				{Agent: "codex", ReviewType: "security", Status: "done", Output: "No issues found."},
			})
		h.completeSynthesisWithReview(t, synth.ID, "No issues found.")

		h.Poller.handleReviewCompleted(ciEvent(synth.ID, "review.completed"))

		require.Len(t, *comments, 1)
		body := (*comments)[0].Body
		assert.Contains(t, body, "## roborev: Combined Review (`"+git.ShortSHA(headSHA)+"`)")
		assert.Contains(t, body, "No issues found.")
		assert.NotContains(t, body, "Synthesized from", "persisted synthesis output is body-only")
		assert.Contains(t, body, "Reviewers: codex, codex (security)")
		assert.NotContains(t, body, "Panel:")
		assert.NotContains(t, body, "Members:")
		assert.Equal(t, 1, strings.Count(body, "\n\n---\n*"), "only the panel footer should remain")
	})

	t.Run("public footer omits reviewer role names", func(t *testing.T) {
		h.Cfg.CI.IncludeCosts = false
		comments := h.CaptureComments()
		const headSHA = "5ec0fed1234567"
		_, synth, members := h.seedCIPanelRun(t, "acme/api", 23, headSHA, "base.."+headSHA,
			[]jobSpec{
				{Agent: "codex", ReviewType: "default", Status: "done", Output: "No issues found."},
				{Agent: "codex", ReviewType: "security", Status: "done", Output: "No issues found."},
			})
		_, err := h.DB.ExecContext(t.Context(), `UPDATE review_jobs SET panel_name = ? WHERE id IN (?, ?, ?)`,
			"ci_default_security", synth.ID, members[0].ID, members[1].ID)
		require.NoError(t, err)
		_, err = h.DB.ExecContext(t.Context(), `UPDATE review_jobs SET panel_member_name = ? WHERE id = ?`,
			"codex_security", members[1].ID)
		require.NoError(t, err)
		h.completeSynthesisWithReview(t, synth.ID, "No issues found.")

		h.Poller.handleReviewCompleted(ciEvent(synth.ID, "review.completed"))

		require.Len(t, *comments, 1)
		body := (*comments)[0].Body
		assert.Contains(t, body, "No issues found.")
		assert.Contains(t, body, "Reviewers: codex, codex (security)")
		assert.NotContains(t, body, "ci_default_security")
		assert.NotContains(t, body, "codex_security")
		assert.NotContains(t, body, "codex/security")
		assert.NotContains(t, body, "Panel:")
		assert.NotContains(t, body, "Members:")
	})

	t.Run("footer uses synthesis review agent", func(t *testing.T) {
		h.Cfg.CI.IncludeCosts = false
		comments := h.CaptureComments()
		const headSHA = "facefeed1234567"
		_, synth, _ := h.seedCIPanelRun(t, "acme/api", 20, headSHA, "base.."+headSHA,
			[]jobSpec{{Agent: "codex", ReviewType: "default", Status: "done", Output: "x"}})
		_, err := h.DB.ExecContext(t.Context(), `UPDATE review_jobs SET agent = ? WHERE id = ?`, "codex", synth.ID)
		require.NoError(t, err)
		h.markJobDoneWithReview(t, synth.ID, "claude-code", "Medium issue found.")

		h.Poller.handleReviewCompleted(ciEvent(synth.ID, "review.completed"))

		require.Len(t, *comments, 1)
		body := (*comments)[0].Body
		assert.Contains(t, body, "Synthesis: claude-code")
		assert.NotContains(t, body, "Synthesis: codex")
	})

	t.Run("plain output footer hides cost by default", func(t *testing.T) {
		h.Cfg.CI.IncludeCosts = false
		comments := h.CaptureComments()
		_, synth, members := h.seedCIPanelRun(t, "acme/api", 18, "headsha3333", "base..headsha3333",
			[]jobSpec{
				{Agent: "codex", ReviewType: "default", Status: "done", Output: "x"},
				{Agent: "codex", ReviewType: "security", Status: "done", Output: "y"},
			})
		setJobTiming(t, h.DB, members[0].ID, "2026-06-01T18:00:00Z", "2026-06-01T18:04:32Z")
		setJobTiming(t, h.DB, members[1].ID, "2026-06-01T18:00:00Z", "2026-06-01T18:02:08Z")
		setJobTiming(t, h.DB, synth.ID, "2026-06-01T18:04:40Z", "2026-06-01T18:04:58Z")
		seedJobCost(t, h.DB, members[0].ID, `{"cost_usd":0.11,"has_cost":true}`)
		seedJobCost(t, h.DB, members[1].ID, `{"cost_usd":0.06,"has_cost":true}`)
		seedJobCost(t, h.DB, synth.ID, `{"cost_usd":0.03,"has_cost":true}`)
		h.completeSynthesisWithReview(t, synth.ID, "Medium issue found.")

		h.Poller.handleReviewCompleted(ciEvent(synth.ID, "review.completed"))

		require.Len(t, *comments, 1)
		body := (*comments)[0].Body
		assert.Contains(t, body, "Reviewers: codex, codex (security)")
		assert.Contains(t, body, "Synthesis: test, 18s")
		assert.Contains(t, body, "Total: 6m58s")
		assert.NotContains(t, body, "~$")
		assert.NotContains(t, body, "cost partial")
		assert.NotContains(t, body, "codex/default")
		assert.NotContains(t, body, "codex/security")
	})

	t.Run("plain output footer includes runtime and cost when enabled", func(t *testing.T) {
		h.Cfg.CI.IncludeCosts = true
		comments := h.CaptureComments()
		_, synth, members := h.seedCIPanelRun(t, "acme/api", 16, "headsha1111", "base..headsha1111",
			[]jobSpec{
				{Agent: "codex", ReviewType: "default", Status: "done", Output: "x"},
				{Agent: "codex", ReviewType: "security", Status: "done", Output: "y"},
			})
		setJobTiming(t, h.DB, members[0].ID, "2026-06-01T18:00:00Z", "2026-06-01T18:04:32Z")
		setJobTiming(t, h.DB, members[1].ID, "2026-06-01T18:00:00Z", "2026-06-01T18:02:08Z")
		setJobTiming(t, h.DB, synth.ID, "2026-06-01T18:04:40Z", "2026-06-01T18:04:58Z")
		seedJobCost(t, h.DB, members[0].ID, `{"cost_usd":0.11,"has_cost":true}`)
		seedJobCost(t, h.DB, members[1].ID, `{"cost_usd":0.06,"has_cost":true}`)
		seedJobCost(t, h.DB, synth.ID, `{"cost_usd":0.03,"has_cost":true}`)
		h.completeSynthesisWithReview(t, synth.ID, "Medium issue found.")

		h.Poller.handleReviewCompleted(ciEvent(synth.ID, "review.completed"))

		require.Len(t, *comments, 1)
		body := (*comments)[0].Body
		assert.Contains(t, body, "Reviewers: codex, codex (security)")
		assert.Contains(t, body, "Synthesis: test, 18s, ~$0.03")
		assert.Contains(t, body, "Total: 6m58s, ~$0.20")
		assert.NotContains(t, body, "codex/default")
		assert.NotContains(t, body, "codex/security")
	})

	t.Run("plain output footer shows partial cost when enabled", func(t *testing.T) {
		h.Cfg.CI.IncludeCosts = true
		comments := h.CaptureComments()
		_, synth, members := h.seedCIPanelRun(t, "acme/api", 17, "headsha2222", "base..headsha2222",
			[]jobSpec{
				{Agent: "codex", ReviewType: "default", Status: "done", Output: "x"},
				{Agent: "gemini", ReviewType: "security", Status: "canceled", Error: "timeout"},
			})
		setJobTiming(t, h.DB, members[0].ID, "2026-06-01T18:00:00Z", "2026-06-01T18:04:32Z")
		setJobTiming(t, h.DB, members[1].ID, "2026-06-01T18:00:00Z", "2026-06-01T18:01:14Z")
		seedJobCost(t, h.DB, members[0].ID, `{"cost_usd":0.11,"has_cost":true}`)
		h.completeSynthesisWithReview(t, synth.ID, "Medium issue found.")

		h.Poller.handleReviewCompleted(ciEvent(synth.ID, "review.completed"))

		require.Len(t, *comments, 1)
		body := (*comments)[0].Body
		assert.Contains(t, body, "Reviewers: codex; 1 canceled")
		assert.Contains(t, body, "Total: 5m46s, cost partial ~$0.11")
		assert.NotContains(t, body, "codex/default")
		assert.NotContains(t, body, "gemini/security")
	})

	t.Run("plain output footer includes failed and canceled members", func(t *testing.T) {
		h.Cfg.CI.IncludeCosts = false
		comments := h.CaptureComments()
		_, synth, _ := h.seedCIPanelRun(t, "acme/api", 15, "headsha000", "base..headsha000",
			[]jobSpec{
				{Agent: "codex", ReviewType: "default", Status: "done", Output: "x"},
				{Agent: "claude", ReviewType: "security", Status: "failed", Error: "boom"},
				{Agent: "gemini", ReviewType: "design", Status: "canceled", Error: "timeout"},
			})
		h.completeSynthesisWithReview(t, synth.ID, "Medium issue found.")

		h.Poller.handleReviewCompleted(ciEvent(synth.ID, "review.completed"))

		require.Len(t, *comments, 1)
		body := (*comments)[0].Body
		assert.Contains(t, body, "Reviewers: codex; 1 failed, 1 canceled")
		assert.NotContains(t, body, "codex/default")
		assert.NotContains(t, body, "claude/security")
		assert.NotContains(t, body, "gemini/design")
	})

	t.Run("plain output footer counts quota timeout and outage members as skipped", func(t *testing.T) {
		h.Cfg.CI.IncludeCosts = false
		comments := h.CaptureComments()
		_, synth, _ := h.seedCIPanelRun(t, "acme/api", 24, "headsha4444", "base..headsha4444",
			[]jobSpec{
				{Agent: "codex", ReviewType: "default", Status: "done", Output: "x"},
				{Agent: "gemini", ReviewType: "security", Status: "failed", Error: reviewpkg.QuotaErrorPrefix + "quota exhausted"},
				{Agent: "claude", ReviewType: "default", Status: "canceled", Error: reviewpkg.TimeoutErrorPrefix + "batch expired"},
				{Agent: "droid", ReviewType: "default", Status: "failed", Error: reviewpkg.OutageErrorPrefix + "503"},
			})
		h.completeSynthesisWithReview(t, synth.ID, "Medium issue found.")

		h.Poller.handleReviewCompleted(ciEvent(synth.ID, "review.completed"))

		require.Len(t, *comments, 1)
		body := (*comments)[0].Body
		assert.Contains(t, body, "Reviewers: codex; 3 skipped")
		assert.NotContains(t, body, "1 failed")
		assert.NotContains(t, body, "1 canceled")
		assert.NotContains(t, body, "gemini/security")
	})
}

// TestPanelNonVotingMemberExcludedFromComment verifies a non_voting member is
// kept out of the posted review body and the reviewer footer.
func TestPanelNonVotingMemberExcludedFromComment(t *testing.T) {
	t.Run("raw fallback omits the non-voting review", func(t *testing.T) {
		assert := assert.New(t)
		h := newCIPollerHarness(t, "https://github.com/acme/api.git")
		comments := h.CaptureComments()
		statuses := h.CaptureCommitStatuses()

		const headSHA = "3333333ccccccc"
		_, synth, _ := h.seedCIPanelRun(t, "acme/api", 12, headSHA, "1111111aaaaaa.."+headSHA,
			[]jobSpec{
				{Agent: "codex", ReviewType: "review", Status: "done", Output: "Voting finding"},
				{Agent: "trial", ReviewType: "review", Status: "done", Output: "Observer finding", NonVoting: true},
			})
		h.markJobFailed(t, synth.ID, "synthesis crashed")

		h.Poller.handleReviewFailed(ciEvent(synth.ID, "review.failed"))

		require.Len(t, *comments, 1)
		body := (*comments)[0].Body
		assert.Contains(body, "Voting finding")
		assert.NotContains(body, "Observer finding")
		assert.NotContains(body, "trial")
		require.Len(t, *statuses, 1)
		assert.Equal("success", (*statuses)[0].State)
	})
}

func TestPanelRawFallbackRendersHeadSHA(t *testing.T) {
	assert := assert.New(t)
	h := newCIPollerHarness(t, "https://github.com/acme/api.git")
	comments := h.CaptureComments()

	const headSHA = "2222222bbbbbb"
	_, synth, _ := h.seedCIPanelRun(t, "acme/api", 11, headSHA, "1111111aaaaaa.."+headSHA,
		[]jobSpec{{Agent: "test", ReviewType: "review", Status: "done", Output: "finding"}})
	h.markJobFailed(t, synth.ID, "synthesis crashed") // raw fallback path renders the SHA

	h.Poller.handleReviewFailed(ciEvent(synth.ID, "review.failed"))

	require.Len(t, *comments, 1)
	body := (*comments)[0].Body
	assert.Contains(body, git.ShortSHA(headSHA), "renders the head short SHA")
	assert.NotContains(body, "1111111", "must not render the merge-base SHA")
}

// panelRetiredAt reports whether the panel row's retired_at is set.
func (h *ciPollerHarness) panelRetiredAt(t *testing.T, id int64) bool {
	t.Helper()
	var retiredAt *string
	err := h.DB.QueryRowContext(t.Context(), `SELECT retired_at FROM ci_pr_panels WHERE id = ?`, id).Scan(&retiredAt)
	require.NoError(t, err)
	return retiredAt != nil
}

// TestPostPanelRunDefersTransient covers the non-blocking transient policy: an
// all-transient panel (no member succeeded; every failure is a provider outage)
// posts NO comment, sets a pending status, defers the attempt, and retires the
// panel run so a later sweep re-enqueues — never a terminal "Review Failed".
func TestPostPanelRunDefersTransient(t *testing.T) {
	assert := assert.New(t)
	h := newCIPollerHarness(t, "https://github.com/acme/api.git")
	comments := h.CaptureComments()
	statuses := h.CaptureCommitStatuses()

	const headSHA = "transient1234567"
	created, err := h.DB.ReserveReviewAttempt("acme/api", 80, headSHA, time.Now())
	require.NoError(t, err)
	require.True(t, created, "attempt row reserved")

	outage := reviewpkg.OutageErrorPrefix + "429 Too Many Requests"
	panel, synth, _ := h.seedCIPanelRun(t, "acme/api", 80, headSHA, "base.."+headSHA,
		[]jobSpec{{Agent: "test", ReviewType: "review", Status: "failed", Error: outage}})
	h.markJobFailed(t, synth.ID, "synthesis released after all members failed")

	h.Poller.handleReviewFailed(ciEvent(synth.ID, "review.failed"))
	assertPanelRetireReason(t, h.DB, panel.ID, "deferred_retry")

	assert.Empty(*comments, "transient defer must not post a comment")
	require.Len(t, *statuses, 1, "transient defer sets exactly one status")
	assert.Equal("pending", (*statuses)[0].State, "transient defer status is pending, never failure")
	assert.False(h.panelPostedAt(t, panel.ID), "deferred panel is not marked posted")
	assert.True(h.panelRetiredAt(t, panel.ID), "deferred panel is retired (removed from active set)")

	attempt, err := h.DB.GetReviewAttempt("acme/api", 80, headSHA)
	require.NoError(t, err)
	require.NotNil(t, attempt)
	assert.Equal("deferred", attempt.State, "attempt deferred for retry")
	assert.Equal("transient", attempt.LastErrorClass, "deferral records the transient class")
	assert.Equal(0, attempt.ConsecutiveGenuineAttempts, "transient defer does not bump the genuine streak")
	assert.NotNil(attempt.NextAttemptAt, "transient defer schedules a next attempt")
}

// TestPostPanelRunDefersQuotaOnly covers the agent-unavailable policy: when
// every member is skipped because the configured agent is quota/session limited,
// the panel is deferred for the retry sweep instead of posting an all-skipped
// result and marking the HEAD terminal.
func TestPostPanelRunDefersQuotaOnly(t *testing.T) {
	assert := assert.New(t)
	h := newCIPollerHarness(t, "https://github.com/acme/api.git")
	comments := h.CaptureComments()
	statuses := h.CaptureCommitStatuses()

	const headSHA = "quotaonly123456"
	created, err := h.DB.ReserveReviewAttempt("acme/api", 86, headSHA, time.Now())
	require.NoError(t, err)
	require.True(t, created, "attempt row reserved")

	quota := reviewpkg.QuotaErrorPrefix + "agent codex quota cooldown active"
	panel, synth, _ := h.seedCIPanelRun(t, "acme/api", 86, headSHA, "base.."+headSHA,
		[]jobSpec{{Agent: "codex", ReviewType: "review", Status: "failed", Error: quota}})
	h.markJobFailed(t, synth.ID, "synthesis released after all members failed")

	h.Poller.handleReviewFailed(ciEvent(synth.ID, "review.failed"))

	assert.Empty(*comments, "quota-only defer must not post a comment")
	require.Len(t, *statuses, 1, "quota-only defer sets exactly one status")
	assert.Equal("pending", (*statuses)[0].State, "quota-only defer status is pending")
	assert.False(h.panelPostedAt(t, panel.ID), "deferred panel is not marked posted")
	assert.True(h.panelRetiredAt(t, panel.ID), "deferred panel is retired for retry")

	attempt, err := h.DB.GetReviewAttempt("acme/api", 86, headSHA)
	require.NoError(t, err)
	require.NotNil(t, attempt)
	assert.Equal("deferred", attempt.State)
	assert.Equal("transient", attempt.LastErrorClass)
	assert.Equal(0, attempt.ConsecutiveGenuineAttempts)
	assert.NotNil(attempt.NextAttemptAt, "quota-only defer schedules a next attempt")
}

// TestPostPanelRunDefersGenuine covers the genuine-failure defer: a genuine
// failure below the give-up cap posts nothing, sets pending, bumps the
// consecutive-genuine streak, and retires the run.
func TestPostPanelRunDefersGenuine(t *testing.T) {
	assert := assert.New(t)
	h := newCIPollerHarness(t, "https://github.com/acme/api.git")
	comments := h.CaptureComments()
	statuses := h.CaptureCommitStatuses()

	const headSHA = "genuine12345678"
	_, err := h.DB.ReserveReviewAttempt("acme/api", 81, headSHA, time.Now())
	require.NoError(t, err)

	panel, synth, _ := h.seedCIPanelRun(t, "acme/api", 81, headSHA, "base.."+headSHA,
		[]jobSpec{{Agent: "test", ReviewType: "review", Status: "failed", Error: "bad model config"}})
	h.markJobFailed(t, synth.ID, "synthesis released after all members failed")

	h.Poller.handleReviewFailed(ciEvent(synth.ID, "review.failed"))
	assertPanelRetireReason(t, h.DB, panel.ID, "deferred_retry")

	assert.Empty(*comments, "genuine defer must not post a comment")
	require.Len(t, *statuses, 1)
	assert.Equal("pending", (*statuses)[0].State, "genuine defer status is pending")
	assert.True(h.panelRetiredAt(t, panel.ID), "deferred panel is retired")

	attempt, err := h.DB.GetReviewAttempt("acme/api", 81, headSHA)
	require.NoError(t, err)
	require.NotNil(t, attempt)
	assert.Equal("deferred", attempt.State)
	assert.Equal("genuine", attempt.LastErrorClass)
	assert.Equal(1, attempt.ConsecutiveGenuineAttempts, "genuine defer bumps the streak")
}

// Once genuine retries are exhausted, finalize with an error and no comment.
func TestPostPanelRunGenuineGiveUp(t *testing.T) {
	assert := assert.New(t)
	h := newCIPollerHarness(t, "https://github.com/acme/api.git")
	comments := h.CaptureComments()
	statuses := h.CaptureCommitStatuses()

	const headSHA = "giveup123456789"
	_, err := h.DB.ReserveReviewAttempt("acme/api", 82, headSHA, time.Now())
	require.NoError(t, err)
	// Drive the streak to one below the cap so this attempt (streak+1) hits it.
	_, err = h.DB.ExecContext(t.Context(), `UPDATE ci_pr_review_attempts SET consecutive_genuine_attempts = ?
		WHERE github_repo = ? AND pr_number = ? AND head_sha = ?`,
		reviewpkg.DefaultRetrySchedule.GenuineMax-1, "acme/api", 82, headSHA)
	require.NoError(t, err)

	const rawError = "private launcher detail\nsecond diagnostic line"
	panel, synth, _ := h.seedCIPanelRun(t, "acme/api", 82, headSHA, "base.."+headSHA,
		[]jobSpec{{Agent: "test", ReviewType: "review", Status: "failed", Error: rawError}})
	h.markJobFailed(t, synth.ID, "synthesis released after all members failed")

	h.Poller.handleReviewFailed(ciEvent(synth.ID, "review.failed"))

	assert.Empty(*comments, "failed reviews do not post PR comments")
	require.Len(t, *statuses, 1)
	assert.Equal("error", (*statuses)[0].State, "genuine give-up status blocks required checks")
	assert.Equal("All reviews failed", (*statuses)[0].Desc)
	assert.True(h.panelPostedAt(t, panel.ID), "give-up finalizes the panel")

	attempt, err := h.DB.GetReviewAttempt("acme/api", 82, headSHA)
	require.NoError(t, err)
	require.NotNil(t, attempt)
	assert.Equal("done", attempt.State, "give-up marks the attempt done")

	got, err := h.DB.GetCIPanelByPRSHA("acme/api", 82, headSHA)
	require.NoError(t, err)
	require.NotNil(t, got.Outcome)
	assert.Equal(storage.PanelOutcomeNoReviewPosted, *got.Outcome)
}

// Exhausted provider retries also finish with an error and no comment.
func TestPostPanelRunTransientGiveUp(t *testing.T) {
	assert := assert.New(t)
	h := newCIPollerHarness(t, "https://github.com/acme/api.git")
	comments := h.CaptureComments()
	statuses := h.CaptureCommitStatuses()

	const headSHA = "transientgiveup1"
	created, err := h.DB.ReserveReviewAttempt("acme/api", 85, headSHA, time.Now())
	require.NoError(t, err)
	require.True(t, created, "attempt row reserved")
	// Backdate first_attempt_at past the transient wall so TransientExhausted is
	// true (the wall is a strict threshold to exceed).
	oldFirst := time.Now().Add(-(reviewpkg.DefaultRetrySchedule.TransientWall + time.Hour)).Format(time.RFC3339)
	_, err = h.DB.ExecContext(t.Context(), `UPDATE ci_pr_review_attempts SET first_attempt_at = ?
		WHERE github_repo = ? AND pr_number = ? AND head_sha = ?`,
		oldFirst, "acme/api", 85, headSHA)
	require.NoError(t, err)

	outage := reviewpkg.OutageErrorPrefix + "private provider detail\nsecond diagnostic line"
	panel, synth, _ := h.seedCIPanelRun(t, "acme/api", 85, headSHA, "base.."+headSHA,
		[]jobSpec{{Agent: "test", ReviewType: "review", Status: "failed", Error: outage}})
	h.markJobFailed(t, synth.ID, "synthesis released after all members failed")

	h.Poller.handleReviewFailed(ciEvent(synth.ID, "review.failed"))

	assert.Empty(*comments, "exhausted provider retries do not post PR comments")

	require.Len(t, *statuses, 1, "transient give-up sets exactly one status")
	assert.Equal("error", (*statuses)[0].State)
	assert.Equal("Review unavailable", (*statuses)[0].Desc)

	assert.True(h.panelPostedAt(t, panel.ID), "give-up finalizes the panel (posted_at set)")
	assert.False(h.panelRetiredAt(t, panel.ID), "give-up finalizes the panel without scheduling another review")

	attempt, err := h.DB.GetReviewAttempt("acme/api", 85, headSHA)
	require.NoError(t, err)
	require.NotNil(t, attempt)
	assert.Equal("done", attempt.State, "transient give-up marks the attempt done")

	got, err := h.DB.GetCIPanelByPRSHA("acme/api", 85, headSHA)
	require.NoError(t, err)
	require.NotNil(t, got.Outcome)
	assert.Equal(storage.PanelOutcomeNoReviewPosted, *got.Outcome)
}

// A panel of timeout skips has no review to post or count in review metrics.
func TestPostPanelRunAllSkipPersistsNoReviewOutcome(t *testing.T) {
	assert := assert.New(t)
	h := newCIPollerHarness(t, "https://github.com/acme/api.git")
	comments := h.CaptureComments()
	statuses := h.CaptureCommitStatuses()

	timeoutErr := reviewpkg.TimeoutErrorPrefix + "posted early"
	panel, synth, _ := h.seedCIPanelRun(t, "acme/api", 87, "allskip1234567", "base..allskip1234567",
		[]jobSpec{{Agent: "test", ReviewType: "review", Status: "canceled", Error: timeoutErr}})
	h.markJobFailed(t, synth.ID, "synthesis released after all members skipped")

	h.Poller.handleReviewFailed(ciEvent(synth.ID, "review.failed"))

	assert.Empty(*comments, "a panel without review output does not post PR comments")
	require.Len(t, *statuses, 1)
	assert.Equal("error", (*statuses)[0].State)
	assert.True(h.panelPostedAt(t, panel.ID), "all-skip finalizes the panel (posted_at set)")

	got, err := h.DB.GetCIPanelByPRSHA("acme/api", 87, "allskip1234567")
	require.NoError(t, err)
	require.NotNil(t, got.Outcome)
	assert.Equal(storage.PanelOutcomeNoReviewPosted, *got.Outcome, "all-skip persists the no-review outcome")
}

func TestPanelWithoutReviewFinalizesAfterStatusError(t *testing.T) {
	for _, status := range []int{http.StatusBadGateway, http.StatusForbidden} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			assert := assert.New(t)
			h := newCIPollerHarness(t, "https://github.com/example/project.git")
			comments := h.CaptureComments()
			panel, synth, _ := h.seedCIPanelRun(t, "example/project", 1, "status-error", "base..status-error",
				[]jobSpec{{Agent: "test", Status: "canceled", Error: reviewpkg.TimeoutErrorPrefix + "expired"}})
			h.markJobFailed(t, synth.ID, "no usable output")
			writes := 0
			h.Poller.setCommitStatusFn = func(_, _, state, _ string) error {
				writes++
				assert.Equal("error", state)
				return &googlegithub.ErrorResponse{
					Response: &http.Response{StatusCode: status},
					Message:  "Resource not accessible by integration",
				}
			}
			h.Poller.handleReviewFailed(ciEvent(synth.ID, "review.failed"))
			h.Poller.reconcilePanelPosting(t.Context(), "example/project")
			assert.Equal(1, writes, "terminal panels do not retry status writes")
			assert.True(h.panelPostedAt(t, panel.ID))
			assert.Empty(*comments)
			got, err := h.DB.GetCIPanelByRunUUID(panel.PanelRunUUID)
			require.NoError(t, err)
			require.NotNil(t, got.Outcome)
			assert.Equal(storage.PanelOutcomeNoReviewPosted, *got.Outcome)
			attempt, err := h.DB.GetReviewAttempt("example/project", 1, "status-error")
			require.NoError(t, err)
			require.NotNil(t, attempt)
			assert.Equal("done", attempt.State)
		})
	}
}

func TestPanelWithoutReviewOnlyNotifiesMemberFailures(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		assert := assert.New(t)
		h := newCIPollerHarness(t, "https://github.com/example/project.git")
		comments := h.CaptureComments()
		statuses := h.CaptureCommitStatuses()
		requests := make(chan string, 4)
		server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests <- r.URL.Path
			w.WriteHeader(http.StatusNoContent)
		}))
		transport := http.DefaultTransport
		http.DefaultTransport = server.Client().Transport
		defer func() { http.DefaultTransport = transport }()
		h.Cfg.Hooks = []config.HookConfig{{Event: "review.failed", Type: "webhook", URL: server.URL + "/hook"}}
		h.Cfg.CI.DiscordWebhookURL = server.URL + "/discord"
		broadcaster := NewBroadcaster()
		hooks := NewHookRunner(NewStaticConfig(h.Cfg), broadcaster, nil)
		defer hooks.Stop()
		subID, events := broadcaster.Subscribe("")
		defer broadcaster.Unsubscribe(subID)
		pool := NewWorkerPool(h.DB, NewStaticConfig(h.Cfg), 1, broadcaster, nil, nil)

		panel, _, members := h.seedCIPanelRun(t, "example/project", 1, "no-output", "base..no-output",
			[]jobSpec{{Agent: "test", Status: "failed", Error: "agent execution failed"}})
		_, err := h.DB.ReserveReviewAttempt("example/project", 1, "no-output", time.Now())
		require.NoError(t, err)
		_, err = h.DB.ExecContext(t.Context(), `UPDATE ci_pr_review_attempts SET consecutive_genuine_attempts = ?`,
			reviewpkg.DefaultRetrySchedule.GenuineMax-1)
		require.NoError(t, err)
		pool.broadcastFailed(members[0], "test", "agent execution failed")
		h.Poller.handleReviewFailed(<-events)
		hooks.WaitUntilIdle()
		synctest.Wait()
		require.Len(t, requests, 2)
		assert.ElementsMatch([]string{"/hook", "/discord"}, []string{<-requests, <-requests})

		require.NoError(t, h.DB.MaybeReleasePanelSynthesis(panel.PanelRunUUID))
		synth, err := h.DB.ClaimJob(testWorkerID)
		require.NoError(t, err)
		require.NotNil(t, synth)
		require.True(t, synth.IsSynthesisJob())
		pool.processSynthesisJob(t.Context(), testWorkerID, synth)
		event := <-events
		assert.Equal("review.failed", event.Type)
		assert.Empty(event.Agent, "an uncalled synthesis agent is not blamed")
		h.Poller.handleReviewFailed(event)
		hooks.WaitUntilIdle()
		synctest.Wait()
		assert.Empty(requests, "the parent does not duplicate member failure alerts")
		assert.Empty(*comments)
		require.Len(t, *statuses, 1)
		assert.Equal("error", (*statuses)[0].State)
		assert.True(h.panelPostedAt(t, panel.ID), "CI still receives the terminal event")
	})
}

// TestFinalizePanelRunBackfillsMissingAttemptRow covers upgrade-boundary panel
// rows that predate reserve-on-enqueue. A terminal panel with no attempt row
// must self-heal and still post instead of remaining active/unposted forever.
func TestFinalizePanelRunBackfillsMissingAttemptRow(t *testing.T) {
	assert := assert.New(t)
	h := newCIPollerHarness(t, "https://github.com/acme/api.git")
	comments := h.CaptureComments()
	statuses := h.CaptureCommitStatuses()

	const headSHA = "missingattempt01"
	panel, synth, _ := h.seedCIPanelRun(t, "acme/api", 86, headSHA, "base.."+headSHA,
		[]jobSpec{{Agent: "test", ReviewType: "review", Status: "done", Output: "Finding A"}})
	h.completeSynthesisWithReview(t, synth.ID, "## Combined\nVerified.")

	// Force the invariant violation: delete the reserve-on-enqueue attempt row.
	require.NoError(t, h.DB.DeleteReviewAttempt("acme/api", 86, headSHA))
	gone, err := h.DB.GetReviewAttempt("acme/api", 86, headSHA)
	require.NoError(t, err)
	require.Nil(t, gone, "attempt row deleted to force the missing-row invariant")

	// Drive finalize through the real event path.
	h.Poller.handleReviewCompleted(ciEvent(synth.ID, "review.completed"))

	assert.Len(*comments, 1, "missing attempt row is backfilled and comment still posts")
	assert.Len(*statuses, 1, "commit status is set after backfill")
	assert.True(h.panelPostedAt(t, panel.ID), "panel finalized after backfill")
	assert.False(h.panelRetiredAt(t, panel.ID), "posted panel is not retired")

	attempt, err := h.DB.GetReviewAttempt("acme/api", 86, headSHA)
	require.NoError(t, err)
	require.NotNil(t, attempt)
	assert.Equal("done", attempt.State, "backfilled attempt is marked done")
}

// TestPanelMemberEventIgnored verifies a member job's event posts nothing: only
// the synthesis job routes to posting.
func TestPanelMemberEventIgnored(t *testing.T) {
	assert := assert.New(t)
	h := newCIPollerHarness(t, "https://github.com/acme/api.git")
	comments := h.CaptureComments()

	_, _, members := h.seedCIPanelRun(t, "acme/api", 12, "headsha777", "base..headsha777",
		[]jobSpec{{Agent: "test", ReviewType: "review", Status: "done", Output: "finding"}})

	h.Poller.handleReviewCompleted(ciEvent(members[0].ID, "review.completed"))

	assert.Empty(*comments, "a member event must not post a PR comment")
}
