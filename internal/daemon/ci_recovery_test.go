package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/daemon/cipoll"
	"go.kenn.io/roborev/internal/daemon/daemontest"
	"go.kenn.io/roborev/internal/daemon/events"
	"go.kenn.io/roborev/internal/daemon/jobtest"
	"go.kenn.io/roborev/internal/daemonapi"
	reviewpkg "go.kenn.io/roborev/internal/review"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/cistore"
	"go.kenn.io/roborev/internal/storage/listing"
)

func TestCIPanelRerunPublishesReview(t *testing.T) {
	for _, outcome := range []string{cistore.PanelOutcomeNoReviewPosted, cistore.PanelOutcomeReviewPosted} {
		t.Run(outcome, func(t *testing.T) {
			h := newCIPollerHarness(t, "https://github.com/acme/api.git")
			comments := h.CaptureComments()
			statuses := h.CaptureCommitStatuses()
			spec := jobtest.JobSpec{Agent: "test", Status: "failed", Error: "model unavailable"}
			if outcome == cistore.PanelOutcomeReviewPosted {
				spec = jobtest.JobSpec{Agent: "test", Status: "done", Output: "No issues found."}
			}
			panel, synth, _ := h.seedCIPanelRun(t, "acme/api", 7, "reviewed-head", "base..reviewed-head",
				[]jobtest.JobSpec{spec})
			if outcome == cistore.PanelOutcomeReviewPosted {
				h.completeSynthesisWithReview(t, synth.ID, "No issues found.")
			} else {
				h.markJobFailed(t, synth.ID, "no member output")
			}
			require.NoError(t, cistore.MarkPanelPosted(h.DB, panel.ID, outcome, "", ""))
			server := newServerWithLogs(h.DB, h.Cfg, "", events.NewMemoryErrorLog(), events.NewMemoryActivityLog())
			t.Cleanup(func() { require.NoError(t, server.Close()) })

			request := []byte(fmt.Sprintf(`{"job_id":%d,"request_id":%q}`, synth.ID, daemontest.UUID("ci-rerun")))
			response := serveHuma(t, server, http.MethodPost, "/api/job/rerun", request)
			require.Equal(t, http.StatusOK, response.Code, response.Body.String())
			var rerun daemonapi.RerunJobOutput
			require.NoError(t, json.Unmarshal(response.Body.Bytes(), &rerun.Body))
			attempt, err := cistore.GetReviewAttempt(h.DB, "acme/api", 7, "reviewed-head")
			require.NoError(t, err)
			assert.Equal(t, "pending", attempt.State, "explicit rerun reopens the CI attempt")
			members, err := h.DB.GetPanelMembers(*rerun.Body.RunUUID)
			require.NoError(t, err)
			require.Len(t, members, 1)
			assert.Equal(t, "base..reviewed-head", members[0].GitRef)
			h.markJobDoneWithReview(t, members[0].ID, "test", "No issues found.")
			h.completeSynthesisWithReview(t, rerun.Body.JobID, "No issues found.")

			// A duplicate API request and completion event must not publish twice.
			replayed := serveHuma(t, server, http.MethodPost, "/api/job/rerun", request)
			require.Equal(t, http.StatusOK, replayed.Code)
			coalesced := serveHuma(t, server, http.MethodPost, "/api/job/rerun",
				[]byte(fmt.Sprintf(`{"job_id":%d}`, synth.ID)))
			require.Equal(t, http.StatusOK, coalesced.Code)
			var duplicate daemonapi.RerunJobOutput
			require.NoError(t, json.Unmarshal(coalesced.Body.Bytes(), &duplicate.Body))
			assert.Equal(t, rerun.Body.JobID, duplicate.Body.JobID, "unpublished successor still owns the request")
			h.Poller.HandleReviewCompleted(jobtest.CiEvent(rerun.Body.JobID, "review.completed"))
			h.Poller.HandleReviewCompleted(jobtest.CiEvent(rerun.Body.JobID, "review.completed"))
			require.Len(t, *comments, 1, "CI rerun must reach the GitHub publisher")
			assert.Equal(t, "acme/api", (*comments)[0].Repo)
			assert.Equal(t, 7, (*comments)[0].PR)
			require.Len(t, *statuses, 1)
			assert.Equal(t, "reviewed-head", (*statuses)[0].SHA)
			assert.Contains(t, (*comments)[0].Body, "No issues found.")
			original, err := cistore.GetCIPanelByRunUUID(h.DB, panel.PanelRunUUID)
			require.NoError(t, err)
			assert.Equal(t, outcome, *original.Outcome)
			assert.NotNil(t, original.RetiredAt)
			jobtest.AssertPanelRetireReason(t, h.DB, original.ID, "")
			failures, err := cistore.GetFailedReviewAttempts(h.DB, "acme/api")
			require.NoError(t, err)
			assert.Empty(t, failures, "historical failures must not obscure delivered recovery")
		})
	}
}

