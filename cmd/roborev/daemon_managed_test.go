package main

import (
	"bytes"
	"context"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/cmd/roborev/cli"
	"go.kenn.io/roborev/cmd/roborev/lifecycle"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon"
)

// managedNoRuntime isolates EnsureDaemon in managed mode with no runtime
// record, counting detached starts and service starts.
func managedNoRuntime(t *testing.T, label string) (starts *int, units *[]string) {
	t.Helper()
	isolateDaemonSelection(t)
	t.Setenv("ROBOREV_NO_AUTOSTART", "1")
	if label != "" {
		require.NoError(t, os.WriteFile(filepath.Join(config.DataDir(), "config.toml"),
			[]byte("daemon_service_unit = '"+label+"'\n"), 0o644))
	}
	oldWait, oldService := lifecycle.ManagedDaemonWait, lifecycle.StartDaemonService
	t.Cleanup(func() { lifecycle.ManagedDaemonWait, lifecycle.StartDaemonService = oldWait, oldService })
	lifecycle.ManagedDaemonWait = 300 * time.Millisecond
	starts, units = new(int), new([]string)
	lifecycle.GetAnyRunningDaemon = func() (*daemon.RuntimeInfo, error) { return nil, os.ErrNotExist }
	lifecycle.CleanupZombieDaemons = func(daemon.DaemonEndpoint) int { return 0 }
	lifecycle.StartDaemonForEnsure = func() error { *starts++; return nil }
	lifecycle.StartDaemonService = func(_ context.Context, unit string) error { *units = append(*units, unit); return nil }
	return starts, units
}

// countDiscoveryPolls counts runtime discovery calls, which awaitManagedDaemon
// repeats while it waits.
func countDiscoveryPolls(t *testing.T) *int {
	t.Helper()
	polls := new(int)
	lifecycle.GetAnyRunningDaemon = func() (*daemon.RuntimeInfo, error) { *polls++; return nil, os.ErrNotExist }
	return polls
}

func TestEnsureDaemonManagedStartsServiceInsteadOfDetachedDaemon(t *testing.T) {
	starts, units := managedNoRuntime(t, "co.example.roborev")
	lifecycle.StartDaemonService = func(_ context.Context, unit string) error {
		*units = append(*units, unit)
		lifecycle.GetAnyRunningDaemon = func() (*daemon.RuntimeInfo, error) { return &daemon.RuntimeInfo{PID: 7}, nil }
		return nil
	}
	require.NoError(t, lifecycle.EnsureDaemon())
	assert.Zero(t, *starts)
	require.Len(t, *units, 1)
	assert.True(t, strings.HasSuffix((*units)[0], "co.example.roborev"), (*units)[0])
}

func TestEnsureDaemonManagedFailsWhenServiceStaysDown(t *testing.T) {
	starts, units := managedNoRuntime(t, "co.example.roborev")
	lifecycle.ManagedDaemonWait = 10 * time.Second
	synctest.Test(t, func(t *testing.T) {
		require.ErrorIs(t, lifecycle.EnsureDaemon(), lifecycle.ErrManagedDaemonDown)
	})
	assert.Zero(t, *starts)
	assert.Len(t, *units, 1)
}

func TestPauseManagedDaemonDownDoesNotStartService(t *testing.T) {
	// The service starts its daemon unpaused, so queued jobs could start
	// before the pause request reaches it.
	starts, units := managedNoRuntime(t, "co.example.roborev")
	err := setQueuePaused(t.Context(), true)
	require.ErrorIs(t, err, lifecycle.ErrManagedDaemonDown)
	var exitErr *cli.ExitError
	require.ErrorAs(t, err, &exitErr)
	assert.Contains(t, exitErr.Hint, "co.example.roborev")
	assert.Contains(t, exitErr.Hint, "retry roborev pause")
	assert.Empty(t, *units)
	assert.Zero(t, *starts)
}

func TestUnpauseManagedDaemonDownStartsService(t *testing.T) {
	starts, units := managedNoRuntime(t, "co.example.roborev")
	lifecycle.ManagedDaemonWait = 10 * time.Second
	synctest.Test(t, func(t *testing.T) {
		require.ErrorIs(t, setQueuePaused(t.Context(), false), lifecycle.ErrManagedDaemonDown)
	})
	assert.Len(t, *units, 1)
	assert.Zero(t, *starts)
}

func TestEnsureDaemonForHookManagedDoesNotWait(t *testing.T) {
	starts, units := managedNoRuntime(t, "co.example.roborev")
	lifecycle.ManagedDaemonWait = 5 * time.Second // the hook path must not use it
	polls := countDiscoveryPolls(t)
	require.ErrorIs(t, lifecycle.EnsureDaemonForHook(), lifecycle.ErrManagedDaemonDown)
	assert.Equal(t, 2, *polls, "discovery plus one check; waiting would poll again")
	assert.Zero(t, *starts)
	assert.Empty(t, *units, "a commit hook must not run the service manager")
}

