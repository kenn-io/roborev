package daemon

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon/daemontest"
	"go.kenn.io/roborev/internal/daemon/events"
	"go.kenn.io/roborev/internal/daemon/hookrun"
	"go.kenn.io/roborev/internal/daemon/jobtest"
	"go.kenn.io/roborev/internal/daemon/workerpool"
	reviewpkg "go.kenn.io/roborev/internal/review"
	"go.kenn.io/roborev/internal/storage/cistore"
)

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
		broadcaster := events.NewBroadcaster()
		hooks := hookrun.NewHookRunner(daemontest.NewStaticConfig(h.Cfg), broadcaster, nil)
		defer hooks.Stop()
		subID, events := broadcaster.Subscribe("")
		defer broadcaster.Unsubscribe(subID)
		pool := workerpool.NewWorkerPool(h.DB, daemontest.NewStaticConfig(h.Cfg), 1, broadcaster, nil, nil)

		panel, _, members := h.seedCIPanelRun(t, "example/project", 1, "no-output", "base..no-output",
			[]jobtest.JobSpec{{Agent: "test", Status: "failed", Error: "agent execution failed"}})
		_, err := cistore.ReserveReviewAttempt(h.DB, "example/project", 1, "no-output", time.Now())
		require.NoError(t, err)
		_, err = h.DB.ExecContext(t.Context(), `UPDATE ci_pr_review_attempts SET consecutive_genuine_attempts = ?`,
			reviewpkg.DefaultRetrySchedule.GenuineMax-1)
		require.NoError(t, err)
		pool.BroadcastFailed(members[0], "test", "agent execution failed")
		h.Poller.HandleReviewFailed(<-events)
		hooks.WaitUntilIdle()
		synctest.Wait()
		require.Len(t, requests, 2)
		assert.ElementsMatch([]string{"/hook", "/discord"}, []string{<-requests, <-requests})

		require.NoError(t, h.DB.MaybeReleasePanelSynthesis(panel.PanelRunUUID))
		synth, err := h.DB.ClaimJob(jobtest.TestWorkerID)
		require.NoError(t, err)
		require.NotNil(t, synth)
		require.True(t, synth.IsSynthesisJob())
		pool.ProcessSynthesisJob(t.Context(), jobtest.TestWorkerID, synth)
		event := <-events
		assert.Equal("review.failed", event.Type)
		assert.Empty(event.Agent, "an uncalled synthesis agent is not blamed")
		h.Poller.HandleReviewFailed(event)
		hooks.WaitUntilIdle()
		synctest.Wait()
		assert.Empty(requests, "the parent does not duplicate member failure alerts")
		assert.Empty(*comments)
		require.Len(t, *statuses, 1)
		assert.Equal("error", (*statuses)[0].State)
		assert.True(h.panelPostedAt(t, panel.ID), "CI still receives the terminal event")
	})
}
