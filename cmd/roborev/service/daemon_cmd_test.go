package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/secretref"

	"go.kenn.io/roborev/cmd/roborev/clitest"
	"go.kenn.io/roborev/cmd/roborev/lifecycle"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemonapi"
)

func TestStopDaemonWithRetryRepeatsPreparationFailures(t *testing.T) {
	attempts := 0
	stop := func() error {
		attempts++
		if attempts < 3 {
			return errors.New("temporary database failure")
		}
		return nil
	}

	stopDaemonWithRetry(stop, 0)

	assert.Equal(t, 3, attempts)
}

func TestDaemonRunValidatesHookEnabledAutoDesignHeuristics(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("ROBOREV_DATA_DIR", tmp)

	configPath := filepath.Join(tmp, "config.toml")
	require.NoError(t, os.WriteFile(configPath, []byte(`[auto_design_review]
hook_enabled = true
trigger_paths = ["["]
`), 0o644))

	cmd := daemonRunCmd()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd.SetContext(ctx)
	cmd.SetArgs([]string{
		"--db", filepath.Join(tmp, "reviews.db"),
		"--config", configPath,
		"--addr", "127.0.0.1:0",
	})

	err := cmd.Execute()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid [auto_design_review] config")
	assert.Contains(t, err.Error(), "trigger_paths")
}

func TestDaemonRunHidesWebDevelopmentOrigin(t *testing.T) {
	cmd := daemonRunCmd()
	flag := cmd.Flags().Lookup("web-dev-origin")
	require.NotNil(t, flag)
	assert.True(t, flag.Hidden)
}

func TestDaemonSyncRecoveryHoldFlagsAndValidation(t *testing.T) {
	t.Run("sync-recovery-hold flag is visible on start and run", func(t *testing.T) {
		root := DaemonCmd()
		startCmd, _, err := root.Find([]string{"start"})
		require.NoError(t, err)
		startFlag := startCmd.Flags().Lookup("sync-recovery-hold")
		require.NotNil(t, startFlag)
		assert.False(t, startFlag.Hidden)

		runFlag := daemonRunCmd().Flags().Lookup("sync-recovery-hold")
		require.NotNil(t, runFlag)
		assert.False(t, runFlag.Hidden)
	})

	t.Run("daemon start --sync-recovery-hold refuses when daemon already running", func(t *testing.T) {
		origRunning := daemonRunning
		origEnsure := daemonEnsure
		t.Cleanup(func() {
			daemonRunning = origRunning
			daemonEnsure = origEnsure
		})

		daemonRunning = func() (*daemonapi.RuntimeInfo, error) {
			return &daemonapi.RuntimeInfo{PID: 4242, Address: "127.0.0.1:7373"}, nil
		}
		ensureCalled := false
		daemonEnsure = func() error {
			ensureCalled = true
			return nil
		}

		cmd := DaemonCmd()
		cmd.SetArgs([]string{"start", "--sync-recovery-hold"})
		err := cmd.Execute()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "already running")
		assert.False(t, ensureCalled)
		assert.False(t, lifecycle.PendingStartSyncRecoveryHold)
	})

	t.Run("daemon run --sync-recovery-hold fails before opening SQLite when sync disabled", func(t *testing.T) {
		tmp := t.TempDir()
		t.Setenv("ROBOREV_DATA_DIR", tmp)
		configPath := filepath.Join(tmp, "config.toml")
		require.NoError(t, os.WriteFile(configPath, []byte("[sync]\nenabled = false\n"), 0o600))
		dbPath := filepath.Join(tmp, "reviews.db")

		cmd := daemonRunCmd()
		cmd.SetArgs([]string{
			"--db", dbPath,
			"--config", configPath,
			"--addr", "127.0.0.1:0",
			"--sync-recovery-hold",
		})
		err := cmd.Execute()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "PostgreSQL sync to be enabled")
		_, statErr := os.Stat(dbPath)
		assert.True(t, os.IsNotExist(statErr), "SQLite database must not be created or modified when sync is disabled")
	})

	t.Run("daemon run --sync-recovery-hold fails before opening SQLite when postgres_url is empty", func(t *testing.T) {
		tmp := t.TempDir()
		t.Setenv("ROBOREV_DATA_DIR", tmp)
		configPath := filepath.Join(tmp, "config.toml")
		require.NoError(t, os.WriteFile(configPath, []byte("[sync]\nenabled = true\npostgres_url = \"\"\n"), 0o600))
		dbPath := filepath.Join(tmp, "reviews.db")

		cmd := daemonRunCmd()
		cmd.SetArgs([]string{
			"--db", dbPath,
			"--config", configPath,
			"--addr", "127.0.0.1:0",
			"--sync-recovery-hold",
		})
		err := cmd.Execute()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "postgres_url")
		_, statErr := os.Stat(dbPath)
		assert.True(t, os.IsNotExist(statErr), "SQLite database must not be created or modified when postgres_url is empty")
	})
}

