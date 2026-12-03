package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	reviewpkg "go.kenn.io/roborev/internal/review"
	"go.kenn.io/roborev/internal/storage"
)

func TestCIPanelRerunPublishesReview(t *testing.T) {
	for _, outcome := range []string{storage.PanelOutcomeNoReviewPosted, storage.PanelOutcomeReviewPosted} {
		t.Run(outcome, func(t *testing.T) {
			h := newCIPollerHarness(t, "https://github.com/acme/api.git")
			comments := h.CaptureComments()
			statuses := h.CaptureCommitStatuses()
			spec := jobSpec{Agent: "test", Status: "failed", Error: "model unavailable"}
			if outcome == storage.PanelOutcomeReviewPosted {
				spec = jobSpec{Agent: "test", Status: "done", Output: "No issues found."}
			}
			panel, synth, _ := h.seedCIPanelRun(t, "acme/api", 7, "reviewed-head", "base..reviewed-head",
				[]jobSpec{spec})
			if outcome == storage.PanelOutcomeReviewPosted {
				h.completeSynthesisWithReview(t, synth.ID, "No issues found.")
			} else {
				h.markJobFailed(t, synth.ID, "no member output")
			}
			require.NoError(t, h.DB.MarkPanelPosted(panel.ID, outcome, "", ""))
			server := newServerWithLogs(h.DB, h.Cfg, "", newTestErrorLog(), newTestActivityLog())
			t.Cleanup(func() { require.NoError(t, server.Close()) })

			request := []byte(fmt.Sprintf(`{"job_id":%d,"request_id":%q}`, synth.ID, testUUID("ci-rerun")))
			response := serveHuma(t, server, http.MethodPost, "/api/job/rerun", request)
			require.Equal(t, http.StatusOK, response.Code, response.Body.String())
			var rerun RerunJobOutput
			require.NoError(t, json.Unmarshal(response.Body.Bytes(), &rerun.Body))
			attempt, err := h.DB.GetReviewAttempt("acme/api", 7, "reviewed-head")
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
			var duplicate RerunJobOutput
			require.NoError(t, json.Unmarshal(coalesced.Body.Bytes(), &duplicate.Body))
			assert.Equal(t, rerun.Body.JobID, duplicate.Body.JobID, "unpublished successor still owns the request")
			h.Poller.handleReviewCompleted(ciEvent(rerun.Body.JobID, "review.completed"))
			h.Poller.handleReviewCompleted(ciEvent(rerun.Body.JobID, "review.completed"))
			require.Len(t, *comments, 1, "CI rerun must reach the GitHub publisher")
			assert.Equal(t, "acme/api", (*comments)[0].Repo)
			assert.Equal(t, 7, (*comments)[0].PR)
			require.Len(t, *statuses, 1)
			assert.Equal(t, "reviewed-head", (*statuses)[0].SHA)
			assert.Contains(t, (*comments)[0].Body, "No issues found.")
			original, err := h.DB.GetCIPanelByRunUUID(panel.PanelRunUUID)
			require.NoError(t, err)
			assert.Equal(t, outcome, *original.Outcome)
			assert.NotNil(t, original.RetiredAt)
			assertPanelRetireReason(t, h.DB, original.ID, "")
			failures, err := h.DB.GetFailedReviewAttempts("acme/api")
			require.NoError(t, err)
			assert.Empty(t, failures, "historical failures must not obscure delivered recovery")
		})
	}
}

