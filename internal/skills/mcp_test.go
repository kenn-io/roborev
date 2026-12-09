package skills

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMCPInstallPreservesModeOnUpdate(t *testing.T) {
	for _, agent := range Agents() {
		t.Run(string(agent), func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "skills")
			_, err := InstallToPath(agent, dir, new(true))
			require.NoError(t, err)
			require.True(t, installedMCPMode(dir))
			fix, err := os.ReadFile(skillInstallPath(dir, "roborev-fix"))
			require.NoError(t, err)
			assert.Contains(t, string(fix), "roborev_complete_fix")
			assert.Contains(t, string(fix), "roborev_add_comment")
			_, err = InstallToPath(agent, dir, nil)
			require.NoError(t, err)
			updated, err := os.ReadFile(skillInstallPath(dir, "roborev-fix"))
			require.NoError(t, err)
			assert.Equal(t, fix, updated)
			_, err = InstallToPath(agent, dir, new(false))
			require.NoError(t, err)
			assert.False(t, installedMCPMode(dir))
			cli, err := os.ReadFile(skillInstallPath(dir, "roborev-fix"))
			require.NoError(t, err)
			assert.Contains(t, string(cli), "roborev job show --from-skill --job")
		})
	}
}

func TestNewAgentHomeOverridesApplyToInstallAndStatus(t *testing.T) {
	for _, tc := range []struct {
		agent       Agent
		env, subdir string
	}{
		{AgentCopilot, "COPILOT_HOME", ""},
		{AgentGemini, "GEMINI_CLI_HOME", ".gemini"},
		{AgentHermes, "HERMES_HOME", ""},
		{AgentOmp, "PI_CODING_AGENT_DIR", ""},
		{AgentQwen, "QWEN_HOME", ""},
	} {
		t.Run(string(tc.agent), func(t *testing.T) {
			setupTestEnv(t)
			root := t.TempDir()
			t.Setenv(tc.env, root)
			dir := filepath.Join(root, tc.subdir)
			require.NoError(t, os.MkdirAll(dir, 0o755))
			_, err := Install(new(true))
			require.NoError(t, err)
			content, err := os.ReadFile(filepath.Join(dir, "skills", "roborev-fix", "SKILL.md"))
			require.NoError(t, err)
			assert.Contains(t, string(content), "roborev_complete_fix")
			status, ok := StatusForAgent(tc.agent)
			require.True(t, ok)
			assert.True(t, status.MCP)
			assert.Equal(t, SkillCurrent, status.Skills["roborev-fix"])
		})
	}
}

func TestOmpProfileSelectsAgentDirectory(t *testing.T) {
	home := setupTestEnv(t)
	t.Setenv("OMP_PROFILE", "work")
	agentDir := filepath.Join(home, ".omp", "profiles", "work", "agent")
	require.NoError(t, os.MkdirAll(agentDir, 0o755))

	dir, err := ConfigDir(AgentOmp)
	require.NoError(t, err)
	assert.Equal(t, agentDir, dir)

	_, err = Install(nil)
	require.NoError(t, err)
	assert.FileExists(t, filepath.Join(agentDir, "skills", "roborev-fix", "SKILL.md"))
	assert.NoDirExists(t, filepath.Join(home, ".omp", "agent"))
	status, ok := StatusForAgent(AgentOmp)
	require.True(t, ok)
	assert.Equal(t, SkillCurrent, status.Skills["roborev-fix"])
}

func TestOmpInvalidProfileDoesNotFallBackToDefaultDirectory(t *testing.T) {
	home := setupTestEnv(t)
	t.Setenv("OMP_PROFILE", "Work")
	defaultDir := filepath.Join(home, ".omp", "agent")
	require.NoError(t, os.MkdirAll(defaultDir, 0o755))

	_, err := ConfigDir(AgentOmp)
	require.ErrorContains(t, err, "Work")

	_, err = Install(nil)
	require.ErrorContains(t, err, "omp skills")
	require.ErrorContains(t, err, "Work")
	assert.NoDirExists(t, filepath.Join(defaultDir, "skills"))

	status, ok := StatusForAgent(AgentOmp)
	require.True(t, ok)
	assert.False(t, status.Available)
	require.ErrorContains(t, status.Err, "Work")
	assert.False(t, IsInstalled(AgentOmp))
}

func TestInvalidOmpProfileDoesNotStopOtherAgents(t *testing.T) {
	home := setupTestEnv(t)
	t.Setenv("OMP_PROFILE", "Work")
	qwen := filepath.Join(home, ".qwen")
	zcode := filepath.Join(home, ".zcode")
	require.NoError(t, os.MkdirAll(qwen, 0o755))
	require.NoError(t, os.MkdirAll(zcode, 0o755))

	results, err := Install(nil)
	require.ErrorContains(t, err, "omp skills")
	require.ErrorContains(t, err, "Work")
	assert.FileExists(t, filepath.Join(qwen, "skills", "roborev-fix", "SKILL.md"))
	assert.FileExists(t, filepath.Join(zcode, "skills", "roborev-fix", "SKILL.md"))
	assert.NotEmpty(t, results)

	require.NoError(t, os.WriteFile(filepath.Join(qwen, "skills", "roborev-fix", "SKILL.md"), []byte("old"), 0o644))
	results, err = Update(nil)
	require.ErrorContains(t, err, "Work")
	content, readErr := os.ReadFile(filepath.Join(qwen, "skills", "roborev-fix", "SKILL.md"))
	require.NoError(t, readErr)
	assert.NotEqual(t, "old", string(content))
	assert.NotEmpty(t, results)
}
