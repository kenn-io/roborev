package hooks

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	kitagenthook "go.kenn.io/kit/agenthook"

	"go.kenn.io/roborev/cmd/roborev/clitest"
	"go.kenn.io/roborev/internal/agenthook"
)

func runHookCommand(t *testing.T, args ...string) (string, error) {
	t.Helper()
	cmd := AgentHookCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(io.Discard)
	cmd.SetArgs(args)
	err := cmd.ExecuteContext(t.Context())
	return out.String(), err
}

func TestAgentHookRegistrationLifecycle(t *testing.T) {
	assert := assert.New(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "settings.json")
	args := []string{"--agent", "qwen", "--config", path}
	out, err := runHookCommand(t, append([]string{"check"}, args...)...)
	require.ErrorContains(t, err, "missing")
	assert.Contains(out, path)
	assert.NoFileExists(path)

	const original = `{"theme":"dark","mcpServers":{"roborev":{"command":"keep"}},"hooks":{"Stop":[{"hooks":[{"type":"command","command":"other"}]}]}}`
	require.NoError(t, os.WriteFile(path, []byte(original), 0o600))
	require.NoError(t, agenthook.RunInstall(agenthook.InstallOptions{
		Agent: "qwen", ConfigPath: path, Executable: filepath.Join(dir, "gone", "roborev"),
	}, io.Discard))
	sidecar := filepath.Join(dir, ".settings.json.agenthook")
	owned, installed := clitest.ReadFile(t, sidecar), clitest.ReadFile(t, path)
	out, err = runHookCommand(t, append([]string{"check"}, args...)...)
	require.NoError(t, err)
	assert.Contains(out, "registered")
	out, err = runHookCommand(t, append([]string{"uninstall", "--dry-run"}, args...)...)
	require.NoError(t, err)
	assert.Contains(out, "would remove")
	assert.Equal(owned, clitest.ReadFile(t, sidecar))
	assert.Equal(installed, clitest.ReadFile(t, path))

	out, err = runHookCommand(t, append([]string{"uninstall"}, args...)...)
	require.NoError(t, err)
	assert.Contains(out, "removed")
	assert.JSONEq(original, clitest.ReadFile(t, path))
	assert.NoFileExists(sidecar)
	assert.DirExists(filepath.Join(dir, "skills"))
	out, err = runHookCommand(t, append([]string{"uninstall"}, args...)...)
	require.NoError(t, err)
	assert.Contains(out, "no roborev")
}

func TestAgentHookCheckReportsUntrustedWithoutApproving(t *testing.T) {
	home, _ := clitest.CodexSetupFixture(t, false)
	path := filepath.Join(home, "hooks.json")
	exe, err := os.Executable()
	require.NoError(t, err)
	require.NoError(t, agenthook.RunInstall(agenthook.InstallOptions{
		Agent: "codex", ConfigPath: path, Executable: exe,
	}, io.Discard))
	before := clitest.ReadFile(t, path)
	out, err := runHookCommand(t, "check", "--agent", "codex", "--config", path, "--timeout", "0")
	require.ErrorContains(t, err, "untrusted")
	assert.Contains(t, out, "/hooks")
	assert.Equal(t, before, clitest.ReadFile(t, path))
	assert.NoFileExists(t, filepath.Join(home, "test-trusted.json"))
}

func TestAgentHookRegistrationKeepsForeignHooks(t *testing.T) {
	assert := assert.New(t)
	path := filepath.Join(t.TempDir(), "settings.json")
	require.NoError(t, agenthook.RunInstall(agenthook.InstallOptions{
		Agent: "claude", ConfigPath: path, Executable: "missing-roborev",
	}, io.Discard))
	const foreign = "other agent-hook run --agent claude --source=roborev-agent-hook"
	body := bytes.Replace([]byte(clitest.ReadFile(t, path)), []byte(`"Stop": [`),
		[]byte(`"Stop": [{"hooks":[{"type":"command","command":"`+foreign+`"}]},`), 1)
	require.NoError(t, os.WriteFile(path, body, 0o600))

	for _, args := range [][]string{{"check"}, {"uninstall", "--dry-run"}, {"uninstall"}} {
		out, err := runHookCommand(t, append(args, "--agent", "claude", "--config", path)...)
		require.Error(t, err)
		assert.Contains(out, "foreign")
		assert.NotContains(out, "--replace")
		assert.NotContains(out, foreign)
		if args[0] == "check" || len(args) > 1 {
			assert.Equal(string(body), clitest.ReadFile(t, path))
		} else {
			require.ErrorIs(t, err, kitagenthook.ErrForeignHook)
			assert.Contains(clitest.ReadFile(t, path), foreign)
			assert.NotContains(clitest.ReadFile(t, path), "missing-roborev")
		}
	}
}

func TestAgentHookRegistrationRejectsAmbiguousTargets(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	for _, action := range []string{"check", "uninstall"} {
		_, err := runHookCommand(t, action, "--agent", "all", "--config", path)
		require.ErrorContains(t, err, "--config requires one explicit agent")
		_, err = runHookCommand(t, action, "--agent", "opencode")
		require.ErrorContains(t, err, "unsupported agent hook profile")
		_, err = runHookCommand(t, action, "--agent", "claude", "--replace")
		require.ErrorContains(t, err, "unknown flag")
		_, err = runHookCommand(t, action, "--agent", "claude", "--config", " ")
		require.ErrorContains(t, err, "--config requires a path")
	}
	_, err := runHookCommand(t, "uninstall")
	require.ErrorContains(t, err, "--agent")
	assert.NoFileExists(t, path)
}

func TestAgentHookCheckActiveClaudeConfig(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", dir)
	t.Chdir(t.TempDir())
	path := filepath.Join(dir, "settings.json")
	exe, err := os.Executable()
	require.NoError(t, err)
	opts, err := agenthook.KitInstallOptions(kitagenthook.AgentClaude, agenthook.InstallOptions{
		ConfigPath: path, Executable: exe, MCP: true,
	})
	require.NoError(t, err)
	_, err = kitagenthook.Install(kitagenthook.AgentClaude, opts)
	require.NoError(t, err)
	out, err := runHookCommand(t, "check", "--agent", "claude", "--config", path, "--timeout", "0", "--mcp")
	require.NoError(t, err, out)
	assert.Contains(t, out, ": ok ")
	_, err = runHookCommand(t, "check", "--agent", "claude", "--config", path, "--timeout", "0")
	require.ErrorContains(t, err, "outdated")
}

func TestAgentHookCheckCustomCommand(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", dir)
	t.Chdir(t.TempDir())
	path := filepath.Join(dir, "settings.json")
	exe, err := os.Executable()
	require.NoError(t, err)
	command := "'" + exe + "' agent-hook run --agent=claude --turn-threshold=7"
	opts, err := agenthook.KitInstallOptions(kitagenthook.AgentClaude, agenthook.InstallOptions{
		ConfigPath: path, Command: command,
	})
	require.NoError(t, err)
	_, err = kitagenthook.Install(kitagenthook.AgentClaude, opts)
	require.NoError(t, err)
	out, err := runHookCommand(t, "check", "--agent", "claude", "--config", path, "--timeout", "0", "--command", command)
	require.NoError(t, err, out)
	assert.Contains(t, out, ": ok ")
	_, err = runHookCommand(t, "check", "--agent", "all", "--command", command)
	require.ErrorContains(t, err, "--command requires one explicit agent")
	_, err = runHookCommand(t, "check", "--agent", "claude", "--command", "other")
	require.ErrorContains(t, err, "hook command must invoke")
}
