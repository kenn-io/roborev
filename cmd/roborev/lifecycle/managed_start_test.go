package lifecycle_test

import (
	"bytes"
	"context"
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/cmd/roborev/cli"
	"go.kenn.io/roborev/cmd/roborev/clitest"
	"go.kenn.io/roborev/cmd/roborev/lifecycle"
	"go.kenn.io/roborev/internal/daemonapi"
)

func TestEnsureDaemonManagedStartsServiceInsteadOfDetachedDaemon(t *testing.T) {
	starts, units := clitest.ManagedNoRuntime(t, "co.example.roborev")
	lifecycle.StartDaemonService = func(_ context.Context, unit string) error {
		*units = append(*units, unit)
		lifecycle.GetAnyRunningDaemon = func() (*daemonapi.RuntimeInfo, error) { return &daemonapi.RuntimeInfo{PID: 7}, nil }
		return nil
	}
	require.NoError(t, lifecycle.EnsureDaemon())
	assert.Zero(t, *starts)
	require.Len(t, *units, 1)
	assert.True(t, strings.HasSuffix((*units)[0], "co.example.roborev"), (*units)[0])
}

func TestEnsureDaemonManagedFailsWhenServiceStaysDown(t *testing.T) {
	starts, units := clitest.ManagedNoRuntime(t, "co.example.roborev")
	lifecycle.ManagedDaemonWait = 10 * time.Second
	synctest.Test(t, func(t *testing.T) {
		require.ErrorIs(t, lifecycle.EnsureDaemon(), lifecycle.ErrManagedDaemonDown)
	})
	assert.Zero(t, *starts)
	assert.Len(t, *units, 1)
}

func TestEnsureDaemonForHookManagedDoesNotWait(t *testing.T) {
	starts, units := clitest.ManagedNoRuntime(t, "co.example.roborev")
	lifecycle.ManagedDaemonWait = 5 * time.Second // the hook path must not use it
	polls := clitest.CountDiscoveryPolls(t)
	require.ErrorIs(t, lifecycle.EnsureDaemonForHook(), lifecycle.ErrManagedDaemonDown)
	assert.Equal(t, 2, *polls, "discovery plus one check; waiting would poll again")
	assert.Zero(t, *starts)
	assert.Empty(t, *units, "a commit hook must not run the service manager")
}

func TestManagedRecoveryOfUnownedDaemonDoesNotStartDetached(t *testing.T) {
	clitest.StubServiceRecovery(t)
	t.Setenv("ROBOREV_NO_AUTOSTART", "1")
	cli.LifecycleOut = &bytes.Buffer{}
	oldList, oldDiscover, oldWait := lifecycle.ListAllRuntimes, lifecycle.GetAnyRunningDaemon, lifecycle.ManagedDaemonWait
	t.Cleanup(func() {
		lifecycle.ListAllRuntimes, lifecycle.GetAnyRunningDaemon, lifecycle.ManagedDaemonWait = oldList, oldDiscover, oldWait
	})
	lifecycle.ManagedDaemonWait = 10 * time.Second

	// A stale detached daemon from before the switch to a service manager.
	stray := &daemonapi.RuntimeInfo{PID: 1234, Version: "v-old", Network: "tcp", Address: "127.0.0.1:1"}
	runtimes := []*daemonapi.RuntimeInfo{stray}
	lifecycle.ListAllRuntimes = func() ([]*daemonapi.RuntimeInfo, error) { return runtimes, nil }
	lifecycle.GetAnyRunningDaemonForStart = func(context.Context) (*daemonapi.RuntimeInfo, error) {
		if len(runtimes) == 0 {
			return nil, os.ErrNotExist
		}
		return runtimes[0], nil
	}
	lifecycle.GetAnyRunningDaemon = func() (*daemonapi.RuntimeInfo, error) { return nil, os.ErrNotExist }
	lifecycle.FindDaemonService = func(context.Context, int) (*lifecycle.DaemonService, error) { return nil, nil }
	var drained []int
	lifecycle.DrainManagedDaemon = func(info *daemonapi.RuntimeInfo) error {
		drained = append(drained, info.PID)
		runtimes = nil
		return nil
	}
	ensures := 0
	lifecycle.StartDaemonForEnsure = func() error { ensures++; return nil }

	synctest.Test(t, func(t *testing.T) {
		require.ErrorIs(t, lifecycle.RecoverDaemon(stray, os.ErrDeadlineExceeded, false), lifecycle.ErrManagedDaemonDown)
	})
	assert.Equal(t, []int{1234}, drained, "the unowned daemon is still stopped")
	assert.Zero(t, ensures, "no detached replacement in managed mode")
}
