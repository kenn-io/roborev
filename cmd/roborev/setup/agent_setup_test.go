package setup

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	kitagenthook "go.kenn.io/kit/agenthook"
	"go.kenn.io/kit/agentsetup"

	"go.kenn.io/roborev/cmd/roborev/clitest"
	"go.kenn.io/roborev/cmd/roborev/lifecycle"
	"go.kenn.io/roborev/internal/agenthook"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/mcpconfig"
	"go.kenn.io/roborev/internal/skills"
)

func runSetup(args ...string) (string, error) {
	out, _, err := runSetupWithStderr(args...)
	return out, err
}

func runSetupWithStderr(args ...string) (string, string, error) {
	previousServer, previousEndpoint := lifecycle.ServerAddr, lifecycle.ParsedServerEndpoint
	defer func() { lifecycle.ServerAddr, lifecycle.ParsedServerEndpoint = previousServer, previousEndpoint }()
	cmd := groupRootCmd()
	var out, stderr bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&stderr)
	cmd.SetArgs(append([]string{"agent", "setup"}, args...))
	err := cmd.Execute()
	return out.String(), stderr.String(), err
}

func setupReport(t *testing.T, args ...string) (map[string]agentsetup.State, error) {
	t.Helper()
	states, _, err := setupReportWithStderr(t, args...)
	return states, err
}

func setupReportWithStderr(t *testing.T, args ...string) (map[string]agentsetup.State, string, error) {
	t.Helper()
	out, stderr, err := runSetupWithStderr(append(args, "--json")...)
	var report agentsetup.Report
	require.NoError(t, json.Unmarshal([]byte(out), &report), out)
	states := map[string]agentsetup.State{}
	for _, row := range report.Rows {
		states[row.Piece] = row.State
	}
	return states, stderr, err
}

func TestAgentSetupCodexWithoutConsent(t *testing.T) {
	home, _ := clitest.CodexSetupFixture(t, false)
	states, err := setupReport(t, "--agent", "codex")
	require.ErrorIs(t, err, agentsetup.ErrNotReady)
	assert.Equal(t, agentsetup.StateUntrusted, states["hooks"])
	_, err = os.Stat(filepath.Join(home, "test-trusted.json"))
	assert.ErrorIs(t, err, os.ErrNotExist)
}

func TestAgentSetupCodexConsentOffPath(t *testing.T) {
	_, executable := clitest.CodexSetupFixture(t, true)
	states, err := setupReport(t, "--agent", "codex", "--codex-executable", executable, "--approve-new-codex-hooks")
	require.NoError(t, err)
	assert.Equal(t, agentsetup.StateOK, states["hooks"])
	states, err = setupReport(t, "--check", "--agent", "codex", "--codex-executable", executable)
	require.NoError(t, err)
	assert.Equal(t, agentsetup.StateOK, states["hooks"])
}

func TestAgentSetupCodexInstallsWhenHookListFails(t *testing.T) {
	// The hook list fails before install (snapshot) or after it (post-install check).
	for _, when := range []string{"before", "after"} {
		t.Run(when, func(t *testing.T) {
			home, executable := clitest.CodexSetupFixture(t, true)
			t.Setenv("ROBOREV_TEST_HOOK_LIST_FAIL", when)
			states, stderr, err := setupReportWithStderr(t, "--agent", "codex", "--codex-executable", executable, "--approve-new-codex-hooks")
			require.ErrorIs(t, err, agentsetup.ErrNotReady)
			assert.Equal(t, agentsetup.StateUntrusted, states["hooks"])
			assert.Contains(t, stderr, "Could not approve Codex hooks:")
			_, err = os.Stat(filepath.Join(home, "hooks.json"))
			require.NoError(t, err)
			_, err = os.Stat(filepath.Join(home, "test-trusted.json"))
			assert.ErrorIs(t, err, os.ErrNotExist)
		})
	}
}

