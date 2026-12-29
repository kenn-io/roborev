package workerpool

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/daemon/jobtest"
	"go.kenn.io/roborev/internal/daemon/reviewplan"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

func TestLocalPanelFallbackThenWorkflowBackup(t *testing.T) {
	tc := newWorkerTestContext(t, 1)
	cfg := tc.Pool.CfgGetter.Config()
	cfg.ReviewAgent, cfg.ReviewModel = "test", "primary"
	cfg.ReviewBackupAgent, cfg.ReviewBackupModel = "test", "last"
	job, err := tc.DB.EnqueueJob(storage.EnqueueOpts{
		RepoID: tc.Repo.ID, GitRef: "abc1234", PanelRole: storage.PanelRoleMember,
		Agent: "test", Model: "primary", PanelMemberConfigJSON: `{"fallbacks":[{"agent":"test","model":"second"}]}`,
	})
	require.NoError(t, err)
	for _, want := range []string{"second", "last"} {
		claimed, err := tc.DB.ClaimJob(jobtest.TestWorkerID)
		require.NoError(t, err)
		require.NotNil(t, claimed)
		require.True(t, tc.Pool.TryFailoverLocked(jobtest.TestWorkerID, claimed, claimed.Agent, "unavailable"))
		next, err := tc.DB.GetJobByID(job.ID)
		require.NoError(t, err)
		assert.Equal(t, "test", next.Agent)
		assert.Equal(t, want, next.Model)
	}
}

func TestPanelMissingPrimaryCLI(t *testing.T) {
	tc := newWorkerTestContext(t, 1)
	tc.Pool.CfgGetter.Config().CodexCmd = t.TempDir() + "/missing"
	job, err := tc.DB.EnqueueJob(storage.EnqueueOpts{RepoID: tc.Repo.ID, GitRef: testutil.GetHeadSHA(t, tc.TmpDir), Agent: "codex", PanelRole: storage.PanelRoleMember, PanelMemberConfigJSON: `{"fallbacks":[{"agent":"test"}]}`})
	require.NoError(t, err)
	claimed, err := tc.DB.ClaimJob(jobtest.TestWorkerID)
	require.NoError(t, err)
	require.NotNil(t, claimed)
	tc.Pool.ProcessJob(jobtest.TestWorkerID, claimed)
	next, err := tc.DB.GetJobByID(job.ID)
	require.NoError(t, err)
	require.Equal(t, "test", next.Agent)
}

func TestWorkflowBackupWithoutFallbacksUsesReviewModel(t *testing.T) {
	tc := newWorkerTestContext(t, 1)
	cfg := tc.Pool.CfgGetter.Config()
	cfg.ReviewAgent, cfg.ReviewBackupAgent, cfg.ReviewModel = "test", "test", "configured"
	assert.Equal(t, "configured", tc.Pool.ResolveBackupModel(&storage.ReviewJob{Agent: "pi"}))
}

func TestPanelFallbackNestedName(t *testing.T) {
	const raw = `{"acp_agents":{"first":{},"fallback_progress":{"command":"review"}},"fallbacks":[{"agent":"test"}]}`
	s := JobFallbacks(&storage.ReviewJob{PanelMemberConfigJSON: raw})
	s.Progress = &reviewplan.FallbackProgress{Next: 1}
	encoded, err := s.encode()
	require.NoError(t, err)
	s = JobFallbacks(&storage.ReviewJob{PanelMemberConfigJSON: encoded})
	require.NotNil(t, s.Progress)
	s.Progress = nil
	got, err := s.encode()
	require.NoError(t, err)
	if got != raw {
		t.Errorf("fallback settings changed: got %q, want %q", got, raw)
	}
}
