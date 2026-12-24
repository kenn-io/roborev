package main

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/cmd/roborev/cli"
	"go.kenn.io/roborev/cmd/roborev/clitest"
	"go.kenn.io/roborev/cmd/roborev/lifecycle"
	"go.kenn.io/roborev/internal/daemon"
	"go.kenn.io/roborev/internal/version"
)

func TestRecoverDaemonServiceRecovery(t *testing.T) {
	probeErr := errors.New("probe failed")
	for _, tc := range []struct {
		outcome          string
		probeErr         error
		wantError        string
		stops, starts    int
		queueCommand     bool
		paused           bool
		failPause        bool
		pauseNotFound    bool
		failDiscovery    bool
		recheckCurrent   bool
		skipVersionCheck bool
		reprobeFails     bool
	}{
		{outcome: "replacement current"},
		{outcome: "skip version check", skipVersionCheck: true},
		{outcome: "live current after probe failure", probeErr: probeErr, recheckCurrent: true},
		{outcome: "pause write failure", queueCommand: true, paused: true, failPause: true, wantError: "pause queue before shutdown"},
		{outcome: "pause unsupported by old daemon", queueCommand: true, paused: true, pauseNotFound: true, wantError: "daemon lacks queue-pause support; recovery stopped before shutdown; wait for active reviews to finish, then run systemctl --user restart fixture.service and retry roborev pause"},
		{outcome: "failed version probe", queueCommand: true, paused: true, probeErr: probeErr, reprobeFails: true, wantError: "daemon is unresponsive: repeat probe failed; run systemctl --user restart fixture.service"},
		{outcome: "failed rediscovery", queueCommand: true, paused: true, failDiscovery: true, stops: 1, starts: 1},
		{outcome: "unpause", queueCommand: true, stops: 1, starts: 1},
		{outcome: "child responsive"},
		{outcome: "child failed", probeErr: probeErr, wantError: "service child requires attention: probe failed; run systemctl --user restart roborev.service"},
		{outcome: "replacement outdated", stops: 1, starts: 1},
		{outcome: "vanished owned", starts: 1},
		{outcome: "failed", probeErr: probeErr, wantError: "daemon is unresponsive: probe failed; run systemctl --user restart fixture.service"},
		{outcome: "foreign responsive"},
		{outcome: "foreign failed", probeErr: probeErr, wantError: "requires attention: probe failed; run systemctl --user restart fixture.service"},
		{outcome: "remain after exit"},
		{outcome: "transient"},
		{outcome: "forking"},
		{outcome: "forking failed", probeErr: probeErr, wantError: "unsupported service Type=forking; run systemctl --user restart fixture.service"},
		{outcome: "uncertain"},
		{outcome: "unreadable"},
		{outcome: "uncertain failed", probeErr: probeErr, wantError: "properties unavailable"},
		{outcome: "start failure", wantError: "start rejected", stops: 1, starts: 1},
		{outcome: "drain failure", wantError: "drain rejected", stops: 1},
		{outcome: "wrong PID", wantError: "replacement is outside service", stops: 1, starts: 1},
		{outcome: "readiness failure", wantError: "replacement readiness", stops: 1, starts: 1},
	} {
		t.Run(tc.outcome, func(t *testing.T) {
			clitest.StubServiceRecovery(t)
			var progress bytes.Buffer
			cli.LifecycleOut, cli.Verbose = &progress, false
			original := &daemon.RuntimeInfo{PID: os.Getpid(), Version: version.Version, Network: "tcp", Address: "127.0.0.1:1"}
			if tc.skipVersionCheck {
				t.Setenv("ROBOREV_SKIP_VERSION_CHECK", "1")
				original.Version = "v-old"
			}
			var events []string
			if tc.queueCommand {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					events = append(events, r.URL.Path)
					if tc.pauseNotFound {
						http.NotFound(w, r)
						return
					}
					if tc.failPause {
						http.Error(w, "queue unavailable", http.StatusInternalServerError)
						return
					}
					_, _ = w.Write([]byte(`{"queue_paused":true}`))
				}))
				t.Cleanup(server.Close)
				original.Address = strings.TrimPrefix(server.URL, "http://")
				original.Version = "v-old"
				lifecycle.PendingStartPause = &tc.paused
			}
			oldProbe := lifecycle.ProbeDaemonForEnsure
			t.Cleanup(func() { lifecycle.ProbeDaemonForEnsure = oldProbe })
			lifecycle.ProbeDaemonForEnsure = func(ep daemon.DaemonEndpoint, _ time.Duration) (*daemon.PingInfo, error) {
				assert.Equal(t, original.Endpoint(), ep)
				if tc.reprobeFails {
					return nil, errors.New("repeat probe failed")
				}
				liveVersion := "v-old"
				if tc.recheckCurrent {
					liveVersion = version.Version
				}
				return &daemon.PingInfo{Version: liveVersion}, nil
			}
			current := original
			if strings.HasPrefix(tc.outcome, "replacement") {
				current = &daemon.RuntimeInfo{PID: 5678, Version: "v-old", Network: "tcp", Address: "127.0.0.1:1"}
				if tc.outcome == "replacement current" {
					current.Version = version.Version
				}
			}
			selectedPID := current.PID
			executable := "/proc/self/exe"
			if strings.HasPrefix(tc.outcome, "foreign") {
				executable = filepath.Join(t.TempDir(), "roborev")
				require.NoError(t, os.WriteFile(executable, []byte("another installation"), 0o700))
			} else if tc.outcome == "unreadable" {
				executable = filepath.Join(t.TempDir(), "missing")
			}
			owner := func(pid int) *lifecycle.DaemonService {
				service := &lifecycle.DaemonService{Unit: "fixture.service", Executable: executable, MainPID: pid, ServiceType: "notify"}
				if strings.HasPrefix(tc.outcome, "child") {
					service.Unit = "roborev.service"
				}
				switch tc.outcome {
				case "remain after exit":
					service.RemainAfterExit = true
				case "transient":
					service.Transient = true
				case "forking", "forking failed":
					service.ServiceType = "forking"
				}
				if strings.HasPrefix(tc.outcome, "child") {
					service.MainPID = 9999
				}
				return service
			}
			started := false
			lookups := 0
			lifecycle.FindDaemonService = func(_ context.Context, pid int) (*lifecycle.DaemonService, error) {
				lookups++
				if lookups == 1 {
					assert.Equal(t, original.PID, pid)
					return owner(pid), nil
				}
				assert.Equal(t, current.PID, pid, "ownership must use the daemon discovered under the lock")
				switch {
				case tc.outcome == "replacement current":
					return nil, errors.New("user manager unavailable")
				case tc.outcome == "vanished owned":
					return nil, os.ErrNotExist
				case strings.HasPrefix(tc.outcome, "uncertain"):
					return nil, &lifecycle.ManagedRecoveryError{Unit: "fixture.service", Cause: errors.New("properties unavailable")}
				}
				return owner(pid), nil
			}
			lifecycle.GetAnyRunningDaemonForStart = func(context.Context) (*daemon.RuntimeInfo, error) {
				if !started && (tc.probeErr != nil && !tc.queueCommand && !tc.recheckCurrent || tc.failDiscovery || tc.outcome == "vanished owned") || started && tc.outcome == "readiness failure" {
					return nil, os.ErrNotExist
				}
				return current, nil
			}
			lifecycle.ServiceMainPID = func(_ context.Context, unit string) (int, error) {
				assert.Equal(t, "fixture.service", unit)
				if tc.outcome == "wrong PID" {
					return 9999, nil
				}
				return current.PID, nil
			}
			stops, starts, detached := 0, 0, 0
			lifecycle.StartDaemonForEnsure = func() error { detached++; return nil }
			lifecycle.DrainManagedDaemon = func(info *daemon.RuntimeInfo) error {
				stops++
				if tc.queueCommand {
					events = append(events, "drain")
				}
				assert.Equal(t, selectedPID, info.PID)
				if tc.outcome == "drain failure" {
					return errors.New("drain rejected")
				}
				return nil
			}
			lifecycle.StartDaemonService = func(_ context.Context, unit string) error {
				assert.Equal(t, "fixture.service", unit)
				starts++
				started = true
				current = &daemon.RuntimeInfo{PID: 9012, Version: version.Version, Network: "tcp", Address: "127.0.0.1:1"}
				if tc.outcome == "start failure" {
					return errors.New("start rejected")
				}
				return nil
			}
			var err error
			if tc.outcome == "readiness failure" || tc.outcome == "wrong PID" {
				// Readiness polls until its startup budget expires.
				synctest.Test(t, func(*testing.T) { err = lifecycle.RecoverDaemon(original, tc.probeErr, false) })
			} else {
				err = lifecycle.RecoverDaemon(original, tc.probeErr, false)
			}
			if tc.wantError == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.wantError)
				var managed *lifecycle.ManagedRecoveryError
				require.ErrorAs(t, err, &managed)
			}
			if tc.outcome == "readiness failure" {
				require.ErrorIs(t, err, context.DeadlineExceeded)
				require.ErrorIs(t, err, os.ErrNotExist)
			}
			if tc.queueCommand {
				var want []string
				if tc.paused && !tc.reprobeFails {
					want = append(want, "/api/queue/pause")
				}
				if tc.stops != 0 {
					want = append(want, "drain")
				}
				assert.Equal(t, want, events)
			}
			assert.Equal(t, tc.stops, stops)
			assert.Equal(t, tc.starts, starts)
			if tc.pauseNotFound {
				oldRestart := lifecycle.ServiceRestartCommand
				t.Cleanup(func() { lifecycle.ServiceRestartCommand = oldRestart })
				lifecycle.ServiceRestartCommand = "launchctl kickstart -k"
				require.ErrorContains(t, lifecycle.PauseServiceBeforeRecovery(t.Context(), original, "gui/501/com.example.daemon"), "run launchctl kickstart -k gui/501/com.example.daemon and retry roborev pause")
			}
			if reason := map[string]string{
				"uncertain":          "properties unavailable",
				"unreadable":         "cannot confirm executable",
				"foreign responsive": "uses another installation",
				"child responsive":   "runs the daemon as a child process",
				"remain after exit":  "RemainAfterExit=yes",
				"transient":          "transient units",
				"forking":            "unsupported service Type=forking",
			}[tc.outcome]; reason != "" {
				assert.Contains(t, progress.String(), "Daemon recovery skipped;")
				assert.Contains(t, progress.String(), reason)
			}
			if tc.outcome == "replacement current" {
				assert.Empty(t, progress.String(), "a current replacement needs no ownership lookup or skip notice")
			}
			if tc.outcome == "remain after exit" || tc.outcome == "transient" || tc.outcome == "forking" {
				assert.Contains(t, progress.String(), "systemctl --user restart fixture.service")
			}
			assert.Zero(t, detached)
			clitest.AssertRecoveryLock(t, true)
		})
	}
}