func TestCIPollerRestartRecoversExhaustedReview(t *testing.T) {
	h := newCIPollerHarness(t, "https://github.com/acme/api.git")
	h.Cfg.CI.Agents = []string{"test"}
	h.stubProcessPRGit()
	comments := h.CaptureComments()
	pr := ghPR{Number: 7, HeadRefOid: "retry-head", BaseRefName: "main"}
	panel, synth, _ := h.seedCIPanelRun(t, "acme/api", pr.Number, pr.HeadRefOid, "base..retry-head",
		[]jobSpec{{Agent: "test", Status: "failed", Error: "model unavailable"}})
	h.markJobFailed(t, synth.ID, "no member output")
	for range 2 {
		require.NoError(t, h.DB.DeferReviewAttempt("acme/api", pr.Number, pr.HeadRefOid,
			"genuine", "model unavailable", &panel.PanelRunUUID, time.Now(), true))
	}
	h.Poller.handleReviewFailed(ciEvent(synth.ID, "review.failed"))
	attempt, err := h.DB.GetReviewAttempt("acme/api", pr.Number, pr.HeadRefOid)
	require.NoError(t, err)
	require.Equal(t, "done", attempt.State)

	// Restart grants a fresh bounded budget after an operator repairs the agent.
	require.NoError(t, h.Poller.Start())
	// Wall-clock wait: startup rearm runs asynchronously in the poller loop.
	require.Eventually(t, func() bool {
		current, err := h.DB.GetReviewAttempt("acme/api", pr.Number, pr.HeadRefOid)
		return err == nil && current != nil && current.State == "deferred"
	}, 5*time.Second, time.Millisecond)
	h.Poller.Stop()
	attempt, err = h.DB.GetReviewAttempt("acme/api", pr.Number, pr.HeadRefOid)
	require.NoError(t, err)
	require.Equal(t, "deferred", attempt.State)
	assertPanelRetireReason(t, h.DB, panel.ID, "")
	failures, err := h.DB.GetFailedReviewAttempts("acme/api")
	require.NoError(t, err)
	require.Len(t, failures, 1, "rearming must retain failure health until delivery")

	// A fetch failure after claiming the recovery must not strand it behind
	// the previous terminal panel's posted_at marker.
	h.Poller.gitFetchFn = func(context.Context, string, []string) error { return errors.New("fetch unavailable") }
	require.NoError(t, h.Poller.retryDueReviewAttempts(t.Context(), "acme/api", []ghPR{pr}, h.Cfg))
	require.NoError(t, h.Poller.reconcileStuckAttempts("acme/api"))
	attempt, err = h.DB.GetReviewAttempt("acme/api", pr.Number, pr.HeadRefOid)
	require.NoError(t, err)
	require.Equal(t, "deferred", attempt.State, "failed recovery enqueue must remain retryable")
	h.stubProcessPRGit()

	// If repair did not help, the normal three-failure budget still stops work.
	for range 3 {
		_, err = h.DB.ExecContext(t.Context(), `UPDATE ci_pr_review_attempts SET next_attempt_at = datetime('now','-1 hour')`)
		require.NoError(t, err)
		require.NoError(t, h.Poller.retryDueReviewAttempts(t.Context(), "acme/api", []ghPR{pr}, h.Cfg))
		current, err := h.DB.GetActiveCIPanelByPRSHA("acme/api", pr.Number, pr.HeadRefOid)
		require.NoError(t, err)
		members, err := h.DB.GetPanelMembers(current.PanelRunUUID)
		require.NoError(t, err)
		for _, member := range members {
			h.markJobFailed(t, member.ID, "model unavailable")
		}
		h.markJobFailed(t, *current.SynthesisJobID, "no member output")
		h.Poller.handleReviewFailed(ciEvent(*current.SynthesisJobID, "review.failed"))
	}
	attempt, err = h.DB.GetReviewAttempt("acme/api", pr.Number, pr.HeadRefOid)
	require.NoError(t, err)
	require.Equal(t, "done", attempt.State)
	require.NoError(t, h.Poller.processPR(t.Context(), "acme/api", pr, h.Cfg))
	require.NoError(t, h.Poller.retryDueReviewAttempts(t.Context(), "acme/api", []ghPR{pr}, h.Cfg))
	attempt, err = h.DB.GetReviewAttempt("acme/api", pr.Number, pr.HeadRefOid)
	require.NoError(t, err)
	require.Equal(t, "done", attempt.State, "normal polling must not reset an exhausted budget")

	require.NoError(t, h.Poller.Start())
	// Wall-clock wait: startup rearm runs asynchronously in the poller loop.
	require.Eventually(t, func() bool {
		current, err := h.DB.GetReviewAttempt("acme/api", pr.Number, pr.HeadRefOid)
		return err == nil && current != nil && current.State == "deferred"
	}, 5*time.Second, time.Millisecond)
	h.Poller.Stop()
	require.NoError(t, h.Poller.retryDueReviewAttempts(t.Context(), "acme/api", []ghPR{pr}, h.Cfg))
	id := h.drivePanelOutcome(t, "acme/api", pr.Number, pr.HeadRefOid, "done")
	h.Poller.handleReviewCompleted(ciEvent(id, "review.completed"))
	require.Len(t, *comments, 1)
	assert.Equal(t, "acme/api", (*comments)[0].Repo)
	assert.Equal(t, pr.Number, (*comments)[0].PR)
	failures, err = h.DB.GetFailedReviewAttempts("acme/api")
	require.NoError(t, err)
	assert.Empty(t, failures)
}

