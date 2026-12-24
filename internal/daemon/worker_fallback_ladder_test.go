package daemon

import (
	"encoding/json/v2"
	"testing"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/config"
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
				opts, err = panelSynthesisOpts(targetDescriptor{}, "full", run, config.SynthesisSpec{Agent: "pi", Model: "a", Fallbacks: targets, BackupAgent: "test"}, nil, config.DefaultConfig())
				require.NoError(t, err)
				opts.ClaimBlocked = false
			} else {
				raw, err := json.Marshal(config.ResolvedMember{Agent: "pi", Model: "a", Fallbacks: targets})
				require.NoError(t, err)
				opts = storage.EnqueueOpts{Agent: "pi", Model: "a", BackupAgent: "test", PanelRole: role, PanelMemberConfigJSON: string(raw)}
			}
			opts.RepoID, opts.GitRef = tc.Repo.ID, "abc1234"
			job, err := tc.DB.EnqueueJob(opts)
			require.NoError(t, err)
			for i, want := range []config.FallbackTarget{targets[0], targets[1], {Agent: "test"}} {
				claimed, err := tc.DB.ClaimJob(testWorkerID)
				require.NoError(t, err)
				require.NotNil(t, claimed)
				tc.Pool.failOrRetryInnerLocked(testWorkerID, claimed, claimed.Agent, "quota", true, &agent.LimitClassification{Kind: agent.LimitKindQuota})
				next, err := tc.DB.GetJobByID(job.ID)
				require.NoError(t, err)
				require.Equal(t, storage.JobStatusQueued, next.Status)
				require.Equal(t, want, config.FallbackTarget{Agent: next.Agent, Provider: next.Provider, Model: next.Model})
				assert.False(t, tc.Pool.jobCoolingDown(next, next.Agent))
				snapshot := jobFallbacks(next)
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
				assert.Empty(t, rerun.Provider)
				assert.JSONEq(t, opts.PanelMemberConfigJSON, rerun.PanelMemberConfigJSON)
			}
			backup, err := tc.DB.ClaimJob(testWorkerID)
			require.NoError(t, err)
			require.NotNil(t, backup)
			assert.False(t, tc.Pool.tryFailoverLocked(testWorkerID, backup, backup.Agent))
		})
	}
}

func TestPanelFallbackValidation(t *testing.T) {
	member := config.ResolvedMember{Name: "custom", Agent: "test", ReviewType: "custom", Fallbacks: []config.FallbackTarget{{Agent: "opencode"}}}
	cfg := config.DefaultConfig()
	_, _, _, _, err := resolvePanelMemberExecution(member, targetDescriptor{}, nil, cfg)
	require.ErrorContains(t, err, "opencode")
	_, _, _, _, err = (&CIPoller{}).resolveCIPanelMemberExecution(nil, cfg, member)
	require.ErrorContains(t, err, "opencode")
	member.ReviewType = "default"
	require.NoError(t, validateMemberFallbacks(member, agent.WorkflowConfig{}))
}
