package agenthook

import (
	"bytes"
	"encoding/json/v2"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	kitagenthook "go.kenn.io/kit/agenthook"

	"go.kenn.io/roborev/internal/testutil"
)

func TestKitInstallOptionsUseProfileSpecificRunArguments(t *testing.T) {
	for _, profile := range kitagenthook.Profiles() {
		t.Run(string(profile.Agent), func(t *testing.T) {
			opts := kitInstallOptions(profile.Agent, InstallOptions{
				Executable: "/opt/bin/roborev",
				Timeout:    10 * time.Second,
			})

			assert.Equal(t, []string{
				"agent-hook", "run", "--agent", string(profile.Agent), agentHookMarker,
			}, opts.Arguments)
			assert.Equal(t, agentHookMarker, opts.Marker)
			count := 3
			if slices.Contains(profile.SupportedEvents, kitagenthook.EventPostToolUseFailure) {
				count = 4
				assert.Contains(t, opts.Hooks, kitagenthook.Hook{Event: kitagenthook.EventPostToolUseFailure, Matcher: kitagenthook.ToolBash, Timeout: 10 * time.Second})
			}
			assert.Len(t, opts.Hooks, count)
		})
	}
}

func TestClaudeKitInstallOptionsKeepExecutableAndArguments(t *testing.T) {
	executable := `C:\Users\example\roborev.exe`
	opts, err := KitInstallOptions(kitagenthook.AgentClaude, InstallOptions{
		Executable: executable,
		Timeout:    10 * time.Second,
	})
	require.NoError(t, err)

	assert.Equal(t, executable, opts.Executable)
	assert.Equal(t, []string{"agent-hook", "run", "--agent", "claude", agentHookMarker}, opts.Arguments)
}

func TestRunInstallReplaceRequiresExplicitKitProfile(t *testing.T) {
	for _, profile := range []string{"", "all", "grok", "zcode"} {
		err := RunInstall(InstallOptions{Agent: profile, ReplaceForeign: true}, io.Discard)
		require.ErrorContains(t, err, "--replace requires one explicit Kit agent profile")
	}
}

func TestRunInstallReportsKeptSkillsAfterWriteFailure(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "settings.json")
	opts := InstallOptions{Agent: "claude", ConfigPath: path, Executable: "/opt/bin/roborev"}
	require.NoError(t, RunInstall(opts, &bytes.Buffer{}))
	dir := filepath.Join(root, "skills")
	kept := filepath.Join(dir, "roborev-design-review", "SKILL.md")
	require.NoError(t, os.WriteFile(kept, []byte("personal"), 0o644))
	blocked := filepath.Join(dir, "roborev-design-review-branch", "SKILL.md")
	require.NoError(t, os.Remove(blocked))
	if err := os.Symlink(filepath.Join(root, "missing", "skill"), blocked); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	var output bytes.Buffer
	err := RunInstall(opts, &output)
	require.ErrorContains(t, err, "roborev-design-review-branch/SKILL.md")
	assert.Contains(t, output.String(), ": roborev-design-review; replace all of them with")
	assert.Contains(t, output.String(), "--replace")
}

