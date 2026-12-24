package clitest

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/cmd/roborev/cli"
	"go.kenn.io/roborev/cmd/roborev/lifecycle"
	"go.kenn.io/roborev/cmd/roborev/session"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/testenv"
)

func ExitedDaemonPID(t *testing.T) int {
	t.Helper()
	binary, err := os.Executable()
	require.NoError(t, err)
	child := exec.CommandContext(t.Context(), binary, "-test.run=^$")
	require.NoError(t, child.Run())
	return child.Process.Pid
}

func OwnedDaemonService(t *testing.T) *lifecycle.DaemonService {
	t.Helper()
	path, err := os.Executable()
	require.NoError(t, err)
	lifecycle.CLIExecutableInfo = func() (os.FileInfo, error) { return os.Stat(path) }
	return &lifecycle.DaemonService{Unit: "gui/501/com.example.roborev", MainPID: os.Getpid(), Executable: path, ServiceType: "exec"}
}

func AssertRecoveryLock(t *testing.T, wantAcquired bool) {
	t.Helper()
	release, acquired, err := daemonapi.RuntimeStore().TryAcquireStartLock(t.Context())
	require.NoError(t, err)
	if release != nil {
		release()
	}
	assert.Equal(t, wantAcquired, acquired)
}

// StubServiceRecovery restores the recovery seams each test replaces.
func StubServiceRecovery(t *testing.T) {
	t.Helper()
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	oldOut, oldVerbose := cli.LifecycleOut, cli.Verbose
	oldFind, oldMainPID, oldStart, oldDrain := lifecycle.FindDaemonService, lifecycle.ServiceMainPID, lifecycle.StartDaemonService, lifecycle.DrainManagedDaemon
	oldCgroup := lifecycle.DaemonCgroupUnit
	oldDiscovery, oldEnsure, oldDetached := lifecycle.GetAnyRunningDaemonForStart, lifecycle.StartDaemonForEnsure, lifecycle.StartDaemonDetached
	oldPause := lifecycle.PendingStartPause
	oldRestart, oldCommand, oldIdentity := lifecycle.RestartThroughService, lifecycle.ServiceRestartCommand, lifecycle.CLIExecutableInfo
	oldUnitRule, oldDescription := lifecycle.UnitRunsRoborev, lifecycle.ServiceDescription
	t.Cleanup(func() {
		cli.LifecycleOut, cli.Verbose = oldOut, oldVerbose
		lifecycle.FindDaemonService, lifecycle.ServiceMainPID, lifecycle.StartDaemonService, lifecycle.DrainManagedDaemon = oldFind, oldMainPID, oldStart, oldDrain
		lifecycle.DaemonCgroupUnit = oldCgroup
		lifecycle.GetAnyRunningDaemonForStart, lifecycle.StartDaemonForEnsure, lifecycle.StartDaemonDetached = oldDiscovery, oldEnsure, oldDetached
		lifecycle.PendingStartPause = oldPause
		lifecycle.RestartThroughService, lifecycle.ServiceRestartCommand, lifecycle.CLIExecutableInfo = oldRestart, oldCommand, oldIdentity
		lifecycle.UnitRunsRoborev, lifecycle.ServiceDescription = oldUnitRule, oldDescription
	})
}

// ManagedNoRuntime isolates EnsureDaemon in managed mode with no runtime
// record, counting detached starts and service starts.
func ManagedNoRuntime(t *testing.T, label string) (starts *int, units *[]string) {
	t.Helper()
	IsolateDaemonSelection(t)
	t.Setenv("ROBOREV_NO_AUTOSTART", "1")
	if label != "" {
		require.NoError(t, os.WriteFile(filepath.Join(config.DataDir(), "config.toml"),
			[]byte("daemon_service_unit = '"+label+"'\n"), 0o644))
	}
	oldWait, oldService := lifecycle.ManagedDaemonWait, lifecycle.StartDaemonService
	t.Cleanup(func() { lifecycle.ManagedDaemonWait, lifecycle.StartDaemonService = oldWait, oldService })
	lifecycle.ManagedDaemonWait = 300 * time.Millisecond
	starts, units = new(int), new([]string)
	lifecycle.GetAnyRunningDaemon = func() (*daemonapi.RuntimeInfo, error) { return nil, os.ErrNotExist }
	lifecycle.CleanupZombieDaemons = func(daemonapi.DaemonEndpoint) int { return 0 }
	lifecycle.StartDaemonForEnsure = func() error { *starts++; return nil }
	lifecycle.StartDaemonService = func(_ context.Context, unit string) error { *units = append(*units, unit); return nil }
	return starts, units
}

// CountDiscoveryPolls counts runtime discovery calls, which awaitManagedDaemon
// repeats while it waits.
func CountDiscoveryPolls(t *testing.T) *int {
	t.Helper()
	polls := new(int)
	lifecycle.GetAnyRunningDaemon = func() (*daemonapi.RuntimeInfo, error) { *polls++; return nil, os.ErrNotExist }
	return polls
}

