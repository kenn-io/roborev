package main

import (
	"bufio"
	"bytes"
	"crypto/sha256"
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

	"go.kenn.io/roborev/internal/agenthook"
	"go.kenn.io/roborev/internal/daemon"
	"go.kenn.io/roborev/internal/mcpconfig"
	"go.kenn.io/roborev/internal/skills"
)

func runSetup(args ...string) (string, error) {
	out, _, err := runSetupWithStderr(args...)
	return out, err
}

func runSetupWithStderr(args ...string) (string, string, error) {
	previousServer, previousEndpoint := serverAddr, parsedServerEndpoint
	defer func() { serverAddr, parsedServerEndpoint = previousServer, previousEndpoint }()
	cmd := newRootCmd()
	var out, stderr bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&stderr)
	cmd.SetArgs(append([]string{"agent", "setup"}, args...))
	err := cmd.Execute()
	return out.String(), stderr.String(), err
}

func fakeAgent(t *testing.T, name string) {
	t.Helper()
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	t.Setenv("ROBOREV_TEST_FAKE_"+strings.ToUpper(name), "1")
	exe, err := os.Executable()
	require.NoError(t, err)
	data, err := os.ReadFile(exe)
	require.NoError(t, err)
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	require.NoError(t, os.WriteFile(filepath.Join(bin, name), data, 0o700))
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

func codexSetupFixture(t *testing.T, offPath bool) (string, string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	fakeAgent(t, "codex")
	executable, err := exec.LookPath("codex")
	require.NoError(t, err)
	if offPath {
		t.Setenv("PATH", t.TempDir())
	}
	return home, executable
}

func TestAgentSetupCodexWithoutConsent(t *testing.T) {
	home, _ := codexSetupFixture(t, false)
	states, err := setupReport(t, "--agent", "codex")
	require.ErrorIs(t, err, agentsetup.ErrNotReady)
	assert.Equal(t, agentsetup.StateUntrusted, states["hooks"])
	_, err = os.Stat(filepath.Join(home, "test-trusted.json"))
	assert.ErrorIs(t, err, os.ErrNotExist)
}

func TestAgentSetupCodexConsentOffPath(t *testing.T) {
	_, executable := codexSetupFixture(t, true)
	states, err := setupReport(t, "--agent", "codex", "--codex-executable", executable, "--approve-new-codex-hooks")
	require.NoError(t, err)
	assert.Equal(t, agentsetup.StateOK, states["hooks"])
	states, err = setupReport(t, "--check", "--agent", "codex", "--codex-executable", executable)
	require.NoError(t, err)
	assert.Equal(t, agentsetup.StateOK, states["hooks"])
}

func TestAgentSetupCodexInstallsWhenSnapshotFails(t *testing.T) {
	home, executable := codexSetupFixture(t, true)
	t.Setenv("ROBOREV_TEST_HOOK_LIST_FAIL", "before")
	states, stderr, err := setupReportWithStderr(t, "--agent", "codex", "--codex-executable", executable, "--approve-new-codex-hooks")
	require.ErrorIs(t, err, agentsetup.ErrNotReady)
	assert.Equal(t, agentsetup.StateUntrusted, states["hooks"])
	assert.Contains(t, stderr, "Could not approve Codex hooks:")
	_, err = os.Stat(filepath.Join(home, "hooks.json"))
	require.NoError(t, err)
	_, err = os.Stat(filepath.Join(home, "test-trusted.json"))
	assert.ErrorIs(t, err, os.ErrNotExist)
}

func TestAgentSetupCodexPostInstallCheckFails(t *testing.T) {
	home, executable := codexSetupFixture(t, true)
	t.Setenv("ROBOREV_TEST_HOOK_LIST_FAIL", "after")
	states, stderr, err := setupReportWithStderr(t, "--agent", "codex", "--codex-executable", executable, "--approve-new-codex-hooks")
	require.ErrorIs(t, err, agentsetup.ErrNotReady)
	assert.Equal(t, agentsetup.StateUntrusted, states["hooks"])
	assert.Contains(t, stderr, "Could not approve Codex hooks:")
	_, err = os.Stat(filepath.Join(home, "hooks.json"))
	require.NoError(t, err)
	_, err = os.Stat(filepath.Join(home, "test-trusted.json"))
	assert.ErrorIs(t, err, os.ErrNotExist)
}

func TestAgentSetupCodexConsentSkipsHooksWhenMCPFails(t *testing.T) {
	home, executable := codexSetupFixture(t, true)
	require.NoError(t, os.Mkdir(filepath.Join(home, "config.toml"), 0o700))
	_, err := setupReport(t, "--agent", "codex", "--codex-executable", executable, "--approve-new-codex-hooks", "--mcp")
	require.ErrorIs(t, err, agentsetup.ErrNotReady)
	_, err = os.Stat(filepath.Join(home, "hooks.json"))
	require.ErrorIs(t, err, os.ErrNotExist)
	_, err = os.Stat(filepath.Join(home, "test-trusted.json"))
	assert.ErrorIs(t, err, os.ErrNotExist)
}

func TestAgentSetupCodexConsentLeavesExistingHooks(t *testing.T) {
	home, executable := codexSetupFixture(t, true)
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

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	return string(data)
}

func TestAgentSetupMCPReruns(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	fakeAgent(t, "codex")
	t.Setenv("ROBOREV_TEST_HOOK_TRUST", "trusted")
	out, err := runSetup("--agent", "codex", "--mcp")
	require.NoError(t, err, out)
	path := filepath.Join(home, "config.toml")
	hooks := readFile(t, filepath.Join(home, "hooks.json"))
	config := readFile(t, path)
	out, err = runSetup("--agent", "codex", "--check")
	require.NoError(t, err, out)
	assert.Equal(t, hooks, readFile(t, filepath.Join(home, "hooks.json")))
	assert.Equal(t, config, readFile(t, path))
	states, err := setupReport(t, "--agent", "codex", "--check")
	require.NoError(t, err)
	assert.Equal(t, agentsetup.StateOK, states["mcp roborev"])
}

func TestAgentSetupPreservesMCPSettings(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", home)
	fakeAgent(t, "claude")
	_, err := mcpconfig.Install(mcpconfig.Options{Agent: skills.AgentClaude})
	require.NoError(t, err)
	path := filepath.Join(home, ".claude.json")
	var config map[string]any
	require.NoError(t, json.Unmarshal([]byte(readFile(t, path)), &config))
	server := config["mcpServers"].(map[string]any)["roborev"].(map[string]any)
	server["env"] = map[string]any{"TOKEN": "example"}
	server["headers"] = map[string]any{"X-Client": "roborev"}
	data, err := json.Marshal(config)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, data, 0o600))
	out, err := runSetup("--agent", "claude", "--mcp")
	require.NoError(t, err, out)
	require.NoError(t, json.Unmarshal([]byte(readFile(t, path)), &config))
	server = config["mcpServers"].(map[string]any)["roborev"].(map[string]any)
	assert.Equal(t, map[string]any{"TOKEN": "example"}, server["env"])
	assert.Equal(t, map[string]any{"X-Client": "roborev"}, server["headers"])
}

