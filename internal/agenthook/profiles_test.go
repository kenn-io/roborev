package agenthook

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	kitagenthook "go.kenn.io/kit/agenthook"
)

func TestSelectProfilesAutoDetectsExecutableOrConfigDirectory(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	bin := filepath.Join(root, "bin")
	require.NoError(t, os.MkdirAll(home, 0o755))
	require.NoError(t, os.MkdirAll(bin, 0o755))

	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("LOCALAPPDATA", filepath.Join(root, "local-app-data"))
	for name, dir := range map[string]string{
		"CODEX_HOME":        "codex",
		"CLAUDE_CONFIG_DIR": "claude",
		"COPILOT_HOME":      "copilot",
		"GEMINI_CLI_HOME":   "gemini",
		"HERMES_HOME":       "hermes",
		"QWEN_HOME":         "qwen",
	} {
		t.Setenv(name, filepath.Join(root, "agent-homes", dir))
	}

	gemini := filepath.Join(bin, "gemini")
	if runtime.GOOS == "windows" {
		gemini += ".bat"
	}
	require.NoError(t, os.WriteFile(gemini, []byte("exit 0\n"), 0o755))
	// Pi is a local profile in roborev; its extension directory selects it
	// when PI_CODING_AGENT_DIR is unset (testenv), so omp is not detected here.
	pi, err := kitagenthook.ConfigPath(kitagenthook.AgentPi)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Dir(pi), 0o755))
	t.Setenv("PATH", bin)
	require.NoError(t, os.MkdirAll(filepath.Join(root, "agent-homes", "qwen"), 0o755))

	agents, err := SelectProfiles("")

	require.NoError(t, err)
	assert.Equal(t, []kitagenthook.Agent{
		kitagenthook.AgentGemini,
		kitagenthook.AgentQwen,
		kitagenthook.AgentPi,
	}, agents)
}

func TestSelectProfilesDetectsOmpByExecutableOrExtensionsDirectory(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("USERPROFILE", root)
	t.Setenv("LOCALAPPDATA", filepath.Join(root, "local-app-data"))
	for _, name := range []string{"CODEX_HOME", "CLAUDE_CONFIG_DIR", "COPILOT_HOME", "GEMINI_CLI_HOME", "HERMES_HOME", "QWEN_HOME", "GROK_HOME"} {
		t.Setenv(name, filepath.Join(root, "agent-homes", name))
	}
	bin := filepath.Join(root, "bin")
	require.NoError(t, os.MkdirAll(bin, 0o755))
	t.Setenv("PATH", bin)

	_, err := SelectProfiles("")
	require.ErrorContains(t, err, "no installed coding agents")

	require.NoError(t, os.MkdirAll(filepath.Join(root, ".omp", "agent"), 0o755))
	_, err = SelectProfiles("")
	require.ErrorContains(t, err, "no installed coding agents")

	require.NoError(t, os.MkdirAll(filepath.Join(root, ".omp", "agent", "extensions"), 0o755))
	agents, err := SelectProfiles("")
	require.NoError(t, err)
	assert.Equal(t, []kitagenthook.Agent{kitagenthook.AgentOmp}, agents)

	require.NoError(t, os.RemoveAll(filepath.Join(root, ".omp")))
	omp := filepath.Join(bin, "omp")
	if runtime.GOOS == "windows" {
		omp += ".bat"
	}
	require.NoError(t, os.WriteFile(omp, []byte("exit 0\n"), 0o755))
	agents, err = SelectProfiles("")
	require.NoError(t, err)
	assert.Equal(t, []kitagenthook.Agent{kitagenthook.AgentOmp}, agents)
}

