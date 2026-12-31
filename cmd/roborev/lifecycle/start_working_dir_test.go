package lifecycle_test

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/cmd/roborev/cli"
	"go.kenn.io/roborev/cmd/roborev/clitest"
	"go.kenn.io/roborev/cmd/roborev/lifecycle"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/version"
	"go.kenn.io/roborev/pkg/client/generated"
)

func TestEnsureDaemonHandlesVersionProbe(t *testing.T) {
	for _, tc := range []struct {
		name          string
		probeErr      error
		accessDenied  bool
		managed       bool
		hook          bool
		statusTimeout bool
		running       int64
		wantStarts    int
	}{
		{name: "ordinary command", running: 1, wantStarts: 1},
		{name: "busy hook", hook: true, running: 1},
		{name: "idle hook", hook: true, wantStarts: 1},
		{name: "hook, status unreadable", hook: true, statusTimeout: true},
		{name: "probe access denied", probeErr: &net.OpError{Op: "dial", Net: "tcp", Err: syscall.EPERM}, accessDenied: true},
		{name: "live unresponsive managed daemon", probeErr: errors.New("probe timed out"), managed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clitest.IsolateDaemonSelection(t)
			t.Setenv("ROBOREV_SKIP_VERSION_CHECK", "")
			var service *lifecycle.DaemonService
			if tc.managed {
				clitest.StubServiceRecovery(t)
				service = clitest.OwnedDaemonService(t)
			}
			oldDiscovery, oldStatus, oldOut := lifecycle.GetAnyRunningDaemonForStart, lifecycle.FetchStatusForEnsure, cli.LifecycleOut
			t.Cleanup(func() {
				lifecycle.GetAnyRunningDaemonForStart, lifecycle.FetchStatusForEnsure, cli.LifecycleOut = oldDiscovery, oldStatus, oldOut
			})
			var out bytes.Buffer
			cli.LifecycleOut = &out
			current := &daemonapi.RuntimeInfo{PID: os.Getpid(), Version: version.Version, Network: "tcp", Address: "127.0.0.1:1"}
			lifecycle.GetAnyRunningDaemon = func() (*daemonapi.RuntimeInfo, error) { return current, nil }
			lifecycle.GetAnyRunningDaemonForStart = func(context.Context) (*daemonapi.RuntimeInfo, error) { return current, nil }
			lifecycle.ProbeDaemonForEnsure = func(daemonapi.DaemonEndpoint, time.Duration) (*daemonapi.PingInfo, error) {
				if tc.probeErr != nil {
					return nil, tc.probeErr
				}
				return &daemonapi.PingInfo{OK: true, Service: "roborev", Version: "v-other-daemon"}, nil
			}
			starts := 0
			lifecycle.FindDaemonService = func(_ context.Context, pid int) (*lifecycle.DaemonService, error) {
				assert.Equal(t, current.PID, pid)
				return service, nil
			}
			lifecycle.StartDaemonForEnsure = func() error { starts++; return nil }
			reads := 0
			lifecycle.FetchStatusForEnsure = func(ctx context.Context, _ daemonapi.DaemonEndpoint) (*generated.DaemonStatus, error) {
				reads++
				if tc.statusTimeout {
					<-ctx.Done()
					return nil, ctx.Err()
				}
				return &generated.DaemonStatus{RunningJobs: tc.running}, nil
			}
			var err error
			if tc.statusTimeout {
				synctest.Test(t, func(t *testing.T) {
					start := time.Now()
					err = lifecycle.EnsureDaemonForHook()
					assert.Equal(t, 2*time.Second, time.Since(start))
				})
			} else if tc.hook {
				err = lifecycle.EnsureDaemonForHook()
			} else {
				err = lifecycle.EnsureDaemon()
			}
			if tc.managed {
				var managed *lifecycle.ManagedRecoveryError
				require.ErrorAs(t, err, &managed)
				var exit *cli.ExitError
				require.ErrorAs(t, err, &exit)
				assert.Empty(t, exit.Hint)
				assert.Equal(t, 1, exit.Code)
				assert.Equal(t, "daemon_unreachable", exit.Kind)
				assert.Zero(t, starts)
			} else if tc.accessDenied {
				require.True(t, daemonapi.IsDaemonAccessError(err))
				assert.Zero(t, starts)
			} else {
				require.NoError(t, err)
				assert.Equal(t, tc.wantStarts, starts)
				if tc.hook {
					assert.Equal(t, 1, reads)
				} else {
					assert.Zero(t, reads)
				}
				if tc.hook && tc.running > 0 {
					assert.Equal(t, "Daemon upgrade deferred; reviews are running. Run roborev daemon restart to upgrade now.\n", out.String())
				} else {
					assert.NotContains(t, out.String(), "Daemon upgrade deferred")
				}
			}
		})
	}
}

