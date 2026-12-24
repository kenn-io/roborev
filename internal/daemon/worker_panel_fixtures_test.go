package daemon

import (
	"encoding/json"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon/jobtest"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

// enqueuePanelRun builds and enqueues a panel run (members + gated synthesis)
// for the given members against the repo HEAD. It returns the run UUID, the
// member jobs, and the synthesis job.
func enqueuePanelRun(
	t *testing.T, tc *workerTestContext, panelName string, members []jobtest.MemberSpec,
) (uuid.UUID, []*storage.ReviewJob, *storage.ReviewJob) {
	t.Helper()
	sha := testutil.GetHeadSHA(t, tc.TmpDir)
	commit, err := tc.DB.GetOrCreateCommit(tc.Repo.ID, sha, "Author", "Subject", time.Now())
	require.NoError(t, err)

	runUUID := uuid.New()
	opts := make([]storage.EnqueueOpts, 0, len(members))
	for i, m := range members {
		cfgJSON, err := json.Marshal(config.ResolvedMember{
			Name:         m.Name,
			ReviewType:   m.ReviewType,
			Index:        i,
			Agent:        m.Agent,
			Instructions: m.Instructions,
			Timeout:      m.Timeout,
			NonVoting:    m.NonVoting,
			AllowFailure: m.AllowFailure,
		})
		require.NoError(t, err)
		opts = append(opts, storage.EnqueueOpts{
			RepoID:                tc.Repo.ID,
			CommitID:              commit.ID,
			GitRef:                sha,
			Agent:                 m.Agent,
			ReviewType:            m.ReviewType,
			JobType:               storage.JobTypeReview,
			PanelRunUUID:          &runUUID,
			PanelRole:             storage.PanelRoleMember,
			PanelName:             panelName,
			PanelMemberName:       m.Name,
			PanelMemberIndex:      i,
			PanelMemberConfigJSON: string(cfgJSON),
			NonVoting:             m.NonVoting,
		})
	}
	synthesis := storage.EnqueueOpts{
		RepoID:       tc.Repo.ID,
		CommitID:     commit.ID,
		GitRef:       sha,
		Agent:        "test",
		PanelRunUUID: &runUUID,
		PanelRole:    storage.PanelRoleSynthesis,
		PanelName:    panelName,
	}
	memberJobs, synthJob, err := tc.DB.EnqueuePanelRun(opts, synthesis)
	require.NoError(t, err)
	require.Len(t, memberJobs, len(members))
	require.NotNil(t, synthJob)
	return runUUID, memberJobs, synthJob
}
