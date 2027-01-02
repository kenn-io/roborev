package cipoll

import (
	"database/sql"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/daemon/events"
	"go.kenn.io/roborev/internal/daemon/jobtest"
	reviewpkg "go.kenn.io/roborev/internal/review"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/cistore"
)

// seedBlockedPanelRun creates a CI panel run whose synthesis is claim-blocked
// (production layout) and drives each member to its spec'd terminal state. It
// mirrors seedCIPanelRun but keeps the synthesis gated so timeout/cleanup tests
// can observe MaybeReleasePanelSynthesis flipping claim_blocked off. Returns the
// panel row, the synthesis job, and the member jobs.
func (h *ciPollerHarness) seedBlockedPanelRun(
	t *testing.T, ghRepo string, pr int, headSHA, gitRef string, specs []jobtest.JobSpec,
) (*cistore.CIPanel, *storage.ReviewJob, []*storage.ReviewJob) {
	t.Helper()
	members := make([]storage.EnqueueOpts, 0, len(specs))
	for i, s := range specs {
		members = append(members, storage.EnqueueOpts{
			RepoID: h.Repo.ID, GitRef: gitRef, Agent: s.Agent, ReviewType: s.ReviewType,
			JobType: storage.JobTypeRange, PanelName: "ci", PanelMemberName: s.Agent,
			PanelMemberIndex: i, PanelMemberConfigJSON: s.PanelMemberConfigJSON,
		})
	}
	synthesis := storage.EnqueueOpts{
		RepoID: h.Repo.ID, GitRef: gitRef, Agent: "test", PanelName: "ci",
		JobType: storage.JobTypeSynthesis, ClaimBlocked: true,
	}
	created, memberJobs, synthJob, err := cistore.CreateCIPanelRun(h.DB, ghRepo, pr, headSHA, members, synthesis)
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
		case "running":
			h.markJobRunning(t, memberJobs[i].ID)
		}
	}

	panel, err := cistore.GetCIPanelByPRSHA(h.DB, ghRepo, pr, headSHA)
	require.NoError(t, err)
	return panel, synthJob, memberJobs
}

// jobStatus returns a job's current status.
func (h *ciPollerHarness) jobStatus(t *testing.T, jobID int64) storage.JobStatus {
	t.Helper()
	job, err := h.DB.GetJobByID(jobID)
	require.NoError(t, err)
	return job.Status
}

// synthBlocked reports whether the synthesis for a run is still claim-blocked.
func (h *ciPollerHarness) synthBlocked(t *testing.T, runUUID *uuid.UUID) bool {
	t.Helper()
	require.NotNil(t, runUUID)
	synth, err := h.DB.GetSynthesisJob(*runUUID)
	require.NoError(t, err)
	require.NotNil(t, synth)
	return synth.ClaimBlocked
}

// backdatePanelCreatedAt forces a panel row's created_at an hour into the past so
// the timeout sweep selects it.
func (h *ciPollerHarness) backdatePanelCreatedAt(t *testing.T, id int64) {
	t.Helper()
	_, err := h.DB.ExecContext(t.Context(), "UPDATE ci_pr_panels SET created_at = datetime('now','-1 hour') WHERE id = ?", id)
	require.NoError(t, err)
}

// backdateJobStartedAt forces a running job to appear to have consumed runtime
// beyond the CI batch timeout.
func (h *ciPollerHarness) backdateJobStartedAt(t *testing.T, jobID int64) {
	t.Helper()
	_, err := h.DB.ExecContext(t.Context(), "UPDATE review_jobs SET started_at = datetime('now','-1 hour') WHERE id = ?", jobID)
	require.NoError(t, err)
}

