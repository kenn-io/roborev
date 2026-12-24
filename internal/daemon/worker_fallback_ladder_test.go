package daemon

import (
	"encoding/json/v2"
	"os"
	"path/filepath"
	"testing"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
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
				opts, err = panelSynthesisOpts(targetDescriptor{}, "full", run, config.SynthesisSpec{Agent: "pi", Model: "a", Fallbacks: targets, BackupAgent: "opencode", BackupModel: "d"}, nil, config.DefaultConfig())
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
				claimed, err := tc.DB.ClaimJob(testWorkerID)
				require.NoError(t, err)
				require.NotNil(t, claimed)
				tc.Pool.failOrRetryInnerLocked(testWorkerID, claimed, claimed.Agent, "quota", true, &agent.LimitClassification{Kind: agent.LimitKindQuota})
				next, err := tc.DB.GetJobByID(job.ID)
				require.NoError(t, err)
				require.Equal(t, storage.JobStatusQueued, next.Status)
				require.Equal(t, want, config.FallbackTarget{Agent: next.Agent, Provider: next.Provider, Model: next.Model})
				assert.False(t, tc.Pool.isJobCoolingDown(next, tc.Pool.cfgGetter.Config()))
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
				assert.Equal(t, opts.Provider, rerun.Provider)
				assert.False(t, tc.Pool.isJobCoolingDown(&storage.ReviewJob{Agent: rerun.Agent, PanelMemberConfigJSON: rerun.PanelMemberConfigJSON}, tc.Pool.cfgGetter.Config()))
				assert.Equal(t, opts.PanelMemberConfigJSON, rerun.PanelMemberConfigJSON)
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
	require.ErrorIs(t, err, errNoCIAgent)
	member.ReviewType = "default"
	require.NoError(t, agent.ValidateMemberFallbacks(member, agent.WorkflowConfig{}))
}

func TestUnavailablePanelPrimaryKeepsFallbackOrder(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.CodexCmd = t.TempDir() + "/missing"
	cfg.ReviewBackupModel = "last"
	member := config.ResolvedMember{Name: "bug", Agent: "codex", AgentExplicit: true, Model: "primary", ModelExplicit: true, ReviewType: "default", Fallbacks: []config.FallbackTarget{{Agent: "test", Model: "first"}}}
	for _, backup := range []string{"test", "codex"} {
		cfg.ReviewBackupAgent = backup
		for _, ci := range []bool{false, true} {
			var got, model, last, lastModel string
			var err error
			if ci {
				got, model, last, lastModel, err = (&CIPoller{}).resolveCIPanelMemberExecution(nil, cfg, member)
			} else {
				got, model, last, lastModel, err = resolvePanelMemberExecution(member, targetDescriptor{}, nil, cfg)
			}
			require.NoError(t, err)
			assert.Equal(t, "codex", got)
			assert.Equal(t, "primary", model)
			assert.Equal(t, backup, last)
			assert.Equal(t, "last", lastModel)
		}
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
			opts, err := panelSynthesisOpts(targetDescriptor{}, "full", uuid.New(), config.SynthesisSpec{Agent: "pi", Model: "a", Fallbacks: tt.fallbacks, BackupAgent: "pi", BackupModel: tt.backup}, nil, config.DefaultConfig())
			require.NoError(t, err)
			opts.RepoID, opts.GitRef, opts.ClaimBlocked = tc.Repo.ID, "abc1234", false
			job, err := tc.DB.EnqueueJob(opts)
			require.NoError(t, err)
			for i := 0; i <= len(tt.fallbacks); i++ {
				claimed, err := tc.DB.ClaimJob(testWorkerID)
				require.NoError(t, err)
				require.NotNil(t, claimed)
				tc.Pool.failOrRetryInnerLocked(testWorkerID, claimed, claimed.Agent, "quota", true, &agent.LimitClassification{Kind: agent.LimitKindQuota})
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
			assert.False(t, tc.Pool.isJobCoolingDown(next, tc.Pool.cfgGetter.Config()))
		})
	}
}