func TestCommandAgentRequiresExactlyOneSelection(t *testing.T) {
	tests := []struct {
		name    string
		command string
		want    kitagenthook.Agent
		wantErr string
	}{
		{name: "space form", command: "roborev agent-hook run --agent qwen", want: kitagenthook.AgentQwen},
		{name: "equals form", command: "roborev agent-hook run --agent=qwen", want: kitagenthook.AgentQwen},
		{name: "quoted executable and agent", command: `"/opt/Roborev Dev" agent-hook run --agent "qwen"`, want: kitagenthook.AgentQwen},
		{name: "duplicate", command: "roborev agent-hook run --agent qwen --agent qwen", wantErr: "exactly one"},
		{name: "conflict", command: "roborev agent-hook run --agent qwen --agent gemini", wantErr: "exactly one"},
		{name: "missing value", command: "roborev agent-hook run --agent", wantErr: "requires a value"},
		{name: "empty value", command: "roborev agent-hook run --agent=", wantErr: "requires a value"},
		{name: "argument terminator", command: "roborev agent-hook run -- --agent qwen", wantErr: "argument terminator"},
		{name: "quoted data", command: `echo "roborev agent-hook run --agent qwen"`, wantErr: "must invoke"},
		{name: "chained command", command: "roborev agent-hook run --agent qwen; echo skipped", wantErr: "shell operator"},
		{name: "quoted invocation", command: `sh -c "roborev agent-hook run --agent qwen"`, wantErr: "must invoke"},
		{name: "quoted command substitution", command: `roborev agent-hook run --agent "$(agent)"`, wantErr: "shell operator"},
		{name: "quoted backticks", command: "roborev agent-hook run --agent \"`agent`\"", wantErr: "shell operator"},
		{name: "escaped newline substitution", command: "roborev agent-hook run --agent \"$\\\n(agent)\"", wantErr: "single command line"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := commandAgent(tt.command)
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestRunInstallAllInstallsSupportedProfiles(t *testing.T) {
	for _, mcp := range []bool{false, true} {
		t.Run(fmt.Sprint(mcp), func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			t.Setenv("LOCALAPPDATA", filepath.Join(home, "local"))
			for _, name := range []string{"CODEX_HOME", "CLAUDE_CONFIG_DIR", "COPILOT_HOME", "GEMINI_CLI_HOME", "HERMES_HOME", "QWEN_HOME", "GROK_HOME"} {
				t.Setenv(name, "")
			}
			require.NoError(t, RunInstall(InstallOptions{Agent: "all", Executable: "/opt/bin/roborev", MCP: mcp}, &bytes.Buffer{}))
		})
	}
}

func TestRunInstallUsesKitForQwen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	var stdout bytes.Buffer

	err := RunInstall(InstallOptions{
		Agent:      "qwen",
		Executable: "/opt/bin/custom-hook",
		ConfigPath: path,
		Timeout:    10 * time.Second,
	}, &stdout)

	require.NoError(t, err)
	body, err := os.ReadFile(path)
	require.NoError(t, err)
	testutil.AssertQwenHookCommands(t, body, "/opt/bin/custom-hook",
		"agent-hook", "run", "--agent", "qwen", agentHookMarker)
	assert.Contains(t, stdout.String(), "installed Qwen Code agent hooks")
}

func TestRunInstallKeepsDifferingBundledSkillsForSupportedProfiles(t *testing.T) {
	tests := []struct {
		agent      string
		configName string
	}{
		{agent: "claude", configName: "settings.json"},
		{agent: "codex", configName: "hooks.json"},
		{agent: "droid", configName: "hooks.json"},
		{agent: "grok", configName: filepath.Join("hooks", "roborev.json")},
		{agent: "copilot", configName: filepath.Join("hooks", "agenthook.json")},
		{agent: "cursor", configName: "hooks.json"},
		{agent: "gemini", configName: "settings.json"},
		{agent: "hermes", configName: "config.yaml"},
		{agent: "omp", configName: filepath.Join("extensions", "agenthook-omp.js")},
		{agent: "qwen", configName: "settings.json"},
		{agent: "zcode", configName: filepath.Join("cli", "config.json")},
	}

	for _, tt := range tests {
		t.Run(tt.agent, func(t *testing.T) {
			root := t.TempDir()
			if tt.agent == "zcode" {
				// The ZCode install writes plugin files under the roborev
				// data directory; keep them inside the test sandbox.
				t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
			}
			configPath := filepath.Join(root, tt.configName)
			opts := InstallOptions{
				Agent: tt.agent, Executable: "/opt/bin/roborev",
				ConfigPath: configPath, Timeout: 10 * time.Second,
			}

			require.NoError(t, RunInstall(opts, &bytes.Buffer{}))
			skillPath := filepath.Join(root, "skills", "roborev-fix", "SKILL.md")
			installed, err := os.ReadFile(skillPath)
			require.NoError(t, err)
			assert.NotEmpty(t, installed)

			require.NoError(t, os.WriteFile(skillPath, []byte("stale"), 0o644))
			var output bytes.Buffer
			require.NoError(t, RunInstall(opts, &output))
			assert.Contains(t, output.String(), "roborev-fix")
			assert.Contains(t, output.String(), "--replace")
			updated, err := os.ReadFile(skillPath)
			require.NoError(t, err)
			assert.Equal(t, []byte("stale"), updated)
		})
	}
}

func TestRunInstallOmpFollowsProfileDirectory(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("OMP_PROFILE", "work")
	agentDir := filepath.Join(home, ".omp", "profiles", "work", "agent")

	require.NoError(t, RunInstall(InstallOptions{
		Agent: "omp", Executable: "/opt/bin/roborev", Timeout: 10 * time.Second,
	}, &bytes.Buffer{}))

	assert.FileExists(t, filepath.Join(agentDir, "extensions", "agenthook-omp.js"))
	assert.FileExists(t, filepath.Join(agentDir, "skills", "roborev-fix", "SKILL.md"))
}

func TestRunInstallRejectsCommandForExtensionProfiles(t *testing.T) {
	for agent, module := range map[string]string{"omp": "agenthook-omp.js", "pi": "agenthook.js"} {
		t.Run(agent, func(t *testing.T) {
			control := filepath.Join(t.TempDir(), "extensions", module)
			require.NoError(t, RunInstall(InstallOptions{
				Agent: agent, Executable: "/opt/bin/roborev", ConfigPath: control,
			}, &bytes.Buffer{}))
			path := filepath.Join(t.TempDir(), "extensions", module)

			err := RunInstall(InstallOptions{
				Agent:      agent,
				Command:    "roborev agent-hook run --agent " + agent,
				ConfigPath: path,
			}, &bytes.Buffer{})

			require.ErrorContains(t, err, "hooks need Executable and Arguments")
			_, statErr := os.Stat(path)
			assert.ErrorIs(t, statErr, os.ErrNotExist)
		})
	}
}

func TestRunDumpRefusesProfilesInstallRefuses(t *testing.T) {
	for _, agent := range []string{"muse", "opencode", "agy"} {
		t.Run(agent, func(t *testing.T) {
			var stdout bytes.Buffer
			err := RunDump(InstallOptions{Agent: agent, Executable: "/opt/bin/roborev"}, &stdout)
			require.ErrorContains(t, err, "unsupported agent hook profile")
			assert.Empty(t, stdout.String())
		})
	}
}

func TestRunDumpPrintsOmpModule(t *testing.T) {
	var stdout bytes.Buffer
	err := RunDump(InstallOptions{
		Agent: "omp", Executable: "/opt/bin/roborev", ConfigPath: filepath.Join(t.TempDir(), "agenthook-omp.js"),
	}, &stdout)
	require.NoError(t, err)
	assert.Contains(t, stdout.String(), "export default function (omp)")
	assert.Contains(t, stdout.String(), "agent-hook")
	assert.False(t, strings.HasPrefix(strings.TrimSpace(stdout.String()), "{"))
}

func TestRunInstallRejectsCommandForDifferentProfile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")

	err := RunInstall(InstallOptions{
		Agent:      "gemini",
		Command:    "roborev agent-hook run --agent qwen",
		ConfigPath: path,
	}, &bytes.Buffer{})

	require.Error(t, err)
	require.ErrorContains(t, err, "selects qwen, not gemini")
	_, statErr := os.Stat(path)
	assert.ErrorIs(t, statErr, os.ErrNotExist)
}