func TestSelectProfilesAllUsesKitOrderThenGrok(t *testing.T) {
	agents, err := SelectProfiles("all")

	require.NoError(t, err)
	assert.Equal(t, []kitagenthook.Agent{
		kitagenthook.AgentClaude,
		kitagenthook.AgentCodex,
		kitagenthook.AgentCopilot,
		kitagenthook.AgentCursor,
		kitagenthook.AgentDroid,
		kitagenthook.AgentGemini,
		kitagenthook.AgentHermes,
		kitagenthook.AgentOmp,
		kitagenthook.AgentQwen,
		kitagenthook.AgentPi,
		AgentGrok,
		AgentZcode,
	}, agents)
}

func TestSelectProfilesRejectsUnsupportedAgent(t *testing.T) {
	_, err := SelectProfiles("opencode")
	require.ErrorContains(t, err, "unsupported agent hook profile")
}

func TestSelectProfilesExplicitPi(t *testing.T) {
	agents, err := SelectProfiles("pi")
	require.NoError(t, err)
	assert.Equal(t, []kitagenthook.Agent{kitagenthook.AgentPi}, agents)
}

func TestSelectProfilesDetectsPiByExecutable(t *testing.T) {
	for _, executable := range []string{"pi", "pi-bolt"} {
		t.Run(executable, func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("HOME", root)
			t.Setenv("USERPROFILE", root)
			t.Setenv("LOCALAPPDATA", filepath.Join(root, "local-app-data"))
			for _, name := range []string{"CODEX_HOME", "CLAUDE_CONFIG_DIR", "COPILOT_HOME", "GEMINI_CLI_HOME", "HERMES_HOME", "QWEN_HOME", "GROK_HOME"} {
				t.Setenv(name, filepath.Join(root, "agent-homes", name))
			}
			bin := filepath.Join(root, "bin")
			require.NoError(t, os.MkdirAll(bin, 0o755))
			name := executable
			if runtime.GOOS == "windows" {
				name += ".bat"
			}
			require.NoError(t, os.WriteFile(filepath.Join(bin, name), []byte("exit 0\n"), 0o755))
			t.Setenv("PATH", bin)

			agents, err := SelectProfiles("")
			require.NoError(t, err)
			assert.Contains(t, agents, kitagenthook.AgentPi)
		})
	}
}

func TestSelectProfilesDoesNotTreatGrokAgentAliasAsCursor(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	bin := filepath.Join(root, "bin")
	require.NoError(t, os.MkdirAll(home, 0o755))
	require.NoError(t, os.MkdirAll(bin, 0o755))

	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("LOCALAPPDATA", filepath.Join(root, "local-app-data"))
	t.Setenv("PATH", bin)
	for _, name := range []string{
		"CODEX_HOME", "CLAUDE_CONFIG_DIR", "COPILOT_HOME",
		"GEMINI_CLI_HOME", "HERMES_HOME", "QWEN_HOME",
	} {
		t.Setenv(name, filepath.Join(root, "agent-homes", name))
	}

	extension := ""
	if runtime.GOOS == "windows" {
		extension = ".exe"
	}
	grok := filepath.Join(bin, "grok"+extension)
	alias := filepath.Join(bin, "agent"+extension)
	require.NoError(t, os.WriteFile(grok, []byte("grok fixture"), 0o755))
	require.NoError(t, os.Link(grok, alias))

	agents, err := SelectProfiles("")

	require.NoError(t, err)
	assert.Equal(t, []kitagenthook.Agent{AgentGrok}, agents)
}

func TestSelectProfilesAutoReturnsActionableErrorWhenNothingDetected(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", filepath.Join(root, "home"))
	t.Setenv("USERPROFILE", filepath.Join(root, "home"))
	t.Setenv("LOCALAPPDATA", filepath.Join(root, "local-app-data"))
	t.Setenv("PATH", filepath.Join(root, "bin"))
	for _, name := range []string{
		"CODEX_HOME", "CLAUDE_CONFIG_DIR", "COPILOT_HOME",
		"GEMINI_CLI_HOME", "HERMES_HOME", "QWEN_HOME",
	} {
		t.Setenv(name, filepath.Join(root, "agent-homes", name))
	}

	_, err := SelectProfiles("")

	require.Error(t, err)
	require.ErrorContains(t, err, "--agent")
	require.ErrorContains(t, err, "--agent all")
}