// TestSupersedePriorPanels covers the supersede sweep (F-supersede): a new HEAD
// for a PR cancels the prior run's synthesis AND members (parent-first), kills
// their workers, and deletes the stale mapping.
func TestSupersedePriorPanels(t *testing.T) {
	assert := assert.New(t)
	h := newCIPollerHarness(t, "https://github.com/acme/api.git")
	statuses := h.CaptureCommitStatuses()
	broadcaster := events.NewBroadcaster()
	_, events := broadcaster.Subscribe("")
	h.Poller.Broadcaster = broadcaster

	var canceled []int64
	var synthID int64
	var synthMappingActiveAtCancel bool
	h.Poller.JobCancelFn = func(jobID int64) {
		canceled = append(canceled, jobID)
		if jobID == synthID {
			_, err := cistore.GetActiveCIPanelByPRSHA(h.DB, "acme/api", 7, "oldsha")
			synthMappingActiveAtCancel = err == nil
			require.ErrorIs(t, err, sql.ErrNoRows, "mapping must be retired before synthesis cancel event can fire")
			h.Poller.HandleReviewCanceled(jobtest.CiEvent(jobID, "review.canceled"))
		}
	}

	panel, synth, members := h.seedBlockedPanelRun(t, "acme/api", 7, "oldsha", "base..oldsha",
		[]jobtest.JobSpec{{Agent: "test", ReviewType: "review"}}) // members left queued (cancelable)
	synthID = synth.ID
	require.Len(t, members, 1)
	attempt, err := cistore.GetReviewAttempt(h.DB, "acme/api", 7, "oldsha")
	require.NoError(t, err)
	require.NotNil(t, attempt, "panel run reserves an attempt row")

	require.NoError(t, h.Poller.supersedePriorPanelsContext(t.Context(), "acme/api", 7, "newsha", true))

	assert.Equal(storage.JobStatusCanceled, h.jobStatus(t, synth.ID), "old synthesis canceled")
	assert.Equal(storage.JobStatusCanceled, h.jobStatus(t, members[0].ID), "old member canceled")
	assert.Contains(canceled, synth.ID, "synthesis worker killed")
	assert.Contains(canceled, members[0].ID, "member worker killed")

	rows, err := cistore.GetActivePanelsForPR(h.DB, "acme/api", 7)
	require.NoError(t, err)
	assert.Empty(rows, "stale mapping deleted")
	assert.False(synthMappingActiveAtCancel, "synthesis cancellation must not observe an active stale mapping")
	attempt, err = cistore.GetReviewAttempt(h.DB, "acme/api", 7, "oldsha")
	require.NoError(t, err)
	assert.Nil(attempt, "superseding an old HEAD deletes its retry attempt row")
	require.Len(t, events, 2, "each canceled panel job should notify live clients")
	parentEvent := <-events
	memberEvent := <-events
	assert.Equal("review.canceled", parentEvent.Type)
	assert.Equal(synth.ID, parentEvent.JobID)
	assert.True(parentEvent.SuppressHooks, "CI maintenance events must not introduce hook executions")
	assert.Equal("review.canceled", memberEvent.Type)
	assert.Equal(members[0].ID, memberEvent.JobID)
	assert.True(memberEvent.SuppressHooks, "CI maintenance events must not introduce hook executions")
	jobtest.AssertPanelRetireReason(t, h.DB, panel.ID, "superseded")
	assert.Equal([]jobtest.CapturedStatus{{
		Repo:  "acme/api",
		SHA:   "oldsha",
		State: "success",
		Desc:  "Review canceled: superseded by new commit",
	}}, *statuses, "superseded commit must receive a terminal canceled status")
}