func TestAgentSetupCodexConsentSkipsHooksWhenMCPFails(t *testing.T) {
	home, executable := clitest.CodexSetupFixture(t, true)
	require.NoError(t, os.Mkdir(filepath.Join(home, "config.toml"), 0o700))
	_, err := setupReport(t, "--agent", "codex", "--codex-executable", executable, "--approve-new-codex-hooks", "--mcp")
	require.ErrorIs(t, err, agentsetup.ErrNotReady)
	_, err = os.Stat(filepath.Join(home, "hooks.json"))
	require.ErrorIs(t, err, os.ErrNotExist)
	_, err = os.Stat(filepath.Join(home, "test-trusted.json"))
	assert.ErrorIs(t, err, os.ErrNotExist)
}

func TestAgentSetupCodexConsentLeavesExistingHooks(t *testing.T) {
	home, executable := clitest.CodexSetupFixture(t, true)
	states, err := setupReport(t, "--agent", "codex", "--codex-executable", executable)
	require.ErrorIs(t, err, agentsetup.ErrNotReady)
	assert.Equal(t, agentsetup.StateUntrusted, states["hooks"])
	states, err = setupReport(t, "--agent", "codex", "--codex-executable", executable, "--approve-new-codex-hooks")
	require.ErrorIs(t, err, agentsetup.ErrNotReady)
	assert.Equal(t, agentsetup.StateUntrusted, states["hooks"])
	_, err = os.Stat(filepath.Join(home, "test-trusted.json"))
	assert.ErrorIs(t, err, os.ErrNotExist)
}

func TestAgentSetupCodexConsentRejectsReadOnlyFlags(t *testing.T) {
	for _, args := range [][]string{{"--check"}, {"--print"}} {
		_, err := runSetup(append(args, "--approve-new-codex-hooks")...)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "--approve-new-codex-hooks cannot be combined")
	}
}

func TestAgentSetupMCPReruns(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	clitest.FakeAgent(t, "codex")
	t.Setenv("ROBOREV_TEST_HOOK_TRUST", "trusted")
	out, err := runSetup("--agent", "codex", "--mcp")
	require.NoError(t, err, out)
	path := filepath.Join(home, "config.toml")
	hooks := clitest.ReadFile(t, filepath.Join(home, "hooks.json"))
	config := clitest.ReadFile(t, path)
	var doc struct {
		Servers map[string]struct {
			EnvVars []string `toml:"env_vars"`
		} `toml:"mcp_servers"`
	}
	require.NoError(t, toml.Unmarshal([]byte(config), &doc))
	entry := doc.Servers["roborev"]
	assert.ElementsMatch(t, []string{"ROBOREV_AUTH_KEY", "ROBOREV_AUTH_KEY_FILE"}, entry.EnvVars)
	out, err = runSetup("--agent", "codex", "--check")
	require.NoError(t, err, out)
	assert.Equal(t, hooks, clitest.ReadFile(t, filepath.Join(home, "hooks.json")))
	assert.Equal(t, config, clitest.ReadFile(t, path))
	states, err := setupReport(t, "--agent", "codex", "--check")
	require.NoError(t, err)
	assert.Equal(t, agentsetup.StateOK, states["mcp roborev"])
}

func TestAgentSetupPreservesMCPSettings(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", home)
	clitest.FakeAgent(t, "claude")
	_, err := mcpconfig.Install(mcpconfig.Options{Agent: skills.AgentClaude})
	require.NoError(t, err)
	path := filepath.Join(home, ".claude.json")
	var config map[string]any
	require.NoError(t, json.Unmarshal([]byte(clitest.ReadFile(t, path)), &config))
	server := config["mcpServers"].(map[string]any)["roborev"].(map[string]any)
	server["env"] = map[string]any{"TOKEN": "example"}
	server["headers"] = map[string]any{"X-Client": "roborev"}
	data, err := json.Marshal(config)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, data, 0o600))
	out, err := runSetup("--agent", "claude", "--mcp")
	require.NoError(t, err, out)
	require.NoError(t, json.Unmarshal([]byte(clitest.ReadFile(t, path)), &config))
	server = config["mcpServers"].(map[string]any)["roborev"].(map[string]any)
	assert.Equal(t, map[string]any{"TOKEN": "example"}, server["env"])
	assert.Equal(t, map[string]any{"X-Client": "roborev"}, server["headers"])
}