func TestLocalPanelFallbackThenWorkflowBackup(t *testing.T) {
	tc := newWorkerTestContext(t, 1)
	cfg := tc.Pool.cfgGetter.Config()
	cfg.ReviewAgent, cfg.ReviewModel = "test", "primary"
	cfg.ReviewBackupAgent, cfg.ReviewBackupModel = "test", "last"
	job, err := tc.DB.EnqueueJob(storage.EnqueueOpts{
		RepoID: tc.Repo.ID, GitRef: "abc1234", PanelRole: storage.PanelRoleMember,
		Agent: "test", Model: "primary", PanelMemberConfigJSON: `{"fallbacks":[{"agent":"test","model":"second"}]}`,
	})
	require.NoError(t, err)
	for _, want := range []string{"second", "last"} {
		claimed, err := tc.DB.ClaimJob(testWorkerID)
		require.NoError(t, err)
		require.NotNil(t, claimed)
		require.True(t, tc.Pool.tryFailoverLocked(testWorkerID, claimed, claimed.Agent))
		next, err := tc.DB.GetJobByID(job.ID)
		require.NoError(t, err)
		assert.Equal(t, "test", next.Agent)
		assert.Equal(t, want, next.Model)
	}
}

func TestSynthesisBackupRunsOnceWithProvider(t *testing.T) {
	tc := newWorkerTestContext(t, 1)
	opts, err := panelSynthesisOpts(targetDescriptor{}, "full", uuid.New(), config.SynthesisSpec{Agent: "pi", Model: "a", BackupAgent: "opencode", BackupModel: "b"}, nil, config.DefaultConfig())
	require.NoError(t, err)
	opts.RepoID, opts.GitRef, opts.ClaimBlocked = tc.Repo.ID, "abc1234", false
	opts.Provider = "p1"
	_, err = tc.DB.EnqueueJob(opts)
	require.NoError(t, err)
	primary, err := tc.DB.ClaimJob(testWorkerID)
	require.NoError(t, err)
	require.True(t, tc.Pool.tryFailoverLocked(testWorkerID, primary, primary.Agent))
	backup, err := tc.DB.ClaimJob(testWorkerID)
	require.NoError(t, err)
	require.Equal(t, "p1", backup.Provider)
	require.False(t, tc.Pool.tryFailoverLocked(testWorkerID, backup, backup.Agent))
}

func TestPanelMissingPrimaryCLI(t *testing.T) {
	tc := newWorkerTestContext(t, 1)
	tc.Pool.cfgGetter.Config().CodexCmd = t.TempDir() + "/missing"
	job, err := tc.DB.EnqueueJob(storage.EnqueueOpts{RepoID: tc.Repo.ID, GitRef: testutil.GetHeadSHA(t, tc.TmpDir), Agent: "codex", PanelRole: storage.PanelRoleMember, PanelMemberConfigJSON: `{"fallbacks":[{"agent":"test"}]}`})
	require.NoError(t, err)
	claimed, err := tc.DB.ClaimJob(testWorkerID)
	require.NoError(t, err)
	require.NotNil(t, claimed)
	tc.Pool.processJob(testWorkerID, claimed)
	next, err := tc.DB.GetJobByID(job.ID)
	require.NoError(t, err)
	require.Equal(t, "test", next.Agent)
}

func TestWorkflowBackupWithoutFallbacksUsesReviewModel(t *testing.T) {
	tc := newWorkerTestContext(t, 1)
	cfg := tc.Pool.cfgGetter.Config()
	cfg.ReviewAgent, cfg.ReviewBackupAgent, cfg.ReviewModel = "test", "test", "configured"
	assert.Equal(t, "configured", tc.Pool.resolveBackupModel(&storage.ReviewJob{Agent: "pi"}))
}

func TestRerunSynthesisWithOnlyFallbackProgress(t *testing.T) {
	job := &storage.ReviewJob{Agent: "pi", Model: "backup", PanelMemberConfigJSON: `{"fallback_progress":{"primary":{"agent":"pi","model":"original"},"next":1}}`}
	opts := panelRerunSynthesisOpts(job, uuid.New(), "", nil, "")
	assert.Equal(t, "original", opts.Model)
	assert.Equal(t, "{}", opts.PanelMemberConfigJSON)
}

func TestPanelFallbackNestedName(t *testing.T) {
	const raw = `{"acp_agents":{"first":{},"fallback_progress":{"command":"review"}},"fallbacks":[{"agent":"test"}]}`
	s := jobFallbacks(&storage.ReviewJob{PanelMemberConfigJSON: raw})
	s.Progress = &fallbackProgress{Next: 1}
	encoded, err := s.encode()
	require.NoError(t, err)
	s = jobFallbacks(&storage.ReviewJob{PanelMemberConfigJSON: encoded})
	require.NotNil(t, s.Progress)
	s.Progress = nil
	got, err := s.encode()
	require.NoError(t, err)
	if got != raw {
		t.Errorf("fallback settings changed: got %q, want %q", got, raw)
	}
}

