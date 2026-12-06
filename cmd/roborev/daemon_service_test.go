package main

import (
	"bytes"
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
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

func TestTakeOverUnmanagedDaemons(t *testing.T) {
	drainErr := errors.New("drain failed")
	for _, tc := range []struct {
		name                   string
		selfOwner, holderOwner *daemonService
		holderErr, drainErr    error
		wantDrain, noHolders   bool
	}{
		{name: "service takes over", selfOwner: &daemonService{mainPID: os.Getpid()}, wantDrain: true},
		{name: "manual start"},
		{name: "no holders", selfOwner: &daemonService{mainPID: os.Getpid()}, noHolders: true},
		{name: "service child", selfOwner: &daemonService{mainPID: -1}, wantDrain: true},
		{name: "managed holder", selfOwner: &daemonService{mainPID: os.Getpid()}, holderOwner: &daemonService{}},
		{name: "holder vanished", selfOwner: &daemonService{mainPID: os.Getpid()}, holderErr: os.ErrNotExist},
		{name: "ownership lookup fails", selfOwner: &daemonService{mainPID: os.Getpid()}, holderErr: errors.New("lookup failed")},
		{name: "drain fails", selfOwner: &daemonService{mainPID: os.Getpid()}, drainErr: drainErr, wantDrain: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stubServiceRecovery(t)
			oldList := listAllRuntimes
			t.Cleanup(func() { listAllRuntimes = oldList })
			listAllRuntimes = func() ([]*daemon.RuntimeInfo, error) {
				if tc.noHolders {
					return nil, nil
				}
				return []*daemon.RuntimeInfo{{PID: os.Getppid()}}, nil
			}
			findDaemonService = func(_ context.Context, pid int) (*daemonService, error) {
				if pid == os.Getpid() {
					return tc.selfOwner, nil
				}
				return tc.holderOwner, tc.holderErr
			}
			drained := false
			drainManagedDaemon = func(*daemon.RuntimeInfo) error { drained = true; return tc.drainErr }
			err := takeOverUnmanagedDaemons(t.Context())
			if tc.drainErr != nil {
				require.ErrorIs(t, err, tc.drainErr)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tc.wantDrain, drained)
		})
	}
}

func TestDaemonRunInvalidConfigKeepsLogOwner(t *testing.T) {
	for _, tc := range []struct {
		name, config string
		args         []string
		missing      bool
	}{
		{name: "missing config", missing: true},
		{name: "invalid address flag", args: []string{"--addr", "0.0.0.0:1234"}},
		{name: "invalid configured address", config: "server_addr = \"0.0.0.0:1234\"\n"},
		{name: "invalid remote", config: "[remote]\nenabled = true\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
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
			path := filepath.Join(t.TempDir(), "config.toml")
			if !tc.missing {
				require.NoError(t, os.WriteFile(path, []byte(tc.config), 0o600))
			}
			cmd := daemonRunCmd()
			cmd.SetArgs(append([]string{"--config", path}, tc.args...))
			require.Error(t, cmd.ExecuteContext(t.Context()))
			assert.False(t, drained)
			owned, err := daemonLogOwnerExists(os.Getenv("ROBOREV_DATA_DIR"))
			require.NoError(t, err)
			assert.True(t, owned)
		})
	}
}

func TestDaemonRunSocketActivationSkipsConfiguredAddress(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("systemd socket activation requires Linux")
	}
	if os.Getenv("ROBOREV_TEST_SOCKET_ACTIVATION") == "" {
		for _, tc := range []struct {
			name string
			mode os.FileMode
		}{{"safe", 0o600}, {"unsafe", 0o666}} {
			t.Run(tc.name, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "daemon.sock")
				listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
				require.NoError(t, err)
				defer listener.Close()
				require.NoError(t, os.Chmod(path, tc.mode))
				file, err := listener.File()
				require.NoError(t, err)
				defer file.Close()
				child := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestDaemonRunSocketActivationSkipsConfiguredAddress$")
				child.ExtraFiles = []*os.File{file}
				child.Env = append(os.Environ(), "ROBOREV_TEST_SOCKET_ACTIVATION="+tc.name)
				output, err := child.CombinedOutput()
				require.NoError(t, err, "%s", output)
			})
		}
		return
	}
	stubServiceRecovery(t)
	t.Setenv("LISTEN_PID", strconv.Itoa(os.Getpid()))
	t.Setenv("LISTEN_FDS", "1")
	oldList := listAllRuntimes
	t.Cleanup(func() { listAllRuntimes = oldList })
	listAllRuntimes = func() ([]*daemon.RuntimeInfo, error) { return []*daemon.RuntimeInfo{{PID: os.Getppid()}}, nil }
	findDaemonService = func(_ context.Context, pid int) (*daemonService, error) {
		if pid == os.Getpid() {
			return &daemonService{mainPID: pid}, nil
		}
		return nil, nil
	}
	drainErr := errors.New("drain reached")
	drainManagedDaemon = func(*daemon.RuntimeInfo) error { return drainErr }
	path := filepath.Join(t.TempDir(), "config.toml")
	require.NoError(t, os.WriteFile(path, []byte("server_addr = \"0.0.0.0:1234\"\n"), 0o600))
	cmd := daemonRunCmd()
	cmd.SetArgs([]string{"--config", path})
	err := cmd.ExecuteContext(t.Context())
	if os.Getenv("ROBOREV_TEST_SOCKET_ACTIVATION") == "unsafe" {
		require.ErrorContains(t, err, "unsafe permissions")
	} else {
		require.ErrorIs(t, err, drainErr)
	}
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
		require.NoError(t, takeOverUnmanagedDaemons(t.Context()))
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