func TestAgentSetupKeepsResolvableHookExecutable(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", home)
	clitest.FakeAgent(t, "claude")
	exe, err := os.Executable()
	require.NoError(t, err)
	data, err := os.ReadFile(exe)
	require.NoError(t, err)
	moved := filepath.Join(t.TempDir(), "roborev-moved")
	if runtime.GOOS == "windows" {
		moved += ".exe"
	}
	require.NoError(t, os.WriteFile(moved, data, 0o700))
	require.NoError(t, agenthook.RunInstall(agenthook.InstallOptions{Agent: "claude", Executable: moved, Timeout: 10 * time.Second}, io.Discard))
	row, _ := AgentReadiness(t.Context(), "claude", true)
	assert.Equal(t, agentsetup.StateOK, row.State, row.Reason)
	out, err := runSetup("--agent", "claude")
	require.NoError(t, err, out)
	var settings struct {
		Hooks map[string][]struct {
			Hooks []struct {
				Command string `json:"command"`
			} `json:"hooks"`
		} `json:"hooks"`
	}
	require.NoError(t, json.Unmarshal([]byte(clitest.ReadFile(t, filepath.Join(home, "settings.json"))), &settings))
	var commands []string
	for _, groups := range settings.Hooks {
		for _, group := range groups {
			for _, hook := range group.Hooks {
				commands = append(commands, hook.Command)
			}
		}
	}
	require.NotEmpty(t, commands)
	for _, command := range commands {
		assert.Contains(t, command, moved)
	}
}

func TestAgentReadinessRequiresMatchingHookAndSkillMode(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", home)
	clitest.FakeAgent(t, "claude")
	configPath, err := kitagenthook.ConfigPath(kitagenthook.AgentClaude)
	require.NoError(t, err)
	executable, err := os.Executable()
	require.NoError(t, err)
	require.NoError(t, agenthook.RunInstall(agenthook.InstallOptions{
		Agent:      "claude",
		Executable: executable,
		MCP:        true,
		Timeout:    10 * time.Second,
	}, io.Discard))
	_, err = agenthook.InstallSkills(kitagenthook.AgentClaude, configPath, false)
	require.NoError(t, err)

	quickstart, _ := AgentReadiness(t.Context(), "claude", true)
	assert.Equal(t, agentsetup.StateOK, quickstart.State)
	doctor, _ := AgentReadiness(t.Context(), "claude", false)
	assert.Equal(t, agentsetup.StateOutdated, doctor.State)
	assert.Equal(t, "roborev agent setup --agent claude", doctor.NextStep)

	states, err := setupReport(t, "--agent", "claude", "--check")
	require.ErrorIs(t, err, agentsetup.ErrNotReady)
	assert.Equal(t, agentsetup.StateOutdated, states["hooks"])
}

func TestAgentSetupReportsKeptSkillsAfterWriteFailure(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", home)
	path := filepath.Join(home, "settings.json")
	_, err := agenthook.InstallSkills(kitagenthook.AgentClaude, path, false)
	require.NoError(t, err)
	dir := filepath.Join(home, "skills")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "roborev-review", "SKILL.md"), []byte("personal"), 0o644))
	blocked := filepath.Join(dir, "roborev-design-review", "SKILL.md")
	require.NoError(t, os.Remove(blocked))
	if err := os.Symlink(filepath.Join(home, "missing", "skill"), blocked); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	items, err := agentSetupItems("claude", nil, nil, false, false, io.Discard)
	require.NoError(t, err)
	err = items[1].Install(t.Context())
	require.ErrorContains(t, err, "roborev-design-review/SKILL.md")
	assert.Contains(t, err.Error(), "roborev-review")
	assert.Contains(t, err.Error(), "--replace")
}

func TestAgentSetupReportsUnsupportedAgentUnknown(t *testing.T) {
	states, err := setupReport(t, "--agent", "gemini")
	require.ErrorIs(t, err, agentsetup.ErrNotReady)
	assert.Equal(t, agentsetup.StateUnknown, states["setup"])
}

