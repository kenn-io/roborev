package cipoll

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/daemon/jobtest"
	reviewpkg "go.kenn.io/roborev/internal/review"
	"go.kenn.io/roborev/internal/storage/cistore"
)

func TestCIPollerRestartRecoversExhaustedReview(t *testing.T) {
	h := newCIPollerHarness(t, "https://github.com/acme/api.git")
	h.Cfg.CI.Agents = []string{"test"}
	h.stubProcessPRGit()
	comments := h.CaptureComments()
	pr := GhPR{Number: 7, HeadRefOid: "retry-head", BaseRefName: "main"}
	panel, synth, _ := h.seedCIPanelRun(t, "acme/api", pr.Number, pr.HeadRefOid, "base..retry-head",
		[]jobtest.JobSpec{{Agent: "test", Status: "failed", Error: "model unavailable"}})
	h.markJobFailed(t, synth.ID, "no member output")
	for range 2 {
		require.NoError(t, cistore.DeferReviewAttempt(h.DB, "acme/api", pr.Number, pr.HeadRefOid,
			"genuine", "model unavailable", &panel.PanelRunUUID, time.Now(), true))
	}
	h.Poller.HandleReviewFailed(jobtest.CiEvent(synth.ID, "review.failed"))
	attempt, err := cistore.GetReviewAttempt(h.DB, "acme/api", pr.Number, pr.HeadRefOid)
	require.NoError(t, err)
	require.Equal(t, "done", attempt.State)

	// Restart grants a fresh bounded budget after an operator repairs the agent.
	require.NoError(t, h.Poller.Start())
	h.Poller.Stop()
	attempt, err = cistore.GetReviewAttempt(h.DB, "acme/api", pr.Number, pr.HeadRefOid)
	require.NoError(t, err)
	require.Equal(t, "deferred", attempt.State)
	jobtest.AssertPanelRetireReason(t, h.DB, panel.ID, "")
	failures, err := cistore.GetFailedReviewAttempts(h.DB, "acme/api")
	require.NoError(t, err)
	require.Len(t, failures, 1, "rearming must retain failure health until delivery")

	// A fetch failure after claiming the recovery must not strand it behind
	// the previous terminal panel's posted_at marker.
	h.Poller.GitFetchFn = func(context.Context, string, []string) error { return errors.New("fetch unavailable") }
	require.NoError(t, h.Poller.RetryDueReviewAttempts(t.Context(), "acme/api", []GhPR{pr}, h.Cfg))
	require.NoError(t, h.Poller.reconcileStuckAttempts("acme/api"))
	attempt, err = cistore.GetReviewAttempt(h.DB, "acme/api", pr.Number, pr.HeadRefOid)
	require.NoError(t, err)
	require.Equal(t, "deferred", attempt.State, "failed recovery enqueue must remain retryable")
	h.stubProcessPRGit()

	// If repair did not help, the normal three-failure budget still stops work.
	for range 3 {
		_, err = h.DB.ExecContext(t.Context(), `UPDATE ci_pr_review_attempts SET next_attempt_at = datetime('now','-1 hour')`)
		require.NoError(t, err)
		require.NoError(t, h.Poller.RetryDueReviewAttempts(t.Context(), "acme/api", []GhPR{pr}, h.Cfg))
		current, err := cistore.GetActiveCIPanelByPRSHA(h.DB, "acme/api", pr.Number, pr.HeadRefOid)
		require.NoError(t, err)
		members, err := h.DB.GetPanelMembers(current.PanelRunUUID)
		require.NoError(t, err)
		for _, member := range members {
			h.markJobFailed(t, member.ID, "model unavailable")
		}
		h.markJobFailed(t, *current.SynthesisJobID, "no member output")
		h.Poller.HandleReviewFailed(jobtest.CiEvent(*current.SynthesisJobID, "review.failed"))
	}
	attempt, err = cistore.GetReviewAttempt(h.DB, "acme/api", pr.Number, pr.HeadRefOid)
	require.NoError(t, err)
	require.Equal(t, "done", attempt.State)
	require.NoError(t, h.Poller.ProcessPR(t.Context(), "acme/api", pr, h.Cfg))
	require.NoError(t, h.Poller.RetryDueReviewAttempts(t.Context(), "acme/api", []GhPR{pr}, h.Cfg))
	attempt, err = cistore.GetReviewAttempt(h.DB, "acme/api", pr.Number, pr.HeadRefOid)
	require.NoError(t, err)
	require.Equal(t, "done", attempt.State, "normal polling must not reset an exhausted budget")

	require.NoError(t, h.Poller.Start())
	h.Poller.Stop()
	require.NoError(t, h.Poller.RetryDueReviewAttempts(t.Context(), "acme/api", []GhPR{pr}, h.Cfg))
	id := h.drivePanelOutcome(t, "acme/api", pr.Number, pr.HeadRefOid, "done")
	h.Poller.HandleReviewCompleted(jobtest.CiEvent(id, "review.completed"))
	require.Len(t, *comments, 1)
	assert.Equal(t, "acme/api", (*comments)[0].Repo)
	assert.Equal(t, pr.Number, (*comments)[0].PR)
	failures, err = cistore.GetFailedReviewAttempts(h.DB, "acme/api")
	require.NoError(t, err)
	assert.Empty(t, failures)
}