func TestPostCommitManagedDaemonDownWarnsAndSucceeds(t *testing.T) {
	starts, _ := managedNoRuntime(t, "")
	lifecycle.ManagedDaemonWait = 5 * time.Second
	repo := newTestGitRepo(t)
	repo.CommitFile("file.txt", "content", "initial")
	polls := countDiscoveryPolls(t)
	_, stderr, err := executePostCommitCmd("--repo", repo.Dir)
	require.NoError(t, err, "post-commit must exit 0 so the commit is unaffected")
	assert.LessOrEqual(t, *polls, 2, "post-commit waited for the managed daemon")
	assert.Contains(t, stderr, "commit not queued for review")
	assert.Contains(t, stderr, "managed externally")
	assert.Zero(t, *starts)
}

func TestListManagedDaemonDownStillFails(t *testing.T) {
	// The push and checkout gates read review state through `roborev list`.
	starts, _ := managedNoRuntime(t, "")
	cmd := listCmd()
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs([]string{"--json"})
	require.ErrorIs(t, cmd.Execute(), lifecycle.ErrManagedDaemonDown)
	assert.Zero(t, *starts)
}

func TestUpdateManagedDaemonSkipsRestart(t *testing.T) {
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	var out bytes.Buffer
	t.Setenv("ROBOREV_NO_AUTOSTART", "")
	assert.False(t, managedUpdateNoRestart(&out, false))
	assert.Empty(t, out.String())

	t.Setenv("ROBOREV_NO_AUTOSTART", "1")
	assert.True(t, managedUpdateNoRestart(&out, false))
	assert.Contains(t, out.String(), "--no-restart")
}

func TestManagedRecoveryOfUnownedDaemonDoesNotStartDetached(t *testing.T) {
	stubServiceRecovery(t)
	t.Setenv("ROBOREV_NO_AUTOSTART", "1")
	cli.LifecycleOut = &bytes.Buffer{}
	oldList, oldDiscover, oldWait := lifecycle.ListAllRuntimes, lifecycle.GetAnyRunningDaemon, lifecycle.ManagedDaemonWait
	t.Cleanup(func() {
		lifecycle.ListAllRuntimes, lifecycle.GetAnyRunningDaemon, lifecycle.ManagedDaemonWait = oldList, oldDiscover, oldWait
	})
	lifecycle.ManagedDaemonWait = 10 * time.Second

	// A stale detached daemon from before the switch to a service manager.
	stray := &daemon.RuntimeInfo{PID: 1234, Version: "v-old", Network: "tcp", Address: "127.0.0.1:1"}
	runtimes := []*daemon.RuntimeInfo{stray}
	lifecycle.ListAllRuntimes = func() ([]*daemon.RuntimeInfo, error) { return runtimes, nil }
	lifecycle.GetAnyRunningDaemonForStart = func(context.Context) (*daemon.RuntimeInfo, error) {
		if len(runtimes) == 0 {
			return nil, os.ErrNotExist
		}
		return runtimes[0], nil
	}
	lifecycle.GetAnyRunningDaemon = func() (*daemon.RuntimeInfo, error) { return nil, os.ErrNotExist }
	lifecycle.FindDaemonService = func(context.Context, int) (*lifecycle.DaemonService, error) { return nil, nil }
	var drained []int
	lifecycle.DrainManagedDaemon = func(info *daemon.RuntimeInfo) error {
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

func TestDaemonStartAdvice(t *testing.T) {
	const escaped = `roborev@my\x2dproject.service`
	for _, tc := range []struct{ name, unit, command, advice string }{
		{"unmanaged", "", "roborev daemon start", "run roborev daemon start"},
		{"server", "", "", "--server"},
		{"managed", "", "", "start the daemon through its service manager"},
		{"plain unit", "example.service", lifecycle.ServiceStartCommand + " " + lifecycle.ServiceUnit("example.service"), ""},
		{"escaped unit", escaped, lifecycle.ServiceStartCommand + " '" + lifecycle.ServiceUnit(escaped) + "'", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			managedNoRuntime(t, tc.unit)
			if tc.name == "unmanaged" {
				t.Setenv("ROBOREV_NO_AUTOSTART", "")
			}
			if tc.name == "server" {
				lifecycle.ServerAddr = "http://127.0.0.1:1"
			}
			command, advice := lifecycle.DaemonStartAdvice()
			assert.Equal(t, tc.command, command)
			if tc.unit != "" {
				assert.Equal(t, "run "+tc.command, advice)
			} else {
				assert.Contains(t, advice, tc.advice)
			}
			if tc.name == "unmanaged" || tc.name == "managed" {
				q := checkDaemon(lifecycle.ErrDaemonNotRunning)
				assert.Equal(t, tc.command, q.FixCommand)
				fix := checkDoctorDaemon(&doctorEnv{pingErr: lifecycle.ErrDaemonNotRunning})[0].Fix
				if command == "" {
					assert.Contains(t, q.Details, advice)
					assert.Equal(t, advice, fix)
				} else {
					assert.Equal(t, command, fix)
				}
			}
		})
	}
	t.Run("refused key", func(t *testing.T) {
		isolateDaemonSelection(t)
		t.Setenv("ROBOREV_NO_AUTOSTART", "")
		lifecycle.ServerAddr = "http://127.0.0.1:7373"
		q := checkDaemon(&url.Error{Op: "Get", URL: lifecycle.ServerAddr + "/api/ping", Err: daemon.ErrDaemonAccessDenied})
		assert.Contains(t, q.Details, "refused the key")
		assert.NotContains(t, q.Details, "/api/ping")
		assert.Equal(t, daemon.LocalAuthKeyHint, q.FixCommand)
	})
}