// TestExpireTimedOutPanelsLeavesRunAlone covers sweeps that must not expire an
// old panel: every member keeps its status, no worker is killed, and the
// synthesis stays blocked and uncanceled.
func TestExpireTimedOutPanelsLeavesRunAlone(t *testing.T) {
	done := jobtest.JobSpec{Agent: "codex", ReviewType: "review", Status: "done", Output: "finding"}
	running := jobtest.JobSpec{Agent: "gemini", ReviewType: "review", Status: "running"}
	for _, tc := range []struct {
		name    string
		timeout string
		specs   []jobtest.JobSpec
		// stale lists members whose started_at is backdated past the timeout.
		stale []int
	}{
		{
			name:    "queued member has no runtime yet",
			timeout: "15m",
			specs:   []jobtest.JobSpec{done, {Agent: "gemini", ReviewType: "review"}},
		},
		{
			// CI restart/backlog: an old panel row may have a member that only
			// just started. Timeout runs from member started_at, not panel
			// created_at.
			name:    "recently started member",
			timeout: "15m",
			specs:   []jobtest.JobSpec{done, running},
		},
		{
			// With no member done or failed, canceling would fabricate an
			// all-timeout-skip panel that synthesizes into a fake success.
			name:    "every member stuck",
			timeout: "1ms",
			specs:   []jobtest.JobSpec{{Agent: "codex", ReviewType: "review", Status: "running"}, running},
			stale:   []int{0, 1},
		},
		{
			// A quota failure is a skip downstream, not a postable result.
			name:    "only a quota failure is terminal",
			timeout: "1ms",
			specs: []jobtest.JobSpec{
				{Agent: "codex", ReviewType: "review", Status: "failed", Error: reviewpkg.QuotaErrorPrefix + "exhausted"},
				running,
			},
			stale: []int{1},
		},
		{
			name:    "only an allowed failure is terminal",
			timeout: "1ms",
			specs: []jobtest.JobSpec{
				{
					Agent: "pi", ReviewType: "review", Status: "failed", Error: "pi host disappeared",
					PanelMemberConfigJSON: `{"allow_failure":true}`,
				},
				{Agent: "codex", ReviewType: "review", Status: "running"},
			},
			stale: []int{1},
		},
		{name: "zero timeout disables the sweep", timeout: "0", specs: []jobtest.JobSpec{done, running}, stale: []int{1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			h := newCIPollerHarness(t, "https://github.com/acme/api.git")
			h.Cfg.CI.BatchTimeout = tc.timeout
			var canceled []int64
			h.Poller.JobCancelFn = func(jobID int64) { canceled = append(canceled, jobID) }

			panel, synth, members := h.seedBlockedPanelRun(t, "acme/api", 8, "headsha", "base..headsha", tc.specs)
			require.Len(t, members, len(tc.specs))
			h.backdatePanelCreatedAt(t, panel.ID)
			for _, i := range tc.stale {
				h.backdateJobStartedAt(t, members[i].ID)
			}
			before := make([]storage.JobStatus, len(members))
			for i, m := range members {
				before[i] = h.jobStatus(t, m.ID)
			}
			require.True(t, h.synthBlocked(t, synth.PanelRunUUID), "synthesis blocked before sweep")

			h.Poller.expireTimedOutPanels("acme/api", h.Cfg)

			for i, m := range members {
				assert.Equal(before[i], h.jobStatus(t, m.ID), "member %d status", i)
			}
			assert.Empty(canceled, "no worker killed")
			assert.True(h.synthBlocked(t, synth.PanelRunUUID), "synthesis stays blocked")
			assert.NotEqual(storage.JobStatusCanceled, h.jobStatus(t, synth.ID), "synthesis not canceled")
		})
	}
}

// TestExpireTimedOutPanels covers F5: a timed-out running member is canceled
// WITH the timeout prefix, the synthesis is NOT canceled, the synthesis releases
// (claim_blocked off), and the resulting member breakdown maps to a success
// commit status (timeout = skip, never failure).
func TestExpireTimedOutPanels(t *testing.T) {
	assert := assert.New(t)
	h := newCIPollerHarness(t, "https://github.com/acme/api.git")
	h.Cfg.CI.BatchTimeout = "15m"

	var canceled []int64
	h.Poller.JobCancelFn = func(jobID int64) { canceled = append(canceled, jobID) }

	panel, synth, members := h.seedBlockedPanelRun(t, "acme/api", 24, "headsha", "base..headsha",
		[]jobtest.JobSpec{
			{Agent: "codex", ReviewType: "review", Status: "done", Output: "finding"},
			{Agent: "gemini", ReviewType: "review", Status: "running"},
		})
	require.Len(t, members, 2)
	h.backdatePanelCreatedAt(t, panel.ID)
	h.backdateJobStartedAt(t, members[1].ID)
	require.True(t, h.synthBlocked(t, synth.PanelRunUUID), "synthesis blocked before sweep")

	h.Poller.expireTimedOutPanels("acme/api", h.Cfg)

	hung, err := h.DB.GetJobByID(members[1].ID)
	require.NoError(t, err)
	assert.Equal(storage.JobStatusCanceled, hung.Status, "timed-out member canceled")
	assert.True(strings.HasPrefix(hung.Error, reviewpkg.TimeoutErrorPrefix),
		"member tagged with timeout prefix, got %q", hung.Error)
	assert.Contains(canceled, members[1].ID, "timed-out member worker killed")

	assert.NotEqual(storage.JobStatusCanceled, h.jobStatus(t, synth.ID), "synthesis not canceled")
	assert.NotContains(canceled, synth.ID, "synthesis worker not killed")
	assert.False(h.synthBlocked(t, synth.PanelRunUUID), "synthesis released after members terminal")

	// The member breakdown yields success (timeout = skip, not failure/error).
	require.NotNil(t, synth.PanelRunUUID)
	reviews, err := h.DB.GetPanelMemberReviews(*synth.PanelRunUUID)
	require.NoError(t, err)
	state, _ := panelCommitStatus(reviews)
	assert.Equal("success", state, "timeout skip keeps success, never failure")
}

