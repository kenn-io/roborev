package skills

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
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
			fix, err := os.ReadFile(skillInstallPath(dir, "roborev-fix"))
			require.NoError(t, err)
			assert.Contains(t, string(fix), mcpModeMarker)
			assert.Contains(t, string(fix), "roborev_complete_fix")
			assert.Contains(t, string(fix), "roborev_add_comment")
			_, err = InstallToPath(agent, dir, nil)
			require.NoError(t, err)
			updated, err := os.ReadFile(skillInstallPath(dir, "roborev-fix"))
			require.NoError(t, err)
			assert.Equal(t, fix, updated)
			_, err = InstallToPath(agent, dir, new(false))
			require.NoError(t, err)
			cli, err := os.ReadFile(skillInstallPath(dir, "roborev-fix"))
			require.NoError(t, err)
			assert.NotContains(t, string(cli), mcpModeMarker)
			assert.Contains(t, string(cli), "roborev job show --from-skill --job")
		})
	}
}

func TestMCPModeIgnoresEditedSkills(t *testing.T) {
	for _, tc := range []struct {
		name    string
		edit    func([]byte) []byte
		mode    *bool
		wantMCP bool
	}{
		{"edit drops the marker", func([]byte) []byte { return []byte("custom skill") }, nil, true},
		{"edit keeps the marker after a switch to CLI", func(b []byte) []byte { return append(b, "\ncustom"...) }, new(false), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "skills")
			_, err := InstallToPath(AgentClaude, dir, new(true))
			require.NoError(t, err)
			fixPath := skillInstallPath(dir, "roborev-fix")
			fix, err := os.ReadFile(fixPath)
			require.NoError(t, err)
			edited := tc.edit(fix)
			require.NoError(t, os.WriteFile(fixPath, edited, 0o644))
			if tc.mode != nil {
				_, err = InstallToPath(AgentClaude, dir, tc.mode)
				require.NoError(t, err)
			}
			_, err = InstallToPath(AgentClaude, dir, nil)
			require.NoError(t, err)
			got, err := os.ReadFile(fixPath)
			require.NoError(t, err)
			assert.Equal(t, edited, got)
			review, err := os.ReadFile(skillInstallPath(dir, "roborev-review"))
			require.NoError(t, err)
			assert.Equal(t, tc.wantMCP, strings.Contains(string(review), mcpModeMarker))
		})
	}
}

func TestReplacePreservesEditedMCPMode(t *testing.T) {
	for _, partial := range []bool{false, true} {
		t.Run(map[bool]string{false: "all skills edited", true: "one skill remains"}[partial], func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "skills")
			_, err := InstallToPath(AgentClaude, dir, new(true))
			require.NoError(t, err)
			entries, err := os.ReadDir(dir)
			require.NoError(t, err)
			for _, entry := range entries {
				path := skillInstallPath(dir, entry.Name())
				if partial && entry.Name() != "roborev-fix" {
					require.NoError(t, os.Remove(path))
					continue
				}
				content, err := os.ReadFile(path)
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(path, append(content, "\ncustom"...), 0o644))
			}
			_, err = InstallToPath(AgentClaude, dir, nil, Replace)
			require.NoError(t, err)
			fix, err := os.ReadFile(skillInstallPath(dir, "roborev-fix"))
			require.NoError(t, err)
			assert.Contains(t, string(fix), mcpModeMarker)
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
			if tc.agent == AgentOmp {
				putOmpOnPath(t)
			}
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
	t.Setenv("PATH", t.TempDir())
	require.NoError(t, os.MkdirAll(filepath.Join(home, ".omp"), 0o755))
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
	results, err = Update(nil, Replace)
	require.ErrorContains(t, err, "Work")
	content, readErr := os.ReadFile(filepath.Join(qwen, "skills", "roborev-fix", "SKILL.md"))
	require.NoError(t, readErr)
	assert.NotEqual(t, "old", string(content))
	assert.NotEmpty(t, results)
}

func TestInvalidOmpProfileIsIgnoredWhenOmpIsAbsent(t *testing.T) {
	home := setupTestEnv(t)
	t.Setenv("OMP_PROFILE", "Work")
	t.Setenv("PATH", t.TempDir())
	qwen := filepath.Join(home, ".qwen")
	require.NoError(t, os.MkdirAll(qwen, 0o755))

	assert.False(t, Detected(AgentOmp))
	results, err := Install(nil)
	require.NoError(t, err)
	for _, result := range results {
		if result.Agent == AgentOmp {
			assert.True(t, result.Skipped)
		}
	}
	assert.FileExists(t, filepath.Join(qwen, "skills", "roborev-fix", "SKILL.md"))
	_, err = Update(nil)
	require.NoError(t, err)
	status, ok := StatusForAgent(AgentOmp)
	require.True(t, ok)
	require.NoError(t, status.Err)
	assert.False(t, status.Available)

	putOmpOnPath(t)
	_, err = Install(nil)
	require.ErrorContains(t, err, "Work")
}

