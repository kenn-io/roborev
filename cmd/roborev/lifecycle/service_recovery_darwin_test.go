package lifecycle_test

import (
	"context"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/cmd/roborev/clitest"
	"go.kenn.io/roborev/cmd/roborev/lifecycle"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/version"
)

func TestRecoverLaunchdDaemonKickstartsAfterDrainThenPrints(t *testing.T) {
	check := assert.New(t)
	clitest.StubServiceRecovery(t)
	oldRun := lifecycle.RunLaunchctl
	t.Cleanup(func() { lifecycle.RunLaunchctl = oldRun })
	path, err := os.Executable()
	require.NoError(t, err)
	owner := &lifecycle.DaemonService{Unit: "gui/501/com.example.daemon", Executable: path, MainPID: 42, ServiceType: "simple"}
	lifecycle.FindDaemonService = func(context.Context, int) (*lifecycle.DaemonService, error) { return owner, nil }
	current := &daemonapi.RuntimeInfo{PID: 42, Version: "v-old"}
	lifecycle.GetAnyRunningDaemonForStart = func(context.Context) (*daemonapi.RuntimeInfo, error) { return current, nil }
	drains, detached := 0, 0
	lifecycle.DrainManagedDaemon = func(info *daemonapi.RuntimeInfo) error { check.Equal(42, info.PID); drains++; return nil }
	lifecycle.StartDaemonForEnsure = func() error { detached++; return nil }
	var calls [][]string
	lifecycle.RunLaunchctl = func(ctx context.Context, args ...string) ([]byte, error) {
		calls = append(calls, args)
		if args[0] == "kickstart" {
			check.Equal(1, drains)
			current = &daemonapi.RuntimeInfo{PID: 43, Version: version.Version}
			return nil, nil
		}
		return []byte("\ttype = LaunchAgent\n\tpid = 43\n"), nil
	}
	lifecycle.StartDaemonService = lifecycle.StartUserService
	lifecycle.ServiceMainPID = lifecycle.UserServiceMainPID
	require.NoError(t, lifecycle.RecoverDaemon(current, nil, false))
	check.Zero(detached)
	check.Equal(1, drains)
	check.Equal([][]string{{"kickstart", owner.Unit}, {"print", owner.Unit}}, calls)
}
