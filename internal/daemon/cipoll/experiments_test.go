package cipoll

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/storage/cistore"
)

func TestCIPollerUsesStoredRepoAndSourceBranchExperimentIdentity(t *testing.T) {
	poller, db, storedRepo, repo, cfg := newCIPanelGitHarness(t)
	enabled := true
	ratio := 1.0
	cfg.Experiments = map[string]config.ExperimentDefinition{
		"ci-session-v1": {
			Enabled: &enabled, Ratio: &ratio,
			Workflows: []config.ExperimentWorkflow{
				config.ExperimentWorkflowReview,
				config.ExperimentWorkflowCI,
			},
			Config: map[string]any{"reuse_review_session": true},
		},
	}

	base := repo.HeadSHA()
	head := repo.CommitFile("review.go", "package review\n", "add CI review")
	poller.MergeBaseFn = func(_, _, _ string) (string, error) { return base, nil }
	err := poller.ProcessPR(t.Context(), "acme/api", GhPR{
		Number:      41,
		HeadRefOid:  head,
		HeadRefName: "feature/ci-experiment",
		BaseRefName: "main",
	}, cfg)
	require.NoError(t, err)

	panel, err := cistore.GetCIPanelByPRSHA(db, "acme/api", 41, head)
	require.NoError(t, err)
	members, err := db.GetPanelMembers(panel.PanelRunUUID)
	require.NoError(t, err)
	require.NotEmpty(t, members)
	synthesis, err := db.GetJobByID(*panel.SynthesisJobID)
	require.NoError(t, err)
	require.Len(t, synthesis.Experiments, 1)
	assert.Equal(t, "ci-session-v1", synthesis.Experiments[0].ID)
	assert.Equal(t, "feature/ci-experiment", synthesis.Branch)
	expected, err := config.SelectReviewExperiment(config.ExperimentSelectionInput{
		Workflow: config.ExperimentWorkflowReview,
		Subject: config.ExperimentSubject{
			Repository: storedRepo.Identity,
			Branch:     "feature/ci-experiment",
		},
		Global: cfg,
	})
	require.NoError(t, err)
	require.NotNil(t, expected.Assignment)
	assert.Equal(t, expected.Assignment.SubjectHash, synthesis.Experiments[0].SubjectHash)
	for _, member := range members {
		assert.Equal(t, synthesis.Experiments, member.Experiments)
		assert.Equal(t, "feature/ci-experiment", member.Branch)
	}
}

func TestCIPollerExperimentFreezesSynthesisSeverity(t *testing.T) {
	poller, db, _, repo, cfg := newCIPanelGitHarness(t)
	enabled := true
	ratio := 1.0
	cfg.CI.MinSeverity = "high"
	cfg.Experiments = map[string]config.ExperimentDefinition{
		"ci-severity-v1": {
			Enabled: &enabled, Ratio: &ratio,
			Workflows: []config.ExperimentWorkflow{config.ExperimentWorkflowCI},
			Config: map[string]any{"ci": map[string]any{
				"min_severity": "critical",
			}},
		},
	}

	base := repo.HeadSHA()
	head := repo.CommitFile("review.go", "package review\n", "add CI review")
	poller.MergeBaseFn = func(_, _, _ string) (string, error) { return base, nil }
	err := poller.ProcessPR(t.Context(), "acme/api", GhPR{
		Number:      42,
		HeadRefOid:  head,
		HeadRefName: "feature/ci-severity",
		BaseRefName: "main",
	}, cfg)
	require.NoError(t, err)

	panel, err := cistore.GetCIPanelByPRSHA(db, "acme/api", 42, head)
	require.NoError(t, err)
	require.NotNil(t, panel)
	synthesis, err := db.GetJobByID(*panel.SynthesisJobID)
	require.NoError(t, err)
	assert.Equal(t, "critical", synthesis.MinSeverity)
}