// TestCleanupClosedPRPanels covers F13: a pending run whose PR is closed has its
// synthesis+members canceled (parent-first) and its mapping retired.
func TestCleanupClosedPRPanels(t *testing.T) {
	assert := assert.New(t)
	h := newCIPollerHarness(t, "https://github.com/acme/api.git")
	statuses := h.CaptureCommitStatuses()
	h.Poller.IsPROpenFn = func(string, int) bool { return false } // PR is closed
	broadcaster := events.NewBroadcaster()
	_, events := broadcaster.Subscribe("")
	h.Poller.Broadcaster = broadcaster

	var canceled []int64
	h.Poller.JobCancelFn = func(jobID int64) {
		canceled = append(canceled, jobID)
		h.Poller.HandleReviewCanceled(jobtest.CiEvent(jobID, "review.canceled"))
	}

	panel, synth, members := h.seedBlockedPanelRun(t, "acme/api", 10, "headsha", "base..headsha",
		[]jobtest.JobSpec{{Agent: "test", ReviewType: "review"}})
	require.Len(t, members, 1)

	openPRs := map[int]bool{} // PR 10 absent → not open
	h.Poller.CleanupClosedPRPanels(t.Context(), "acme/api", openPRs)

	assert.Equal(storage.JobStatusCanceled, h.jobStatus(t, synth.ID), "synthesis canceled")
	assert.Equal(storage.JobStatusCanceled, h.jobStatus(t, members[0].ID), "member canceled")
	assert.Contains(canceled, synth.ID, "synthesis worker killed")

	rows, err := cistore.GetActivePanelsForPR(h.DB, "acme/api", 10)
	require.NoError(t, err)
	assert.Empty(rows, "closed-PR mapping retired")
	jobtest.AssertPanelRetireReason(t, h.DB, panel.ID, "closed_pr")
	require.Len(t, events, 2, "each canceled panel job should notify live clients")
	parentEvent := <-events
	memberEvent := <-events
	assert.Equal("review.canceled", parentEvent.Type)
	assert.Equal(synth.ID, parentEvent.JobID)
	assert.True(parentEvent.SuppressHooks, "CI maintenance events must not introduce hook executions")
	assert.Equal("review.canceled", memberEvent.Type)
	assert.Equal(members[0].ID, memberEvent.JobID)
	assert.True(memberEvent.SuppressHooks, "CI maintenance events must not introduce hook executions")
	assert.Equal([]jobtest.CapturedStatus{{
		Repo:  "acme/api",
		SHA:   "headsha",
		State: "success",
		Desc:  "Review canceled: pull request closed",
	}}, *statuses, "closed PR commit must receive a terminal canceled status")
}

// TestCleanupClosedPRPanelsKeepsOpenPR verifies a still-open PR's run is left
// intact: neither the open-PR map nor the callIsPROpen double-check flags it.
func TestCleanupClosedPRPanelsKeepsOpenPR(t *testing.T) {
	h := newCIPollerHarness(t, "https://github.com/acme/api.git")
	h.Poller.IsPROpenFn = func(string, int) bool { return true } // still open per double-check

	_, synth, members := h.seedBlockedPanelRun(t, "acme/api", 11, "headsha", "base..headsha",
		[]jobtest.JobSpec{{Agent: "test", ReviewType: "review"}})

	openPRs := map[int]bool{} // absent from list, but callIsPROpen confirms open
	h.Poller.CleanupClosedPRPanels(t.Context(), "acme/api", openPRs)

	assert.NotEqual(t, storage.JobStatusCanceled, h.jobStatus(t, synth.ID), "open-PR synthesis kept")
	assert.Equal(t, storage.JobStatusQueued, h.jobStatus(t, members[0].ID), "open-PR member kept")
	rows, err := cistore.GetActivePanelsForPR(h.DB, "acme/api", 11)
	require.NoError(t, err)
	assert.Len(t, rows, 1, "open-PR mapping kept")
}