func TestSelectProfilesAutoDetectsZcodeConfigDirectory(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	require.NoError(t, os.MkdirAll(home, 0o755))
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("LOCALAPPDATA", filepath.Join(root, "local-app-data"))
	t.Setenv("PATH", filepath.Join(root, "empty-bin"))
	require.NoError(t, os.MkdirAll(filepath.Join(home, ".zcode", "cli"), 0o755))

	agents, err := SelectProfiles("")

	require.NoError(t, err)
	assert.Equal(t, []kitagenthook.Agent{AgentZcode}, agents)
}

func TestSelectProfilesIgnoresOmpDirectoryFromPiAgentDirAlone(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("USERPROFILE", root)
	t.Setenv("LOCALAPPDATA", filepath.Join(root, "local-app-data"))
	for _, name := range []string{"CODEX_HOME", "CLAUDE_CONFIG_DIR", "COPILOT_HOME", "GEMINI_CLI_HOME", "HERMES_HOME", "QWEN_HOME", "GROK_HOME"} {
		t.Setenv(name, filepath.Join(root, "agent-homes", name))
	}
	agentDir := filepath.Join(root, "pi-agent")
	require.NoError(t, os.MkdirAll(filepath.Join(agentDir, "extensions"), 0o755))
	t.Setenv("PI_CODING_AGENT_DIR", agentDir)
	bin := filepath.Join(root, "bin")
	require.NoError(t, os.MkdirAll(bin, 0o755))
	t.Setenv("PATH", bin)

	_, err := SelectProfiles("")
	require.ErrorContains(t, err, "no installed coding agents")

	agents, err := SelectProfiles("omp")
	require.NoError(t, err)
	assert.Equal(t, []kitagenthook.Agent{kitagenthook.AgentOmp}, agents)

	omp := filepath.Join(bin, "omp")
	if runtime.GOOS == "windows" {
		omp += ".bat"
	}
	require.NoError(t, os.WriteFile(omp, []byte("exit 0\n"), 0o755))
	agents, err = SelectProfiles("")
	require.NoError(t, err)
	assert.Equal(t, []kitagenthook.Agent{kitagenthook.AgentOmp}, agents)
}

func TestRunInstallExplicitOmpHonoursPiAgentDir(t *testing.T) {
	agentDir := t.TempDir()
	t.Setenv("PI_CODING_AGENT_DIR", agentDir)
	t.Setenv("PATH", t.TempDir())

	require.NoError(t, RunInstall(InstallOptions{Agent: "omp", Executable: "/opt/bin/roborev", MCP: true}, &bytes.Buffer{}))

	assert.FileExists(t, filepath.Join(agentDir, "extensions", "agenthook-omp.js"))
	assert.FileExists(t, filepath.Join(agentDir, "mcp.json"))
}

func TestRunInstallExplicitPiHonoursPiAgentDir(t *testing.T) {
	agentDir := t.TempDir()
	t.Setenv("PI_CODING_AGENT_DIR", agentDir)
	t.Setenv("PATH", t.TempDir())

	require.NoError(t, RunInstall(InstallOptions{Agent: "pi", Executable: "/opt/bin/roborev", Timeout: 10 * time.Second, MCP: true}, &bytes.Buffer{}))

	assert.FileExists(t, filepath.Join(agentDir, "extensions", "agenthook.js"))
	assert.FileExists(t, filepath.Join(agentDir, "mcp.json"))
	assert.FileExists(t, filepath.Join(agentDir, "skills", "roborev-fix", "SKILL.md"))
	ok, err := InstalledForAgent(filepath.Join(agentDir, "extensions", "agenthook.js"), "pi")
	require.NoError(t, err)
	assert.True(t, ok)
	ok, err = InstalledForAgent(filepath.Join(agentDir, "extensions", "missing.js"), "pi")
	require.NoError(t, err)
	assert.False(t, ok)
}

