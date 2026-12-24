package main

import (
	"bytes"
	"encoding/json/v2"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/skills"
)

func TestMCPInstallCommandHTTPAndDryRun(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mc\u202ep.json")
	original := []byte(`{"mcpServers":{"other":{"command":"other"}}}`)
	require.NoError(t, os.WriteFile(path, original, 0o600))
	for _, dryRun := range []bool{true, false} {
		cmd := mcpCmd()
		var out bytes.Buffer
		cmd.SetOut(&out)
		args := []string{"install", "--agent", "droid", "--config", path, "--transport", "http", "--url", "http://127.0.0.1:7373/mcp"}
		if dryRun {
			args = append(args, "--dry-run")
		}
		cmd.SetArgs(args)
		require.NoError(t, cmd.Execute())
		assert.Contains(t, out.String(), "mcp.json")
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		if dryRun {
			assert.Equal(t, original, data)
			assert.Contains(t, out.String(), "http://127.0.0.1:7373/mcp")
		} else {
			var config struct {
				Servers map[string]map[string]any `json:"mcpServers"`
			}
			require.NoError(t, json.Unmarshal(data, &config))
			assert.Equal(t, "http", config.Servers["roborev"]["type"])
			assert.Equal(t, "other", config.Servers["other"]["command"])
		}
	}
}

func TestSkillsInstallCommandSelectsMCPMode(t *testing.T) {
	dir := t.TempDir()
	cmd := skillsCmd()
	cmd.SetArgs([]string{"install", "--path", dir, "--agent", "qwen", "--mcp"})
	require.NoError(t, cmd.Execute())
	body, err := os.ReadFile(filepath.Join(dir, "roborev-fix", "SKILL.md"))
	require.NoError(t, err)
	assert.Contains(t, string(body), "roborev_get_review")
	assert.Contains(t, string(body), "roborev_complete_fix")
}

func TestMCPInstallValidatesBeforeAgentDetection(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	for _, key := range []string{"CLAUDE_CONFIG_DIR", "CODEX_HOME", "GROK_HOME", "COPILOT_HOME", "GEMINI_CLI_HOME", "HERMES_HOME", "QWEN_HOME"} {
		t.Setenv(key, filepath.Join(home, key))
	}

	for _, args := range [][]string{{"install", "--transport", "invalid"}, {"install", "--transport", "http"}} {
		cmd := mcpCmd()
		cmd.SetArgs(args)
		require.Error(t, cmd.Execute())
	}
}

func TestMCPInstallDetectionReportsInvalidOmpProfileAndContinues(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("OMP_PROFILE", "Work")
	// Qwen comes after omp, so its config proves the loop continues past omp.
	qwenHome := filepath.Join(home, "qwen")
	require.NoError(t, os.MkdirAll(qwenHome, 0o755))
	t.Setenv("QWEN_HOME", qwenHome)
	require.NoError(t, os.MkdirAll(filepath.Join(home, ".omp", "agent"), 0o755))

	cmd := mcpCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	binary := filepath.Join(home, "roborev-bin")
	require.NoError(t, os.WriteFile(binary, []byte("exit 0\n"), 0o755))
	cmd.SetArgs([]string{"install", "--binary", binary})
	err := cmd.Execute()

	require.ErrorContains(t, err, "omp:")
	require.ErrorContains(t, err, "Work")
	assert.FileExists(t, filepath.Join(qwenHome, "settings.json"))
	assert.NoFileExists(t, filepath.Join(home, ".omp", "agent", "mcp.json"))
}

func TestMCPInstallDetectionIgnoresOmpDirectoryFromPiAgentDirAlone(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	agentDir := filepath.Join(home, "pi-agent")
	require.NoError(t, os.MkdirAll(agentDir, 0o755))
	t.Setenv("PI_CODING_AGENT_DIR", agentDir)
	t.Setenv("PATH", t.TempDir())
	binary := filepath.Join(home, "roborev-bin")
	require.NoError(t, os.WriteFile(binary, []byte("exit 0\n"), 0o755))

	run := func(args ...string) {
		cmd := mcpCmd()
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetArgs(append([]string{"install", "--binary", binary}, args...))
		require.NoError(t, cmd.Execute())
	}
	run()
	assert.NoFileExists(t, filepath.Join(agentDir, "mcp.json"))
	run("--agent", "omp")
	assert.FileExists(t, filepath.Join(agentDir, "mcp.json"))
}

func TestMCPInstallDetectionKeepsOmpWithInstalledSkillsInPiAgentDir(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	agentDir := filepath.Join(home, "pi-agent")
	t.Setenv("PI_CODING_AGENT_DIR", agentDir)
	t.Setenv("PATH", t.TempDir())
	_, err := skills.InstallToPath(skills.AgentOmp, filepath.Join(agentDir, "skills"), nil)
	require.NoError(t, err)
	binary := filepath.Join(home, "roborev-bin")
	require.NoError(t, os.WriteFile(binary, []byte("exit 0\n"), 0o755))

	cmd := mcpCmd()
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetArgs([]string{"install", "--binary", binary})
	require.NoError(t, cmd.Execute())

	assert.FileExists(t, filepath.Join(agentDir, "mcp.json"))
}
