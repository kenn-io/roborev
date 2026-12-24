//go:build darwin && integration

package service

import (
	"os"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/cmd/roborev/lifecycle"
	"go.kenn.io/roborev/internal/daemonapi"
)

func assertSuspendedManagedDaemon(t *testing.T, original *daemonapi.RuntimeInfo, unit string, mainPID int) {
	t.Helper()
	record, err := daemonapi.ReadRuntimeForPID(original.PID)
	require.NoError(t, err)
	process, err := os.FindProcess(original.PID)
	require.NoError(t, err)
	require.NoError(t, process.Signal(syscall.SIGSTOP))
	defer func() { require.NoError(t, process.Signal(syscall.SIGCONT)) }()

	oldStart := lifecycle.StartDaemonForEnsure
	defer func() { lifecycle.StartDaemonForEnsure = oldStart }()
	starts := 0
	lifecycle.StartDaemonForEnsure = func() error { starts++; return nil }
	var managed *lifecycle.ManagedRecoveryError
	require.ErrorAs(t, lifecycle.EnsureDaemon(), &managed)
	assert.Zero(t, starts)
	runtimes, err := daemonapi.ListJudgedRuntimes()
	require.NoError(t, err)
	require.Len(t, runtimes, 1)
	assert.Equal(t, record, runtimes[0])
	pid, err := lifecycle.UserServiceMainPID(t.Context(), unit)
	require.NoError(t, err)
	assert.Equal(t, mainPID, pid)
	require.NoError(t, process.Signal(syscall.SIGCONT))
	resumed, err := daemonapi.GetAnyRunningDaemonContext(t.Context())
	require.NoError(t, err)
	assert.Equal(t, original.PID, resumed.PID)
}