func TestDaemonRunPreparesStartupBeforeTakeover(t *testing.T) {
	writeConfig := func(t *testing.T, dir, body string) string {
		t.Helper()
		path := filepath.Join(dir, "config.toml")
		require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
		return path
	}
	for _, tc := range []struct {
		name      string
		args      func(*testing.T, string) []string
		wantError string
		takeover  bool
	}{
		{
			name: "valid selected config",
			args: func(t *testing.T, dir string) []string {
				configPath := writeConfig(t, dir, "auth_key = \"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef\"\n")
				return []string{"--config", configPath, "--db", filepath.Join(dir, "missing", "nested", "reviews.db"), "--addr", "127.0.0.1:0"}
			},
			takeover: true,
		},
		{
			name: "selected auth key file",
			args: func(t *testing.T, dir string) []string {
				path := filepath.Join(dir, "auth.key")
				require.NoError(t, secretref.WriteFile(path, "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"))
				configPath := writeConfig(t, dir, fmt.Sprintf("auth_key_file = %q\n", path))
				return []string{"--config", configPath, "--addr", "127.0.0.1:0"}
			},
			takeover: true,
		},
		{
			name: "invalid database directory",
			args: func(t *testing.T, dir string) []string {
				configPath := writeConfig(t, dir, "")
				file := filepath.Join(dir, "file")
				require.NoError(t, os.WriteFile(file, nil, 0o600))
				return []string{"--config", configPath, "--addr", "127.0.0.1:0", "--db", filepath.Join(file, "reviews.db")}
			},
			wantError: "check database path",
		},

		{
			name: "invalid trigger paths",
			args: func(t *testing.T, dir string) []string {
				configPath := writeConfig(t, dir, "[auto_design_review]\nhook_enabled = true\ntrigger_paths = [\"[\"]\n")
				return []string{"--config", configPath, "--addr", "127.0.0.1:0"}
			},
			wantError: "trigger_paths",
		},
		{
			name: "invalid post-commit quiet period",
			args: func(t *testing.T, dir string) []string {
				configPath := writeConfig(t, dir, "post_commit_quiet_period = \"-1s\"\n")
				return []string{"--config", configPath, "--addr", "127.0.0.1:0"}
			},
			wantError: "post_commit_quiet_period",
		},
		{
			name: "missing TCP client certificate",
			args: func(t *testing.T, dir string) []string {
				configPath := writeConfig(t, dir, fmt.Sprintf("[daemon_tls]\nca_file = %q\nclient_cert_file = %q\nclient_key_file = %q\n",
					filepath.Join(dir, "ca.pem"), filepath.Join(dir, "client.pem"), filepath.Join(dir, "client-key.pem")))
				return []string{"--config", configPath, "--addr", "127.0.0.1:0"}
			},
			wantError: "load daemon_tls client certificate",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clitest.StubServiceRecovery(t)
			dir := t.TempDir()
			t.Setenv("ROBOREV_DATA_DIR", dir)

			oldList := lifecycle.ListAllRuntimes
			t.Cleanup(func() { lifecycle.ListAllRuntimes = oldList })
			lifecycle.ListAllRuntimes = func() ([]*daemonapi.RuntimeInfo, error) {
				return []*daemonapi.RuntimeInfo{{PID: os.Getppid()}}, nil
			}
			lifecycle.FindDaemonService = func(_ context.Context, pid int) (*lifecycle.DaemonService, error) {
				if pid == os.Getpid() {
					return clitest.OwnedDaemonService(t), nil
				}
				return nil, nil
			}
			oldKill := killDaemonWithAuth
			t.Cleanup(func() { killDaemonWithAuth = oldKill })
			stopped := false
			stop := errors.New("stop called")
			killDaemonWithAuth = func(info *daemonapi.RuntimeInfo, auth config.ClientAuth) error {
				stopped = true
				assert.Equal(t, os.Getppid(), info.PID)
				assert.Equal(t, config.ClientAuth{Key: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"}, auth)
				return stop
			}

			cmd := daemonRunCmd()
			cmd.SetArgs(tc.args(t, dir))
			err := cmd.Execute()
			require.Error(t, err)
			if tc.takeover {
				require.ErrorIs(t, err, stop)
				assert.True(t, stopped)
			} else {
				assert.Contains(t, err.Error(), tc.wantError)
				assert.False(t, stopped, "startup preparation must finish before takeover")
			}
		})
	}
}

func TestDaemonStartAndRestartShowWebUIURL(t *testing.T) {
	for _, tc := range []struct {
		name, command string
		info          *daemonapi.RuntimeInfo
		err           error
		want          string
	}{
		{"start", "start", &daemonapi.RuntimeInfo{WebOrigin: "http://127.0.0.1:7374"}, nil, "Daemon started\nWeb UI: http://127.0.0.1:7374\n"},
		{"restart public", "restart", &daemonapi.RuntimeInfo{WebOrigin: "https://reviews.example.com"}, nil, "Daemon restarted\nWeb UI: https://reviews.example.com\n"},
		{"restart prefixed", "restart", &daemonapi.RuntimeInfo{WebOrigin: "https://reviews.example.com", WebBasePath: "/roborev-ci"}, nil, "Daemon restarted\nWeb UI: https://reviews.example.com/roborev-ci/\n"},
		{"restart browser disabled", "restart", nil, errors.New("browser metadata unavailable"), "Daemon restarted\nWeb UI: unavailable\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.command == "restart" {
				stubDaemonRestartOutput(t)
			}
			withDaemonCommandDependencies(t,
				func() error { return nil },
				func() error { return nil },
				func() (*daemonapi.RuntimeInfo, error) { return tc.info, tc.err },
			)

			output := clitest.CaptureStdout(t, func() {
				cmd := DaemonCmd()
				cmd.SetArgs([]string{tc.command})
				require.NoError(t, cmd.Execute())
			})

			assert.Equal(t, tc.want, output)
		})
	}
}