func TestPanelFallbackNoneInstalled(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	m := config.ResolvedMember{Agent: "codex", ReviewType: "default", Fallbacks: []config.FallbackTarget{{Agent: "gemini"}}}
	_, _, _, _, err := resolvePanelMemberExecution(m, targetDescriptor{}, nil, config.DefaultConfig())
	require.Error(t, err)
}

func TestCodexFallbackProvider(t *testing.T) {
	t.Setenv("OPENROUTER_API_KEY", "fixture-secret")
	cfg := openRouterConfig()
	targets := []config.FallbackTarget{{Agent: "codex", Provider: "openrouter"}}
	_, err := panelSynthesisOpts(targetDescriptor{}, "full", uuid.New(), config.SynthesisSpec{Fallbacks: targets}, nil, cfg)
	require.ErrorContains(t, err, "model is required")
	targets[0].Model = "openai/gpt-5-nano"
	opts, err := panelSynthesisOpts(targetDescriptor{}, "full", uuid.New(), config.SynthesisSpec{Agent: "pi", Fallbacks: targets, BackupAgent: "codex", BackupModel: "backup"}, nil, cfg)
	require.NoError(t, err)
	tc := newWorkerTestContext(t, 1)
	opts.RepoID, opts.GitRef, opts.ClaimBlocked, opts.Provider = tc.Repo.ID, "abc1234", false, "anthropic"
	job, err := tc.DB.EnqueueJob(opts)
	require.NoError(t, err)
	for _, want := range []config.FallbackTarget{targets[0], {Agent: "codex", Model: "backup"}} {
		claimed, err := tc.DB.ClaimJob(testWorkerID)
		require.NoError(t, err)
		require.NotNil(t, claimed)
		require.True(t, tc.Pool.tryFailoverLocked(testWorkerID, claimed, claimed.Agent))
		next, err := tc.DB.GetJobByID(job.ID)
		require.NoError(t, err)
		require.Equal(t, want, config.FallbackTarget{Agent: next.Agent, Provider: next.Provider, Model: next.Model})
	}
	cfg.Agent.Codex.Providers = nil
	require.ErrorContains(t, validatePanelRerunProviders(cfg, tc.TmpDir, nil, opts), "unknown Codex provider")
}

func TestFrozenPanelCodexFailover(t *testing.T) {
	t.Setenv("OPENROUTER_API_KEY", "fixture-secret")
	tc := newWorkerTestContext(t, 1)
	cfg := openRouterConfig()
	cfg.CodexCmd = "go"
	tc.reconfigurePool(cfg)
	m := config.ResolvedMember{Name: "reviewer", Agent: "codex", Provider: "openrouter", Model: "vendor/model", ModelExplicit: true, Fallbacks: []config.FallbackTarget{{Agent: "codex", Provider: "openai", Model: "gpt-5"}}}
	members, err := panelMemberOpts(targetDescriptor{repoID: tc.Repo.ID, gitRef: "abc1234"}, "review", uuid.New(), []config.ResolvedMember{m}, nil, cfg)
	require.NoError(t, err)
	plan, err := experimentPlanForPanel(members, storage.EnqueueOpts{Agent: "test"})
	require.NoError(t, err)
	assignment, err := storageAssignmentForExperiment(&config.ExperimentAssignment{ID: "provider", Arm: config.ExperimentArmExperimental}, plan)
	require.NoError(t, err)
	_, err = tc.DB.EnqueueJob(members[0])
	require.NoError(t, err)
	job, err := tc.DB.ClaimJob(testWorkerID)
	require.NoError(t, err)
	require.NotNil(t, job)
	require.True(t, tc.Pool.tryFailoverLocked(testWorkerID, job, job.Agent))
	next, err := tc.DB.ClaimJob(testWorkerID)
	require.NoError(t, err)
	require.NotNil(t, next)
	require.Equal(t, "openai", next.Provider)
	require.NoError(t, applyFrozenExperimentSettings(next, assignment))
	assert.Equal(t, "openai", next.Provider)
}