func TestCIPollerHealthWaitsForInitialPoll(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newCIPollerHarness(t, "https://github.com/acme/api.git")
		h.Cfg.CI.Repos = []string{"acme/api"}
		h.Poller.RepoResolver.CanonicalRepoFn = nil
		release := make(chan struct{})
		h.Poller.ListOpenPRsFn = func(context.Context, string) ([]GhPR, error) {
			<-release
			return nil, nil
		}
		require.NoError(t, h.Poller.Start())
		defer h.Poller.Stop()
		synctest.Wait()
		healthy, _ := h.Poller.HealthCheck()
		assert.False(t, healthy, "starting a poller does not establish review health")
		ready, _ := h.Poller.ReadinessCheck()
		assert.False(t, ready)
		close(release)
		synctest.Wait()
		healthy, _ = h.Poller.HealthCheck()
		assert.True(t, healthy, "a completed initial poll establishes health")
		ready, _ = h.Poller.ReadinessCheck()
		assert.True(t, ready)
	})
}

func TestCIPollerRestartKeepsNonFailureOutcomesTerminal(t *testing.T) {
	for _, tc := range []struct {
		name            string
		member          jobtest.JobSpec
		outcome         string
		advisoryFailure bool
	}{
		{"empty", jobtest.JobSpec{Agent: "test", Status: "done", Output: " "}, cistore.PanelOutcomeNoReviewPosted, false},
		{"no verdict", jobtest.JobSpec{Agent: "test", Status: "failed", Error: reviewpkg.NoVerdictErrorPrefix + "empty output"}, cistore.PanelOutcomeNoReviewPosted, false},
		{"unreadable", jobtest.JobSpec{Agent: "test", Status: "failed", Error: reviewpkg.NoVerdictErrorPrefix + "unable to read the diff"}, cistore.PanelOutcomeNoReviewPosted, false},
		{"timeout", jobtest.JobSpec{Agent: "test", Status: "canceled", Error: reviewpkg.TimeoutErrorPrefix + "deadline"}, cistore.PanelOutcomeNoReviewPosted, false},
		{"posted", jobtest.JobSpec{Agent: "test", Status: "done", Output: "No issues found."}, cistore.PanelOutcomeReviewPosted, false},
		{"inaccessible", jobtest.JobSpec{Agent: "test", Status: "failed", Error: "model unavailable"}, cistore.PanelOutcomeAbandoned, false},
		{"no verdict with advisory failure", jobtest.JobSpec{Agent: "test", Status: "failed", Error: reviewpkg.NoVerdictErrorPrefix + "empty output"}, cistore.PanelOutcomeNoReviewPosted, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newCIPollerHarness(t, "https://github.com/acme/api.git")
			members := []jobtest.JobSpec{tc.member}
			if tc.advisoryFailure {
				members = append(members, jobtest.JobSpec{Agent: "test", Status: "failed", Error: "model unavailable", NonVoting: true})
			}
			panel, synth, _ := h.seedCIPanelRun(t, "acme/api", 7, "head-a", "base..head-a", members)
			h.markJobFailed(t, synth.ID, "no member output")
			// Prior attempts may have failed even when the final outcome is empty.
			require.NoError(t, cistore.DeferReviewAttempt(h.DB, "acme/api", 7, "head-a", "genuine", "old failure",
				&panel.PanelRunUUID, time.Now(), true))
			require.NoError(t, cistore.MarkPanelPosted(h.DB, panel.ID, tc.outcome, "", ""))
			require.NoError(t, h.Poller.Start())
			h.Poller.Stop()
			attempt, err := cistore.GetReviewAttempt(h.DB, "acme/api", 7, "head-a")
			require.NoError(t, err)
			assert.Equal(t, "done", attempt.State)
		})
	}
}