func TestSupersedeDeferredPanelClearsPendingStatusOnce(t *testing.T) {
	h := newCIPollerHarness(t, "https://github.com/acme/api.git")
	statuses := h.CaptureCommitStatuses()

	panel, synth, _ := h.seedBlockedPanelRun(t, "acme/api", 12, "oldsha", "base..oldsha",
		[]jobtest.JobSpec{{Agent: "test", ReviewType: "review", Status: "failed", Error: "provider 503"}})
	h.markJobCanceled(t, synth.ID, "deferred")
	require.NoError(t, cistore.DeferReviewAttempt(h.DB, "acme/api", 12, "oldsha", "transient", "provider 503", &panel.PanelRunUUID, time.Now().Add(time.Minute), false))
	require.NoError(t, cistore.MarkPanelRetired(h.DB, panel.ID, cistore.PanelRetireReasonDeferredRetry))

	require.NoError(t, h.Poller.supersedePriorPanelsContext(t.Context(), "acme/api", 12, "sha2", true))
	assert.Equal(t, []jobtest.CapturedStatus{{
		Repo:  "acme/api",
		SHA:   "oldsha",
		State: "success",
		Desc:  "Review canceled: superseded by new commit",
	}}, *statuses)

	*statuses = nil
	require.NoError(t, h.Poller.supersedePriorPanelsContext(t.Context(), "acme/api", 12, "sha3", true))
	assert.Empty(t, *statuses, "already-cleared superseded commit must not receive duplicate statuses")
}

func TestSupersedeDoesNotOverwritePostedReviewStatus(t *testing.T) {
	h := newCIPollerHarness(t, "https://github.com/acme/api.git")
	statuses := h.CaptureCommitStatuses()

	// Prior posted review on oldsha, retired by an explicit rerun that later gets superseded.
	postedPanel, _, _ := h.seedCIPanelRun(t, "acme/api", 13, "oldsha", "base..oldsha",
		[]jobtest.JobSpec{{Agent: "test", ReviewType: "review", Status: "done", Output: "No issues found."}})
	require.NoError(t, cistore.MarkPanelPosted(h.DB, postedPanel.ID, cistore.PanelOutcomeReviewPosted, "success", "Review complete"))
	_, err := h.DB.ExecContext(t.Context(), `UPDATE ci_pr_panels SET retired_at = datetime('now') WHERE id = ?`, postedPanel.ID)
	require.NoError(t, err)

	_, _, _ = h.seedBlockedPanelRun(t, "acme/api", 13, "oldsha", "base..oldsha",
		[]jobtest.JobSpec{{Agent: "test", ReviewType: "review"}})

	require.NoError(t, h.Poller.supersedePriorPanelsContext(t.Context(), "acme/api", 13, "newsha", true))
	assert.Empty(t, *statuses, "must not overwrite an already-posted review status on oldsha")
}

func TestCancelClosedPRWithDeferredAndActiveRetryPublishesStatus(t *testing.T) {
	h := newCIPollerHarness(t, "https://github.com/acme/api.git")
	h.Poller.IsPROpenFn = func(string, int) bool { return false }
	statuses := h.CaptureCommitStatuses()

	// Seed a retired deferred_retry panel followed by an active retry panel on the same SHA.
	deferred, deferredSynth, _ := h.seedBlockedPanelRun(t, "acme/api", 14, "retrysha", "base..retrysha",
		[]jobtest.JobSpec{{Agent: "test", ReviewType: "review", Status: "failed", Error: "provider 503"}})
	h.markJobCanceled(t, deferredSynth.ID, "deferred")
	require.NoError(t, cistore.MarkPanelRetired(h.DB, deferred.ID, cistore.PanelRetireReasonDeferredRetry))

	_, _, _ = h.seedBlockedPanelRun(t, "acme/api", 14, "retrysha", "base..retrysha",
		[]jobtest.JobSpec{{Agent: "test", ReviewType: "review"}})

	h.Poller.CleanupClosedPRPanels(t.Context(), "acme/api", map[int]bool{})
	assert.Equal(t, []jobtest.CapturedStatus{{
		Repo:  "acme/api",
		SHA:   "retrysha",
		State: "success",
		Desc:  "Review canceled: pull request closed",
	}}, *statuses, "closing a PR with both deferred and active rows on one SHA must publish canceled status")
}

