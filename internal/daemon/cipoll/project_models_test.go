package cipoll

import (
	"fmt"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon/jobtest"
	"go.kenn.io/roborev/internal/daemon/reviewplan"
	"go.kenn.io/roborev/internal/storage/cistore"
	"go.kenn.io/roborev/internal/testutil"
)

func TestProjectPanelOverrideSurvivesAgentAutoDetection(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("minimal PATH setup uses POSIX symlink")
	}
	repo := testutil.NewTestRepoWithCommit(t)
	repo.AddRemote("origin", "https://example.com/team/project-a.git")
	cfg := config.DefaultConfig()
	cfg.Projects = map[string]config.ProjectConfig{
		"example.com/team/project-a": {ReviewModel: "project-model", OverridePanelModels: true},
	}
	cfg.CI.Panel = "panel-a"
	cfg.Review = config.ReviewConfig{
		Subagents: map[string]config.SubagentSpec{
			"security-check": {ReviewType: "security"},
		},
		Panels: map[string]config.PanelSpec{
			"panel-a": {Members: []string{"security-check"}, SynthesisAgent: "test"},
		},
	}
	cfg = cfg.ForRepo(repo.Path())
	members, _, err := config.ResolveCIPanel("panel-a", nil, cfg)
	require.NoError(t, err)
	require.Len(t, members, 1)
	jobtest.PathWithOnlyGit(t)
	agent.RegisterForTest(t, &agent.FakeAgent{NameStr: "project-panel-auto"})

	t.Run("local", func(t *testing.T) {
		selected, model, _, _, err := ResolvePanelMemberExecution(members[0], TargetDescriptor{}, nil, cfg)
		require.NoError(t, err)
		assert.Equal(t, "project-panel-auto", selected)
		assert.Equal(t, "project-model", model)
	})
	t.Run("CI", func(t *testing.T) {
		p := &CIPoller{}
		selected, model, _, _, err := p.resolveCIPanelMemberExecution(nil, cfg, members[0])
		require.NoError(t, err)
		assert.Equal(t, "project-panel-auto", selected)
		assert.Equal(t, "project-model", model)
	})
}

func TestCIPollerProjectPanelOverrides(t *testing.T) {
	for _, named := range []bool{false, true} {
		for _, override := range []bool{false, true} {
			t.Run(fmt.Sprintf("named=%t/override=%t", named, override), func(t *testing.T) {
				assert := assert.New(t)
				p, db, _, repo, cfg := newCIPanelGitHarness(t)
				repo.AddRemote("origin", "git@github.com:acme/api.git")
				cfg.CI.ReviewTypes = []string{"default", "security"}
				cfg.CI.Model = "pinned-model"
				cfg.CI.SynthesisModel = "pinned-synthesis"
				cfg.AutoDesignReview.Enabled = true
				cfg.DesignAgent = "test"
				project := config.ProjectConfig{ReviewModel: "project-model", OverridePanelModels: override, ReviewReasoning: "medium", OverridePanelReasoning: override, SynthesisReasoning: "low"}
				if override {
					project.SynthesisModel = "project-synthesis"
				}
				cfg.Projects = map[string]config.ProjectConfig{"github.com/acme/api": project}
				cfg.Review = config.ReviewConfig{
					Subagents: map[string]config.SubagentSpec{
						"general":        {Agent: "test", Model: "pinned-model", Reasoning: "high", ReviewType: "default"},
						"security-check": {Agent: "test", Model: "pinned-model", Reasoning: "high", ReviewType: "security"},
					},
					Panels: map[string]config.PanelSpec{
						"panel-a": {Members: []string{"general", "security-check"}, SynthesisAgent: "test", SynthesisModel: "pinned-synthesis"},
					},
				}
				if named {
					cfg.CI.Panel = "panel-a"
				}
				p.LoadRepoConfigFn = func(string) (reviewplan.CiRepoConfigSource, error) {
					return reviewplan.CiRepoConfigSource{Config: &config.RepoConfig{CI: config.RepoCIConfig{Reasoning: "high"}}}, nil
				}
				base := repo.HeadSHA()
				head := repo.CommitFile("db/migrations/001_widgets.sql", "CREATE TABLE widgets(id INT);\n", "Add widgets table")
				p.MergeBaseFn = func(_, _, _ string) (string, error) { return base, nil }
				err := p.ProcessPR(t.Context(), "acme/api", GhPR{
					Number: 1, HeadRefOid: head, BaseRefName: "main",
				}, cfg)
				require.NoError(t, err)
				panel, err := cistore.GetCIPanelByPRSHA(db, "acme/api", 1, head)
				require.NoError(t, err)
				require.NotNil(t, panel)
				members, err := db.GetPanelMembers(panel.PanelRunUUID)
				require.NoError(t, err)
				require.Len(t, members, 3)
				want := "pinned-model"
				if override {
					want = "project-model"
				}
				for _, member := range members {
					assert.Equal(want, member.Model, member.ReviewType)
					wantReasoning := "high"
					if override {
						wantReasoning = "medium"
					}
					assert.Equal(wantReasoning, member.Reasoning, member.ReviewType)
				}
				require.NotNil(t, panel.SynthesisJobID)
				synth, err := db.GetJobByID(*panel.SynthesisJobID)
				require.NoError(t, err)
				wantSynthesis := "pinned-synthesis"
				if override {
					wantSynthesis = "project-synthesis"
				}
				assert.Equal(wantSynthesis, synth.Model)
				assert.Equal("low", synth.Reasoning)
				assert.Equal("pinned-model", cfg.Review.Subagents["general"].Model)
			})
		}
	}
}

func TestProjectCIReasoningExperimentSynthesisReset(t *testing.T) {
	repo := testutil.NewTestRepoWithCommit(t)
	repo.AddRemote("origin", "https://example.com/team/project-a.git")
	cfg := config.DefaultConfig()
	cfg.Projects = map[string]config.ProjectConfig{
		"example.com/team/project-a": {ReviewReasoning: "medium"},
	}
	cfg.Experiments = map[string]config.ExperimentDefinition{"reasoning-a": {
		Enabled: new(true), Ratio: new(1.0),
		Workflows: []config.ExperimentWorkflow{config.ExperimentWorkflowCI},
		Config:    map[string]any{"ci": map[string]any{"reasoning": ""}},
	}}
	cfg = cfg.ForRepo(repo.Path())
	selection, err := config.SelectReviewExperiment(config.ExperimentSelectionInput{
		Workflow: config.ExperimentWorkflowCI,
		Subject:  config.ExperimentSubject{Repository: "example.com/team/project-a", Branch: "feature"},
		Global:   cfg, Repo: &config.RepoConfig{}, RawRepo: map[string]any{},
	})
	require.NoError(t, err)
	_, reasoning := resolveCIMatrix(selection.RepoConfig, nil, cfg, "team/project-a")
	assert.Equal(t, "thorough", reasoning)
	synth, err := config.ResolveCISynthesis(reasoning, selection.RepoConfig, cfg)
	require.NoError(t, err)
	assert.Equal(t, "thorough", synth.Reasoning)
}
