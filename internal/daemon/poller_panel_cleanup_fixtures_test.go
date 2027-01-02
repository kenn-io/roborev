package daemon

import (
	"testing"
	"uuid"

	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/daemon/jobtest"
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

// backdateJobStartedAt forces a running job to appear to have consumed runtime
// beyond the CI batch timeout.
func (h *ciPollerHarness) backdateJobStartedAt(t *testing.T, jobID int64) {
	t.Helper()
	_, err := h.DB.ExecContext(t.Context(), "UPDATE review_jobs SET started_at = datetime('now','-1 hour') WHERE id = ?", jobID)
	require.NoError(t, err)
}
