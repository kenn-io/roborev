package daemon

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/daemon/cipoll"
	"go.kenn.io/roborev/internal/daemon/events"
	"go.kenn.io/roborev/internal/daemon/jobtest"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/storage/cistore"
)

func TestCIPanelSuppressedRerunCancellation(t *testing.T) {
	h := newCIPollerHarness(t, "https://github.com/acme/api.git")
	clean := false
	h.Cfg.CI.CommentWhenClean = &clean
	comments := h.CaptureComments()
	h.CaptureCommitStatuses()
	panel, synth, _ := h.seedCIPanelRun(t, "acme/api", 7, "head-a", "base..head-a", []jobtest.JobSpec{{Agent: "test", Status: "done", Output: "No issues found."}})
	h.completeSynthesisWithReview(t, synth.ID, "No issues found.")
	// This fixture has a structured empty result, rather than clean-looking prose.
	_, err := h.DB.ExecContext(t.Context(), `UPDATE reviews SET structured_output = ? WHERE job_id = ?`, `{"schema_version":2,"summary":"Clean.","verdict":"pass","findings":[]}`, synth.ID)
	require.NoError(t, err)
	h.Poller.HandleReviewCompleted(jobtest.CiEvent(synth.ID, "review.completed"))
	assert.Empty(t, *comments)
	// Successful suppression must clear stale attempt failures when rerunning.
	_, err = h.DB.ExecContext(t.Context(), `UPDATE ci_pr_review_attempts SET last_error_class='genuine',last_error_excerpt='old error' WHERE github_repo='acme/api'`)
	require.NoError(t, err)
	server := newServerWithLogs(h.DB, h.Cfg, "", events.NewMemoryErrorLog(), events.NewMemoryActivityLog())
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	rerun, err := server.humaRerunJob(t.Context(), &daemonapi.RerunJobInput{Body: daemonapi.RerunJobRequest{JobID: synth.ID}})
	require.NoError(t, err)
	attempt, err := cistore.GetReviewAttempt(h.DB, "acme/api", 7, "head-a")
	require.NoError(t, err)
	assert.Empty(t, attempt.LastErrorClass)
	assert.Empty(t, attempt.LastErrorExcerpt)
	_, err = server.humaCancelJob(t.Context(), &daemonapi.CancelJobInput{Body: daemonapi.CancelJobRequest{JobID: rerun.Body.JobID}})
	require.NoError(t, err)
	reviewed, _, err := h.Poller.AlreadyReviewedPR("acme/api", cipoll.GhPR{Number: 7, HeadRefOid: "head-a"})
	require.NoError(t, err)
	assert.True(t, reviewed)
	original, err := cistore.GetCIPanelBySynthesisJobID(h.DB, synth.ID)
	require.NoError(t, err)
	assert.Equal(t, panel.ID, original.ID)
	assert.Equal(t, "review_suppressed", *original.Outcome)
}
