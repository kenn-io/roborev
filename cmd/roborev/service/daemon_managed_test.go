package service

import (
	"bytes"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/cmd/roborev/cli"
	"go.kenn.io/roborev/cmd/roborev/clitest"
	"go.kenn.io/roborev/cmd/roborev/lifecycle"
)

func TestPauseManagedDaemonDownDoesNotStartService(t *testing.T) {
	// The service starts its daemon unpaused, so queued jobs could start
	// before the pause request reaches it.
	starts, units := clitest.ManagedNoRuntime(t, "co.example.roborev")
	err := setQueuePaused(t.Context(), true)
	require.ErrorIs(t, err, lifecycle.ErrManagedDaemonDown)
	var exitErr *cli.ExitError
	require.ErrorAs(t, err, &exitErr)
	assert.Contains(t, exitErr.Hint, "co.example.roborev")
	assert.Contains(t, exitErr.Hint, "retry roborev pause")
	assert.Empty(t, *units)
	assert.Zero(t, *starts)
}

func TestUnpauseManagedDaemonDownStartsService(t *testing.T) {
	starts, units := clitest.ManagedNoRuntime(t, "co.example.roborev")
	lifecycle.ManagedDaemonWait = 10 * time.Second
	synctest.Test(t, func(t *testing.T) {
		require.ErrorIs(t, setQueuePaused(t.Context(), false), lifecycle.ErrManagedDaemonDown)
	})
	assert.Len(t, *units, 1)
	assert.Zero(t, *starts)
}

func TestUpdateManagedDaemonSkipsRestart(t *testing.T) {
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	var out bytes.Buffer
	t.Setenv("ROBOREV_NO_AUTOSTART", "")
	assert.False(t, managedUpdateNoRestart(&out, false))
	assert.Empty(t, out.String())

	t.Setenv("ROBOREV_NO_AUTOSTART", "1")
	assert.True(t, managedUpdateNoRestart(&out, false))
	assert.Contains(t, out.String(), "--no-restart")
}