func TestRecoverDaemonLeavesUnrelatedWrapperChildUnmanaged(t *testing.T) {
	probeErr := errors.New("probe failed")
	for _, tc := range []struct {
		name, unit string
		probeErr   error
	}{
		{name: "responsive outdated", unit: "foot-server.service"},
		{name: "unresponsive", unit: "foot-server.service", probeErr: probeErr},
		{name: "custom-named roborev unit", unit: "roborev-work.service"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clitest.StubServiceRecovery(t)
			var progress bytes.Buffer
			cli.LifecycleOut, cli.Verbose = &progress, false
			original := &daemon.RuntimeInfo{PID: 1234, Version: "v-old", Network: "tcp", Address: "127.0.0.1:1"}
			oldList := lifecycle.ListAllRuntimes
			t.Cleanup(func() { lifecycle.ListAllRuntimes = oldList })
			lifecycle.ListAllRuntimes = func() ([]*daemon.RuntimeInfo, error) { return []*daemon.RuntimeInfo{original}, nil }
			oldProbe := lifecycle.ProbeDaemonForEnsure
			t.Cleanup(func() { lifecycle.ProbeDaemonForEnsure = oldProbe })
			lifecycle.ProbeDaemonForEnsure = func(daemon.DaemonEndpoint, time.Duration) (*daemon.PingInfo, error) {
				return &daemon.PingInfo{Version: "v-old"}, nil
			}
			lifecycle.GetAnyRunningDaemonForStart = func(context.Context) (*daemon.RuntimeInfo, error) {
				if tc.probeErr != nil {
					return nil, os.ErrNotExist
				}
				return original, nil
			}
			lifecycle.FindDaemonService = func(_ context.Context, pid int) (*lifecycle.DaemonService, error) {
				assert.Equal(t, original.PID, pid)
				return &lifecycle.DaemonService{Unit: tc.unit, MainPID: 9999, Executable: "/proc/self/exe", ServiceType: "notify"}, nil
			}
			var drained []int
			lifecycle.DrainManagedDaemon = func(info *daemon.RuntimeInfo) error {
				drained = append(drained, info.PID)
				return nil
			}
			detached := 0
			lifecycle.StartDaemonForEnsure = func() error { detached++; return nil }
			serviceStarts := 0
			lifecycle.StartDaemonService = func(context.Context, string) error { serviceStarts++; return nil }
			require.NoError(t, lifecycle.RecoverDaemon(original, tc.probeErr, false))
			assert.Equal(t, []int{original.PID}, drained)
			assert.Equal(t, 1, detached)
			assert.Zero(t, serviceStarts)
			assert.NotContains(t, progress.String(), "Daemon recovery skipped")
			assert.NotContains(t, progress.String(), "systemctl --user restart")
		})
	}
}