func TestRunInstallAddsOwnershipMarkerToCustomCommand(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")

	err := RunInstall(InstallOptions{
		Agent:      "qwen",
		Command:    `"/opt/Roborev Dev" agent-hook run --agent "qwen"`,
		ConfigPath: path,
	}, &bytes.Buffer{})

	require.NoError(t, err)
	body, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Contains(t, string(body), agentHookMarker)
}

func TestRunDumpWritesCompleteNativeConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	var stdout bytes.Buffer

	err := RunDump(InstallOptions{
		Agent:      "qwen",
		Executable: "/opt/bin/roborev",
		ConfigPath: path,
		Timeout:    10 * time.Second,
	}, &stdout)

	require.NoError(t, err)
	testutil.AssertQwenHookCommands(t, stdout.Bytes(), "/opt/bin/roborev",
		"agent-hook", "run", "--agent", "qwen", agentHookMarker)
	_, statErr := os.Stat(path)
	assert.ErrorIs(t, statErr, os.ErrNotExist)
}

func TestRunInstallMCPMergesSharedSettingsAndInstallsSkill(t *testing.T) {
	root := t.TempDir()
	configPath := filepath.Join(root, "settings.json")
	opts := InstallOptions{Agent: "gemini", Executable: "/opt/bin/roborev", ConfigPath: configPath, Timeout: 10 * time.Second, MCP: true, MCPTransport: "http", MCPURL: "http://127.0.0.1:7373/mcp"}
	require.NoError(t, RunInstall(opts, &bytes.Buffer{}))
	data, err := os.ReadFile(configPath)
	require.NoError(t, err)
	var config map[string]any
	require.NoError(t, json.Unmarshal(data, &config))
	assert.Contains(t, config, "hooks")
	assert.Equal(t, "http://127.0.0.1:7373/mcp", config["mcpServers"].(map[string]any)["roborev"].(map[string]any)["httpUrl"])
	assert.Contains(t, string(data), "--mcp")
	assert.Contains(t, string(data), "--roborev-server")
	skill, err := os.ReadFile(filepath.Join(root, "skills", "roborev-fix", "SKILL.md"))
	require.NoError(t, err)
	assert.Contains(t, string(skill), "roborev_complete_fix")
	require.NoError(t, RunInstall(opts, &bytes.Buffer{}))
	repeated, err := os.ReadFile(configPath)
	require.NoError(t, err)
	assert.JSONEq(t, string(data), string(repeated))
}

