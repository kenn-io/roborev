package daemon

import (
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/daemon/jobtest"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/cistore"
)

// seedCIPanelRun creates a ci_pr_panels mapping with a member + synthesis run
// (via CreateCIPanelRun) and drives each member to its spec'd terminal state.
// The synthesis job is left blocked/queued; callers complete or fail it to pick
// the posting body source. Returns the panel row, synthesis job, and members.
func (h *ciPollerHarness) seedCIPanelRun(
	t *testing.T, ghRepo string, pr int, headSHA, gitRef string, specs []jobtest.JobSpec,
) (*cistore.CIPanel, *storage.ReviewJob, []*storage.ReviewJob) {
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
		}
	}

	panel, err := cistore.GetCIPanelByPRSHA(h.DB, ghRepo, pr, headSHA)
	require.NoError(t, err)
	return panel, synthJob, memberJobs
}

// completeSynthesisWithReview drives the synthesis job to done with a stored
// review output (the verify-dedupe / passthrough success path).
func (h *ciPollerHarness) completeSynthesisWithReview(t *testing.T, jobID int64, output string) {
	t.Helper()
	h.markJobDoneWithReview(t, jobID, "test", output)
}

// panelPostedAt reports whether the panel row's posted_at is set.
func (h *ciPollerHarness) panelPostedAt(t *testing.T, id int64) bool {
	t.Helper()
	var postedAt *string
	err := h.DB.QueryRowContext(t.Context(), `SELECT posted_at FROM ci_pr_panels WHERE id = ?`, id).Scan(&postedAt)
	require.NoError(t, err)
	return postedAt != nil
}

// panelRetiredAt reports whether the panel row's retired_at is set.
func (h *ciPollerHarness) panelRetiredAt(t *testing.T, id int64) bool {
	t.Helper()
	var retiredAt *string
	err := h.DB.QueryRowContext(t.Context(), `SELECT retired_at FROM ci_pr_panels WHERE id = ?`, id).Scan(&retiredAt)
	require.NoError(t, err)
	return retiredAt != nil
}
