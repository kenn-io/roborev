package cipoll

import (
	"context"
	"encoding/json/v2"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon/reviewplan"
	"go.kenn.io/roborev/internal/prompt"
	"go.kenn.io/roborev/internal/storage"
)

func TestCICheckSnapshot(t *testing.T) {
	p := &CIPoller{}
	p.BuildReviewPromptFn = func(context.Context, string, string, int64, int, string, string, string, string, prompt.PullRequest, *config.RepoConfig, string, *config.Config) (string, error) {
		return "prompt", nil
	}
	cfg := config.DefaultConfig()
	in := BuildPanelOptsInput{Repo: &storage.Repo{ID: 1, RootPath: t.TempDir()}, Cfg: cfg, GitRef: "base..head", baseBranch: "main", Members: []config.ResolvedMember{{Name: "one", Agent: "codex"}}, Synth: config.SynthesisSpec{Agent: "codex", Instructions: "merge"}}
	_, off, err := p.BuildPanelOpts(t.Context(), in)
	require.NoError(t, err)
	assert.Equal(t, `{"instructions":"merge"}`, off.PanelMemberConfigJSON) //nolint:testifylint // Checker off preserves the existing snapshot byte for byte.
	cfg.CI.Label = true
	cfg.CI.Rewrite = true
	_, rewriteOnly, err := p.BuildPanelOpts(t.Context(), in)
	require.NoError(t, err)
	assert.Equal(t, off.PanelMemberConfigJSON, rewriteOnly.PanelMemberConfigJSON)
	cfg.CI.Label = false
	cfg.CI.Rewrite = false
	cfg.CI.Check = true
	cfg.CI.CheckModel = "checker-model"
	cfg.CI.CheckReasoning = " HIGH "
	_, on, err := p.BuildPanelOpts(t.Context(), in)
	require.NoError(t, err)
	assert.Equal(t, `{"instructions":"merge","check":{"model":"checker-model","reasoning":"high"}}`, on.PanelMemberConfigJSON) //nolint:testifylint // Rewrite off preserves the checker snapshot byte for byte.
	var snapshot reviewplan.SynthesisJobConfig
	in.pullRequest = prompt.PullRequest{Title: "Export files", Description: "Keep the user's files"}
	cfg.CI.Label = true
	cfg.CI.Rewrite = true
	cfg.CI.LabelModel = "label-model"
	cfg.CI.LabelReasoning = " LOW "
	_, rewritten, err := p.BuildPanelOpts(t.Context(), in)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal([]byte(rewritten.PanelMemberConfigJSON), &snapshot))
	require.NotNil(t, snapshot.Check)
	assert.Equal(t, &reviewplan.CiLabelConfig{Model: "label-model", Reasoning: "low"}, snapshot.Check.Label)
	assert.True(t, snapshot.Check.Rewrite)
	assert.Equal(t, prompt.PullRequestBlock(in.pullRequest), snapshot.Check.PullRequest)
	in.RepoCfg = &config.RepoConfig{CI: config.RepoCIConfig{Rewrite: new(false), Label: new(false)}}
	_, repoOff, err := p.BuildPanelOpts(t.Context(), in)
	require.NoError(t, err)
	assert.Equal(t, on.PanelMemberConfigJSON, repoOff.PanelMemberConfigJSON)
	override := false
	in.RepoCfg = &config.RepoConfig{CI: config.RepoCIConfig{Check: &override}}
	_, overridden, err := p.BuildPanelOpts(t.Context(), in)
	require.NoError(t, err)
	assert.Equal(t, off.PanelMemberConfigJSON, overridden.PanelMemberConfigJSON)
}