func TestDaemonRestartExplainsWebDisabledReason(t *testing.T) {
	stubDaemonRestartOutput(t)
	cases := []struct {
		reason  string
		display string
	}{
		{
			reason:  daemonapi.WebDisabledReasonMissingAssets,
			display: "disabled (this build has no embedded web assets; reinstall from an official release)",
		},
		{
			reason:  daemonapi.WebDisabledReasonConfig,
			display: "disabled ([web] enabled = false)",
		},
	}
	for _, testCase := range cases {
		withDaemonCommandDependencies(t,
			func() error { return nil },
			func() error { return nil },
			func() (*daemonapi.RuntimeInfo, error) {
				return &daemonapi.RuntimeInfo{WebDisabledReason: testCase.reason}, nil
			},
		)

		output := clitest.CaptureStdout(t, func() {
			cmd := DaemonCmd()
			cmd.SetArgs([]string{"restart"})
			require.NoError(t, cmd.Execute())
		})

		assert.Equal(t, "Daemon restarted\nWeb UI: "+testCase.display+"\n", output)
	}
}

func stubDaemonRestartOutput(t *testing.T) {
	t.Helper()
	clitest.StubServiceRecovery(t)
	lifecycle.RestartThroughService = false
}

func withDaemonCommandDependencies(
	t *testing.T,
	ensure func() error,
	stop func() error,
	discover func() (*daemonapi.RuntimeInfo, error),
) {
	t.Helper()
	originalEnsure := daemonEnsure
	originalStop := daemonStop
	originalDiscover := daemonDiscover
	daemonEnsure = ensure
	daemonStop = stop
	daemonDiscover = discover
	t.Cleanup(func() {
		daemonEnsure = originalEnsure
		daemonStop = originalStop
		daemonDiscover = originalDiscover
	})
}