func TestCIPanelRerunDoesNotPostToAdvancedHead(t *testing.T) {
	h := newCIPollerHarness(t, "https://github.com/acme/api.git")
	comments := h.CaptureComments()
	panel, synth, _ := h.seedCIPanelRun(t, "acme/api", 7, "old-head", "base..old-head",
		[]jobtest.JobSpec{{Agent: "test", Status: "failed", Error: "model unavailable"}})
	h.markJobFailed(t, synth.ID, "no member output")
	require.NoError(t, cistore.MarkPanelPosted(h.DB, panel.ID, cistore.PanelOutcomeNoReviewPosted, "", ""))
	server := newServerWithLogs(h.DB, h.Cfg, "", events.NewMemoryErrorLog(), events.NewMemoryActivityLog())
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	rerun, err := server.humaRerunJob(t.Context(), &daemonapi.RerunJobInput{Body: daemonapi.RerunJobRequest{JobID: synth.ID}})
	require.NoError(t, err)
	members, err := h.DB.GetPanelMembers(*rerun.Body.RunUUID)
	require.NoError(t, err)
	for _, member := range members {
		h.markJobDoneWithReview(t, member.ID, "test", "No issues found.")
	}
	h.completeSynthesisWithReview(t, rerun.Body.JobID, "No issues found.")
	h.Poller.PrPostTargetFn = func(context.Context, string, int) (cipoll.PanelPostTarget, error) {
		return cipoll.PanelPostTarget{Open: true, HeadSHA: "new-head"}, nil
	}
	h.Poller.HandleReviewCompleted(jobtest.CiEvent(rerun.Body.JobID, "review.completed"))
	assert.Empty(t, *comments)
	rerunPanel, err := cistore.GetCIPanelByRunUUID(h.DB, *rerun.Body.RunUUID)
	require.NoError(t, err)
	assert.Equal(t, "old-head", rerunPanel.HeadSHA)
	assert.NotNil(t, rerunPanel.RetiredAt)
}

func TestCIPanelRerunIgnoresCanceledPredecessor(t *testing.T) {
	for _, successorState := range []string{"pending", "done"} {
		t.Run(successorState, func(t *testing.T) {
			h := newCIPollerHarness(t, "https://github.com/acme/api.git")
			panel, synth, _ := h.seedCIPanelRun(t, "acme/api", 7, "head-a", "base..head-a",
				[]jobtest.JobSpec{{Agent: "test", Status: "failed", Error: "model unavailable"}})
			h.markJobCanceled(t, synth.ID, "canceled by user")
			server := newServerWithLogs(h.DB, h.Cfg, "", events.NewMemoryErrorLog(), events.NewMemoryActivityLog())
			t.Cleanup(func() { require.NoError(t, server.Close()) })
			rerun, err := server.humaRerunJob(t.Context(), &daemonapi.RerunJobInput{Body: daemonapi.RerunJobRequest{JobID: synth.ID}})
			require.NoError(t, err)
			if successorState == "done" {
				panel, err := cistore.GetCIPanelByRunUUID(h.DB, *rerun.Body.RunUUID)
				require.NoError(t, err)
				require.NoError(t, cistore.MarkPanelPosted(h.DB, panel.ID, cistore.PanelOutcomeNoReviewPosted, "", ""))
			}
			// API cancellation broadcasts asynchronously; its event can arrive
			// after a rerun has taken ownership of the same PR HEAD.
			h.Poller.HandleReviewCanceled(jobtest.CiEvent(synth.ID, "review.canceled"))
			server.retireCIPanelForCanceledSynthesis(synth)
			jobtest.AssertPanelRetireReason(t, h.DB, panel.ID, "superseded")
			attempt, err := cistore.GetReviewAttempt(h.DB, "acme/api", 7, "head-a")
			require.NoError(t, err)
			require.NotNil(t, attempt, "old cancellation must not remove the successor's attempt")
			assert.Equal(t, successorState, attempt.State)
			active, err := cistore.GetActiveCIPanelByPRSHA(h.DB, "acme/api", 7, "head-a")
			require.NoError(t, err)
			assert.Equal(t, *rerun.Body.RunUUID, active.PanelRunUUID)
		})
	}
}