func TestCIPollerHealthWaitsForInitialPoll(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newCIPollerHarness(t, "https://github.com/acme/api.git")
		h.Cfg.CI.Repos = []string{"acme/api"}
		h.Poller.repoResolver.canonicalRepoFn = nil
		release := make(chan struct{})
		h.Poller.listOpenPRsFn = func(context.Context, string) ([]ghPR, error) {
			<-release
			return nil, nil
		}
		require.NoError(t, h.Poller.Start())
		defer h.Poller.Stop()
		synctest.Wait()
		healthy, _ := h.Poller.HealthCheck()
		assert.False(t, healthy, "starting a poller does not establish review health")
		ready, msg := h.Poller.ReadinessCheck()
		assert.True(t, ready, "initial background poll must not hold daemon readiness false")
		assert.Equal(t, "initial poll in progress", msg)
		close(release)
		synctest.Wait()
		healthy, _ = h.Poller.HealthCheck()
		assert.True(t, healthy, "a completed initial poll establishes health")
		ready, msg = h.Poller.ReadinessCheck()
		assert.True(t, ready)
		assert.Equal(t, "running", msg)
	})
}

func TestCIPanelRerunDoesNotPostToAdvancedHead(t *testing.T) {
	h := newCIPollerHarness(t, "https://github.com/acme/api.git")
	comments := h.CaptureComments()
	panel, synth, _ := h.seedCIPanelRun(t, "acme/api", 7, "old-head", "base..old-head",
		[]jobSpec{{Agent: "test", Status: "failed", Error: "model unavailable"}})
	h.markJobFailed(t, synth.ID, "no member output")
	require.NoError(t, h.DB.MarkPanelPosted(panel.ID, storage.PanelOutcomeNoReviewPosted, "", ""))
	server := newServerWithLogs(h.DB, h.Cfg, "", newTestErrorLog(), newTestActivityLog())
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	rerun, err := server.humaRerunJob(t.Context(), &RerunJobInput{Body: RerunJobRequest{JobID: synth.ID}})
	require.NoError(t, err)
	members, err := h.DB.GetPanelMembers(*rerun.Body.RunUUID)
	require.NoError(t, err)
	for _, member := range members {
		h.markJobDoneWithReview(t, member.ID, "test", "No issues found.")
	}
	h.completeSynthesisWithReview(t, rerun.Body.JobID, "No issues found.")
	h.Poller.prPostTargetFn = func(context.Context, string, int) (panelPostTarget, error) {
		return panelPostTarget{Open: true, HeadSHA: "new-head"}, nil
	}
	h.Poller.handleReviewCompleted(ciEvent(rerun.Body.JobID, "review.completed"))
	assert.Empty(t, *comments)
	rerunPanel, err := h.DB.GetCIPanelByRunUUID(*rerun.Body.RunUUID)
	require.NoError(t, err)
	assert.Equal(t, "old-head", rerunPanel.HeadSHA)
	assert.NotNil(t, rerunPanel.RetiredAt)
}