func TestStartDaemonSetsNeutralWorkingDirectory(t *testing.T) {
	base := t.TempDir()
	callerDir := filepath.Join(base, "worktree")
	dataDir := filepath.Join(base, "data")
	require.NoError(t, os.MkdirAll(callerDir, 0o755))

	t.Chdir(callerDir)
	t.Setenv("ROBOREV_DATA_DIR", dataDir)
	t.Setenv("GIT_DIR", filepath.Join(callerDir, ".git"))

	oldGet, oldStart := lifecycle.GetAnyRunningDaemonForStart, lifecycle.StartDaemonDetached
	t.Cleanup(func() { lifecycle.GetAnyRunningDaemonForStart, lifecycle.StartDaemonDetached = oldGet, oldStart })

	var captured lifecycle.DetachedDaemonOptions
	spawned := false
	lifecycle.GetAnyRunningDaemonForStart = func(context.Context) (*daemonapi.RuntimeInfo, error) {
		if spawned {
			return &daemonapi.RuntimeInfo{PID: os.Getpid()}, nil
		}
		return nil, os.ErrNotExist
	}
	lifecycle.StartDaemonDetached = func(_ context.Context, opts lifecycle.DetachedDaemonOptions) error {
		captured = opts
		spawned = true
		return nil
	}

	require.NoError(t, lifecycle.StartDaemon())
	assert := assert.New(t)
	assert.True(filepath.IsAbs(captured.Dir), "daemon working dir %q must be absolute", captured.Dir)
	clitest.AssertSameDirectory(t, dataDir, captured.Dir)
	_, hasGitDir := clitest.EnvLookup(captured.Env, "GIT_DIR")
	assert.False(hasGitDir, "GIT_DIR must be stripped from detached daemon env")
	envDataDir, hasDataDir := clitest.EnvLookup(captured.Env, "ROBOREV_DATA_DIR")
	require.True(t, hasDataDir)
	clitest.AssertSameDirectory(t, dataDir, envDataDir)
}