func TestAgentSetupKeepsResolvableHookExecutable(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", home)
	fakeAgent(t, "claude")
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
	row, _ := agentReadiness(t.Context(), "claude", true)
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
	require.NoError(t, json.Unmarshal([]byte(readFile(t, filepath.Join(home, "settings.json"))), &settings))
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
	fakeAgent(t, "claude")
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

	quickstart, _ := agentReadiness(t.Context(), "claude", true)
	assert.Equal(t, agentsetup.StateOK, quickstart.State)
	doctor, _ := agentReadiness(t.Context(), "claude", false)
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
	fakeAgent(t, "claude")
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
	fakeAgent(t, "claude")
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
	assert.Equal(t, hooks, readFile(t, hooksPath))
}

func TestDoctorReportsDaemonStartedDuringMCPCheck(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	fakeAgent(t, "codex")
	t.Setenv("ROBOREV_TEST_HOOK_TRUST", "trusted")
	_, err := runSetup("--agent", "codex", "--mcp")
	require.NoError(t, err)
	marker := filepath.Join(t.TempDir(), "mcp-probe")
	t.Setenv("ROBOREV_TEST_MCP_MARKER", marker)
	env := loadDoctorEnv(t.Context(), "", fakeDoctorDaemon{pingFn: func() (*daemon.PingInfo, error) {
		if _, err := os.Stat(marker); err != nil {
			return nil, errors.New("connection refused")
		}
		return &daemon.PingInfo{PID: 123}, nil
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

func fakeCodexAppServer() int {
	scanner := bufio.NewScanner(os.Stdin)
	encoder := json.NewEncoder(os.Stdout)
	path := filepath.Join(os.Getenv("CODEX_HOME"), "hooks.json")
	trustPath := filepath.Join(os.Getenv("CODEX_HOME"), "test-trusted.json")
	for scanner.Scan() {
		var request struct {
			ID     int    `json:"id"`
			Method string `json:"method"`
			Params struct {
				Edits []struct {
					KeyPath string `json:"keyPath"`
					Value   string `json:"value"`
				} `json:"edits"`
			} `json:"params"`
		}
		if json.Unmarshal(scanner.Bytes(), &request) != nil {
			return 1
		}
		var result any
		switch request.Method {
		case "initialized":
			continue
		case "initialize":
			result = map[string]any{}
		case "config/read":
			result = map[string]any{"config": map[string]any{"features": map[string]bool{"hooks": true}}}
		case "hooks/list":
			phase := os.Getenv("ROBOREV_TEST_HOOK_LIST_FAIL")
			_, hookErr := os.Stat(path)
			fail := phase == "before" && errors.Is(hookErr, os.ErrNotExist) || phase == "after" && hookErr == nil
			marker := filepath.Join(os.Getenv("CODEX_HOME"), "test-list-failed")
			if _, err := os.Stat(marker); fail && errors.Is(err, os.ErrNotExist) {
				if os.WriteFile(marker, nil, 0o600) != nil {
					return 4
				}
				if encoder.Encode(map[string]any{"id": request.ID, "error": map[string]any{"code": -32000, "message": "list failed"}}) != nil {
					return 3
				}
				continue
			}
			var hooks []map[string]any
			var config struct {
				Hooks map[string][]struct {
					Hooks []struct {
						Command        string `json:"command"`
						CommandWindows string `json:"commandWindows"`
					} `json:"hooks"`
				} `json:"hooks"`
			}
			data, _ := os.ReadFile(path)
			_ = json.Unmarshal(data, &config)
			trusted := map[string]string{}
			data, _ = os.ReadFile(trustPath)
			_ = json.Unmarshal(data, &trusted)
			for event, groups := range config.Hooks {
				for i, group := range groups {
					for j, hook := range group.Hooks {
						command := hook.Command
						if runtime.GOOS == "windows" && hook.CommandWindows != "" {
							command = hook.CommandWindows
						}
						hash := fmt.Sprintf("%x", sha256.Sum256([]byte(event+command)))
						state := os.Getenv("ROBOREV_TEST_HOOK_TRUST")
						if state == "" {
							state = "untrusted"
						}
						key := fmt.Sprintf("%s:%s:%d:%d", path, strings.ToLower(event), i, j)
						keyPath := toml.Key{"hooks", "state", key, "trusted_hash"}.String()
						if trusted[keyPath] == hash {
							state = "trusted"
						}
						hooks = append(hooks, map[string]any{"key": key, "eventName": event, "command": command, "currentHash": hash, "source": "user", "sourcePath": path, "enabled": true, "trustStatus": state})
					}
				}
			}
			result = map[string]any{"data": []any{map[string]any{"hooks": hooks}}}
		case "config/batchWrite":
			trusted := map[string]string{}
			data, _ := os.ReadFile(trustPath)
			_ = json.Unmarshal(data, &trusted)
			for _, edit := range request.Params.Edits {
				trusted[edit.KeyPath] = edit.Value
			}
			data, _ = json.Marshal(trusted)
			if os.WriteFile(trustPath, data, 0o600) != nil {
				return 4
			}
			result = map[string]any{}
		case "mcpServerStatus/list":
			if path := os.Getenv("ROBOREV_TEST_MCP_MARKER"); path != "" {
				if err := os.WriteFile(path, nil, 0o600); err != nil {
					return 4
				}
			}
			result = map[string]any{"data": []any{map[string]any{"name": "roborev", "tools": map[string]any{"read_review": map[string]any{}}}}}
		default:
			return 2
		}
		if encoder.Encode(map[string]any{"id": request.ID, "result": result}) != nil {
			return 3
		}
	}
	return 0
}

func TestAgentSetupCodexConsentApprovesRewrittenHook(t *testing.T) {
	home, executable := codexSetupFixture(t, true)
	states, err := setupReport(t, "--agent", "codex", "--codex-executable", executable)
	require.ErrorIs(t, err, agentsetup.ErrNotReady)
	require.Equal(t, agentsetup.StateUntrusted, states["hooks"])
	path := filepath.Join(home, "hooks.json")
	before := readFile(t, path)

	states, err = setupReport(t, "--agent", "codex", "--codex-executable", executable, "--approve-new-codex-hooks", "--server", "127.0.0.1:9999")
	require.NoError(t, err)
	assert.NotEqual(t, before, readFile(t, path), "setup must rewrite the existing hook")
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
	home, executable := codexSetupFixture(t, true)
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
	fakeAgent(t, "codex")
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
