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
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/cmd/roborev/cli"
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

func ownedDaemonService(t *testing.T) *daemonService {
	t.Helper()
	path, err := os.Executable()
	require.NoError(t, err)
	cliExecutableInfo = func() (os.FileInfo, error) { return os.Stat(path) }
	return &daemonService{unit: "gui/501/com.example.roborev", mainPID: os.Getpid(), executable: path, serviceType: "exec"}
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
	oldOut, oldVerbose := cli.LifecycleOut, verbose
	oldFind, oldMainPID, oldStart, oldDrain := findDaemonService, serviceMainPID, startDaemonService, drainManagedDaemon
	oldCgroup := daemonCgroupUnit
	oldDiscovery, oldEnsure, oldDetached := getAnyRunningDaemonForStart, startDaemonForEnsure, startDaemonDetached
	oldPause := pendingStartPause
	oldRestart, oldCommand, oldIdentity := restartThroughService, serviceRestartCommand, cliExecutableInfo
	oldUnitRule, oldDescription := unitRunsRoborev, serviceDescription
	t.Cleanup(func() {
		cli.LifecycleOut, verbose = oldOut, oldVerbose
		findDaemonService, serviceMainPID, startDaemonService, drainManagedDaemon = oldFind, oldMainPID, oldStart, oldDrain
		daemonCgroupUnit = oldCgroup
		getAnyRunningDaemonForStart, startDaemonForEnsure, startDaemonDetached = oldDiscovery, oldEnsure, oldDetached
		pendingStartPause = oldPause
		restartThroughService, serviceRestartCommand, cliExecutableInfo = oldRestart, oldCommand, oldIdentity
		unitRunsRoborev, serviceDescription = oldUnitRule, oldDescription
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
			oldList := listAllRuntimes
			t.Cleanup(func() { listAllRuntimes = oldList })
			listAllRuntimes = func() ([]*daemon.RuntimeInfo, error) {
				if tc.listErr != nil {
					return nil, tc.listErr
				}
				return initial, nil
			}
			findDaemonService = func(context.Context, int) (*daemonService, error) { return nil, nil }
			getAnyRunningDaemonForStart = func(context.Context) (*daemon.RuntimeInfo, error) {
				if len(runtimes) == 0 {
					return nil, os.ErrNotExist
				}
				return runtimes[0], nil
			}
			var drained []int
			drainManagedDaemon = func(info *daemon.RuntimeInfo) error {
				drained = append(drained, info.PID)
				if tc.drainErr != nil {
					return tc.drainErr
				}
				runtimes = runtimes[1:]
				return nil
			}
			starts, ensures := 0, 0
			startDaemonForEnsure = func() error { ensures++; return startDaemon() }
			startDaemonDetached = func(context.Context, detachedDaemonOptions) error {
				starts++
				runtimes = []*daemon.RuntimeInfo{{PID: 5678, Version: version.Version, Network: "tcp", Address: "127.0.0.1:1"}}
				return nil
			}
			err := recoverDaemon(original, nil, false)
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
	findDaemonService = func(context.Context, int) (*daemonService, error) { return nil, nil }
	err := recoverDaemon(&daemon.RuntimeInfo{PID: 1234}, nil, false)
	require.ErrorIs(t, err, errRecoveryLock)
	var pathErr *os.PathError
	require.ErrorAs(t, err, &pathErr)
	assert.NotContains(t, err.Error(), "running reviews")
	assert.NotContains(t, err.Error(), "2m0s")
}

func TestTakeOverUnmanagedDaemonsSelfGate(t *testing.T) {
	for _, tc := range []struct {
		name      string
		owner     func(*testing.T) *daemonService
		wantDrain bool
		holder    *daemonService
		lookupErr error
	}{
		{name: "service", owner: ownedDaemonService, wantDrain: true},
		{name: "manual", owner: func(*testing.T) *daemonService { return nil }},
		{name: "exec wrapper service", owner: func(t *testing.T) *daemonService {
			s := ownedDaemonService(t)
			s.unit = "roborev.service"
			s.executable = os.DevNull
			return s
		}, wantDrain: true},
		{name: "service child", owner: func(t *testing.T) *daemonService {
			s := ownedDaemonService(t)
			s.unit = "roborev.service"
			s.mainPID = -1
			s.executable = os.DevNull
			return s
		}, wantDrain: true},
		{name: "unrelated service child", owner: func(t *testing.T) *daemonService {
			s := ownedDaemonService(t)
			s.unit = "terminal.service"
			s.mainPID = -1
			return s
		}},
		{name: "unsupported service child", owner: func(t *testing.T) *daemonService {
			s := ownedDaemonService(t)
			s.unit = "roborev.service"
			s.mainPID = -1
			s.transient = true
			return s
		}},
		{name: "unsupported service main process", owner: func(t *testing.T) *daemonService {
			s := ownedDaemonService(t)
			s.transient = true
			return s
		}},
		{name: "service-owned holder", owner: ownedDaemonService, holder: &daemonService{unit: "other.service", mainPID: os.Getppid()}},
		{name: "roborev service child holder", owner: ownedDaemonService, holder: &daemonService{unit: "roborev.service", mainPID: -1}},
		{name: "holder started from terminal service", owner: ownedDaemonService, holder: &daemonService{unit: "terminal.service", mainPID: -1}, wantDrain: true},
		{name: "lookup error", owner: ownedDaemonService, lookupErr: errors.New("lookup failed")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				stubServiceRecovery(t)
				oldList := listAllRuntimes
				t.Cleanup(func() { listAllRuntimes = oldList })
				listAllRuntimes = func() ([]*daemon.RuntimeInfo, error) { return []*daemon.RuntimeInfo{{PID: os.Getppid()}}, nil }
				findDaemonService = func(_ context.Context, pid int) (*daemonService, error) {
					if pid == os.Getpid() {
						return tc.owner(t), nil
					}
					return tc.holder, tc.lookupErr
				}
				drained := false
				drainManagedDaemon = func(*daemon.RuntimeInfo) error {
					drained = true
					return nil
				}
				err := takeOverUnmanagedDaemons(t.Context(), drainManagedDaemon)
				if (tc.holder != nil && !tc.wantDrain) || tc.lookupErr != nil {
					require.Error(t, err)
					assert.Contains(t, err.Error(), fmt.Sprint(os.Getppid()))
					if tc.holder != nil {
						assert.Contains(t, err.Error(), tc.holder.unit)
					}
				} else {
					require.NoError(t, err)
				}
				assert.Equal(t, tc.wantDrain, drained)
			})
		})
	}
}

func TestExtendServiceStartTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		oldNotify, oldEvery, oldTimeout := notifyService, takeoverExtendEvery, takeoverExtendTimeout
		t.Cleanup(func() { notifyService, takeoverExtendEvery, takeoverExtendTimeout = oldNotify, oldEvery, oldTimeout })
		takeoverExtendEvery = time.Second
		takeoverExtendTimeout = 2 * time.Second
		notifications := make(chan string, 3)
		notifyService = func(state string) { notifications <- state }
		stop := extendServiceStartTimeout()
		assert.Equal(t, "EXTEND_TIMEOUT_USEC=2000000", <-notifications)
		assert.Equal(t, "EXTEND_TIMEOUT_USEC=2000000", <-notifications)
		stop()
		time.Sleep(time.Second)
		assert.Empty(t, notifications)
	})
}
