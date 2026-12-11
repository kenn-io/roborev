package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/agentsetup"

	"go.kenn.io/roborev/internal/agenthook"
	"go.kenn.io/roborev/internal/daemon"
)

func TestAgentSetupCodexForeignHookRetryPreservesConsent(t *testing.T) {
	home, executable := codexSetupFixture(t, true)
	path := filepath.Join(home, "hooks.json")
	foreign := `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"wrapper agent-hook run --source=` + agenthook.RegistrationSource + ` # manager:entry"}]}]}}`
	require.NoError(t, os.WriteFile(path, []byte(foreign), 0o600))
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
	assert.Contains(t, next, "--codex-executable")
	assert.Contains(t, next, executable)
	assert.Contains(t, next, "--approve-new-codex-hooks")
	assert.Contains(t, next, "--replace")

	// Follow the suggested retry and see whether a later consent can approve it.
	fields := strings.Fields(strings.ReplaceAll(next, "'", ""))
	require.GreaterOrEqual(t, len(fields), 4)
	require.Equal(t, []string{"roborev", "agent", "setup"}, fields[:3])
	_, err = runSetup(fields[3:]...)
	assert.NoError(t, err)
	assert.NotEqual(t, foreign, readFile(t, path))
	states, err := setupReport(t, "--agent", "codex", "--codex-executable", executable, "--approve-new-codex-hooks")
	assert.NoError(t, err)
	assert.Equal(t, agentsetup.StateOK, states["hooks"])
	_, err = os.Stat(filepath.Join(home, "test-trusted.json"))
	assert.NoError(t, err)
}

func TestAgentSetupRetryQuotesExecutableAndKeepsCheckValid(t *testing.T) {
	home, executable := codexSetupFixture(t, true)
	spaced := filepath.Join(filepath.Dir(executable), "my codex")
	require.NoError(t, os.Rename(executable, spaced))
	require.NoError(t, os.WriteFile(filepath.Join(home, "hooks.json"), []byte(`{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"wrapper agent-hook run --source=`+agenthook.RegistrationSource+` # manager:entry"}]}]}}`), 0o600))
	out, _ := runSetup("--agent", "codex", "--codex-executable", spaced, "--approve-new-codex-hooks")
	assert.Contains(t, out, daemon.ShellEscape(spaced))
	assert.Contains(t, out, "--approve-new-codex-hooks")
	_, afterRun, _ := strings.Cut(out, "Run `")
	check, _, _ := strings.Cut(afterRun, "`")
	assert.NotContains(t, check, "--approve-new-codex-hooks")
	assert.True(t, strings.HasSuffix(check, " --check"))
}