func TestMCPHookDryRunMatchesInstallation(t *testing.T) {
	for _, agent := range []string{"gemini", "qwen", "hermes", "codex", "omp", "pi"} {
		t.Run(agent, func(t *testing.T) {
			root := t.TempDir()
			name := "settings.json"
			if agent == "hermes" {
				name = "config.yaml"
			}
			if agent == "codex" {
				name = "hooks.json"
			}
			if agent == "omp" {
				name = filepath.Join("extensions", "agenthook-omp.js")
			}
			if agent == "pi" {
				name = filepath.Join("extensions", "agenthook.js")
			}
			path := filepath.Join(root, name)
			opts := InstallOptions{Agent: agent, ConfigPath: path, MCP: true, DryRun: true, Executable: "/opt/bin/roborev"}
			var preview bytes.Buffer
			require.NoError(t, RunInstall(opts, &preview))
			_, err := os.Stat(path)
			require.ErrorIs(t, err, os.ErrNotExist)
			assert.Contains(t, preview.String(), filepath.Join(root, "skills"))
			opts.DryRun = false
			require.NoError(t, RunInstall(opts, &bytes.Buffer{}))
			mcpPath := path
			if agent == "codex" {
				mcpPath = filepath.Join(root, "config.toml")
			}
			if agent == "omp" || agent == "pi" {
				mcpPath = filepath.Join(root, "mcp.json")
			}
			installed, err := os.ReadFile(mcpPath)
			require.NoError(t, err)
			assert.Contains(t, preview.String(), string(installed))
		})
	}
}