func TestCIPanelCanceledRerunKeepsPostedReview(t *testing.T) {
	for _, scenario := range []string{"unreviewed", "reviewed", "reviewed retry"} {
		t.Run(scenario, func(t *testing.T) {
			assert := assert.New(t)
			posted := scenario != "unreviewed"
			h := newCIPollerHarness(t, "https://github.com/acme/api.git")
			h.Cfg.CI.Agents = []string{"test"}
			h.stubProcessPRGit()
			h.CaptureComments()
			statuses := h.CaptureCommitStatuses()
			pr := cipoll.GhPR{Number: 7, HeadRefOid: "head-a", BaseRefName: "main"}
			_, synth, _ := h.seedCIPanelRun(t, "acme/api", 7, "head-a", "base..head-a",
				[]jobtest.JobSpec{{Agent: "test", Status: "done", Output: "No issues found."}})
			h.completeSynthesisWithReview(t, synth.ID, "No issues found.")
			if posted {
				h.Poller.HandleReviewCompleted(jobtest.CiEvent(synth.ID, "review.completed"))
			}
			server := newServerWithLogs(h.DB, h.Cfg, "", events.NewMemoryErrorLog(), events.NewMemoryActivityLog())
			t.Cleanup(func() { require.NoError(t, server.Close()) })
			rerun, err := server.humaRerunJob(t.Context(), &daemonapi.RerunJobInput{Body: daemonapi.RerunJobRequest{JobID: synth.ID}})
			require.NoError(t, err)
			cancelID := rerun.Body.JobID
			if scenario == "reviewed retry" {
				members, err := h.DB.GetPanelMembers(*rerun.Body.RunUUID)
				require.NoError(t, err)
				for _, member := range members {
					h.markJobFailed(t, member.ID, "model unavailable")
				}
				h.markJobFailed(t, rerun.Body.JobID, "no member output")
				h.Poller.HandleReviewFailed(jobtest.CiEvent(rerun.Body.JobID, "review.failed"))
				_, err = h.DB.ExecContext(t.Context(), `UPDATE ci_pr_review_attempts SET next_attempt_at = datetime('now', '-1 hour')`)
				require.NoError(t, err)
				require.NoError(t, h.Poller.RetryDueReviewAttempts(t.Context(), "acme/api", []cipoll.GhPR{pr}, h.Cfg))
				retry, err := cistore.GetActiveCIPanelByPRSHA(h.DB, "acme/api", 7, "head-a")
				require.NoError(t, err)
				require.NotEqual(t, *rerun.Body.RunUUID, retry.PanelRunUUID)
				cancelID = *retry.SynthesisJobID
			}
			_, err = server.humaCancelJob(t.Context(), &daemonapi.CancelJobInput{Body: daemonapi.CancelJobRequest{JobID: cancelID}})
			require.NoError(t, err)

			reviewed, _, err := h.Poller.AlreadyReviewedPR("acme/api", pr)
			require.NoError(t, err)
			assert.Equal(posted, reviewed, "only a delivered review suppresses a new automatic run after cancellation")
			if posted {
				require.NoError(t, h.Poller.ProcessPR(t.Context(), "acme/api", pr, h.Cfg))
				assert.Equal([]jobtest.CapturedStatus{{Repo: "acme/api", SHA: "head-a", State: "success", Desc: "Review complete"}}, *statuses,
					"reruns and automatic retries must preserve the delivered status when canceled")
			}
		})
	}
}

func TestCIPanelRerunRetainsFailureHealthUntilDelivery(t *testing.T) {
	for _, outcome := range []string{cistore.PanelOutcomeNoReviewPosted, cistore.PanelOutcomeAbandoned} {
		t.Run(outcome, func(t *testing.T) {
			h, server := newCIHealthHarness(t)
			h.stubProcessPRGit()
			h.Cfg.CI.Repos = []string{"acme/api"}
			h.Poller.ListOpenPRsFn = func(context.Context, string) ([]cipoll.GhPR, error) {
				return []cipoll.GhPR{{Number: 7, HeadRefOid: "head-a", BaseRefName: "main"}}, nil
			}
			comments := h.CaptureComments()
			panel, synth, _ := h.seedCIPanelRun(t, "acme/api", 7, "head-a", "base..head-a",
				[]jobtest.JobSpec{{Agent: "test", Status: "canceled", Error: reviewpkg.TimeoutErrorPrefix + "deadline"}})
			h.markJobFailed(t, synth.ID, "no member output")
			if outcome == cistore.PanelOutcomeAbandoned {
				h.Poller.AbandonPanelPost(panel, "Review failed to post", "inaccessible GitHub repo/PR")
			} else {
				h.Poller.HandleReviewFailed(jobtest.CiEvent(synth.ID, "review.failed"))
			}
			h.Poller.Poll(t.Context())
			require.False(t, decodeHealthStatus(t, executeHealthCheck(t.Context(), server, http.MethodGet)).Healthy)
			rerun, err := server.humaRerunJob(t.Context(), &daemonapi.RerunJobInput{Body: daemonapi.RerunJobRequest{JobID: synth.ID}})
			require.NoError(t, err)
			h.Poller.Poll(t.Context())
			assert.False(t, decodeHealthStatus(t, executeHealthCheck(t.Context(), server, http.MethodGet)).Healthy,
				"queueing a rerun does not deliver a review")

			members, err := h.DB.GetPanelMembers(*rerun.Body.RunUUID)
			require.NoError(t, err)
			for _, member := range members {
				h.markJobDoneWithReview(t, member.ID, "test", "No issues found.")
			}
			h.completeSynthesisWithReview(t, rerun.Body.JobID, "No issues found.")
			h.Poller.HandleReviewCompleted(jobtest.CiEvent(rerun.Body.JobID, "review.completed"))
			require.Len(t, *comments, 1)
			h.Poller.Poll(t.Context())
			assert.True(t, decodeHealthStatus(t, executeHealthCheck(t.Context(), server, http.MethodGet)).Healthy)
		})
	}
}