func TestDaemonRestartThroughLaunchdJob(t *testing.T) {
	for _, tc := range []struct {
		name             string
		unmanaged, stale bool
	}{
		{name: "owned"},
		{name: "stale", stale: true},
		{name: "unmanaged", unmanaged: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clitest.StubServiceRecovery(t)
			lifecycle.RestartThroughService = true
			lifecycle.ServiceRestartCommand = "launchctl kickstart -k"
			owner := clitest.OwnedDaemonService(t)
			runtimeInfo := &daemonapi.RuntimeInfo{PID: os.Getpid()}
			if tc.stale {
				runtimeInfo.PID = 1 << 30
			}
			oldList := lifecycle.ListAllRuntimes
			t.Cleanup(func() { lifecycle.ListAllRuntimes = oldList })
			lifecycle.ListAllRuntimes = func() ([]*daemonapi.RuntimeInfo, error) { return []*daemonapi.RuntimeInfo{runtimeInfo}, nil }
			lifecycle.FindDaemonService = func(_ context.Context, pid int) (*lifecycle.DaemonService, error) {
				assert.Equal(t, os.Getpid(), pid)
				if tc.unmanaged {
					return nil, nil
				}
				return owner, nil
			}
			var calls []string
			lifecycle.DrainManagedDaemon = func(info *daemonapi.RuntimeInfo) error {
				assert.Same(t, runtimeInfo, info)
				clitest.AssertRecoveryLock(t, tc.unmanaged || tc.stale)
				calls = append(calls, "drain")
				return nil
			}
			lifecycle.StartDaemonService = func(_ context.Context, unit string) error {
				assert.Equal(t, owner.Unit, unit)
				clitest.AssertRecoveryLock(t, false)
				calls = append(calls, "kickstart")
				return nil
			}
			lifecycle.ServiceMainPID = func(_ context.Context, unit string) (int, error) {
				assert.Equal(t, owner.Unit, unit)
				return 200, nil
			}
			lifecycle.GetAnyRunningDaemonForStart = func(context.Context) (*daemonapi.RuntimeInfo, error) { return &daemonapi.RuntimeInfo{PID: 200}, nil }
			withDaemonCommandDependencies(t,
				func() error { calls = append(calls, "ensure"); return nil },
				func() error {
					clitest.AssertRecoveryLock(t, tc.unmanaged || tc.stale)
					calls = append(calls, "stop")
					return nil
				},
				func() (*daemonapi.RuntimeInfo, error) { return nil, os.ErrNotExist },
			)
			var commandErr error
			output := clitest.CaptureStdout(t, func() {
				cmd := DaemonCmd()
				cmd.SetArgs([]string{"restart"})
				commandErr = cmd.ExecuteContext(t.Context())
			})
			clitest.AssertRecoveryLock(t, true)
			require.NoError(t, commandErr)
			assert.Contains(t, output, "Daemon restarted")
			if tc.unmanaged || tc.stale {
				assert.Equal(t, []string{"drain", "ensure"}, calls)
			} else {
				assert.Equal(t, []string{"drain", "kickstart"}, calls)
			}
		})
	}
}

