package daemon

import (
	"encoding/json/v2"
	"testing"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon/cipoll"
	"go.kenn.io/roborev/internal/daemon/jobtest"
	"go.kenn.io/roborev/internal/daemon/workerpool"
	"go.kenn.io/roborev/internal/storage"
)

func TestPanelFallbacksAfterQuota(t *testing.T) {
	for _, role := range []string{storage.PanelRoleMember, storage.PanelRoleSynthesis} {
		t.Run(role, func(t *testing.T) {
			tc := newWorkerTestContext(t, 1)
			targets := []config.FallbackTarget{{Agent: "pi", Provider: "second", Model: "b"}, {Agent: "opencode", Model: "c"}, {Agent: "opencode", Model: "c"}}
			run := uuid.New()
			var opts storage.EnqueueOpts
			if role == storage.PanelRoleSynthesis {
				var err error
				opts, err = panelSynthesisOpts(cipoll.TargetDescriptor{}, "full", run, config.SynthesisSpec{Agent: "pi", Model: "a", Fallbacks: targets, BackupAgent: "opencode", BackupModel: "d"}, nil, config.DefaultConfig())
				require.NoError(t, err)
				opts.ClaimBlocked = false
			} else {
				raw, err := json.Marshal(config.ResolvedMember{Agent: "pi", Model: "a", Fallbacks: targets})
				require.NoError(t, err)
				opts = storage.EnqueueOpts{Agent: "pi", Model: "a", Provider: "first", BackupAgent: "pi", BackupModel: "d", PanelRole: role, PanelMemberConfigJSON: string(raw)}
			}
			opts.RepoID, opts.GitRef = tc.Repo.ID, "abc1234"
			job, err := tc.DB.EnqueueJob(opts)
			require.NoError(t, err)
			for i, want := range []config.FallbackTarget{targets[0], targets[1], {Agent: opts.BackupAgent, Provider: opts.Provider, Model: "d"}} {
				claimed, err := tc.DB.ClaimJob(jobtest.TestWorkerID)
				require.NoError(t, err)
				require.NotNil(t, claimed)
				tc.Pool.FailOrRetryInnerLocked(jobtest.TestWorkerID, claimed, claimed.Agent, "quota", true, &agent.LimitClassification{Kind: agent.LimitKindQuota})
				next, err := tc.DB.GetJobByID(job.ID)
				require.NoError(t, err)
				require.Equal(t, storage.JobStatusQueued, next.Status)
				require.Equal(t, want, config.FallbackTarget{Agent: next.Agent, Provider: next.Provider, Model: next.Model})
				assert.False(t, tc.Pool.JobCoolingDown(next, next.Agent))
				snapshot := workerpool.JobFallbacks(next)
				require.NotNil(t, snapshot.Progress)
				assert.Equal(t, []int{1, 2, 4}[i], snapshot.Progress.Next)
				var rerun storage.EnqueueOpts
				if role == storage.PanelRoleMember {
					rerun = panelRerunMemberOpts(*next, run, "", nil, "")
				} else {
					rerun = panelRerunSynthesisOpts(next, run, "", nil, "")
				}
				assert.Equal(t, "pi", rerun.Agent)
				assert.Equal(t, "a", rerun.Model)
				assert.Equal(t, opts.Provider, rerun.Provider)
				assert.False(t, tc.Pool.JobCoolingDown(&storage.ReviewJob{Agent: rerun.Agent, PanelMemberConfigJSON: rerun.PanelMemberConfigJSON}, rerun.Agent))
				assert.Equal(t, opts.PanelMemberConfigJSON, rerun.PanelMemberConfigJSON)
			}
			backup, err := tc.DB.ClaimJob(jobtest.TestWorkerID)
			require.NoError(t, err)
			require.NotNil(t, backup)
			assert.False(t, tc.Pool.TryFailoverLocked(jobtest.TestWorkerID, backup, backup.Agent))
		})
	}
}