func TestCIPollerRestartKeepsNonFailureOutcomesTerminal(t *testing.T) {
	for _, tc := range []struct {
		name            string
		member          jobSpec
		outcome         string
		advisoryFailure bool
	}{
		{"empty", jobSpec{Agent: "test", Status: "done", Output: " "}, storage.PanelOutcomeNoReviewPosted, false},
		{"no verdict", jobSpec{Agent: "test", Status: "failed", Error: reviewpkg.NoVerdictErrorPrefix + "empty output"}, storage.PanelOutcomeNoReviewPosted, false},
		{"unreadable", jobSpec{Agent: "test", Status: "failed", Error: reviewpkg.NoVerdictErrorPrefix + "unable to read the diff"}, storage.PanelOutcomeNoReviewPosted, false},
		{"timeout", jobSpec{Agent: "test", Status: "canceled", Error: reviewpkg.TimeoutErrorPrefix + "deadline"}, storage.PanelOutcomeNoReviewPosted, false},
		{"posted", jobSpec{Agent: "test", Status: "done", Output: "No issues found."}, storage.PanelOutcomeReviewPosted, false},
		{"inaccessible", jobSpec{Agent: "test", Status: "failed", Error: "model unavailable"}, storage.PanelOutcomeAbandoned, false},
		{"no verdict with advisory failure", jobSpec{Agent: "test", Status: "failed", Error: reviewpkg.NoVerdictErrorPrefix + "empty output"}, storage.PanelOutcomeNoReviewPosted, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newCIPollerHarness(t, "https://github.com/acme/api.git")
			members := []jobSpec{tc.member}
			if tc.advisoryFailure {
				members = append(members, jobSpec{Agent: "test", Status: "failed", Error: "model unavailable", NonVoting: true})
			}
			panel, synth, _ := h.seedCIPanelRun(t, "acme/api", 7, "head-a", "base..head-a", members)
			h.markJobFailed(t, synth.ID, "no member output")
			// Prior attempts may have failed even when the final outcome is empty.
			require.NoError(t, h.DB.DeferReviewAttempt("acme/api", 7, "head-a", "genuine", "old failure",
				&panel.PanelRunUUID, time.Now(), true))
			require.NoError(t, h.DB.MarkPanelPosted(panel.ID, tc.outcome, "", ""))
			require.NoError(t, h.Poller.Start())
			h.Poller.Stop()
			attempt, err := h.DB.GetReviewAttempt("acme/api", 7, "head-a")
			require.NoError(t, err)
			assert.Equal(t, "done", attempt.State)
		})
	}
}