func TestMCPHookCustomCommandUsesItsExecutable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	require.NoError(t, RunInstall(InstallOptions{
		Agent: "qwen", ConfigPath: path, MCP: true,
		Command: `"/opt/Roborev Dev" agent-hook run --agent qwen`,
	}, &bytes.Buffer{}))
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	var doc struct {
		Servers map[string]struct {
			Command string `json:"command"`
		} `json:"mcpServers"`
	}
	require.NoError(t, json.Unmarshal(data, &doc))
	assert.Equal(t, "/opt/Roborev Dev", doc.Servers["roborev"].Command)
}

func TestMCPHookClaudeConfigIsIndependentOfHookPath(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	path := filepath.Join(home, ".claude", "settings.json")
	require.NoError(t, RunInstall(InstallOptions{Agent: "claude", ConfigPath: path, MCP: true, Executable: "/opt/bin/roborev"}, &bytes.Buffer{}))
	data, err := os.ReadFile(filepath.Join(home, ".claude.json"))
	require.NoError(t, err)
	assert.Contains(t, string(data), "mcpServers")
}

func TestMCPHookRejectsUnusableDaemonURL(t *testing.T) {
	for _, url := range []string{"https://127.0.0.1:7373/mcp", "http://192.0.2.1:7373/mcp"} {
		opts := InstallOptions{Agent: "qwen", ConfigPath: filepath.Join(t.TempDir(), "settings.json"), MCP: true, MCPTransport: "http", MCPURL: url}
		require.Error(t, RunInstall(opts, &bytes.Buffer{}))
	}
}

func TestKitProfilesRegisterStopWithTheReviewWaitTimeout(t *testing.T) {
	for agent := range profileExecutables {
		if agent == AgentGrok || agent == AgentZcode {
			continue
		}
		t.Run(string(agent), func(t *testing.T) {
			timeout := 17 * time.Second
			planned, err := planNativeHooks(agent, InstallOptions{
				Executable: "/opt/bin/roborev",
				ConfigPath: filepath.Join(t.TempDir(), "hooks.json"),
				Timeout:    timeout,
			})
			require.NoError(t, err)
			unit := int64(time.Second)
			if agent == kitagenthook.AgentGemini || agent == kitagenthook.AgentQwen {
				unit = int64(time.Millisecond)
			}
			data := string(planned.Data)
			assert.Contains(t, data, fmt.Sprint(int64(StopHookTimeout)/unit), "Stop gets the review wait timeout")
			assert.Contains(t, data, fmt.Sprint(int64(timeout)/unit), "tool hooks keep the requested timeout")
			for _, hook := range kitInstallOptions(agent, InstallOptions{Timeout: timeout}).Hooks {
				want := timeout
				if hook.Event == kitagenthook.EventStop {
					want = StopHookTimeout
				}
				assert.Equal(t, want, hook.Timeout, hook.Event)
			}
		})
	}
}

func TestRunInstallOmpMCPFollowsProfileDirectory(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("OMP_PROFILE", "work")
	agentDir := filepath.Join(home, ".omp", "profiles", "work", "agent")

	require.NoError(t, RunInstall(InstallOptions{
		Agent: "omp", Executable: "/opt/bin/roborev", Timeout: 10 * time.Second, MCP: true,
	}, &bytes.Buffer{}))

	assert.FileExists(t, filepath.Join(agentDir, "mcp.json"))
	assert.NoDirExists(t, filepath.Join(home, ".omp", "agent"))
}

func TestRunInstallOmpExplicitConfigIgnoresInvalidProfile(t *testing.T) {
	root := t.TempDir()
	t.Setenv("OMP_PROFILE", "Work")
	path := filepath.Join(root, "extensions", "agenthook-omp.js")

	require.NoError(t, RunInstall(InstallOptions{
		Agent: "omp", Executable: "/opt/bin/roborev", ConfigPath: path, MCP: true,
	}, &bytes.Buffer{}))

	assert.FileExists(t, filepath.Join(root, "mcp.json"))
}