func TestAgentSetupDoesNotInstallHooksWhenMCPFails(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", home)
	clitest.FakeAgent(t, "claude")
	path := filepath.Join(home, ".claude.json")
	require.NoError(t, os.Mkdir(path, 0o700))
	_, err := runSetup("--agent", "claude", "--mcp")
	require.ErrorIs(t, err, agentsetup.ErrNotReady)
	info, err := os.Stat(path)
	require.NoError(t, err)
	assert.True(t, info.IsDir())
	_, err = os.Stat(filepath.Join(home, "settings.json"))
	require.ErrorIs(t, err, os.ErrNotExist)
	_, err = os.Stat(filepath.Join(home, "skills"))
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestAgentSetupKeepsForeignHook(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", home)
	clitest.FakeAgent(t, "claude")
	hooksPath := filepath.Join(home, "settings.json")
	command := "wrapper agent-hook run --source=" + agenthook.RegistrationSource + " # manager:entry"
	hooks := `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"` + command + `"}]}]}}`
	require.NoError(t, os.WriteFile(hooksPath, []byte(hooks), 0o600))
	out, err := runSetup("--agent", "claude", "--mcp", "--json")
	require.ErrorIs(t, err, agentsetup.ErrNotReady)
	var report agentsetup.Report
	require.NoError(t, json.Unmarshal([]byte(out), &report), out)
	found := false
	for _, row := range report.Rows {
		if row.Piece == "hooks" {
			found = true
			assert.Equal(t, agentsetup.StateForeign, row.State)
			assert.Contains(t, row.Reason, "manager")
			assert.Contains(t, row.NextStep, hooksPath)
			assert.NotContains(t, row.NextStep, "--replace")
		}
	}
	assert.True(t, found, "hooks row missing")
	assert.Equal(t, hooks, clitest.ReadFile(t, hooksPath))
}

func TestDoctorReportsDaemonStartedDuringMCPCheck(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	clitest.FakeAgent(t, "codex")
	t.Setenv("ROBOREV_TEST_HOOK_TRUST", "trusted")
	_, err := runSetup("--agent", "codex", "--mcp")
	require.NoError(t, err)
	marker := filepath.Join(t.TempDir(), "mcp-probe")
	t.Setenv("ROBOREV_TEST_MCP_MARKER", marker)
	env := loadDoctorEnv(t.Context(), "", fakeDoctorDaemon{pingFn: func() (*daemonapi.PingInfo, error) {
		if _, err := os.Stat(marker); err != nil {
			return nil, errors.New("connection refused")
		}
		return &daemonapi.PingInfo{PID: 123}, nil
	}})
	require.NotEmpty(t, env.agentReach)
	assert.Equal(t, "agents.reach.codex", env.agentReach[0].ID)
	check := findDoctorCheck(t, checkDoctorDaemon(env), "daemon.running")
	assert.Equal(t, doctorWarn, check.Status)
	assert.Contains(t, check.Summary, "before")
	assert.Contains(t, check.Summary, "now running")
	assert.Contains(t, check.Summary, "123")
}

func TestAgentReadinessShowsNextStepOnce(t *testing.T) {
	rows := []agentsetup.Row{
		{Piece: "hooks", State: agentsetup.StateUntrusted, NextStep: "Open Codex and run /hooks"},
		{Piece: "skills", State: agentsetup.StateOK},
	}
	worst, details := readinessSummary(rows)
	assert.Equal(t, "Open Codex and run /hooks", worst.NextStep)
	assert.Equal(t, []string{"hooks: untrusted", "skills: ok"}, details)
}

func TestAgentSetupCodexConsentApprovesRewrittenHook(t *testing.T) {
	home, executable := clitest.CodexSetupFixture(t, true)
	states, err := setupReport(t, "--agent", "codex", "--codex-executable", executable)
	require.ErrorIs(t, err, agentsetup.ErrNotReady)
	require.Equal(t, agentsetup.StateUntrusted, states["hooks"])
	path := filepath.Join(home, "hooks.json")
	before := clitest.ReadFile(t, path)

	states, err = setupReport(t, "--agent", "codex", "--codex-executable", executable, "--approve-new-codex-hooks", "--server", "127.0.0.1:9999")
	require.NoError(t, err)
	assert.NotEqual(t, before, clitest.ReadFile(t, path), "setup must rewrite the existing hook")
	assert.Equal(t, agentsetup.StateOK, states["hooks"])
	_, err = os.Stat(filepath.Join(home, "test-trusted.json"))
	assert.NoError(t, err)
}

func TestAgentSetupCodexExecutableRequiresCodexAgent(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
	}{
		{name: "omitted"},
		{name: "other agent", args: []string{"--agent", "claude"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := append([]string{"--check", "--codex-executable", "/example/codex"}, tc.args...)
			_, err := runSetup(args...)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "--codex-executable")
			assert.Contains(t, err.Error(), "--agent")
		})
	}
}

