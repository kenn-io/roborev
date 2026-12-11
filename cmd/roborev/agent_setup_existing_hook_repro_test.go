package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/agentsetup"
)

func TestAgentSetupCodexConsentApprovesRewrittenHook(t *testing.T) {
	home, executable := codexSetupFixture(t, true)
	states, err := setupReport(t, "--agent", "codex", "--codex-executable", executable)
	require.ErrorIs(t, err, agentsetup.ErrNotReady)
	require.Equal(t, agentsetup.StateUntrusted, states["hooks"])
	path := filepath.Join(home, "hooks.json")
	before := readFile(t, path)

	states, err = setupReport(t, "--agent", "codex", "--codex-executable", executable, "--approve-new-codex-hooks", "--server", "127.0.0.1:9999")
	assert.NotEqual(t, before, readFile(t, path), "setup must rewrite the existing hook")
	assert.NoError(t, err)
	assert.Equal(t, agentsetup.StateOK, states["hooks"])
	_, err = os.Stat(filepath.Join(home, "test-trusted.json"))
	assert.NoError(t, err)
}