func TestSynthesisBackupAfterQuota(t *testing.T) {
	for _, tt := range []struct {
		name      string
		backup    string
		fallbacks []config.FallbackTarget
	}{
		{"already listed", "b", []config.FallbackTarget{{Agent: "pi", Model: "b"}, {Agent: "pi", Model: "c"}}},
		{"different model", "b", nil},
		{"different provider", "b", []config.FallbackTarget{{Agent: "pi", Model: "b", Provider: "second"}}},
		{"already tried primary", "a", []config.FallbackTarget{{Agent: "pi", Model: "b"}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tc := newWorkerTestContext(t, 1)
			opts, err := panelSynthesisOpts(cipoll.TargetDescriptor{}, "full", uuid.New(), config.SynthesisSpec{Agent: "pi", Model: "a", Fallbacks: tt.fallbacks, BackupAgent: "pi", BackupModel: tt.backup}, nil, config.DefaultConfig())
			require.NoError(t, err)
			opts.RepoID, opts.GitRef, opts.ClaimBlocked = tc.Repo.ID, "abc1234", false
			job, err := tc.DB.EnqueueJob(opts)
			require.NoError(t, err)
			for i := 0; i <= len(tt.fallbacks); i++ {
				claimed, err := tc.DB.ClaimJob(jobtest.TestWorkerID)
				require.NoError(t, err)
				require.NotNil(t, claimed)
				tc.Pool.FailOrRetryInnerLocked(jobtest.TestWorkerID, claimed, claimed.Agent, "quota", true, &agent.LimitClassification{Kind: agent.LimitKindQuota})
			}
			next, err := tc.DB.GetJobByID(job.ID)
			require.NoError(t, err)
			if tt.backup == "a" || tt.name == "already listed" {
				assert.Equal(t, storage.JobStatusFailed, next.Status)
				return
			}
			require.Equal(t, storage.JobStatusQueued, next.Status)
			assert.Equal(t, tt.backup, next.Model)
			assert.Empty(t, next.Provider)
			assert.False(t, tc.Pool.JobCoolingDown(next, next.Agent))
		})
	}
}

func TestSynthesisBackupRunsOnceWithProvider(t *testing.T) {
	tc := newWorkerTestContext(t, 1)
	opts, err := panelSynthesisOpts(cipoll.TargetDescriptor{}, "full", uuid.New(), config.SynthesisSpec{Agent: "pi", Model: "a", BackupAgent: "opencode", BackupModel: "b"}, nil, config.DefaultConfig())
	require.NoError(t, err)
	opts.RepoID, opts.GitRef, opts.ClaimBlocked = tc.Repo.ID, "abc1234", false
	opts.Provider = "p1"
	_, err = tc.DB.EnqueueJob(opts)
	require.NoError(t, err)
	primary, err := tc.DB.ClaimJob(jobtest.TestWorkerID)
	require.NoError(t, err)
	require.True(t, tc.Pool.TryFailoverLocked(jobtest.TestWorkerID, primary, primary.Agent))
	backup, err := tc.DB.ClaimJob(jobtest.TestWorkerID)
	require.NoError(t, err)
	require.Equal(t, "p1", backup.Provider)
	require.False(t, tc.Pool.TryFailoverLocked(jobtest.TestWorkerID, backup, backup.Agent))
}

func TestRerunSynthesisWithOnlyFallbackProgress(t *testing.T) {
	job := &storage.ReviewJob{Agent: "pi", Model: "backup", PanelMemberConfigJSON: `{"fallback_progress":{"primary":{"agent":"pi","model":"original"},"next":1}}`}
	opts := panelRerunSynthesisOpts(job, uuid.New(), "", nil, "")
	assert.Equal(t, "original", opts.Model)
	assert.Equal(t, "{}", opts.PanelMemberConfigJSON)
}

func TestPanelDifferentAgentBackupRestoresPrimaryOnRerun(t *testing.T) {
	for _, role := range []string{storage.PanelRoleMember, storage.PanelRoleSynthesis} {
		t.Run(role, func(t *testing.T) {
			tc := newWorkerTestContext(t, 1)
			run := uuid.New()
			opts := storage.EnqueueOpts{
				RepoID: tc.Repo.ID, GitRef: "abc1234",
				Agent: "pi", Model: "primary-model", Provider: "p1",
				BackupAgent: "opencode", BackupModel: "backup-model",
				PanelRole: role,
			}
			job, err := tc.DB.EnqueueJob(opts)
			require.NoError(t, err)
			claimed, err := tc.DB.ClaimJob(jobtest.TestWorkerID)
			require.NoError(t, err)
			require.Equal(t, job.ID, claimed.ID)

			require.True(t, tc.Pool.TryFailoverLocked(jobtest.TestWorkerID, claimed, claimed.Agent))
			failedOver, err := tc.DB.GetJobByID(job.ID)
			require.NoError(t, err)
			assert.Equal(t, "opencode", failedOver.Agent)
			assert.Equal(t, "backup-model", failedOver.Model)

			var rerun storage.EnqueueOpts
			if role == storage.PanelRoleMember {
				rerun = panelRerunMemberOpts(*failedOver, run, "", nil, "")
			} else {
				rerun = panelRerunSynthesisOpts(failedOver, run, "", nil, "")
			}
			assert.Equal(t, "pi", rerun.Agent)
			assert.Equal(t, "primary-model", rerun.Model)
			assert.Equal(t, "p1", rerun.Provider)
		})
	}
}