func TestCIPanelRerunAfterClosedPRCleanup(t *testing.T) {
	h := newCIPollerHarness(t, "https://github.com/acme/api.git")
	comments := h.CaptureComments()
	_, synth, _ := h.seedBlockedPanelRun(t, "acme/api", 7, "head-a", "base..head-a",
		[]jobtest.JobSpec{{Agent: "test"}})
	h.Poller.IsPROpenFn = func(string, int) bool { return false }
	require.NoError(t, h.Poller.CleanupClosedPRPanels(t.Context(), "acme/api", nil))
	candidates, err := h.Poller.ClosedPRCleanupCandidates("acme/api")
	require.NoError(t, err)
	assert.Empty(t, candidates, "finished cleanup must not keep checking a closed PR")
	h.Poller.IsPROpenFn = func(string, int) bool { return true }
	server := newServerWithLogs(h.DB, h.Cfg, "", events.NewMemoryErrorLog(), events.NewMemoryActivityLog())
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	rerun, err := server.humaRerunJob(t.Context(), &daemonapi.RerunJobInput{Body: daemonapi.RerunJobRequest{JobID: synth.ID}})
	require.NoError(t, err)
	members, err := h.DB.GetPanelMembers(*rerun.Body.RunUUID)
	require.NoError(t, err)
	for _, member := range members {
		h.markJobDoneWithReview(t, member.ID, "test", "No issues found.")
	}
	h.completeSynthesisWithReview(t, rerun.Body.JobID, "No issues found.")
	h.Poller.HandleReviewCompleted(jobtest.CiEvent(rerun.Body.JobID, "review.completed"))
	require.Len(t, *comments, 1, "historical CI rerun must still publish after the PR reopens")
	assert.Equal(t, "acme/api", (*comments)[0].Repo)
	assert.Equal(t, 7, (*comments)[0].PR)
}

func TestCIPanelRerunRejectsMissingDeliveryTarget(t *testing.T) {
	h := newCIPollerHarness(t, "https://github.com/acme/api.git")
	panel, synth, _ := h.seedCIPanelRun(t, "acme/api", 7, "head-a", "base..head-a",
		[]jobtest.JobSpec{{Agent: "test", Status: "done", Output: "No issues found."}})
	h.completeSynthesisWithReview(t, synth.ID, "No issues found.")
	// Older closed-PR cleanup removed mappings but preserved CI job ownership.
	_, err := h.DB.ExecContext(t.Context(), `UPDATE review_jobs SET source = ? WHERE panel_run_uuid = ?`, storage.JobSourceCI, panel.PanelRunUUID)
	require.NoError(t, err)
	_, err = h.DB.ExecContext(t.Context(), `DELETE FROM ci_pr_panels WHERE id = ?`, panel.ID)
	require.NoError(t, err)
	server := newServerWithLogs(h.DB, h.Cfg, "", events.NewMemoryErrorLog(), events.NewMemoryActivityLog())
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	response := serveHuma(t, server, http.MethodPost, "/api/job/rerun",
		[]byte(fmt.Sprintf(`{"job_id":%d}`, synth.ID)))
	assert.Equal(t, http.StatusConflict, response.Code, response.Body.String())
	jobs, err := listing.ListJobs(h.DB, "", h.RepoPath, 0, 0)
	require.NoError(t, err)
	assert.Len(t, jobs, 2, "a rejected rerun must roll back its new jobs")
}