func TestRecoverDaemonWaitsForVanishedOwner(t *testing.T) {
	for _, tc := range []struct {
		name                                                   string
		replacementAppears, managerUnavailable, outsideService bool
	}{
		{name: "replacement appears", replacementAppears: true},
		{name: "replacement absent"},
		{name: "manager unavailable", managerUnavailable: true},
		{name: "outside service at discovery", outsideService: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				clitest.StubServiceRecovery(t)
				oldRun := lifecycle.RunSystemctl
				t.Cleanup(func() { lifecycle.RunSystemctl = oldRun })
				lifecycle.RunSystemctl = func(_ context.Context, args ...string) ([]byte, error) {
					assert.Equal(t, []string{"show", "--property=Version"}, args)
					if tc.managerUnavailable {
						return nil, errors.New("user manager unavailable")
					}
					return nil, nil
				}
				original := &daemon.RuntimeInfo{PID: 1234, Version: "v-old", Network: "tcp", Address: "127.0.0.1:1"}
				started := time.Now()
				lifecycle.FindDaemonService = func(_ context.Context, pid int) (*lifecycle.DaemonService, error) {
					if pid == original.PID {
						return nil, &lifecycle.ManagedRecoveryError{Unit: "unknown", Cause: os.ErrNotExist}
					}
					assert.Equal(t, 5678, pid)
					return &lifecycle.DaemonService{Unit: "fixture.service", MainPID: pid, Executable: "/proc/self/exe", ServiceType: "notify"}, nil
				}
				lifecycle.GetAnyRunningDaemonForStart = func(context.Context) (*daemon.RuntimeInfo, error) {
					// Model the user manager's RestartSec gap after the old PID exits.
					if !tc.replacementAppears || time.Since(started) < time.Second {
						return nil, os.ErrNotExist
					}
					return &daemon.RuntimeInfo{PID: 5678, Version: version.Version, Network: "tcp", Address: "127.0.0.1:1"}, nil
				}
				detached, starts, drains := 0, 0, 0
				lifecycle.StartDaemonForEnsure = func() error { detached++; return nil }
				lifecycle.StartDaemonService = func(context.Context, string) error { starts++; return nil }
				lifecycle.DrainManagedDaemon = func(*daemon.RuntimeInfo) error { drains++; return nil }
				err := lifecycle.RecoverDaemon(original, os.ErrNotExist, tc.outsideService)
				if tc.managerUnavailable || tc.outsideService {
					require.NoError(t, err)
					assert.Equal(t, 1, detached, "request ordinary startup for a daemon no user service could restart")
					assert.Less(t, time.Since(started), lifecycle.DaemonStartTimeout)
				} else if tc.replacementAppears {
					require.NoError(t, err)
					assert.GreaterOrEqual(t, time.Since(started), time.Second)
				} else {
					require.ErrorContains(t, err, "ownership uncertain")
					require.ErrorIs(t, err, context.DeadlineExceeded)
				}
				if !tc.managerUnavailable && !tc.outsideService {
					assert.Zero(t, detached)
				}
				assert.Zero(t, starts)
				assert.Zero(t, drains)
			})
		})
	}
}

func TestManagedRecoveryBlocksCompetingColdStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		clitest.StubServiceRecovery(t)
		var progress bytes.Buffer
		cli.LifecycleOut, cli.Verbose = &progress, false
		old := &daemon.RuntimeInfo{PID: os.Getpid(), Version: "v-old", Network: "tcp", Address: "127.0.0.1:1"}
		var current atomic.Pointer[daemon.RuntimeInfo]
		current.Store(old)
		drained, resume := make(chan struct{}), make(chan struct{})
		finishDrain := make(chan struct{})
		lifecycle.FindDaemonService = func(_ context.Context, pid int) (*lifecycle.DaemonService, error) {
			return &lifecycle.DaemonService{Unit: "fixture.service", Executable: "/proc/self/exe", MainPID: pid, ServiceType: "notify"}, nil
		}
		lifecycle.GetAnyRunningDaemonForStart = func(context.Context) (*daemon.RuntimeInfo, error) {
			if current.Load() == nil {
				return nil, os.ErrNotExist
			}
			return current.Load(), nil
		}
		lifecycle.ServiceMainPID = func(context.Context, string) (int, error) { return current.Load().PID, nil }
		drains := 0
		lifecycle.DrainManagedDaemon = func(*daemon.RuntimeInfo) error {
			drains++
			current.Store(nil)
			close(drained)
			<-finishDrain
			time.Sleep(lifecycle.DaemonStartTimeout + time.Minute)
			return nil
		}
		lifecycle.StartDaemonService = func(ctx context.Context, _ string) error {
			assert.NoError(t, ctx.Err(), "startup gets a fresh budget after draining") //nolint:testifylint // Keep running so the goroutine sends its recovery result.
			<-resume
			current.Store(&daemon.RuntimeInfo{PID: 5678, Version: version.Version, Network: "tcp", Address: "127.0.0.1:1"})
			return nil
		}
		detached := 0
		lifecycle.StartDaemonDetached = func(context.Context, lifecycle.DetachedDaemonOptions) error { detached++; return nil }
		recovery, coldStart := make(chan error, 1), make(chan error, 1)
		competingRecovery := make(chan error, 1)
		go func() { recovery <- lifecycle.RecoverDaemon(old, nil, false) }()
		<-drained
		synctest.Wait()
		assert.Contains(t, progress.String(), "Waiting for daemon shutdown; no new reviews will start, and any running reviews will finish first...\n")
		assert.Empty(t, recovery, "recovery must remain blocked while reviews drain")
		progress.Reset()
		go func() { coldStart <- lifecycle.StartDaemon() }()
		go func() { competingRecovery <- lifecycle.RecoverDaemon(old, nil, false) }()
		synctest.Wait()
		assert.Contains(t, progress.String(), "Waiting for daemon recovery lock; another command may be waiting for running reviews to finish...\n")
		assert.Empty(t, coldStart, "cold start must wait while the unit replaces its daemon")
		assert.Zero(t, detached)
		time.Sleep(lifecycle.DaemonStartTimeout + time.Minute)
		require.ErrorIs(t, <-coldStart, context.DeadlineExceeded)
		synctest.Wait()
		assert.Empty(t, recovery, "the owning recovery must keep waiting for the active review")
		assert.Empty(t, competingRecovery, "a competing recovery waits for the active review instead of failing")
		close(finishDrain)
		close(resume)
		require.NoError(t, <-recovery)
		require.NoError(t, <-competingRecovery, "a competing recovery reuses the replacement")
		assert.Equal(t, 1, drains)
		assert.Zero(t, detached)
	})
}

