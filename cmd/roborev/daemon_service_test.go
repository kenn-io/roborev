package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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
	oldOut, oldVerbose := lifecycleOut, verbose
	oldFind, oldMainPID, oldStart, oldDrain := findDaemonService, serviceMainPID, startDaemonService, drainManagedDaemon
	oldCgroup := daemonCgroupUnit
	oldDiscovery, oldEnsure, oldDetached := getAnyRunningDaemonForStart, startDaemonForEnsure, startDaemonDetached
	oldPause := pendingStartPause
	oldRestart, oldCommand, oldIdentity := restartThroughService, serviceRestartCommand, cliExecutableInfo
	t.Cleanup(func() {
		lifecycleOut, verbose = oldOut, oldVerbose
		findDaemonService, serviceMainPID, startDaemonService, drainManagedDaemon = oldFind, oldMainPID, oldStart, oldDrain
		daemonCgroupUnit = oldCgroup
		getAnyRunningDaemonForStart, startDaemonForEnsure, startDaemonDetached = oldDiscovery, oldEnsure, oldDetached
		pendingStartPause = oldPause
		restartThroughService, serviceRestartCommand, cliExecutableInfo = oldRestart, oldCommand, oldIdentity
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
			lifecycleOut = &progress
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

func TestTakeOverFromUnmanagedDaemon(t *testing.T) {
	drainErr := errors.New("drain failed")
	otherErr := errors.New("other failure")
	for _, tc := range []struct {
		name                                  string
		selfOwner                             *daemonService
		holderOwner                           *daemonService
		holderErr, lockErr, drainErr, wantErr error
		wantDrain                             bool
	}{
		{name: "service takes over", selfOwner: &daemonService{mainPID: os.Getpid()}, lockErr: errDaemonLogsOwned, wantDrain: true},
		{name: "manual start", lockErr: errDaemonLogsOwned, wantErr: errDaemonLogsOwned},
		{name: "service child", selfOwner: &daemonService{mainPID: -1}, lockErr: errDaemonLogsOwned, wantErr: errDaemonLogsOwned},
		{name: "managed holder", selfOwner: &daemonService{mainPID: os.Getpid()}, holderOwner: &daemonService{}, lockErr: errDaemonLogsOwned, wantErr: errDaemonLogsOwned},
		{name: "holder vanished", selfOwner: &daemonService{mainPID: os.Getpid()}, holderErr: os.ErrNotExist, lockErr: errDaemonLogsOwned, wantErr: errTakeoverHolderPending},
		{name: "ownership lookup fails", selfOwner: &daemonService{mainPID: os.Getpid()}, holderErr: otherErr, lockErr: errDaemonLogsOwned, wantErr: errDaemonLogsOwned},
		{name: "drain fails", selfOwner: &daemonService{mainPID: os.Getpid()}, lockErr: errDaemonLogsOwned, drainErr: drainErr, wantErr: drainErr, wantDrain: true},
		{name: "unrelated error", selfOwner: &daemonService{mainPID: os.Getpid()}, lockErr: otherErr, wantErr: otherErr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stubServiceRecovery(t)
			oldList := listAllRuntimes
			t.Cleanup(func() { listAllRuntimes = oldList })
			listAllRuntimes = func() ([]*daemon.RuntimeInfo, error) { return []*daemon.RuntimeInfo{{PID: os.Getppid()}}, nil }
			findDaemonService = func(_ context.Context, pid int) (*daemonService, error) {
				if pid == os.Getpid() {
					return tc.selfOwner, nil
				}
				return tc.holderOwner, tc.holderErr
			}
			drained := false
			drainManagedDaemon = func(*daemon.RuntimeInfo) error { drained = true; return tc.drainErr }
			err := takeOverFromUnmanagedDaemon(t.Context(), tc.lockErr)
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tc.wantDrain, drained)
		})
	}
}