func TestCanceledStatusGuardsAgainstFailureOutcomeAndSiblingPR(t *testing.T) {
	t.Run("canceling rerun does not overwrite prior giveup_posted failure", func(t *testing.T) {
		h := newCIPollerHarness(t, "https://github.com/acme/api.git")
		statuses := h.CaptureCommitStatuses()

		failedPanel, _, _ := h.seedCIPanelRun(t, "acme/api", 15, "failsha", "base..failsha",
			[]jobtest.JobSpec{{Agent: "test", ReviewType: "review", Status: "failed", Error: "boom"}})
		require.NoError(t, cistore.MarkPanelPosted(h.DB, failedPanel.ID, cistore.PanelOutcomeGiveupPosted, "error", "All reviews failed"))
		_, err := h.DB.ExecContext(t.Context(), `UPDATE ci_pr_panels SET retired_at = datetime('now') WHERE id = ?`, failedPanel.ID)
		require.NoError(t, err)

		_, rerunSynth, _ := h.seedBlockedPanelRun(t, "acme/api", 15, "failsha", "base..failsha",
			[]jobtest.JobSpec{{Agent: "test", ReviewType: "review"}})
		h.markJobCanceled(t, rerunSynth.ID, "user canceled")
		h.Poller.HandleReviewCanceled(jobtest.CiEvent(rerunSynth.ID, "review.canceled"))

		assert.Empty(t, *statuses, "must not clobber a prior giveup_posted error status")
	})

	t.Run("closing PR 7 does not overwrite PR 8 sharing the same head SHA", func(t *testing.T) {
		h := newCIPollerHarness(t, "https://github.com/acme/api.git")
		h.Poller.IsPROpenFn = func(_ string, pr int) bool { return pr == 8 }
		statuses := h.CaptureCommitStatuses()

		_, _, _ = h.seedBlockedPanelRun(t, "acme/api", 7, "sharedsha", "base..sharedsha",
			[]jobtest.JobSpec{{Agent: "test", ReviewType: "review"}})
		pr8Panel, _, _ := h.seedCIPanelRun(t, "acme/api", 8, "sharedsha", "base..sharedsha",
			[]jobtest.JobSpec{{Agent: "test", ReviewType: "review", Status: "done", Output: "finding"}})
		require.NoError(t, cistore.MarkPanelPosted(h.DB, pr8Panel.ID, cistore.PanelOutcomeReviewPosted, "failure", "Review failed"))

		h.Poller.CleanupClosedPRPanels(t.Context(), "acme/api", map[int]bool{8: true})
		assert.Empty(t, *statuses, "closing PR 7 must not overwrite PR 8's commit status on the same SHA")
	})
}

func TestCanceledStatusRetriesAfterTransientGitHubError(t *testing.T) {
	h := newCIPollerHarness(t, "https://github.com/acme/api.git")
	h.Poller.IsPROpenFn = func(string, int) bool { return false }

	attempts := 0
	var delivered []jobtest.CapturedStatus
	h.Poller.SetCommitStatusFn = func(repo, sha, state, desc string) error {
		attempts++
		if attempts == 1 {
			return assert.AnError
		}
		delivered = append(delivered, jobtest.CapturedStatus{Repo: repo, SHA: sha, State: state, Desc: desc})
		return nil
	}

	_, _, _ = h.seedBlockedPanelRun(t, "acme/api", 16, "retry-5xx-sha", "base..retry-5xx-sha",
		[]jobtest.JobSpec{{Agent: "test", ReviewType: "review"}})

	h.Poller.CleanupClosedPRPanels(t.Context(), "acme/api", map[int]bool{})
	assert.Equal(t, 1, attempts)
	assert.Empty(t, delivered)

	// Next poll retries the persisted canceled status and acknowledges it.
	h.Poller.retryFinalPanelStatuses("acme/api")
	assert.Equal(t, []jobtest.CapturedStatus{{
		Repo:  "acme/api",
		SHA:   "retry-5xx-sha",
		State: "success",
		Desc:  "Review canceled: pull request closed",
	}}, delivered)

	// Subsequent retry pass is a no-op once delivered.
	h.Poller.retryFinalPanelStatuses("acme/api")
	assert.Equal(t, 2, attempts)
}