func TestEnsureDaemonReadsOwnershipBeforeProbe(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		clitest.IsolateDaemonSelection(t)
		clitest.StubServiceRecovery(t)
		t.Setenv("ROBOREV_SKIP_VERSION_CHECK", "")
		oldRun := lifecycle.RunSystemctl
		t.Cleanup(func() { lifecycle.RunSystemctl = oldRun })
		// The user manager answers, so only the earlier cgroup read can rule out a service.
		lifecycle.RunSystemctl = func(context.Context, ...string) ([]byte, error) { return nil, nil }
		discovered := &daemon.RuntimeInfo{PID: 1234, Version: "v-old", Network: "tcp", Address: "127.0.0.1:1"}
		lifecycle.GetAnyRunningDaemon = func() (*daemon.RuntimeInfo, error) { return discovered, nil }
		lifecycle.GetAnyRunningDaemonForStart = func(context.Context) (*daemon.RuntimeInfo, error) { return nil, os.ErrNotExist }
		var events []string
		lifecycle.DaemonCgroupUnit = func(pid int) (string, error) {
			assert.Equal(t, discovered.PID, pid)
			events = append(events, "cgroup")
			return "", nil
		}
		lifecycle.ProbeDaemonForEnsure = func(daemon.DaemonEndpoint, time.Duration) (*daemon.PingInfo, error) {
			events = append(events, "probe")
			return nil, errors.New("daemon exited")
		}
		// The PID is gone by the time recovery looks up its owner.
		lifecycle.FindDaemonService = func(context.Context, int) (*lifecycle.DaemonService, error) {
			return nil, &lifecycle.ManagedRecoveryError{Unit: "unknown", Cause: os.ErrNotExist}
		}
		detached := 0
		lifecycle.StartDaemonForEnsure = func() error { detached++; return nil }
		started := time.Now()
		require.NoError(t, lifecycle.EnsureDaemon())
		assert.Equal(t, []string{"cgroup", "probe"}, events)
		assert.Equal(t, 1, detached)
		assert.Less(t, time.Since(started), lifecycle.DaemonStartTimeout, "an unmanaged daemon must not wait for a service replacement")
	})
}

