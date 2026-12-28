package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/cmd/roborev/cli"
	"go.kenn.io/roborev/cmd/roborev/lifecycle"
	"go.kenn.io/roborev/internal/daemon"
	"go.kenn.io/roborev/internal/version"
)

func exitedDaemonPID(t *testing.T) int {
	t.Helper()
	binary, err := os.Executable()
	require.NoError(t, err)
	child := exec.CommandContext(t.Context(), binary, "-test.run=^$")
	require.NoError(t, child.Run())
	return child.Process.Pid
}

func ownedDaemonService(t *testing.T) *lifecycle.DaemonService {
	t.Helper()
	path, err := os.Executable()
	require.NoError(t, err)
	lifecycle.CLIExecutableInfo = func() (os.FileInfo, error) { return os.Stat(path) }
	return &lifecycle.DaemonService{Unit: "gui/501/com.example.roborev", MainPID: os.Getpid(), Executable: path, ServiceType: "exec"}
}

func assertRecoveryLock(t *testing.T, wantAcquired bool) {
	t.Helper()
	release, acquired, err := daemon.RuntimeStore().TryAcquireStartLock(t.Context())
	require.NoError(t, err)
	if release != nil {
		release()
	}
	assert.Equal(t, wantAcquired, acquired)
}

// stubServiceRecovery restores the recovery seams each test replaces.
func stubServiceRecovery(t *testing.T) {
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

func TestUnmanagedRecoveryDrainsDiscoveredRuntimes(t *testing.T) {
	for _, tc := range []struct {
		name     string
		drainErr error
		listErr  error
	}{
		{name: "drain every runtime in the snapshot"},
		{name: "drain failure", drainErr: errors.New("drain rejected")},
		{name: "list failure", listErr: errors.New("runtime directory unreadable")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stubServiceRecovery(t)
			var progress bytes.Buffer
			cli.LifecycleOut = &progress
			runtimes := []*daemon.RuntimeInfo{{PID: 1234, Version: "v-old", Network: "tcp", Address: "127.0.0.1:1"}, {PID: 2345, Version: "v-old", Network: "tcp", Address: "127.0.0.1:1"}}
			original := runtimes[0]
			initial := append([]*daemon.RuntimeInfo(nil), runtimes...)
			oldList := lifecycle.ListAllRuntimes
			t.Cleanup(func() { lifecycle.ListAllRuntimes = oldList })
			lifecycle.ListAllRuntimes = func() ([]*daemon.RuntimeInfo, error) {
				if tc.listErr != nil {
					return nil, tc.listErr
				}
				return initial, nil
			}
			lifecycle.FindDaemonService = func(context.Context, int) (*lifecycle.DaemonService, error) { return nil, nil }
			lifecycle.GetAnyRunningDaemonForStart = func(context.Context) (*daemon.RuntimeInfo, error) {
				if len(runtimes) == 0 {
					return nil, os.ErrNotExist
				}
				return runtimes[0], nil
			}
			var drained []int
			lifecycle.DrainManagedDaemon = func(info *daemon.RuntimeInfo) error {
				drained = append(drained, info.PID)
				if tc.drainErr != nil {
					return tc.drainErr
				}
				runtimes = runtimes[1:]
				return nil
			}
			starts, ensures := 0, 0
			lifecycle.StartDaemonForEnsure = func() error { ensures++; return lifecycle.StartDaemon() }
			lifecycle.StartDaemonDetached = func(context.Context, lifecycle.DetachedDaemonOptions) error {
				starts++
				runtimes = []*daemon.RuntimeInfo{{PID: 5678, Version: version.Version, Network: "tcp", Address: "127.0.0.1:1"}}
				return nil
			}
			err := lifecycle.RecoverDaemon(original, nil, false)
			if tc.listErr != nil {
				require.ErrorIs(t, err, tc.listErr)
				assert.Empty(t, drained)
				assert.Zero(t, ensures)
				return
			}
			assert.Equal(t, []int{1234, 2345}, drained, "drain every runtime in the initial snapshot")
			assert.Equal(t, 2, bytes.Count(progress.Bytes(), []byte("Waiting for daemon shutdown;")))
			if tc.drainErr != nil {
				require.ErrorIs(t, err, tc.drainErr)
				assert.Zero(t, ensures)
				assert.Zero(t, starts)
			} else {
				require.NoError(t, err)
				assert.Equal(t, 1, ensures)
				assert.Equal(t, 1, starts)
			}
		})
	}
}

