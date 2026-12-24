package service

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/cmd/roborev/clitest"
	"go.kenn.io/roborev/cmd/roborev/lifecycle"
	"go.kenn.io/roborev/internal/daemonapi"
)

func TestSystemdRestartThroughUnit(t *testing.T) {
	clitest.StubServiceRecovery(t)
	info := &daemonapi.RuntimeInfo{PID: os.Getpid()}
	oldList := lifecycle.ListAllRuntimes
	t.Cleanup(func() { lifecycle.ListAllRuntimes = oldList })
	lifecycle.ListAllRuntimes = func() ([]*daemonapi.RuntimeInfo, error) { return []*daemonapi.RuntimeInfo{info}, nil }
	owner := clitest.OwnedDaemonService(t)
	owner.Unit = "fixture.service"
	lifecycle.FindDaemonService = func(context.Context, int) (*lifecycle.DaemonService, error) { return owner, nil }
	var calls []string
	lifecycle.DrainManagedDaemon = func(got *daemonapi.RuntimeInfo) error {
		assert.Same(t, info, got)
		calls = append(calls, "drain")
		return nil
	}
	lifecycle.StartDaemonService = func(_ context.Context, unit string) error {
		assert.Equal(t, owner.Unit, unit)
		calls = append(calls, "start")
		return nil
	}
	lifecycle.ServiceMainPID = func(context.Context, string) (int, error) { return 200, nil }
	lifecycle.GetAnyRunningDaemonForStart = func(context.Context) (*daemonapi.RuntimeInfo, error) { return &daemonapi.RuntimeInfo{PID: 200}, nil }
	withDaemonCommandDependencies(t,
		func() error { calls = append(calls, "ensure"); return nil },
		func() error { calls = append(calls, "detached stop"); return nil },
		func() (*daemonapi.RuntimeInfo, error) { return nil, os.ErrNotExist },
	)
	cmd := DaemonCmd()
	cmd.SetArgs([]string{"restart"})
	require.NoError(t, cmd.ExecuteContext(t.Context()))
	assert.Equal(t, []string{"drain", "start"}, calls)
}

func TestSystemdRestartRefusalsAndForeignUnits(t *testing.T) {
	for _, tc := range []struct {
		name, unit, wantError string
		wrapper, forking      bool
		lookupErr             error
		wantCalls             []string
	}{
		{name: "child of another unit restarts detached", unit: "terminal.service", wrapper: true, wantCalls: []string{"drain", "ensure"}},
		{name: "roborev wrapper child is refused", unit: "roborev.service", wrapper: true, wantError: "child process; run systemctl --user restart roborev.service"},
		{name: "unsupported type names the command once", unit: "roborev.service", forking: true, wantError: "Type=forking; run systemctl --user restart roborev.service"},
		{name: "unreadable roborev unit is refused", unit: "roborev.service", lookupErr: &lifecycle.ManagedRecoveryError{Unit: "roborev.service", Cause: errors.New("show failed")}, wantError: "systemd service roborev.service: show failed"},
		{name: "unreadable unrelated unit restarts detached", unit: "terminal.service", lookupErr: &lifecycle.ManagedRecoveryError{Unit: "terminal.service", Cause: errors.New("show failed")}, wantCalls: []string{"drain", "ensure"}},
		{name: "unreadable unit of another name restarts detached", unit: "roborev-work.service", lookupErr: &lifecycle.ManagedRecoveryError{Unit: "roborev-work.service", Cause: errors.New("show failed")}, wantCalls: []string{"drain", "ensure"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clitest.StubServiceRecovery(t)
			info := &daemonapi.RuntimeInfo{PID: os.Getpid()}
			oldList := lifecycle.ListAllRuntimes
			t.Cleanup(func() { lifecycle.ListAllRuntimes = oldList })
			lifecycle.ListAllRuntimes = func() ([]*daemonapi.RuntimeInfo, error) { return []*daemonapi.RuntimeInfo{info}, nil }
			owner := clitest.OwnedDaemonService(t)
			owner.Unit = tc.unit
			if tc.wrapper {
				owner.MainPID = os.Getppid()
			}
			if tc.forking {
				owner.ServiceType = "forking"
			}
			lifecycle.FindDaemonService = func(context.Context, int) (*lifecycle.DaemonService, error) {
				if tc.lookupErr != nil {
					return nil, tc.lookupErr
				}
				return owner, nil
			}
			var calls []string
			lifecycle.DrainManagedDaemon = func(*daemonapi.RuntimeInfo) error { calls = append(calls, "drain"); return nil }
			lifecycle.StartDaemonService = func(context.Context, string) error { calls = append(calls, "start"); return nil }
			withDaemonCommandDependencies(t,
				func() error { calls = append(calls, "ensure"); return nil },
				func() error { calls = append(calls, "detached stop"); return nil },
				func() (*daemonapi.RuntimeInfo, error) { return nil, os.ErrNotExist },
			)
			cmd := DaemonCmd()
			cmd.SetArgs([]string{"restart"})
			err := cmd.ExecuteContext(t.Context())
			if tc.wantError == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.wantError)
				assert.Equal(t, strings.Count(tc.wantError, "systemctl --user restart"), strings.Count(err.Error(), "systemctl --user restart"))
			}
			assert.Equal(t, tc.wantCalls, calls)
		})
	}
}