func TestDaemonRestartChecksEveryRuntime(t *testing.T) {
	secondPID := controlledDaemonPID(t)
	for _, tc := range []struct {
		name, secondKind, wantError string
		single, firstUnmanaged      bool
	}{
		{name: "wrapper", single: true, secondKind: "wrapper", wantError: "child process"},
		{name: "foreign", single: true, secondKind: "foreign", wantError: "another installation"},
		{name: "unreadable", single: true, secondKind: "unreadable", wantError: "job unreadable"},
		{name: "vanished", single: true, secondKind: "vanished", wantError: "daemon exited during restart; run it again"},
		{name: "second wrapper", secondKind: "wrapper", wantError: "child process"},
		{name: "second foreign", secondKind: "foreign", wantError: "another installation"},
		{name: "second unreadable", secondKind: "unreadable", wantError: "job unreadable"},
		{name: "two owners", secondKind: "owned", wantError: "2 live daemons"},
		{name: "owned then unmanaged", secondKind: "unmanaged", wantError: "2 live daemons"},
		{name: "unmanaged then owned", firstUnmanaged: true, secondKind: "owned", wantError: "2 live daemons"},
		{name: "two unmanaged", firstUnmanaged: true, secondKind: "unmanaged"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clitest.StubServiceRecovery(t)
			lifecycle.RestartThroughService = true
			lifecycle.ServiceRestartCommand = "launchctl kickstart -k"
			// Simulate launchd, which owns every process of a job.
			lifecycle.ServiceDescription = "launchd job"
			lifecycle.UnitRunsRoborev = func(string) bool { return true }
			first := clitest.OwnedDaemonService(t)
			second := *first
			second.MainPID = secondPID
			if tc.single {
				second.MainPID = os.Getpid()
			} else {
				second.Unit = "gui/501/com.example.second"
			}
			runtimes := []*daemonapi.RuntimeInfo{{PID: second.MainPID}}
			if !tc.single {
				runtimes = append([]*daemonapi.RuntimeInfo{{PID: first.MainPID}}, runtimes...)
			}
			switch tc.secondKind {
			case "wrapper":
				if tc.single {
					second.MainPID = secondPID
				} else {
					second.MainPID = first.MainPID
				}
			case "foreign":
				second.Executable = filepath.Join(t.TempDir(), "roborev")
				require.NoError(t, os.WriteFile(second.Executable, nil, 0o600))
			}
			oldList := lifecycle.ListAllRuntimes
			t.Cleanup(func() { lifecycle.ListAllRuntimes = oldList })
			lifecycle.ListAllRuntimes = func() ([]*daemonapi.RuntimeInfo, error) { return runtimes, nil }
			lifecycle.FindDaemonService = func(_ context.Context, pid int) (*lifecycle.DaemonService, error) {
				if !tc.single && pid == first.MainPID {
					if tc.firstUnmanaged {
						return nil, nil
					}
					return first, nil
				}
				assert.Equal(t, runtimes[len(runtimes)-1].PID, pid)
				switch tc.secondKind {
				case "unreadable":
					return nil, errors.New("job unreadable")
				case "vanished":
					return nil, os.ErrNotExist
				case "unmanaged":
					return nil, nil
				default:
					return &second, nil
				}
			}
			// Keep accidental restarts observable without waiting for a real daemon.
			lifecycle.GetAnyRunningDaemonForStart = func(context.Context) (*daemonapi.RuntimeInfo, error) { return &daemonapi.RuntimeInfo{PID: 200}, nil }
			lifecycle.ServiceMainPID = func(context.Context, string) (int, error) { return 200, nil }
			var stopped []*daemonapi.RuntimeInfo
			var calls []string
			lifecycle.DrainManagedDaemon = func(info *daemonapi.RuntimeInfo) error {
				stopped = append(stopped, info)
				calls = append(calls, "drain")
				return nil
			}
			lifecycle.StartDaemonService = func(context.Context, string) error { calls = append(calls, "job start"); return nil }
			withDaemonCommandDependencies(t,
				func() error {
					assert.Equal(t, runtimes, stopped)
					calls = append(calls, "ensure")
					return nil
				},
				func() error { calls = append(calls, "detached stop"); return nil },
				func() (*daemonapi.RuntimeInfo, error) { return nil, os.ErrNotExist },
			)
			cmd := DaemonCmd()
			cmd.SetArgs([]string{"restart"})
			err := cmd.ExecuteContext(t.Context())
			if tc.wantError != "" {
				require.ErrorContains(t, err, tc.wantError)
				assert.Empty(t, stopped)
				assert.Empty(t, calls)
				if tc.secondKind == "wrapper" || tc.secondKind == "foreign" {
					assert.Equal(t, 1, strings.Count(err.Error(), "run launchctl kickstart -k "+second.Unit))
				}
				if tc.wantError == "2 live daemons" {
					require.ErrorContains(t, err, "stop the others or restart through each launchd job")
				}
			} else {
				require.NoError(t, err)
				assert.Equal(t, runtimes, stopped)
				assert.Equal(t, []string{"drain", "drain", "ensure"}, calls)
			}
			clitest.AssertRecoveryLock(t, true)
		})
	}
}

// controlledDaemonPID keeps a child alive until cleanup closes its input.
func controlledDaemonPID(t *testing.T) int {
	t.Helper()
	// Git is already required by this package and reads stdin until EOF.
	// Cleanup closes stdin and waits after the test context is canceled.
	cmd := exec.CommandContext(context.WithoutCancel(t.Context()), "git", "hash-object", "--stdin")
	input, err := cmd.StdinPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		assert.NoError(t, input.Close())
		assert.NoError(t, cmd.Wait())
	})
	return cmd.Process.Pid
}

