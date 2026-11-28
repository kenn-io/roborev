package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAgentHookFlowSyntaxAndOptionalConfig(t *testing.T) {
	for _, tc := range []struct {
		name  string
		value any
		valid bool
	}{
		{"anonymous", `digraph { a -> b }`, true},
		{"general", `strict digraph "review process" { node [shape=box]; subgraph cluster_x { a; b }; a -> b [label="yes"] }`, true},
		{"malformed", `digraph { a -> }`, false},
		{"wrong type", int64(3), false},
		{"undirected", `graph { a -- b }`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := AgentHookFlowValue(tc.value)
			if tc.valid {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		})
	}
	for _, value := range []string{`42`, `"not dot"`} {
		t.Run(value, func(t *testing.T) {
			dir := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(dir, ".roborev.toml"), []byte("review_guidelines = 'guidance'\n[agent_hook]\nreview_flow = "+value+"\n"), 0600))
			cfg, err := LoadRepoConfig(dir)
			require.NoError(t, err)
			assert.Equal(t, "guidance", cfg.ReviewGuidelines)
			_, err = AgentHookFlowValue(cfg.AgentHook.ReviewFlow)
			require.Error(t, err)
		})
	}
}

func TestAgentHookFlowSourceAndWorktreeFallback(t *testing.T) {
	dir := t.TempDir()
	execGit(t, dir, "init", "-b", "main")
	execGit(t, dir, "config", "user.email", "test@example.invalid")
	execGit(t, dir, "config", "user.name", "Test")
	writeTestFile(t, dir, "base.txt", "base")
	execGit(t, dir, "add", "base.txt")
	execGit(t, dir, "commit", "-m", "base")
	worktree := filepath.Join(t.TempDir(), "worktree")
	execGit(t, dir, "worktree", "add", "-b", "feature", worktree)
	writeTestFile(t, dir, ".roborev.toml", "[agent_hook]\nreview_flow = 'digraph { main }'\n")
	writeTestFile(t, worktree, ".roborev.toml", "[agent_hook]\nreview_flow = 'digraph { local }'\n")
	flow, err := LoadAgentHookReviewFlow(t.Context(), worktree)
	require.NoError(t, err)
	assert.Equal(t, "digraph { local }", flow.Text)
	assert.Empty(t, flow.Ref)
	execGit(t, dir, "add", ".roborev.toml")
	execGit(t, dir, "commit", "-m", "trusted flow")
	flow, err = LoadAgentHookReviewFlow(t.Context(), worktree)
	require.NoError(t, err)
	assert.Equal(t, "digraph { main }", flow.Text)
	assert.NotEmpty(t, flow.Ref)
	writeTestFile(t, dir, ".roborev.toml", "[agent_hook]\nreview_flow = 'bad'\n")
	execGit(t, dir, "add", ".roborev.toml")
	execGit(t, dir, "commit", "-m", "invalid flow")
	flow, err = LoadAgentHookReviewFlow(t.Context(), worktree)
	require.Error(t, err)
	assert.Empty(t, flow.Text)
}

func TestAgentHookFlowSaveEmpty(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".roborev.toml")
	require.NoError(t, SaveRepoConfigTo(path, &RepoConfig{}))
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.NotContains(t, string(data), "review_flow")
	assert.NotContains(t, string(data), "[agent_hook]")
}

func TestAgentHookFlowSaveRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".roborev.toml")
	cfg := &RepoConfig{AgentHook: RepoAgentHookConfig{ReviewFlow: "digraph { a -> b }"}}
	require.NoError(t, SaveRepoConfigTo(path, cfg))
	loaded, err := LoadRepoConfig(filepath.Dir(path))
	require.NoError(t, err)
	assert.Equal(t, cfg.AgentHook.ReviewFlow, loaded.AgentHook.ReviewFlow)
}

func TestAgentHookFlowConfigKey(t *testing.T) {
	cfg := &RepoConfig{}
	value, err := GetConfigValue(cfg, "agent_hook.review_flow")
	require.NoError(t, err)
	assert.Empty(t, value)
	require.NoError(t, SetConfigValue(cfg, "agent_hook.review_flow", "digraph { a -> b }"))
	value, err = GetConfigValue(cfg, "agent_hook.review_flow")
	require.NoError(t, err)
	assert.Equal(t, "digraph { a -> b }", value)
}