func foreignCodexHookFixture(t *testing.T) (string, string) {
	t.Helper()
	home, executable := clitest.CodexSetupFixture(t, true)
	spaced := filepath.Join(filepath.Dir(executable), "my codex"+filepath.Ext(executable))
	require.NoError(t, os.Rename(executable, spaced))
	foreign := `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"wrapper agent-hook run --source=` + agenthook.RegistrationSource + ` # manager:entry"}]}]}}`
	require.NoError(t, os.WriteFile(filepath.Join(home, "hooks.json"), []byte(foreign), 0o600))
	return home, spaced
}

func setupCommandArgs(t *testing.T, command string) []string {
	t.Helper()
	dir := t.TempDir()
	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		script := "@echo off\r\n:loop\r\nif \"%~1\"==\"\" exit /b 0\r\necho(%~1\r\nshift\r\ngoto loop\r\n"
		require.NoError(t, os.WriteFile(filepath.Join(dir, "roborev.cmd"), []byte(script), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "replay.cmd"), []byte("@echo off\r\n"+command+"\r\n"), 0o600))
		cmd = exec.CommandContext(t.Context(), filepath.Join(os.Getenv("SystemRoot"), "System32", "cmd.exe"), "/d", "/c", "replay.cmd")
		cmd.Dir = dir
	} else {
		require.NoError(t, os.WriteFile(filepath.Join(dir, "roborev"), []byte("#!/bin/sh\nprintf '%s\\n' \"$@\"\n"), 0o700))
		cmd = exec.CommandContext(t.Context(), "/bin/sh", "-c", command)
		cmd.Env = append(os.Environ(), "PATH="+dir)
	}
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", output)
	args := strings.Split(strings.TrimSpace(strings.ReplaceAll(string(output), "\r\n", "\n")), "\n")
	require.GreaterOrEqual(t, len(args), 2)
	require.Equal(t, []string{"agent", "setup"}, args[:2])
	return args[2:]
}

func foreignHookRetry(t *testing.T, executable string) string {
	t.Helper()
	out, err := runSetup("--json", "--agent", "codex", "--codex-executable", executable, "--approve-new-codex-hooks")
	require.ErrorIs(t, err, agentsetup.ErrNotReady)
	var report agentsetup.Report
	require.NoError(t, json.Unmarshal([]byte(out), &report))
	var next string
	for _, row := range report.Rows {
		if row.Piece == "hooks" {
			require.Equal(t, agentsetup.StateForeign, row.State)
			next = row.NextStep
		}
	}
	require.NotEmpty(t, next)
	_, retry, found := strings.Cut(next, ", then run ")
	require.True(t, found, next)
	return retry
}

func TestAgentSetupCodexForeignHookRetryPreservesConsent(t *testing.T) {
	home, executable := foreignCodexHookFixture(t)
	path := filepath.Join(home, "hooks.json")
	retry := foreignHookRetry(t, executable)

	// Remove the foreign hook, then follow the suggested retry.
	require.NoError(t, os.Remove(path))
	fields := setupCommandArgs(t, retry)
	out, stderr, err := runSetupWithStderr(fields...)
	require.NoError(t, err, "stdout: %s\nstderr: %s", out, stderr)
	states, err := setupReport(t, "--check", "--agent", "codex", "--codex-executable", executable)
	require.NoError(t, err)
	assert.Equal(t, agentsetup.StateOK, states["hooks"])
	_, err = os.Stat(filepath.Join(home, "test-trusted.json"))
	assert.NoError(t, err)
}