func TestDaemonRestartOnlyStopsValidatedRuntimes(t *testing.T) {
	clitest.StubServiceRecovery(t)
	lifecycle.RestartThroughService = true
	owner := clitest.OwnedDaemonService(t)
	validated := &daemonapi.RuntimeInfo{PID: os.Getpid()}
	late := &daemonapi.RuntimeInfo{PID: controlledDaemonPID(t)}
	oldList := lifecycle.ListAllRuntimes
	t.Cleanup(func() { lifecycle.ListAllRuntimes = oldList })
	listCalls := 0
	lifecycle.ListAllRuntimes = func() ([]*daemonapi.RuntimeInfo, error) {
		listCalls++
		if listCalls == 1 {
			return []*daemonapi.RuntimeInfo{validated}, nil
		}
		return []*daemonapi.RuntimeInfo{late}, nil
	}
	lifecycle.FindDaemonService = func(_ context.Context, pid int) (*lifecycle.DaemonService, error) {
		assert.Equal(t, validated.PID, pid)
		return owner, nil
	}
	var stopped []*daemonapi.RuntimeInfo
	lifecycle.DrainManagedDaemon = func(info *daemonapi.RuntimeInfo) error {
		stopped = append(stopped, info)
		return nil
	}
	lifecycle.StartDaemonService = func(context.Context, string) error { return nil }
	lifecycle.ServiceMainPID = func(context.Context, string) (int, error) { return 200, nil }
	lifecycle.GetAnyRunningDaemonForStart = func(context.Context) (*daemonapi.RuntimeInfo, error) { return &daemonapi.RuntimeInfo{PID: 200}, nil }
	withDaemonCommandDependencies(t,
		func() error { return errors.New("unexpected detached start") },
		func() error {
			return lifecycle.StopDaemonRuntimes(lifecycle.ListAllRuntimes, lifecycle.DrainManagedDaemon, os.Stderr)
		},
		func() (*daemonapi.RuntimeInfo, error) { return nil, os.ErrNotExist },
	)
	cmd := DaemonCmd()
	cmd.SetArgs([]string{"restart"})
	require.NoError(t, cmd.ExecuteContext(t.Context()))
	assert.Equal(t, []*daemonapi.RuntimeInfo{validated}, stopped)
	assert.Equal(t, 1, listCalls)
	clitest.AssertRecoveryLock(t, true)
}

func TestDaemonRestartRunningPolicy(t *testing.T) {
	t.Run("arguments", func(t *testing.T) {
		stubDaemonRestartOutput(t)
		withDaemonCommandDependencies(t, func() error { return nil }, func() error { return nil }, func() (*daemonapi.RuntimeInfo, error) { return nil, os.ErrNotExist })
		cmd := DaemonCmd()
		cmd.SetArgs([]string{"restart", "--running=invalid"})
		require.Error(t, cmd.ExecuteContext(t.Context()))
	})
	for _, service := range []bool{false, true} {
		t.Run(fmt.Sprintf("service=%t", service), func(t *testing.T) {
			stubDaemonRestartOutput(t)
			lifecycle.RestartThroughService = service
			info := &daemonapi.RuntimeInfo{PID: os.Getpid()}
			oldList, oldInterrupt := lifecycle.ListAllRuntimes, interruptDaemon
			t.Cleanup(func() { lifecycle.ListAllRuntimes, interruptDaemon = oldList, oldInterrupt })
			interruptCalls, stopCalls := 0, 0
			lifecycle.ListAllRuntimes = func() ([]*daemonapi.RuntimeInfo, error) { return []*daemonapi.RuntimeInfo{info}, nil }
			interruptDaemon = func(got *daemonapi.RuntimeInfo) error { assert.Same(t, info, got); interruptCalls++; return nil }
			if service {
				owner := clitest.OwnedDaemonService(t)
				lifecycle.FindDaemonService = func(context.Context, int) (*lifecycle.DaemonService, error) { return owner, nil }
				lifecycle.StartDaemonService = func(context.Context, string) error { return nil }
				lifecycle.ServiceMainPID = func(context.Context, string) (int, error) { return 200, nil }
				lifecycle.GetAnyRunningDaemonForStart = func(context.Context) (*daemonapi.RuntimeInfo, error) { return &daemonapi.RuntimeInfo{PID: 200}, nil }
			}
			withDaemonCommandDependencies(t, func() error { return nil }, func() error { stopCalls++; return nil }, func() (*daemonapi.RuntimeInfo, error) { return nil, os.ErrNotExist })
			cmd := DaemonCmd()
			cmd.SetArgs([]string{"restart", "--running=interrupt"})
			require.NoError(t, cmd.ExecuteContext(t.Context()))
			assert.Equal(t, 1, interruptCalls)
			assert.Zero(t, stopCalls)
		})
	}
}
