package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLoadAgentHookReviewFlow(t *testing.T) {
	const branchFlow, diskFlow = "digraph { branch }", "digraph { disk }"
	for _, tc := range []struct {
		name, committed, working string
		wantText, wantRef        string
		wantErr                  bool
	}{
		{
			name:      "default branch wins over working tree",
			committed: "[agent_hook]\nreview_flow = '  " + branchFlow + "  '\n",
			working:   "[agent_hook]\nreview_flow = '" + diskFlow + "'\n",
			wantText:  branchFlow,
			wantRef:   "main",
		},
		{
			name:      "default branch without key omits working tree flow",
			committed: "review_guidelines = 'guidance'\n",
			working:   "[agent_hook]\nreview_flow = '" + diskFlow + "'\n",
			wantRef:   "main",
		},
		{
			name:     "falls back to working tree when default branch has no config",
			working:  "[agent_hook]\nreview_flow = '" + diskFlow + "'\n",
			wantText: diskFlow,
		},
		{
			name:      "invalid default branch config does not fall back to disk",
			committed: "[agent_hook]\nreview_flow = [\n",
			working:   "[agent_hook]\nreview_flow = '" + diskFlow + "'\n",
			wantRef:   "main",
			wantErr:   true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			execGit(t, dir, "init", "-b", "main")
			execGit(t, dir, "config", "user.email", "test@example.invalid")
			execGit(t, dir, "config", "user.name", "Test")
			writeTestFile(t, dir, "base.txt", "base")
			execGit(t, dir, "add", "base.txt")
			execGit(t, dir, "commit", "-m", "base")
			if tc.committed != "" {
				writeTestFile(t, dir, ".roborev.toml", tc.committed)
				execGit(t, dir, "add", ".roborev.toml")
				execGit(t, dir, "commit", "-m", "config")
			}
			if tc.working != "" {
				writeTestFile(t, dir, ".roborev.toml", tc.working)
			}

			flow, err := LoadAgentHookReviewFlow(t.Context(), dir)
			if tc.wantErr {
				require.Error(t, err)
				assert.Empty(t, flow.Text)
				assert.Equal(t, tc.wantRef, flow.Ref)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.wantText, flow.Text)
			assert.Equal(t, tc.wantRef, flow.Ref)
		})
	}
}

func TestAgentHookFlowSaveAndKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".roborev.toml")
	require.NoError(t, SaveRepoConfigTo(path, &RepoConfig{}))
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.NotContains(t, string(data), "[agent_hook]")

	cfg := &RepoConfig{}
	require.NoError(t, SetConfigValue(cfg, "agent_hook.review_flow", "digraph { a -> b }"))
	value, err := GetConfigValue(cfg, "agent_hook.review_flow")
	require.NoError(t, err)
	assert.Equal(t, "digraph { a -> b }", value)
}