// putOmpOnPath makes an omp executable the only thing on PATH.
func putOmpOnPath(t *testing.T) {
	t.Helper()
	bin := t.TempDir()
	name := "omp"
	if runtime.GOOS == "windows" {
		name += ".bat"
	}
	require.NoError(t, os.WriteFile(filepath.Join(bin, name), []byte("exit 0\n"), 0o755))
	t.Setenv("PATH", bin)
}

func TestInstallIgnoresOmpDirectoryFromPiAgentDirAlone(t *testing.T) {
	setupTestEnv(t)
	root := t.TempDir()
	t.Setenv("PI_CODING_AGENT_DIR", root)
	t.Setenv("PATH", t.TempDir())
	require.NoError(t, os.MkdirAll(filepath.Join(root, "extensions"), 0o755))

	results, err := Install(nil)
	require.NoError(t, err)
	assert.NoDirExists(t, filepath.Join(root, "skills"))
	for _, result := range results {
		if result.Agent == AgentOmp {
			assert.True(t, result.Skipped)
		}
	}

	putOmpOnPath(t)
	_, err = Install(nil)
	require.NoError(t, err)
	assert.FileExists(t, filepath.Join(root, "skills", "roborev-fix", "SKILL.md"))
}

func TestOmpProfileVariablesStayEvidenceWithoutExecutable(t *testing.T) {
	home := setupTestEnv(t)
	t.Setenv("PATH", t.TempDir())
	t.Setenv("PI_CODING_AGENT_DIR", t.TempDir())
	t.Setenv("OMP_PROFILE", "work")
	require.NoError(t, os.MkdirAll(filepath.Join(home, ".omp", "profiles", "work", "agent"), 0o755))

	assert.True(t, Detected(AgentOmp))
	assert.True(t, Detected(AgentQwen))
}

// Inside a profile session omp exports all three variables, naming the same
// directory, to its child processes.
func TestOmpProfileSessionEnvironmentIsDetectedWithoutExecutable(t *testing.T) {
	home := setupTestEnv(t)
	t.Setenv("PATH", t.TempDir())
	agentDir := filepath.Join(home, ".omp", "profiles", "work", "agent")
	require.NoError(t, os.MkdirAll(agentDir, 0o755))
	t.Setenv("OMP_PROFILE", "work")
	t.Setenv("PI_PROFILE", "work")
	t.Setenv("PI_CODING_AGENT_DIR", agentDir)

	assert.True(t, Detected(AgentOmp))
	_, err := Install(nil)
	require.NoError(t, err)
	assert.FileExists(t, filepath.Join(agentDir, "skills", "roborev-fix", "SKILL.md"))
}

func TestOmpDirectoryFromPiAgentDirAloneIsNotAvailableUntilInstalled(t *testing.T) {
	setupTestEnv(t)
	root := t.TempDir()
	t.Setenv("PI_CODING_AGENT_DIR", root)
	t.Setenv("PATH", t.TempDir())

	status, ok := StatusForAgent(AgentOmp)
	require.True(t, ok)
	assert.False(t, status.Available)

	results, err := Install(nil)
	require.NoError(t, err)
	for _, result := range results {
		if result.Agent == AgentOmp {
			assert.True(t, result.Skipped)
			assert.Contains(t, result.SkipReason, "PI_CODING_AGENT_DIR")
		}
	}

	_, err = InstallToPath(AgentOmp, filepath.Join(root, "skills"), nil)
	require.NoError(t, err)
	status, _ = StatusForAgent(AgentOmp)
	assert.True(t, status.Available)
	assert.Equal(t, SkillCurrent, status.Skills["roborev-fix"])
}

func TestOmpDetectionFollowsWhereKitResolvesOmpDirectory(t *testing.T) {
	for _, tc := range []struct {
		name string
		env  map[string]string
		want bool
	}{
		{"pi dir alone", nil, false},
		{"default profile", map[string]string{"OMP_PROFILE": "default"}, false},
		{"config dir naming the same directory", map[string]string{"PI_CONFIG_DIR": ".omp"}, false},
		{"alternate config dir", map[string]string{"PI_CONFIG_DIR": ".omp-alt"}, false},
		{"named profile", map[string]string{"OMP_PROFILE": "work"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := setupTestEnv(t)
			t.Setenv("PATH", t.TempDir())
			t.Setenv("PI_CODING_AGENT_DIR", filepath.Join(home, ".omp", "agent"))
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			assert.Equal(t, tc.want, Detected(AgentOmp))
		})
	}
}

func TestInstallRefreshesExistingOmpSkillsInPiAgentDirAlone(t *testing.T) {
	setupTestEnv(t)
	root := t.TempDir()
	t.Setenv("PI_CODING_AGENT_DIR", root)
	t.Setenv("PATH", t.TempDir())
	skillsDir := filepath.Join(root, "skills")
	_, err := InstallToPath(AgentOmp, skillsDir, nil)
	require.NoError(t, err)
	stale := filepath.Join(skillsDir, "roborev-fix", "SKILL.md")
	require.NoError(t, os.WriteFile(stale, []byte("stale"), 0o644))

	_, err = Install(nil, Replace)
	require.NoError(t, err)

	content, err := os.ReadFile(stale)
	require.NoError(t, err)
	assert.NotEqual(t, "stale", string(content))
}
