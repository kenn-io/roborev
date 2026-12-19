package agenthook

import (
	"bytes"
	"encoding/json/v2"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGrokUninstallRequiresOwnedCommand(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hooks.json")
	const other = `{"theme":"light","hooks":{"Other":[],"Stop":[{"hooks":[
		{"type":"command","command":"echo --source=roborev-agent-hook"},
		{"type":"command","command":"roborev agent-hook run --agent grok"},
		{"type":"command","command":"roborev agent-hook run --agent zcode --source=roborev-agent-hook"},
		{"type":"command","command":"roborev agent-hook run --agent grok --source=roborev-agent-hook-other"},
		{"type":"command","command":"roborev agent-hook run --agent grok --instruction --source=roborev-agent-hook"},
		{"type":"command","command":"roborev agent-hook run --config --agent=grok --source=roborev-agent-hook"},
		{"type":"command","command":"roborev agent-hook run --agent grok --source=roborev-agent-hook","_managedBy":"other"},
        {"type":"command","command":"roborev agent-hook run --agent grok --source=roborev-agent-hook","_managedBy":null},
        {"type":"command","command":"roborev agent-hook run --agent grok --source=roborev-agent-hook --source=other"}
	]}]}}`
	body := bytes.Replace([]byte(other), []byte(`"hooks":[`), []byte(`"hooks":[
		{"type":"command","command":"'/gone/old binary' agent-hook run --agent grok --source=roborev-agent-hook --source=roborev-agent-hook --mcp"},`), 1)
	require.NoError(t, os.WriteFile(path, body, 0o600))
	opts := InstallOptions{Agent: "grok", ConfigPath: path, DryRun: true}
	require.NoError(t, RunCheck(t.Context(), opts, io.Discard))
	var output bytes.Buffer
	require.NoError(t, RunUninstall(opts, &output))
	assert.Contains(t, output.String(), "event Stop entry 1 handler 1")
	assert.Equal(t, 1, bytes.Count(output.Bytes(), []byte("event Stop entry")))
	assert.NotContains(t, output.String(), "--source")
	preview, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, body, preview)
	opts.DryRun = false
	require.NoError(t, RunUninstall(opts, io.Discard))
	after, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.JSONEq(t, other, string(after))
	require.ErrorContains(t, RunCheck(t.Context(), opts, io.Discard), "missing")
}

func TestZcodeUninstallTargetsSelectedRegistration(t *testing.T) {
	assert := assert.New(t)
	path, plugin := zcodeInstallFixture(t)
	opts := InstallOptions{Agent: "zcode", ConfigPath: path, Executable: "gone", StopForm: true}
	require.ErrorContains(t, RunCheck(t.Context(), opts, io.Discard), "outdated")
	// Keep a legacy registration alongside the current plugin and another config's plugin.
	require.NoError(t, installZcodePluginFiles(opts))
	root, err := readHooksConfig(path, "ZCode")
	require.NoError(t, err)
	other := zcodePluginRoot(filepath.Join(t.TempDir(), "config.json"))
	require.NoError(t, registerZcodePluginDir(root, other, path))
	require.NoError(t, registerZcodePluginDir(root, plugin, path))
	before, err := marshalHooksConfig(root)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, before, 0o600))

	require.NoError(t, RunCheck(t.Context(), opts, io.Discard))
	opts.DryRun = true
	var output bytes.Buffer
	require.NoError(t, RunUninstall(opts, &output))
	assert.Contains(output.String(), "plugin path "+plugin)
	assert.Contains(output.String(), "event Stop entry")
	preview, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(before, preview)
	opts.DryRun = false
	require.NoError(t, RunUninstall(opts, io.Discard))
	after, err := os.ReadFile(path)
	require.NoError(t, err)
	var cfg struct {
		Plugins struct {
			Dirs []string `json:"dirs"`
		} `json:"plugins"`
	}
	require.NoError(t, json.Unmarshal(after, &cfg))
	assert.Equal([]string{other}, cfg.Plugins.Dirs)
	assert.NotContains(string(after), agentHookMarker)
	assert.Contains(string(after), "/opt/user-hook")
	assert.Contains(string(after), "enabledPlugins")
	assert.FileExists(filepath.Join(plugin, "hooks", "hooks.json"))
	require.ErrorContains(t, RunCheck(t.Context(), opts, io.Discard), "missing")
}

func TestUninstallAllContinuesAfterInvalidProfileConfig(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("LOCALAPPDATA", filepath.Join(home, "local"))
	t.Setenv("ROBOREV_DATA_DIR", filepath.Join(home, ".roborev"))
	for _, name := range []string{"CODEX_HOME", "CLAUDE_CONFIG_DIR", "COPILOT_HOME", "GEMINI_CLI_HOME", "HERMES_HOME", "QWEN_HOME", "GROK_HOME", "PI_CODING_AGENT_DIR"} {
		t.Setenv(name, "")
	}
	opts := InstallOptions{Agent: "all", Executable: "gone"}
	require.NoError(t, RunInstall(opts, io.Discard))
	broken := filepath.Join(home, ".claude", "settings.json")
	require.NoError(t, os.WriteFile(broken, []byte("{"), 0o600))
	var out bytes.Buffer
	require.ErrorContains(t, RunUninstall(InstallOptions{Agent: "all"}, &out), broken)
	assert.Equal(t, 10, bytes.Count(out.Bytes(), []byte("removed roborev")))
	data, err := os.ReadFile(broken)
	require.NoError(t, err)
	assert.Equal(t, "{", string(data))
}