func TestRecoverDaemonLockFilesystemFailure(t *testing.T) {
	stubServiceRecovery(t)
	path := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(path, nil, 0o600))
	t.Setenv("ROBOREV_DATA_DIR", path)
	lifecycle.FindDaemonService = func(context.Context, int) (*lifecycle.DaemonService, error) { return nil, nil }
	err := lifecycle.RecoverDaemon(&daemon.RuntimeInfo{PID: 1234}, nil, false)
	require.ErrorIs(t, err, lifecycle.ErrRecoveryLock)
	var pathErr *os.PathError
	require.ErrorAs(t, err, &pathErr)
	assert.NotContains(t, err.Error(), "running reviews")
	assert.NotContains(t, err.Error(), "2m0s")
}

func TestTakeOverUnmanagedDaemonsSelfGate(t *testing.T) {
	for _, tc := range []struct {
		name      string
		owner     func(*testing.T) *lifecycle.DaemonService
		wantDrain bool
		holder    *lifecycle.DaemonService
		lookupErr error
	}{
		{name: "service", owner: ownedDaemonService, wantDrain: true},
		{name: "manual", owner: func(*testing.T) *lifecycle.DaemonService { return nil }},
		{name: "exec wrapper service", owner: func(t *testing.T) *lifecycle.DaemonService {
			s := ownedDaemonService(t)
			s.Unit = "roborev.service"
			s.Executable = os.DevNull
			return s
		}, wantDrain: true},
		{name: "service child", owner: func(t *testing.T) *lifecycle.DaemonService {
			s := ownedDaemonService(t)
			s.Unit = "roborev.service"
			s.MainPID = -1
			s.Executable = os.DevNull
			return s
		}, wantDrain: true},
		{name: "unrelated service child", owner: func(t *testing.T) *lifecycle.DaemonService {
			s := ownedDaemonService(t)
			s.Unit = "terminal.service"
			s.MainPID = -1
			return s
		}},
		{name: "unsupported service child", owner: func(t *testing.T) *lifecycle.DaemonService {
			s := ownedDaemonService(t)
			s.Unit = "roborev.service"
			s.MainPID = -1
			s.Transient = true
			return s
		}},
		{name: "unsupported service main process", owner: func(t *testing.T) *lifecycle.DaemonService {
			s := ownedDaemonService(t)
			s.Transient = true
			return s
		}},
		{name: "service-owned holder", owner: ownedDaemonService, holder: &lifecycle.DaemonService{Unit: "other.service", MainPID: os.Getppid()}},
		{name: "roborev service child holder", owner: ownedDaemonService, holder: &lifecycle.DaemonService{Unit: "roborev.service", MainPID: -1}},
		{name: "holder started from terminal service", owner: ownedDaemonService, holder: &lifecycle.DaemonService{Unit: "terminal.service", MainPID: -1}, wantDrain: true},
		{name: "lookup error", owner: ownedDaemonService, lookupErr: errors.New("lookup failed")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				stubServiceRecovery(t)
				oldList := lifecycle.ListAllRuntimes
				t.Cleanup(func() { lifecycle.ListAllRuntimes = oldList })
				lifecycle.ListAllRuntimes = func() ([]*daemon.RuntimeInfo, error) { return []*daemon.RuntimeInfo{{PID: os.Getppid()}}, nil }
				lifecycle.FindDaemonService = func(_ context.Context, pid int) (*lifecycle.DaemonService, error) {
					if pid == os.Getpid() {
						return tc.owner(t), nil
					}
					return tc.holder, tc.lookupErr
				}
				drained := false
				lifecycle.DrainManagedDaemon = func(*daemon.RuntimeInfo) error {
					drained = true
					return nil
				}
				err := lifecycle.TakeOverUnmanagedDaemons(t.Context(), lifecycle.DrainManagedDaemon)
				if (tc.holder != nil && !tc.wantDrain) || tc.lookupErr != nil {
					require.Error(t, err)
					assert.Contains(t, err.Error(), fmt.Sprint(os.Getppid()))
					if tc.holder != nil {
						assert.Contains(t, err.Error(), tc.holder.Unit)
					}
				} else {
					require.NoError(t, err)
				}
				assert.Equal(t, tc.wantDrain, drained)
			})
		})
	}
}
