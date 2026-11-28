package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAgentHookFlowValue(t *testing.T) {
	for _, tc := range []struct {
		name  string
		value any
		want  string
		err   bool
	}{
		{name: "unset", value: nil},
		{name: "blank", value: " \n\t"},
		{name: "trimmed", value: "\n digraph { a -> b }\n", want: "digraph { a -> b }"},
		{name: "trailing line comment", value: "digraph { a -> b }\n// end", want: "digraph { a -> b }\n// end"},
		{name: "trailing hash comment", value: "digraph { a -> b }\n# end", want: "digraph { a -> b }\n# end"},
		{name: "string concatenation", value: `digraph { a [label="one" + "two"] }`, want: `digraph { a [label="one" + "two"] }`},
		{name: "wrong type", value: int64(3), err: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := AgentHookFlowValue(tc.value)
			if tc.err {
				require.ErrorContains(t, err, "agent_hook.review_flow must be a string")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestAgentHookFlowWrongTypeKeepsOrdinaryConfig(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, dir, ".roborev.toml", "review_guidelines = 'guidance'\n[agent_hook]\nreview_flow = 42\n")
	cfg, err := LoadRepoConfig(dir)
	require.NoError(t, err)
	assert.Equal(t, "guidance", cfg.ReviewGuidelines)
	_, err = AgentHookFlowValue(cfg.AgentHook.ReviewFlow)
	require.Error(t, err)
}

// newAgentHookFlowRepo returns a main checkout on main and a linked worktree
// on feature, neither with a .roborev.toml.
func newAgentHookFlowRepo(t *testing.T) (main, worktree string) {
	t.Helper()
	main = t.TempDir()
	execGit(t, main, "init", "-b", "main")
	execGit(t, main, "config", "user.email", "test@example.invalid")
	execGit(t, main, "config", "user.name", "Test")
	writeTestFile(t, main, "base.txt", "base")
	execGit(t, main, "add", "base.txt")
	execGit(t, main, "commit", "-m", "base")
	worktree = filepath.Join(t.TempDir(), "worktree")
	execGit(t, main, "worktree", "add", "-b", "feature", worktree)
	return main, worktree
}

func commitTestFile(t *testing.T, dir, name, content string) {
	t.Helper()
	writeTestFile(t, dir, name, content)
	execGit(t, dir, "add", name)
	execGit(t, dir, "commit", "-m", "update "+name)
}

func TestAgentHookFlowInvalidDefaultBranchConfigDoesNotUseDisk(t *testing.T) {
	main, worktree := newAgentHookFlowRepo(t)
	commitTestFile(t, main, ".roborev.toml", "review_flow = [\n")
	writeTestFile(t, worktree, ".roborev.toml", "[agent_hook]\nreview_flow = 'digraph { untrusted }'\n")

	flow, err := LoadAgentHookReviewFlow(t.Context(), worktree)

	require.Error(t, err)
	assert.Empty(t, flow.Text)
	assert.Equal(t, "main", flow.Ref)
}

func TestAgentHookFlowSources(t *testing.T) {
	const branchFlow, diskFlow = "digraph { branch }", "digraph { disk }"
	for _, tc := range []struct {
		name, committed, mainDisk, worktreeDisk string
		wantText, wantRef                       string
	}{
		{
			name:         "default branch beats a different worktree flow",
			committed:    "[agent_hook]\nreview_flow = '" + branchFlow + "'\n",
			worktreeDisk: "[agent_hook]\nreview_flow = '" + diskFlow + "'\n",
			wantText:     branchFlow, wantRef: "main",
		},
		{
			name:         "default branch config without the key has no flow",
			committed:    "review_guidelines = 'guidance'\n",
			worktreeDisk: "[agent_hook]\nreview_flow = '" + diskFlow + "'\n",
			wantRef:      "main",
		},
		{
			name:         "no default branch config uses the worktree file",
			worktreeDisk: "[agent_hook]\nreview_flow = '" + diskFlow + "'\n",
			wantText:     diskFlow,
		},
		{
			name:     "untracked main checkout config is not read from a worktree",
			mainDisk: "[agent_hook]\nreview_flow = '" + diskFlow + "'\n",
		},
		{
			name:      "blank flow is none",
			committed: "[agent_hook]\nreview_flow = '  '\n",
			wantRef:   "main",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			main, worktree := newAgentHookFlowRepo(t)
			if tc.committed != "" {
				commitTestFile(t, main, ".roborev.toml", tc.committed)
			}
			if tc.mainDisk != "" {
				writeTestFile(t, main, ".roborev.toml", tc.mainDisk)
			}
			if tc.worktreeDisk != "" {
				writeTestFile(t, worktree, ".roborev.toml", tc.worktreeDisk)
			}

			flow, err := LoadAgentHookReviewFlow(t.Context(), worktree)

			require.NoError(t, err)
			assert.Equal(t, tc.wantText, flow.Text)
			assert.Equal(t, tc.wantRef, flow.Ref)
		})
	}
}

func TestAgentHookFlowWithoutDefaultBranchUsesWorktreeFile(t *testing.T) {
	dir := t.TempDir()
	execGit(t, dir, "init", "-b", "work")
	writeTestFile(t, dir, ".roborev.toml", "[agent_hook]\nreview_flow = 'digraph { local }'\n")

	flow, err := LoadAgentHookReviewFlow(t.Context(), dir)

	require.NoError(t, err)
	assert.Equal(t, "digraph { local }", flow.Text)
	assert.Empty(t, flow.Ref)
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

func TestAgentHookFlowReadsQualifiedRemoteDefaultBranch(t *testing.T) {
	remote := t.TempDir()
	execGit(t, remote, "init", "-b", "main")
	execGit(t, remote, "config", "user.email", "test@example.invalid")
	execGit(t, remote, "config", "user.name", "Test")
	writeTestFile(t, remote, ".roborev.toml", "[agent_hook]\nreview_flow = 'digraph { trusted }'\n")
	execGit(t, remote, "add", ".roborev.toml")
	execGit(t, remote, "commit", "-m", "trusted flow")
	clone := filepath.Join(t.TempDir(), "clone")
	execGit(t, t.TempDir(), "clone", remote, clone)
	execGit(t, clone, "config", "user.email", "test@example.invalid")
	execGit(t, clone, "config", "user.name", "Test")
	execGit(t, clone, "checkout", "-b", "origin/main")
	writeTestFile(t, clone, ".roborev.toml", "[agent_hook]\nreview_flow = 'digraph { shadow }'\n")
	execGit(t, clone, "commit", "-am", "shadow flow")

	flow, err := LoadAgentHookReviewFlow(t.Context(), clone)

	require.NoError(t, err)
	assert.Equal(t, "origin/main", flow.Ref)
	assert.Equal(t, "digraph { trusted }", flow.Text)
}