func TestCIPanelRerunIgnoresCanceledPredecessor(t *testing.T) {
	for _, successorState := range []string{"pending", "done"} {
		t.Run(successorState, func(t *testing.T) {
			h := newCIPollerHarness(t, "https://github.com/acme/api.git")
			panel, synth, _ := h.seedCIPanelRun(t, "acme/api", 7, "head-a", "base..head-a",
				[]jobSpec{{Agent: "test", Status: "failed", Error: "model unavailable"}})
			h.markJobCanceled(t, synth.ID, "canceled by user")
			server := newServerWithLogs(h.DB, h.Cfg, "", newTestErrorLog(), newTestActivityLog())
			t.Cleanup(func() { require.NoError(t, server.Close()) })
			rerun, err := server.humaRerunJob(t.Context(), &RerunJobInput{Body: RerunJobRequest{JobID: synth.ID}})
			require.NoError(t, err)
			if successorState == "done" {
				panel, err := h.DB.GetCIPanelByRunUUID(*rerun.Body.RunUUID)
				require.NoError(t, err)
				require.NoError(t, h.DB.MarkPanelPosted(panel.ID, storage.PanelOutcomeNoReviewPosted, "", ""))
			}
			// API cancellation broadcasts asynchronously; its event can arrive
			// after a rerun has taken ownership of the same PR HEAD.
			h.Poller.handleReviewCanceled(ciEvent(synth.ID, "review.canceled"))
			server.retireCIPanelForCanceledSynthesis(synth)
			assertPanelRetireReason(t, h.DB, panel.ID, "superseded")
			attempt, err := h.DB.GetReviewAttempt("acme/api", 7, "head-a")
			require.NoError(t, err)
			require.NotNil(t, attempt, "old cancellation must not remove the successor's attempt")
			assert.Equal(t, successorState, attempt.State)
			active, err := h.DB.GetActiveCIPanelByPRSHA("acme/api", 7, "head-a")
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
			pr := ghPR{Number: 7, HeadRefOid: "head-a", BaseRefName: "main"}
			_, synth, _ := h.seedCIPanelRun(t, "acme/api", 7, "head-a", "base..head-a",
				[]jobSpec{{Agent: "test", Status: "done", Output: "No issues found."}})
			h.completeSynthesisWithReview(t, synth.ID, "No issues found.")
			if posted {
				h.Poller.handleReviewCompleted(ciEvent(synth.ID, "review.completed"))
			}
			server := newServerWithLogs(h.DB, h.Cfg, "", newTestErrorLog(), newTestActivityLog())
			t.Cleanup(func() { require.NoError(t, server.Close()) })
			rerun, err := server.humaRerunJob(t.Context(), &RerunJobInput{Body: RerunJobRequest{JobID: synth.ID}})
			require.NoError(t, err)
			cancelID := rerun.Body.JobID
			if scenario == "reviewed retry" {
				members, err := h.DB.GetPanelMembers(*rerun.Body.RunUUID)
				require.NoError(t, err)
				for _, member := range members {
					h.markJobFailed(t, member.ID, "model unavailable")
				}
				h.markJobFailed(t, rerun.Body.JobID, "no member output")
				h.Poller.handleReviewFailed(ciEvent(rerun.Body.JobID, "review.failed"))
				_, err = h.DB.ExecContext(t.Context(), `UPDATE ci_pr_review_attempts SET next_attempt_at = datetime('now', '-1 hour')`)
				require.NoError(t, err)
				require.NoError(t, h.Poller.retryDueReviewAttempts(t.Context(), "acme/api", []ghPR{pr}, h.Cfg))
				retry, err := h.DB.GetActiveCIPanelByPRSHA("acme/api", 7, "head-a")
				require.NoError(t, err)
				require.NotEqual(t, *rerun.Body.RunUUID, retry.PanelRunUUID)
				cancelID = *retry.SynthesisJobID
			}
			_, err = server.humaCancelJob(t.Context(), &CancelJobInput{Body: CancelJobRequest{JobID: cancelID}})
			require.NoError(t, err)

			reviewed, _, err := h.Poller.alreadyReviewedPR("acme/api", pr)
			require.NoError(t, err)
			assert.Equal(posted, reviewed, "only a delivered review suppresses a new automatic run after cancellation")
			if posted {
				require.NoError(t, h.Poller.processPR(t.Context(), "acme/api", pr, h.Cfg))
				assert.Equal([]capturedStatus{{Repo: "acme/api", SHA: "head-a", State: "success", Desc: "Review complete"}}, *statuses,
					"reruns and automatic retries must preserve the delivered status when canceled")
			}
		})
	}
}

func TestCIPanelRerunRetainsFailureHealthUntilDelivery(t *testing.T) {
	for _, outcome := range []string{storage.PanelOutcomeNoReviewPosted, storage.PanelOutcomeAbandoned} {
		t.Run(outcome, func(t *testing.T) {
			h, server := newCIHealthHarness(t)
			h.stubProcessPRGit()
			h.Cfg.CI.Repos = []string{"acme/api"}
			h.Poller.listOpenPRsFn = func(context.Context, string) ([]ghPR, error) {
				return []ghPR{{Number: 7, HeadRefOid: "head-a", BaseRefName: "main"}}, nil
			}
			comments := h.CaptureComments()
			panel, synth, _ := h.seedCIPanelRun(t, "acme/api", 7, "head-a", "base..head-a",
				[]jobSpec{{Agent: "test", Status: "canceled", Error: reviewpkg.TimeoutErrorPrefix + "deadline"}})
			h.markJobFailed(t, synth.ID, "no member output")
			if outcome == storage.PanelOutcomeAbandoned {
				h.Poller.abandonPanelPost(panel, "Review failed to post", "inaccessible GitHub repo/PR")
			} else {
				h.Poller.handleReviewFailed(ciEvent(synth.ID, "review.failed"))
			}
			h.Poller.poll(t.Context())
			require.False(t, decodeHealthStatus(t, executeHealthCheck(t.Context(), server, http.MethodGet)).Healthy)
			rerun, err := server.humaRerunJob(t.Context(), &RerunJobInput{Body: RerunJobRequest{JobID: synth.ID}})
			require.NoError(t, err)
			h.Poller.poll(t.Context())
			assert.False(t, decodeHealthStatus(t, executeHealthCheck(t.Context(), server, http.MethodGet)).Healthy,
				"queueing a rerun does not deliver a review")

			members, err := h.DB.GetPanelMembers(*rerun.Body.RunUUID)
			require.NoError(t, err)
			for _, member := range members {
				h.markJobDoneWithReview(t, member.ID, "test", "No issues found.")
			}
			h.completeSynthesisWithReview(t, rerun.Body.JobID, "No issues found.")
			h.Poller.handleReviewCompleted(ciEvent(rerun.Body.JobID, "review.completed"))
			require.Len(t, *comments, 1)
			h.Poller.poll(t.Context())
			assert.True(t, decodeHealthStatus(t, executeHealthCheck(t.Context(), server, http.MethodGet)).Healthy)
		})
	}
}