func TestSelectProfilesDetectsInstalledPiExtensionWithoutExecutable(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("USERPROFILE", root)
	t.Setenv("LOCALAPPDATA", filepath.Join(root, "local-app-data"))
	for _, name := range []string{"CODEX_HOME", "CLAUDE_CONFIG_DIR", "COPILOT_HOME", "GEMINI_CLI_HOME", "HERMES_HOME", "QWEN_HOME", "GROK_HOME"} {
		t.Setenv(name, filepath.Join(root, "agent-homes", name))
	}
	t.Setenv("PATH", filepath.Join(root, "empty-bin"))
	agentDir := filepath.Join(root, "pi-agent")
	t.Setenv("PI_CODING_AGENT_DIR", agentDir)
	extPath := filepath.Join(agentDir, "extensions", "agenthook.js")

	// An unrelated directory under PI_CODING_AGENT_DIR is not Pi evidence.
	require.NoError(t, os.MkdirAll(filepath.Dir(extPath), 0o755))
	_, err := SelectProfiles("")
	require.ErrorContains(t, err, "no installed coding agents")

	require.NoError(t, RunInstall(InstallOptions{Agent: "pi", ConfigPath: extPath, Executable: "/opt/bin/roborev", Timeout: 10 * time.Second}, &bytes.Buffer{}))
	agents, err := SelectProfiles("")
	require.NoError(t, err)
	assert.Equal(t, []kitagenthook.Agent{kitagenthook.AgentPi}, agents)
	assert.NoFileExists(t, filepath.Join(agentDir, "extensions", "agenthook-omp.js"))
}

func TestSelectProfilesDetectsInstalledOmpExtensionWithoutExecutable(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("USERPROFILE", root)
	t.Setenv("LOCALAPPDATA", filepath.Join(root, "local-app-data"))
	for _, name := range []string{"CODEX_HOME", "CLAUDE_CONFIG_DIR", "COPILOT_HOME", "GEMINI_CLI_HOME", "HERMES_HOME", "QWEN_HOME", "GROK_HOME"} {
		t.Setenv(name, filepath.Join(root, "agent-homes", name))
	}
	t.Setenv("PATH", filepath.Join(root, "empty-bin"))
	agentDir := filepath.Join(root, "omp-agent")
	t.Setenv("PI_CODING_AGENT_DIR", agentDir)
	extPath := filepath.Join(agentDir, "extensions", "agenthook-omp.js")

	require.NoError(t, RunInstall(InstallOptions{Agent: "omp", ConfigPath: extPath, Executable: "/opt/bin/roborev", Timeout: 10 * time.Second}, &bytes.Buffer{}))
	agents, err := SelectProfiles("")
	require.NoError(t, err)
	assert.Equal(t, []kitagenthook.Agent{kitagenthook.AgentOmp}, agents)
	assert.NoFileExists(t, filepath.Join(agentDir, "extensions", "agenthook.js"))
}

func TestSelectProfilesIgnoresSharedSkillsWithoutHarnessExtension(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("USERPROFILE", root)
	t.Setenv("LOCALAPPDATA", filepath.Join(root, "local-app-data"))
	for _, name := range []string{"CODEX_HOME", "CLAUDE_CONFIG_DIR", "COPILOT_HOME", "GEMINI_CLI_HOME", "HERMES_HOME", "QWEN_HOME", "GROK_HOME"} {
		t.Setenv(name, filepath.Join(root, "agent-homes", name))
	}
	t.Setenv("PATH", filepath.Join(root, "empty-bin"))
	agentDir := filepath.Join(root, "shared-agent")
	t.Setenv("PI_CODING_AGENT_DIR", agentDir)
	require.NoError(t, os.MkdirAll(filepath.Join(agentDir, "extensions"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(agentDir, "skills", "roborev-fix"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(agentDir, "skills", "roborev-fix", "SKILL.md"), []byte("skill"), 0o644))

	_, err := SelectProfiles("")
	require.ErrorContains(t, err, "no installed coding agents")
}