func TestStartUpdatedDaemonSetsNeutralWorkingDirectory(t *testing.T) {
	base := t.TempDir()
	callerDir := filepath.Join(base, "worktree")
	dataDir := filepath.Join(base, "data")
	binDir := filepath.Join(base, "bin")
	require.NoError(t, os.MkdirAll(callerDir, 0o755))

	t.Chdir(callerDir)
	t.Setenv("ROBOREV_DATA_DIR", filepath.Join("..", "data"))
	t.Setenv("GIT_WORK_TREE", callerDir)

	oldStart := lifecycle.StartDaemonDetached
	t.Cleanup(func() { lifecycle.StartDaemonDetached = oldStart })
	var captured lifecycle.DetachedDaemonOptions
	lifecycle.StartDaemonDetached = func(_ context.Context, opts lifecycle.DetachedDaemonOptions) error {
		captured = opts
		return nil
	}

	_, err := lifecycle.StartUpdatedDaemon(binDir)
	require.NoError(t, err)
	wantExe := filepath.Join(binDir, "roborev")
	if runtime.GOOS == "windows" {
		wantExe += ".exe"
	}
	assert := assert.New(t)
	assert.Equal(wantExe, captured.Executable)
	assert.Equal([]string{"daemon", "run"}, captured.Args)
	assert.True(filepath.IsAbs(captured.Dir), "updated daemon working dir %q must be absolute", captured.Dir)
	clitest.AssertSameDirectory(t, dataDir, captured.Dir)
	_, hasGitWorkTree := clitest.EnvLookup(captured.Env, "GIT_WORK_TREE")
	assert.False(hasGitWorkTree, "GIT_WORK_TREE must be stripped from updated daemon env")
	envDataDir, hasDataDir := clitest.EnvLookup(captured.Env, "ROBOREV_DATA_DIR")
	require.True(t, hasDataDir)
	assert.True(filepath.IsAbs(envDataDir))
	clitest.AssertSameDirectory(t, dataDir, envDataDir)
}

func TestStartDetachedDaemonUsesRequestedWorkingDirectory(t *testing.T) {
	exe, err := os.Executable()
	require.NoError(t, err)

	base := t.TempDir()
	callerDir := filepath.Join(base, "worktree")
	targetDir := filepath.Join(base, "data")
	require.NoError(t, os.MkdirAll(callerDir, 0o755))
	require.NoError(t, os.MkdirAll(targetDir, 0o700))

	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })

	origDir, err := os.Getwd()
	require.NoError(t, err)
	t.Chdir(callerDir)

	exited := make(chan error, 1)
	env := append(os.Environ(), "ROBOREV_TEST_DETACHED_CWD_ADDR="+ln.Addr().String())
	err = lifecycle.StartDetachedDaemon(t.Context(), lifecycle.DetachedDaemonOptions{
		Executable: exe,
		Dir:        targetDir,
		Env:        env,
		Exited:     func(err error) { exited <- err },
	})
	require.NoError(t, err)

	// Leave callerDir in the parent so only a leaked cwd handle in the
	// detached child could keep callerDir locked on Windows.
	require.NoError(t, os.Chdir(origDir))

	type acceptResult struct {
		conn net.Conn
		err  error
	}
	accepted := make(chan acceptResult, 1)
	go func() {
		conn, acceptErr := ln.Accept()
		accepted <- acceptResult{conn: conn, err: acceptErr}
	}()

	var (
		conn       net.Conn
		connectErr error
		joined     bool
	)
	select {
	case res := <-accepted:
		conn, connectErr = res.conn, res.err
	case exitErr := <-exited:
		joined = true
		connectErr = fmt.Errorf("detached child exited before connecting: %w", exitErr)
	case <-time.After(15 * time.Second):
		connectErr = errors.New("timed out waiting for detached child to connect")
	}
	require.NoError(t, connectErr)
	t.Cleanup(func() {
		_ = conn.Close()
		if !joined {
			select {
			case <-exited:
			case <-time.After(5 * time.Second):
			}
		}
	})

	require.NoError(t, conn.SetReadDeadline(time.Now().Add(10*time.Second)))
	line, err := bufio.NewReader(conn).ReadString('\n')
	require.NoError(t, err)
	childWD := strings.TrimSpace(line)
	clitest.AssertSameDirectory(t, targetDir, childWD)

	// The detached child is still blocked reading from conn; removing
	// callerDir must succeed even on Windows.
	require.NoError(t, os.Remove(callerDir))
	_, statErr := os.Stat(callerDir)
	require.ErrorIs(t, statErr, os.ErrNotExist)

	require.NoError(t, conn.Close())
	var waitErr error
	select {
	case waitErr = <-exited:
		joined = true
	case <-time.After(10 * time.Second):
		waitErr = errors.New("timed out waiting for detached child to exit")
	}
	require.NoError(t, waitErr)
}