func TestCIPanelRerunAfterClosedPRCleanup(t *testing.T) {
	h := newCIPollerHarness(t, "https://github.com/acme/api.git")
	comments := h.CaptureComments()
	_, synth, _ := h.seedBlockedPanelRun(t, "acme/api", 7, "head-a", "base..head-a",
		[]jobSpec{{Agent: "test"}})
	h.Poller.isPROpenFn = func(string, int) bool { return false }
	require.NoError(t, h.Poller.cleanupClosedPRPanels(t.Context(), "acme/api", nil))
	candidates, err := h.Poller.closedPRCleanupCandidates("acme/api")
	require.NoError(t, err)
	assert.Empty(t, candidates, "finished cleanup must not keep checking a closed PR")
	h.Poller.isPROpenFn = func(string, int) bool { return true }
	server := newServerWithLogs(h.DB, h.Cfg, "", newTestErrorLog(), newTestActivityLog())
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	rerun, err := server.humaRerunJob(t.Context(), &RerunJobInput{Body: RerunJobRequest{JobID: synth.ID}})
	require.NoError(t, err)
	members, err := h.DB.GetPanelMembers(*rerun.Body.RunUUID)
	require.NoError(t, err)
	for _, member := range members {
		h.markJobDoneWithReview(t, member.ID, "test", "No issues found.")
	}
	h.completeSynthesisWithReview(t, rerun.Body.JobID, "No issues found.")
	h.Poller.handleReviewCompleted(ciEvent(rerun.Body.JobID, "review.completed"))
	require.Len(t, *comments, 1, "historical CI rerun must still publish after the PR reopens")
	assert.Equal(t, "acme/api", (*comments)[0].Repo)
	assert.Equal(t, 7, (*comments)[0].PR)
}

func TestCIPanelRerunRejectsMissingDeliveryTarget(t *testing.T) {
	h := newCIPollerHarness(t, "https://github.com/acme/api.git")
	panel, synth, _ := h.seedCIPanelRun(t, "acme/api", 7, "head-a", "base..head-a",
		[]jobSpec{{Agent: "test", Status: "done", Output: "No issues found."}})
	h.completeSynthesisWithReview(t, synth.ID, "No issues found.")
	// Older closed-PR cleanup removed mappings but preserved CI job ownership.
	_, err := h.DB.ExecContext(t.Context(), `UPDATE review_jobs SET source = ? WHERE panel_run_uuid = ?`, storage.JobSourceCI, panel.PanelRunUUID)
	require.NoError(t, err)
	_, err = h.DB.ExecContext(t.Context(), `DELETE FROM ci_pr_panels WHERE id = ?`, panel.ID)
	require.NoError(t, err)
	server := newServerWithLogs(h.DB, h.Cfg, "", newTestErrorLog(), newTestActivityLog())
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	response := serveHuma(t, server, http.MethodPost, "/api/job/rerun",
		[]byte(fmt.Sprintf(`{"job_id":%d}`, synth.ID)))
	assert.Equal(t, http.StatusConflict, response.Code, response.Body.String())
	jobs, err := h.DB.ListJobs("", h.RepoPath, 0, 0)
	require.NoError(t, err)
	assert.Len(t, jobs, 2, "a rejected rerun must roll back its new jobs")
}
