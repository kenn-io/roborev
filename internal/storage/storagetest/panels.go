package storagetest

import (
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
)

// EnqueuePanelRun seeds a synthesis job (claim_blocked=1) plus n members
// for a run, returning the synthesis job and the member jobs.
func EnqueuePanelRun(t *testing.T, db *storage.DB, repoID int64, runUUID string, n int) (*storage.ReviewJob, []*storage.ReviewJob) {
	t.Helper()
	runID := TestUUID(runUUID)
	synth, err := db.EnqueueJob(storage.EnqueueOpts{
		RepoID: repoID, GitRef: "base..head", Agent: "test",
		JobType: storage.JobTypeSynthesis, PanelRunUUID: &runID, PanelRole: "synthesis",
		PanelName: "branch_final", ClaimBlocked: true,
	})
	require.NoError(t, err)
	members := make([]*storage.ReviewJob, n)
	for i := range n {
		m, err := db.EnqueueJob(storage.EnqueueOpts{
			RepoID: repoID, GitRef: "base..head", Agent: "test",
			JobType: storage.JobTypeRange, PanelRunUUID: &runID, PanelRole: "member",
			PanelMemberName: "m", PanelMemberIndex: i,
		})
		require.NoError(t, err)
		members[i] = m
	}
	return synth, members
}

func SetStatus(t *testing.T, db *storage.DB, jobID int64, status storage.JobStatus) {
	t.Helper()
	_, err := db.ExecContext(t.Context(), `UPDATE review_jobs SET status = ? WHERE id = ?`, string(status), jobID)
	require.NoError(t, err)
}