func IsolateDaemonSelection(t *testing.T) {
	t.Helper()
	testenv.SetDataDir(t)
	oldAddr, oldParsed := lifecycle.ServerAddr, lifecycle.ParsedServerEndpoint
	oldDiscover, oldProbe := lifecycle.GetAnyRunningDaemon, lifecycle.ProbeDaemonForEnsure
	oldCleanup, oldStart := lifecycle.CleanupZombieDaemons, lifecycle.StartDaemonForEnsure
	oldService, oldCgroup := lifecycle.FindDaemonService, lifecycle.DaemonCgroupUnit
	lifecycle.ServerAddr, lifecycle.ParsedServerEndpoint = "", nil
	lifecycle.FindDaemonService = func(context.Context, int) (*lifecycle.DaemonService, error) { return nil, nil }
	lifecycle.DaemonCgroupUnit = func(int) (string, error) { return "", nil }
	t.Cleanup(func() {
		lifecycle.ServerAddr, lifecycle.ParsedServerEndpoint = oldAddr, oldParsed
		lifecycle.GetAnyRunningDaemon, lifecycle.ProbeDaemonForEnsure = oldDiscover, oldProbe
		lifecycle.CleanupZombieDaemons, lifecycle.StartDaemonForEnsure = oldCleanup, oldStart
		lifecycle.FindDaemonService, lifecycle.DaemonCgroupUnit = oldService, oldCgroup
	})
}

func SetupBadGlobalConfig(t *testing.T, body string) string {
	t.Helper()
	IsolateDaemonSelection(t)
	path := config.GlobalConfigPath()
	require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
	lifecycle.StartDaemonForEnsure = func() error { return errors.New("unexpected daemon start") }
	return path
}

// Production executes one command per process; root integration tests must
// restore the globals also used by standalone command fixtures.
func IsolateCLIErrorGlobals(t *testing.T) {
	t.Helper()
	oldAddr, oldEndpoint := lifecycle.ServerAddr, lifecycle.ParsedServerEndpoint
	oldVerbose, oldFromSkill := cli.Verbose, session.FromSkill
	lifecycle.ServerAddr, lifecycle.ParsedServerEndpoint = "", nil
	cli.Verbose, session.FromSkill = false, false
	t.Cleanup(func() {
		lifecycle.ServerAddr, lifecycle.ParsedServerEndpoint = oldAddr, oldEndpoint
		cli.Verbose, session.FromSkill = oldVerbose, oldFromSkill
	})
}

type startupSeamCounts struct {
	getAny, probe, cleanup, service, start atomic.Int32
}

func (c *startupSeamCounts) Snapshot() [5]int32 {
	return [5]int32{c.getAny.Load(), c.probe.Load(), c.cleanup.Load(), c.service.Load(), c.start.Load()}
}

func (c *startupSeamCounts) Reset() {
	c.getAny.Store(0)
	c.probe.Store(0)
	c.cleanup.Store(0)
	c.service.Store(0)
	c.start.Store(0)
}

// StubStartupSeams replaces every daemon discovery and startup seam with a counting stub that finds and starts nothing.
func StubStartupSeams(t *testing.T) *startupSeamCounts {
	t.Helper()
	counts := &startupSeamCounts{}
	origGetAny, origProbe, origCleanup := lifecycle.GetAnyRunningDaemon, lifecycle.ProbeDaemonForEnsure, lifecycle.CleanupZombieDaemons
	origStart, origService := lifecycle.StartDaemonForEnsure, lifecycle.FindDaemonService
	lifecycle.FindDaemonService = func(context.Context, int) (*lifecycle.DaemonService, error) { counts.service.Add(1); return nil, nil }
	lifecycle.GetAnyRunningDaemon = func() (*daemonapi.RuntimeInfo, error) {
		counts.getAny.Add(1)
		return nil, os.ErrNotExist
	}
	lifecycle.ProbeDaemonForEnsure = func(daemonapi.DaemonEndpoint, time.Duration) (*daemonapi.PingInfo, error) {
		counts.probe.Add(1)
		return nil, errors.New("connection refused")
	}
	lifecycle.CleanupZombieDaemons = func(daemonapi.DaemonEndpoint) int {
		counts.cleanup.Add(1)
		return 0
	}
	lifecycle.StartDaemonForEnsure = func() error {
		counts.start.Add(1)
		return errors.New("start failed")
	}
	t.Cleanup(func() {
		lifecycle.GetAnyRunningDaemon, lifecycle.ProbeDaemonForEnsure, lifecycle.CleanupZombieDaemons = origGetAny, origProbe, origCleanup
		lifecycle.StartDaemonForEnsure, lifecycle.FindDaemonService = origStart, origService
	})
	return counts
}

// SetupFastPolling reduces job polling and daemon probe intervals to 1ms and
// restores them during cleanup.
func SetupFastPolling(t *testing.T) {
	t.Helper()

	origPollStart := lifecycle.PollStartInterval
	origPollMax := lifecycle.PollMaxInterval
	origDaemonPoll := daemonapi.DefaultPollInterval
	origProbeRetry := lifecycle.EnsureProbeRetryDelay

	lifecycle.PollStartInterval = 1 * time.Millisecond
	lifecycle.PollMaxInterval = 1 * time.Millisecond
	daemonapi.DefaultPollInterval = 1 * time.Millisecond
	lifecycle.EnsureProbeRetryDelay = 1 * time.Millisecond

	t.Cleanup(func() {
		lifecycle.PollStartInterval = origPollStart
		lifecycle.PollMaxInterval = origPollMax
		daemonapi.DefaultPollInterval = origDaemonPoll
		lifecycle.EnsureProbeRetryDelay = origProbeRetry
	})
}
