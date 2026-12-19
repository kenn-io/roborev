package agenthook

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	kitagenthook "go.kenn.io/kit/agenthook"
)

func TestPiInstallUninstallRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "extensions", "agenthook.js")
	opts := InstallOptions{Agent: "pi", ConfigPath: path, Executable: "/opt/bin/roborev", Timeout: 17 * time.Second}
	var out bytes.Buffer
	require.NoError(t, RunInstall(opts, &out))
	assert.Contains(t, out.String(), "installed Pi agent hooks in "+path)

	body, err := os.ReadFile(path)
	require.NoError(t, err)
	cfg, marked, err := extractPiConfig(body)
	require.NoError(t, err)
	require.True(t, marked)
	assert.Equal(t, []string{
		"/opt/bin/roborev", "agent-hook", "run", "--agent", "pi", "--source=roborev-agent-hook",
	}, cfg.Argv)
	assert.Equal(t, 17, cfg.Timeouts["PreToolUse"])
	assert.Equal(t, 17, cfg.Timeouts["PostToolUse"])
	assert.Equal(t, 17, cfg.Timeouts["PostToolUseFailure"])
	assert.Equal(t, 17, cfg.Timeouts["UserPromptSubmit"])
	assert.Equal(t, int(StopHookTimeout/time.Second), cfg.Timeouts["Stop"])
	assert.Contains(t, string(body), "export default function (pi)")

	owned, err := InstalledForAgent(path, "pi")
	require.NoError(t, err)
	assert.True(t, owned)
	check, err := checkLocalRegistration(kitagenthook.AgentPi, opts)
	require.NoError(t, err)
	assert.Equal(t, registered, check.State)

	var preview bytes.Buffer
	require.NoError(t, RunUninstall(InstallOptions{Agent: "pi", ConfigPath: path, DryRun: true}, &preview))
	assert.Contains(t, preview.String(), "would remove roborev Pi hooks")
	assert.FileExists(t, path)

	require.NoError(t, RunUninstall(InstallOptions{Agent: "pi", ConfigPath: path}, &bytes.Buffer{}))
	assert.NoFileExists(t, path)
	owned, err = InstalledForAgent(path, "pi")
	require.NoError(t, err)
	assert.False(t, owned)
}

func TestPiInstallRefusesForeignExtension(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agenthook.js")
	foreign := []byte("export default function (pi) { /* user extension */ }\n")
	require.NoError(t, os.WriteFile(path, foreign, 0o644))

	err := RunInstall(InstallOptions{Agent: "pi", ConfigPath: path, Executable: "/opt/bin/roborev"}, &bytes.Buffer{})
	require.ErrorContains(t, err, "was not written by roborev")
	body, readErr := os.ReadFile(path)
	require.NoError(t, readErr)
	assert.Equal(t, foreign, body)

	owned, err := InstalledForAgent(path, "pi")
	require.NoError(t, err)
	assert.False(t, owned)
	require.NoError(t, RunUninstall(InstallOptions{Agent: "pi", ConfigPath: path}, &bytes.Buffer{}))
	body, readErr = os.ReadFile(path)
	require.NoError(t, readErr)
	assert.Equal(t, foreign, body)
}

func TestPiInstallUsesCommandAndServerOptions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agenthook.js")
	planned, err := planPiInstall(InstallOptions{
		Agent:             "pi",
		ConfigPath:        path,
		Command:           `"/opt/Roborev Dev/roborev" agent-hook run --agent pi`,
		RoborevServerAddr: "http://127.0.0.1:7373",
		MCP:               true,
		Timeout:           10 * time.Second,
	})
	require.NoError(t, err)
	cfg, marked, err := extractPiConfig(planned.Data)
	require.NoError(t, err)
	require.True(t, marked)
	assert.Equal(t, []string{
		"/opt/Roborev Dev/roborev", "agent-hook", "run", "--agent", "pi",
		"--roborev-server", "http://127.0.0.1:7373", "--mcp", "--source=roborev-agent-hook",
	}, cfg.Argv)
}

func TestPiInstallRejectsCommandForOtherProfile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agenthook.js")
	err := RunInstall(InstallOptions{
		Agent: "pi", ConfigPath: path, Command: "roborev agent-hook run --agent omp",
	}, &bytes.Buffer{})
	require.ErrorContains(t, err, "selects omp, not pi")
	assert.NoFileExists(t, path)
}