func TestRecoverDaemonKeepsUnreplaceableServiceWithoutLock(t *testing.T) {
	clitest.StubServiceRecovery(t)
	var progress bytes.Buffer
	cli.LifecycleOut = &progress
	release, err := daemon.RuntimeStore().AcquireStartLock(t.Context())
	require.NoError(t, err)
	defer release()
	foreign := filepath.Join(t.TempDir(), "roborev")
	require.NoError(t, os.WriteFile(foreign, []byte("another installation"), 0o700))
	lifecycle.FindDaemonService = func(_ context.Context, pid int) (*lifecycle.DaemonService, error) {
		return &lifecycle.DaemonService{Unit: "fixture.service", Executable: foreign, MainPID: pid, ServiceType: "notify"}, nil
	}
	done := make(chan error, 1)
	go func() { done <- lifecycle.RecoverDaemon(&daemon.RuntimeInfo{PID: 1234, Version: "v-old"}, nil, false) }()
	// Wall clock: a regression blocks on the start lock file, which synctest cannot observe.
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		require.FailNow(t, "recovery waited for the start lock to keep a daemon it cannot replace")
	}
	assert.Contains(t, progress.String(), "Daemon recovery skipped; systemd service fixture.service uses another installation")
}

func TestSystemdRestartThroughUnit(t *testing.T) {
	clitest.StubServiceRecovery(t)
	info := &daemon.RuntimeInfo{PID: os.Getpid()}
	oldList := lifecycle.ListAllRuntimes
	t.Cleanup(func() { lifecycle.ListAllRuntimes = oldList })
	lifecycle.ListAllRuntimes = func() ([]*daemon.RuntimeInfo, error) { return []*daemon.RuntimeInfo{info}, nil }
	owner := clitest.OwnedDaemonService(t)
	owner.Unit = "fixture.service"
	lifecycle.FindDaemonService = func(context.Context, int) (*lifecycle.DaemonService, error) { return owner, nil }
	var calls []string
	lifecycle.DrainManagedDaemon = func(got *daemon.RuntimeInfo) error {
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
	lifecycle.GetAnyRunningDaemonForStart = func(context.Context) (*daemon.RuntimeInfo, error) { return &daemon.RuntimeInfo{PID: 200}, nil }
	withDaemonCommandDependencies(t,
		func() error { calls = append(calls, "ensure"); return nil },
		func() error { calls = append(calls, "detached stop"); return nil },
		func() (*daemon.RuntimeInfo, error) { return nil, os.ErrNotExist },
	)
	cmd := daemonCmd()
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
			info := &daemon.RuntimeInfo{PID: os.Getpid()}
			oldList := lifecycle.ListAllRuntimes
			t.Cleanup(func() { lifecycle.ListAllRuntimes = oldList })
			lifecycle.ListAllRuntimes = func() ([]*daemon.RuntimeInfo, error) { return []*daemon.RuntimeInfo{info}, nil }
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
			lifecycle.DrainManagedDaemon = func(*daemon.RuntimeInfo) error { calls = append(calls, "drain"); return nil }
			lifecycle.StartDaemonService = func(context.Context, string) error { calls = append(calls, "start"); return nil }
			withDaemonCommandDependencies(t,
				func() error { calls = append(calls, "ensure"); return nil },
				func() error { calls = append(calls, "detached stop"); return nil },
				func() (*daemon.RuntimeInfo, error) { return nil, os.ErrNotExist },
			)
			cmd := daemonCmd()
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

func TestTakeOverFollowsSharedUnitRule(t *testing.T) {
	for _, tc := range []struct {
		name      string
		self      func(*testing.T) *lifecycle.DaemonService
		holder    *lifecycle.DaemonService
		wantDrain bool
	}{
		{
			name: "holder wrapper child of accepted unit is owned", self: clitest.OwnedDaemonService,
			holder: &lifecycle.DaemonService{Unit: "roborev-work.service", MainPID: -1},
		},
		{name: "self wrapper child of accepted unit proceeds", self: func(t *testing.T) *lifecycle.DaemonService {
			s := clitest.OwnedDaemonService(t)
			s.Unit, s.MainPID, s.ServiceType = "roborev-work.service", -1, "exec"
			return s
		}, holder: &lifecycle.DaemonService{Unit: "terminal.service", MainPID: -1}, wantDrain: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				clitest.StubServiceRecovery(t)
				lifecycle.UnitRunsRoborev = func(unit string) bool {
					return unit == "roborev.service" || unit == "roborev-work.service"
				}
				oldList := lifecycle.ListAllRuntimes
				t.Cleanup(func() { lifecycle.ListAllRuntimes = oldList })
				lifecycle.ListAllRuntimes = func() ([]*daemon.RuntimeInfo, error) {
					return []*daemon.RuntimeInfo{{PID: os.Getppid()}}, nil
				}
				lifecycle.FindDaemonService = func(_ context.Context, pid int) (*lifecycle.DaemonService, error) {
					if pid == os.Getpid() {
						return tc.self(t), nil
					}
					return tc.holder, nil
				}
				drained := false
				lifecycle.DrainManagedDaemon = func(*daemon.RuntimeInfo) error {
					drained = true
					return nil
				}
				err := lifecycle.TakeOverUnmanagedDaemons(t.Context(), lifecycle.DrainManagedDaemon)
				if tc.wantDrain {
					require.NoError(t, err)
				} else {
					require.Error(t, err)
					assert.Contains(t, err.Error(), tc.holder.Unit)
				}
				assert.Equal(t, tc.wantDrain, drained)
			})
		})
	}
}
