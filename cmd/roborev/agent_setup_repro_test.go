package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/agentsetup"
)

func TestAgentSetupCodexExecutableAcceptsNormalizedAgent(t *testing.T) {
	_, executable := codexSetupFixture(t, true)
	states, err := setupReport(t, "--agent", "codex", "--codex-executable", executable, "--approve-new-codex-hooks")
	require.NoError(t, err)
	require.Equal(t, agentsetup.StateOK, states["hooks"])
	for _, name := range []string{"CoDeX", " codex "} {
		t.Run(name, func(t *testing.T) {
			out, err := runSetup("--json", "--check", "--agent", name, "--codex-executable", executable)
			require.NoError(t, err, "%s", out)
			var report agentsetup.Report
			require.NoError(t, json.Unmarshal([]byte(out), &report))
			for _, row := range report.Rows {
				if row.Piece == "hooks" {
					assert.Equal(t, agentsetup.StateOK, row.State)
					return
				}
			}
			assert.Fail(t, "hooks row missing")
		})
	}
}

func TestAgentSetupCmdExeRetryPreservesExecutablePath(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("cmd.exe runs on Windows")
	}
	_, executable, _ := foreignCodexHookFixture(t)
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
	require.True(t, strings.HasPrefix(next, "roborev "), next)
	dir := t.TempDir()
	batch := filepath.Join(dir, "roborev.cmd")
	script := "@echo off\r\n:loop\r\nif \"%~1\"==\"\" exit /b 0\r\necho(%~1\r\nshift\r\ngoto loop\r\n"
	require.NoError(t, os.WriteFile(batch, []byte(script), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "replay.cmd"), []byte("@echo off\r\n"+next+"\r\n"), 0o600))
	cmd := exec.CommandContext(t.Context(), filepath.Join(os.Getenv("SystemRoot"), "System32", "cmd.exe"), "/d", "/c", "replay.cmd")
	cmd.Dir = dir
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", output)
	args := strings.Split(strings.TrimSpace(strings.ReplaceAll(string(output), "\r\n", "\n")), "\n")
	require.GreaterOrEqual(t, len(args), 2)
	require.Equal(t, []string{"agent", "setup"}, args[:2])
	stdout, stderr, err := runSetupWithStderr(args[2:]...)
	require.NoError(t, err, "cmd.exe args: %q\nstdout: %s\nstderr: %s", args, stdout, stderr)
}