func TestTakeoverRetriesCompetingStartAndUnpublishedHolder(t *testing.T) {
	stubServiceRecovery(t)
	oldList := listAllRuntimes
	t.Cleanup(func() { listAllRuntimes = oldList })
	findDaemonService = func(_ context.Context, pid int) (*daemonService, error) {
		if pid == os.Getpid() {
			return &daemonService{mainPID: pid}, nil
		}
		return nil, nil
	}
	synctest.Test(t, func(t *testing.T) {
		stage, polls := 0, 0
		dir := os.Getenv("ROBOREV_DATA_DIR")
		owner, err := setupDaemonLogging(dir, os.Stderr, maxDaemonLogBytes)
		require.NoError(t, err)
		listAllRuntimes = func() ([]*daemon.RuntimeInfo, error) {
			polls++
			if stage == 1 && polls < 3 {
				return nil, nil
			}
			return []*daemon.RuntimeInfo{{PID: os.Getppid()}}, nil
		}
		drainManagedDaemon = func(*daemon.RuntimeInfo) error {
			require.NoError(t, owner())
			stage++
			if stage == 1 {
				owner, err = setupDaemonLogging(dir, os.Stderr, maxDaemonLogBytes)
				require.NoError(t, err)
			}
			return nil
		}
		setup := func() (func() error, error) {
			return setupDaemonLogging(dir, os.Stderr, maxDaemonLogBytes)
		}
		closeLogs, err := setupDaemonLoggingWithTakeover(t.Context(), setup)
		require.NoError(t, err)
		require.NoError(t, closeLogs())
		assert.Equal(t, 2, stage)
		assert.GreaterOrEqual(t, polls, 3)
	})
}

func TestDaemonRunInvalidConfigKeepsLogOwner(t *testing.T) {
	stubServiceRecovery(t)
	oldList := listAllRuntimes
	t.Cleanup(func() { listAllRuntimes = oldList })
	listAllRuntimes = func() ([]*daemon.RuntimeInfo, error) { return []*daemon.RuntimeInfo{{PID: os.Getppid()}}, nil }
	closeLogs, err := setupDaemonLogging(os.Getenv("ROBOREV_DATA_DIR"), os.Stderr, maxDaemonLogBytes)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, closeLogs()) })
	drained := false
	findDaemonService = func(_ context.Context, pid int) (*daemonService, error) {
		if pid == os.Getpid() {
			return &daemonService{mainPID: pid}, nil
		}
		return nil, nil
	}
	drainManagedDaemon = func(*daemon.RuntimeInfo) error { drained = true; return nil }
	cmd := daemonRunCmd()
	cmd.SetArgs([]string{"--config", filepath.Join(t.TempDir(), "missing.toml")})
	err = cmd.ExecuteContext(t.Context())
	require.ErrorContains(t, err, "failed to read daemon config")
	assert.False(t, drained)
	owned, err := daemonLogOwnerExists(os.Getenv("ROBOREV_DATA_DIR"))
	require.NoError(t, err)
	assert.True(t, owned)
}

func TestTakeoverWaitForUnpublishedHolderIsBounded(t *testing.T) {
	stubServiceRecovery(t)
	oldList := listAllRuntimes
	t.Cleanup(func() { listAllRuntimes = oldList })
	listAllRuntimes = func() ([]*daemon.RuntimeInfo, error) { return nil, nil }
	findDaemonService = func(_ context.Context, pid int) (*daemonService, error) {
		return &daemonService{mainPID: pid}, nil
	}
	synctest.Test(t, func(t *testing.T) {
		started := time.Now()
		_, err := setupDaemonLoggingWithTakeover(t.Context(), func() (func() error, error) {
			return nil, errDaemonLogsOwned
		})
		require.ErrorIs(t, err, errDaemonLogsOwned)
		assert.Equal(t, daemonStartTimeout, time.Since(started))
	})
}

func TestTakeOverExtendsServiceTimeoutDuringDrain(t *testing.T) {
	stubServiceRecovery(t)
	oldList, oldNotify := listAllRuntimes, notifyService
	t.Cleanup(func() { listAllRuntimes, notifyService = oldList, oldNotify })
	listAllRuntimes = func() ([]*daemon.RuntimeInfo, error) { return []*daemon.RuntimeInfo{{PID: os.Getppid()}}, nil }
	findDaemonService = func(_ context.Context, pid int) (*daemonService, error) {
		if pid == os.Getpid() {
			return &daemonService{mainPID: pid}, nil
		}
		return nil, nil
	}
	synctest.Test(t, func(t *testing.T) {
		var messages []string
		notifyService = func(_ bool, message string) (bool, error) { messages = append(messages, message); return true, nil }
		drainManagedDaemon = func(*daemon.RuntimeInfo) error { time.Sleep(65 * time.Second); return nil }
		require.NoError(t, takeOverFromUnmanagedDaemon(t.Context(), errDaemonLogsOwned))
		assert.Equal(t, []string{"EXTEND_TIMEOUT_USEC=90000000", "EXTEND_TIMEOUT_USEC=90000000", "EXTEND_TIMEOUT_USEC=90000000"}, messages)
	})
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