func TestPanelCodexFallbackExcludesWorkflowBackup(t *testing.T) {
	t.Setenv("OPENROUTER_API_KEY", "fixture-secret")
	cfg := openRouterConfig()
	cfg.CodexCmd, cfg.PiCmd, cfg.DefaultBackupAgent = "missing-codex", "missing-pi", "test"
	m := config.ResolvedMember{Agent: "codex", Provider: "openrouter", Model: "vendor/model", ModelExplicit: true, Fallbacks: []config.FallbackTarget{{Agent: "pi"}}}
	_, err := panelMemberOpts(targetDescriptor{}, "review", uuid.New(), []config.ResolvedMember{m}, nil, cfg)
	require.ErrorIs(t, err, errNoCIAgent)
}

func TestPanelCodexRerunWithAvailableFallback(t *testing.T) {
	t.Setenv("OPENROUTER_API_KEY", "fixture-secret")
	tc := newWorkerTestContext(t, 1)
	cfg := openRouterConfig()
	cfg.CodexCmd, cfg.PiCmd = "missing-codex", "go"
	m := config.ResolvedMember{Agent: "codex", Provider: "openrouter", Model: "vendor/model", ModelExplicit: true, Fallbacks: []config.FallbackTarget{{Agent: "pi"}}}
	members, err := panelMemberOpts(targetDescriptor{repoID: tc.Repo.ID, gitRef: "abc1234"}, "review", uuid.New(), []config.ResolvedMember{m}, nil, cfg)
	require.NoError(t, err)
	job, err := tc.DB.EnqueueJob(members[0])
	require.NoError(t, err)
	opts := panelRerunMemberOpts(*job, uuid.New(), "", nil, "")
	require.NoError(t, validatePanelRerunProviders(cfg, tc.TmpDir, []storage.EnqueueOpts{opts}, storage.EnqueueOpts{Agent: "test"}))
	cfg.PiCmd = "missing-pi"
	require.Error(t, validatePanelRerunProviders(cfg, tc.TmpDir, []storage.EnqueueOpts{opts}, storage.EnqueueOpts{Agent: "test"}))
}

func TestPanelCodexRerunWithRepositoryFallback(t *testing.T) {
	t.Setenv("OPENROUTER_API_KEY", "fixture-secret")
	cfg := openRouterConfig()
	cfg.CodexCmd = "missing-codex"
	const acp = `"acp":{"local":{"Command":"go"}}`
	fallbacks := `"fallbacks":[{"agent":"acp.local"}]`
	opts := storage.EnqueueOpts{Agent: "codex", Provider: "openrouter", Model: "vendor/model", PanelMemberConfigJSON: "{" + fallbacks + "}"}
	synthesis := storage.EnqueueOpts{Agent: "test"}
	repo := t.TempDir()
	require.Error(t, validatePanelRerunProviders(cfg, repo, []storage.EnqueueOpts{opts}, synthesis))
	saved := opts
	saved.Source = storage.JobSourceCI
	saved.PanelMemberConfigJSON = "{" + fallbacks + "," + acp + "}"
	require.NoError(t, validatePanelRerunProviders(cfg, repo, []storage.EnqueueOpts{saved}, synthesis))
	require.NoError(t, os.WriteFile(filepath.Join(repo, ".roborev.toml"), []byte("[acp.local]\ncommand = \"go\"\n"), 0o600))
	require.NoError(t, validatePanelRerunProviders(cfg, repo, []storage.EnqueueOpts{opts}, synthesis))
}

func TestCodexFallbackAfterProviderRemoved(t *testing.T) {
	t.Setenv("OPENROUTER_API_KEY", "fixture-secret")
	tc := newWorkerTestContext(t, 1)
	cfg := openRouterConfig()
	cfg.CodexCmd = "go"
	m := config.ResolvedMember{Agent: "codex", Provider: "openrouter", Model: "vendor/model", ModelExplicit: true, Fallbacks: []config.FallbackTarget{{Agent: "test"}}}
	members, err := panelMemberOpts(targetDescriptor{repoID: tc.Repo.ID, gitRef: testutil.GetHeadSHA(t, tc.TmpDir)}, "review", uuid.New(), []config.ResolvedMember{m}, nil, cfg)
	require.NoError(t, err)
	queued, err := tc.DB.EnqueueJob(members[0])
	require.NoError(t, err)
	cfg.Agent.Codex.Providers = nil
	tc.reconfigurePool(cfg)
	job, err := tc.DB.ClaimJob(testWorkerID)
	require.NoError(t, err)
	require.NotNil(t, job)
	tc.Pool.processJob(testWorkerID, job)
	updated := tc.assertJobStatus(t, queued.ID, storage.JobStatusQueued)
	assert.Equal(t, "test", updated.Agent)
}