func TestAgentSetupCheckHintPreservesExecutableContainingConsentFlag(t *testing.T) {
	for _, approve := range []bool{false, true} {
		t.Run(fmt.Sprintf("consent=%t", approve), func(t *testing.T) {
			_, executable := foreignCodexHookFixture(t)
			path := filepath.Join(filepath.Dir(executable), "codex --approve-new-codex-hooks"+filepath.Ext(executable))
			require.NoError(t, os.Rename(executable, path))
			args := []string{"--agent", "codex", "--codex-executable", path}
			if approve {
				args = append(args, "--approve-new-codex-hooks")
			}
			out, err := runSetup(args...)
			require.ErrorIs(t, err, agentsetup.ErrNotReady)
			_, tail, found := strings.Cut(out, "Run `")
			require.True(t, found, out)
			hint, _, found := strings.Cut(tail, "`")
			require.True(t, found, out)
			assert.Equal(t, []string{"--codex-executable", path, "--agent", "codex", "--check"}, setupCommandArgs(t, hint))
		})
	}
}

func TestAgentSetupCodexExecutableAcceptsNormalizedAgent(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	t.Setenv("CODEX_HOME", t.TempDir())
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	executable := filepath.Join(t.TempDir(), "codex")
	for _, name := range []string{"CoDeX", " codex "} {
		t.Run(name, func(t *testing.T) {
			out, err := runSetup("--json", "--check", "--agent", name, "--codex-executable", executable)
			require.ErrorIs(t, err, agentsetup.ErrNotReady, "%s", out)
			var report agentsetup.Report
			require.NoError(t, json.Unmarshal([]byte(out), &report))
			for _, row := range report.Rows {
				if row.Piece == "hooks" {
					assert.Equal(t, agentsetup.StateMissing, row.State)
					return
				}
			}
			assert.Fail(t, "hooks row missing")
		})
	}
}

func TestAgentSetupReportsKeptSkillWithMissingFiles(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	clitest.FakeAgent(t, "codex")
	configPath, err := kitagenthook.ConfigPath(kitagenthook.AgentCodex)
	require.NoError(t, err)
	_, err = agenthook.InstallSkills(kitagenthook.AgentCodex, configPath, false)
	require.NoError(t, err)
	dir := filepath.Join(home, "skills")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "roborev-review", "agents", "openai.yaml"), []byte("personal"), 0o644))
	require.NoError(t, os.Remove(filepath.Join(dir, "roborev-review", "SKILL.md")))
	mode := false
	items, err := agentSetupItems("codex", &mode, nil, false, false, io.Discard)
	require.NoError(t, err)
	for _, item := range items {
		if item.Name == "bundled skills" {
			status, err := item.Check(t.Context())
			require.NoError(t, err)
			assert.Equal(t, agentsetup.StateModified, status.State)
			assert.Contains(t, status.Reason, "roborev-review")
			assert.Contains(t, status.NextStep, "roborev agent skills install --path ")
			assert.Contains(t, status.NextStep, "--mcp=false --replace")
			assert.Contains(t, status.NextStep, skillsInstallRetry(dir, "codex", runtime.GOOS == "windows"))
			return
		}
	}
	t.Fatal("bundled skills item not found")
}

func TestAgentSetupCodexCheckAcceptsCustomStatusMessage(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	clitest.FakeAgent(t, "codex")
	t.Setenv("ROBOREV_TEST_HOOK_TRUST", "trusted")

	out, err := runSetup("--agent", "codex")
	require.NoError(t, err, out)

	hooksPath := filepath.Join(home, "hooks.json")
	raw := clitest.ReadFile(t, hooksPath)
	assert.Contains(t, raw, `"statusMessage": "roborev before command"`)
	assert.Contains(t, raw, `"statusMessage": "roborev after command"`)
	assert.Contains(t, raw, `"statusMessage": "roborev review check"`)

	customized := strings.NewReplacer(
		"roborev before command", "my pre-tool hook",
		"roborev after command", "my post-tool hook",
		"roborev review check", "my stop hook",
	).Replace(raw)
	require.NoError(t, os.WriteFile(hooksPath, []byte(customized), 0o600))

	states, err := setupReport(t, "--agent", "codex", "--check")
	require.NoError(t, err)
	assert.Equal(t, agentsetup.StateOK, states["hooks"])

	out, err = runSetup("--agent", "codex")
	require.NoError(t, err, out)
	after := clitest.ReadFile(t, hooksPath)
	assert.Contains(t, after, `"statusMessage": "my pre-tool hook"`)
	assert.Contains(t, after, `"statusMessage": "my post-tool hook"`)
	assert.Contains(t, after, `"statusMessage": "my stop hook"`)
}
