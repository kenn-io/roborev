package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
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
			stubServiceRecovery(t)
			var progress bytes.Buffer
			cli.LifecycleOut, verbose = &progress, false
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
				pendingStartPause = &tc.paused
			}
			oldProbe := probeDaemonForEnsure
			t.Cleanup(func() { probeDaemonForEnsure = oldProbe })
			probeDaemonForEnsure = func(ep daemon.DaemonEndpoint, _ time.Duration) (*daemon.PingInfo, error) {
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
			owner := func(pid int) *daemonService {
				service := &daemonService{unit: "fixture.service", executable: executable, mainPID: pid, serviceType: "notify"}
				if strings.HasPrefix(tc.outcome, "child") {
					service.unit = "roborev.service"
				}
				switch tc.outcome {
				case "remain after exit":
					service.remainAfterExit = true
				case "transient":
					service.transient = true
				case "forking", "forking failed":
					service.serviceType = "forking"
				}
				if strings.HasPrefix(tc.outcome, "child") {
					service.mainPID = 9999
				}
				return service
			}
			started := false
			lookups := 0
			findDaemonService = func(_ context.Context, pid int) (*daemonService, error) {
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
					return nil, &managedRecoveryError{"fixture.service", errors.New("properties unavailable")}
				}
				return owner(pid), nil
			}
			getAnyRunningDaemonForStart = func(context.Context) (*daemon.RuntimeInfo, error) {
				if !started && (tc.probeErr != nil && !tc.queueCommand && !tc.recheckCurrent || tc.failDiscovery || tc.outcome == "vanished owned") || started && tc.outcome == "readiness failure" {
					return nil, os.ErrNotExist
				}
				return current, nil
			}
			serviceMainPID = func(_ context.Context, unit string) (int, error) {
				assert.Equal(t, "fixture.service", unit)
				if tc.outcome == "wrong PID" {
					return 9999, nil
				}
				return current.PID, nil
			}
			stops, starts, detached := 0, 0, 0
			startDaemonForEnsure = func() error { detached++; return nil }
			drainManagedDaemon = func(info *daemon.RuntimeInfo) error {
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
			startDaemonService = func(_ context.Context, unit string) error {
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
				synctest.Test(t, func(*testing.T) { err = recoverDaemon(original, tc.probeErr, false) })
			} else {
				err = recoverDaemon(original, tc.probeErr, false)
			}
			if tc.wantError == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.wantError)
				var managed *managedRecoveryError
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
				oldRestart := serviceRestartCommand
				t.Cleanup(func() { serviceRestartCommand = oldRestart })
				serviceRestartCommand = "launchctl kickstart -k"
				require.ErrorContains(t, pauseServiceBeforeRecovery(t.Context(), original, "gui/501/com.example.daemon"), "run launchctl kickstart -k gui/501/com.example.daemon and retry roborev pause")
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
			assertRecoveryLock(t, true)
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
			stubServiceRecovery(t)
			var progress bytes.Buffer
			cli.LifecycleOut, verbose = &progress, false
			original := &daemon.RuntimeInfo{PID: 1234, Version: "v-old", Network: "tcp", Address: "127.0.0.1:1"}
			oldList := listAllRuntimes
			t.Cleanup(func() { listAllRuntimes = oldList })
			listAllRuntimes = func() ([]*daemon.RuntimeInfo, error) { return []*daemon.RuntimeInfo{original}, nil }
			oldProbe := probeDaemonForEnsure
			t.Cleanup(func() { probeDaemonForEnsure = oldProbe })
			probeDaemonForEnsure = func(daemon.DaemonEndpoint, time.Duration) (*daemon.PingInfo, error) {
				return &daemon.PingInfo{Version: "v-old"}, nil
			}
			getAnyRunningDaemonForStart = func(context.Context) (*daemon.RuntimeInfo, error) {
				if tc.probeErr != nil {
					return nil, os.ErrNotExist
				}
				return original, nil
			}
			findDaemonService = func(_ context.Context, pid int) (*daemonService, error) {
				assert.Equal(t, original.PID, pid)
				return &daemonService{unit: tc.unit, mainPID: 9999, executable: "/proc/self/exe", serviceType: "notify"}, nil
			}
			var drained []int
			drainManagedDaemon = func(info *daemon.RuntimeInfo) error {
				drained = append(drained, info.PID)
				return nil
			}
			detached := 0
			startDaemonForEnsure = func() error { detached++; return nil }
			serviceStarts := 0
			startDaemonService = func(context.Context, string) error { serviceStarts++; return nil }
			require.NoError(t, recoverDaemon(original, tc.probeErr, false))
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
				stubServiceRecovery(t)
				oldRun := runSystemctl
				t.Cleanup(func() { runSystemctl = oldRun })
				runSystemctl = func(_ context.Context, args ...string) ([]byte, error) {
					assert.Equal(t, []string{"show", "--property=Version"}, args)
					if tc.managerUnavailable {
						return nil, errors.New("user manager unavailable")
					}
					return nil, nil
				}
				original := &daemon.RuntimeInfo{PID: 1234, Version: "v-old", Network: "tcp", Address: "127.0.0.1:1"}
				started := time.Now()
				findDaemonService = func(_ context.Context, pid int) (*daemonService, error) {
					if pid == original.PID {
						return nil, &managedRecoveryError{"unknown", os.ErrNotExist}
					}
					assert.Equal(t, 5678, pid)
					return &daemonService{unit: "fixture.service", mainPID: pid, executable: "/proc/self/exe", serviceType: "notify"}, nil
				}
				getAnyRunningDaemonForStart = func(context.Context) (*daemon.RuntimeInfo, error) {
					// Model the user manager's RestartSec gap after the old PID exits.
					if !tc.replacementAppears || time.Since(started) < time.Second {
						return nil, os.ErrNotExist
					}
					return &daemon.RuntimeInfo{PID: 5678, Version: version.Version, Network: "tcp", Address: "127.0.0.1:1"}, nil
				}
				detached, starts, drains := 0, 0, 0
				startDaemonForEnsure = func() error { detached++; return nil }
				startDaemonService = func(context.Context, string) error { starts++; return nil }
				drainManagedDaemon = func(*daemon.RuntimeInfo) error { drains++; return nil }
				err := recoverDaemon(original, os.ErrNotExist, tc.outsideService)
				if tc.managerUnavailable || tc.outsideService {
					require.NoError(t, err)
					assert.Equal(t, 1, detached, "request ordinary startup for a daemon no user service could restart")
					assert.Less(t, time.Since(started), daemonStartTimeout)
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
		stubServiceRecovery(t)
		var progress bytes.Buffer
		cli.LifecycleOut, verbose = &progress, false
		old := &daemon.RuntimeInfo{PID: os.Getpid(), Version: "v-old", Network: "tcp", Address: "127.0.0.1:1"}
		var current atomic.Pointer[daemon.RuntimeInfo]
		current.Store(old)
		drained, resume := make(chan struct{}), make(chan struct{})
		finishDrain := make(chan struct{})
		findDaemonService = func(_ context.Context, pid int) (*daemonService, error) {
			return &daemonService{unit: "fixture.service", executable: "/proc/self/exe", mainPID: pid, serviceType: "notify"}, nil
		}
		getAnyRunningDaemonForStart = func(context.Context) (*daemon.RuntimeInfo, error) {
			if current.Load() == nil {
				return nil, os.ErrNotExist
			}
			return current.Load(), nil
		}
		serviceMainPID = func(context.Context, string) (int, error) { return current.Load().PID, nil }
		drains := 0
		drainManagedDaemon = func(*daemon.RuntimeInfo) error {
			drains++
			current.Store(nil)
			close(drained)
			<-finishDrain
			time.Sleep(daemonStartTimeout + time.Minute)
			return nil
		}
		startDaemonService = func(ctx context.Context, _ string) error {
			assert.NoError(t, ctx.Err(), "startup gets a fresh budget after draining") //nolint:testifylint // Keep running so the goroutine sends its recovery result.
			<-resume
			current.Store(&daemon.RuntimeInfo{PID: 5678, Version: version.Version, Network: "tcp", Address: "127.0.0.1:1"})
			return nil
		}
		detached := 0
		startDaemonDetached = func(context.Context, detachedDaemonOptions) error { detached++; return nil }
		recovery, coldStart := make(chan error, 1), make(chan error, 1)
		competingRecovery := make(chan error, 1)
		go func() { recovery <- recoverDaemon(old, nil, false) }()
		<-drained
		synctest.Wait()
		assert.Contains(t, progress.String(), "Waiting for daemon shutdown; no new reviews will start, and any running reviews will finish first...\n")
		assert.Empty(t, recovery, "recovery must remain blocked while reviews drain")
		progress.Reset()
		go func() { coldStart <- startDaemon() }()
		go func() { competingRecovery <- recoverDaemon(old, nil, false) }()
		synctest.Wait()
		assert.Contains(t, progress.String(), "Waiting for daemon recovery lock; another command may be waiting for running reviews to finish...\n")
		assert.Empty(t, coldStart, "cold start must wait while the unit replaces its daemon")
		assert.Zero(t, detached)
		time.Sleep(daemonStartTimeout + time.Minute)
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
		isolateDaemonSelection(t)
		stubServiceRecovery(t)
		t.Setenv("ROBOREV_SKIP_VERSION_CHECK", "")
		oldRun := runSystemctl
		t.Cleanup(func() { runSystemctl = oldRun })
		// The user manager answers, so only the earlier cgroup read can rule out a service.
		runSystemctl = func(context.Context, ...string) ([]byte, error) { return nil, nil }
		discovered := &daemon.RuntimeInfo{PID: 1234, Version: "v-old", Network: "tcp", Address: "127.0.0.1:1"}
		getAnyRunningDaemon = func() (*daemon.RuntimeInfo, error) { return discovered, nil }
		getAnyRunningDaemonForStart = func(context.Context) (*daemon.RuntimeInfo, error) { return nil, os.ErrNotExist }
		var events []string
		daemonCgroupUnit = func(pid int) (string, error) {
			assert.Equal(t, discovered.PID, pid)
			events = append(events, "cgroup")
			return "", nil
		}
		probeDaemonForEnsure = func(daemon.DaemonEndpoint, time.Duration) (*daemon.PingInfo, error) {
			events = append(events, "probe")
			return nil, errors.New("daemon exited")
		}
		// The PID is gone by the time recovery looks up its owner.
		findDaemonService = func(context.Context, int) (*daemonService, error) {
			return nil, &managedRecoveryError{"unknown", os.ErrNotExist}
		}
		detached := 0
		startDaemonForEnsure = func() error { detached++; return nil }
		started := time.Now()
		require.NoError(t, ensureDaemon())
		assert.Equal(t, []string{"cgroup", "probe"}, events)
		assert.Equal(t, 1, detached)
		assert.Less(t, time.Since(started), daemonStartTimeout, "an unmanaged daemon must not wait for a service replacement")
	})
}

func TestRecoverDaemonKeepsUnreplaceableServiceWithoutLock(t *testing.T) {
	stubServiceRecovery(t)
	var progress bytes.Buffer
	cli.LifecycleOut = &progress
	release, err := daemon.RuntimeStore().AcquireStartLock(t.Context())
	require.NoError(t, err)
	defer release()
	foreign := filepath.Join(t.TempDir(), "roborev")
	require.NoError(t, os.WriteFile(foreign, []byte("another installation"), 0o700))
	findDaemonService = func(_ context.Context, pid int) (*daemonService, error) {
		return &daemonService{unit: "fixture.service", executable: foreign, mainPID: pid, serviceType: "notify"}, nil
	}
	done := make(chan error, 1)
	go func() { done <- recoverDaemon(&daemon.RuntimeInfo{PID: 1234, Version: "v-old"}, nil, false) }()
	// Wall clock: a regression blocks on the start lock file, which synctest cannot observe.
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		require.FailNow(t, "recovery waited for the start lock to keep a daemon it cannot replace")
	}
	assert.Contains(t, progress.String(), "Daemon recovery skipped; systemd service fixture.service uses another installation")
}

// stubServiceProcesses serves /proc files and systemctl output for lookups.
func stubServiceProcesses(t *testing.T, cgroup string, parents map[int]int, show string, showErr error) *[][]string {
	t.Helper()
	oldRead, oldRun := readServiceProcessFile, runSystemctl
	t.Cleanup(func() { readServiceProcessFile, runSystemctl = oldRead, oldRun })
	readServiceProcessFile = func(path string) ([]byte, error) {
		var pid int
		if _, err := fmt.Sscanf(path, "/proc/%d/cgroup", &pid); err == nil {
			return []byte("0::" + cgroup + "\n"), nil
		}
		_, err := fmt.Sscanf(path, "/proc/%d/stat", &pid)
		require.NoError(t, err, path)
		return fmt.Appendf(nil, "%d (roborev daemon) S %d 1 1", pid, parents[pid]), nil
	}
	var calls [][]string
	runSystemctl = func(_ context.Context, args ...string) ([]byte, error) {
		calls = append(calls, args)
		return []byte(show), showErr
	}
	return &calls
}

func TestLookupDaemonService(t *testing.T) {
	userCgroup := fmt.Sprintf("/user.slice/user-%d.slice/user@%d.service/app.slice/fixture.service", os.Getuid(), os.Getuid())
	t.Run("cgroup read failure", func(t *testing.T) {
		stubServiceProcesses(t, userCgroup, nil, "", nil)
		readServiceProcessFile = func(path string) ([]byte, error) {
			assert.Equal(t, "/proc/1234/cgroup", path)
			return nil, os.ErrNotExist
		}
		owner, err := lookupDaemonService(t.Context(), 1234)
		assert.Nil(t, owner)
		require.ErrorIs(t, err, os.ErrNotExist)
		var managed *managedRecoveryError
		require.ErrorAs(t, err, &managed)
		assert.Equal(t, "unknown", managed.unit)
	})
	for _, cgroup := range []string{
		"/system.slice/cron.service",
		fmt.Sprintf("/user.slice/user-%d.slice/user@%d.service/app.slice/fixture.service", os.Getuid()+1, os.Getuid()+1),
	} {
		t.Run(cgroup, func(t *testing.T) {
			calls := stubServiceProcesses(t, cgroup, nil, "", nil)
			owner, err := lookupDaemonService(t.Context(), 1234)
			require.NoError(t, err)
			assert.Nil(t, owner)
			assert.Empty(t, *calls)
		})
	}
	t.Run("manager unavailable", func(t *testing.T) {
		stubServiceProcesses(t, userCgroup, nil, "", errors.New("connection refused"))
		_, err := lookupDaemonService(t.Context(), 1234)
		require.ErrorContains(t, err, "connection refused")
		var managed *managedRecoveryError
		require.ErrorAs(t, err, &managed)
		assert.Equal(t, "fixture.service", managed.unit)
	})
	t.Run("direct", func(t *testing.T) {
		assert := assert.New(t)
		calls := stubServiceProcesses(t, userCgroup, nil, "MainPID=1234\nType=notify\nRemainAfterExit=yes\nTransient=no\nExecStart={ path=/opt/roborev current/bin/roborev ; argv[]=/opt/roborev current/bin/roborev daemon run ; ignore_errors=no ; }\n", nil)
		owner, err := lookupDaemonService(t.Context(), 1234)
		require.NoError(t, err)
		require.NotNil(t, owner)
		assert.Equal([][]string{{"show", "--property=MainPID,Type,RemainAfterExit,Transient,ExecStart", "--", "fixture.service"}}, *calls)
		assert.Equal(&daemonService{unit: "fixture.service", executable: "/opt/roborev current/bin/roborev", mainPID: 1234, serviceType: "notify", remainAfterExit: true}, owner)
	})
	t.Run("wrapper child", func(t *testing.T) {
		oldRule := unitRunsRoborev
		t.Cleanup(func() { unitRunsRoborev = oldRule })
		unitRunsRoborev = func(string) bool { return true }
		stubServiceProcesses(t, userCgroup, map[int]int{1234: 1200, 1200: 1100}, "MainPID=1100\nType=exec\nRemainAfterExit=no\nTransient=no\nExecStart={ path=/opt/roborev current/bin/roborev ; argv[]=/opt/roborev current/bin/roborev daemon run ; ignore_errors=no ; }\n", nil)
		owner, err := lookupDaemonService(t.Context(), 1234)
		require.NoError(t, err)
		require.NotNil(t, owner)
		assert.Equal(t, 1100, owner.mainPID)
		require.NoError(t, owner.supported())
	})
	t.Run("foreign unit wrapper child with unreadable parent", func(t *testing.T) {
		stubServiceProcesses(t, userCgroup, map[int]int{1234: 1200}, "MainPID=1100\nType=exec\nExecStart=\n", nil)
		base := readServiceProcessFile
		readServiceProcessFile = func(path string) ([]byte, error) {
			if path == "/proc/1200/stat" {
				return nil, os.ErrPermission
			}
			return base(path)
		}
		owner, err := lookupDaemonService(t.Context(), 1234)
		require.NoError(t, err)
		assert.False(t, serviceOwnsDaemon(owner, 1234))
	})
	t.Run("foreign unit daemon vanished", func(t *testing.T) {
		stubServiceProcesses(t, userCgroup, nil, "MainPID=1100\nType=exec\nExecStart=\n", nil)
		base := readServiceProcessFile
		readServiceProcessFile = func(path string) ([]byte, error) {
			if path == "/proc/1234/stat" {
				return nil, os.ErrNotExist
			}
			return base(path)
		}
		owner, err := lookupDaemonService(t.Context(), 1234)
		assert.Nil(t, owner)
		require.ErrorIs(t, err, os.ErrNotExist)
	})
	t.Run("foreign unit wrapper child without ExecStart", func(t *testing.T) {
		stubServiceProcesses(t, userCgroup, map[int]int{1234: 1100}, "MainPID=1100\nType=exec\nExecStart=\n", nil)
		owner, err := lookupDaemonService(t.Context(), 1234)
		require.NoError(t, err)
		assert.False(t, serviceOwnsDaemon(owner, 1234))
	})
	t.Run("roborev unit wrapper child with unreadable parent still fails", func(t *testing.T) {
		stubServiceProcesses(t, userCgroup, map[int]int{1234: 1200}, "MainPID=1100\n", nil)
		oldRule := unitRunsRoborev
		t.Cleanup(func() { unitRunsRoborev = oldRule })
		unitRunsRoborev = func(string) bool { return true }
		base := readServiceProcessFile
		readServiceProcessFile = func(path string) ([]byte, error) {
			if path == "/proc/1200/stat" {
				return nil, os.ErrPermission
			}
			return base(path)
		}
		_, err := lookupDaemonService(t.Context(), 1234)
		require.ErrorIs(t, err, os.ErrPermission)
	})
	t.Run("unrelated process in service cgroup", func(t *testing.T) {
		stubServiceProcesses(t, userCgroup, map[int]int{1234: 900, 900: 1}, "MainPID=1100\nType=exec\nRemainAfterExit=no\nTransient=no\nExecStart={ path=/opt/roborev current/bin/roborev ; argv[]=/opt/roborev current/bin/roborev daemon run ; ignore_errors=no ; }\n", nil)
		owner, err := lookupDaemonService(t.Context(), 1234)
		require.NoError(t, err)
		assert.Nil(t, owner)
	})
}

func TestUserServiceCommandsNeverRestart(t *testing.T) {
	calls := stubServiceProcesses(t, "", nil, "MainPID=5678\n", nil)
	require.NoError(t, startUserService(t.Context(), "fixture.service"))
	mainPID, err := userServiceMainPID(t.Context(), "fixture.service")
	require.NoError(t, err)
	assert.Equal(t, 5678, mainPID)
	assert.Equal(t, [][]string{{"start", "--", "fixture.service"}, {"show", "--property=MainPID", "--", "fixture.service"}}, *calls)
}

func TestSystemdRestartThroughUnit(t *testing.T) {
	stubServiceRecovery(t)
	info := &daemon.RuntimeInfo{PID: os.Getpid()}
	oldList := listAllRuntimes
	t.Cleanup(func() { listAllRuntimes = oldList })
	listAllRuntimes = func() ([]*daemon.RuntimeInfo, error) { return []*daemon.RuntimeInfo{info}, nil }
	owner := ownedDaemonService(t)
	owner.unit = "fixture.service"
	findDaemonService = func(context.Context, int) (*daemonService, error) { return owner, nil }
	var calls []string
	drainManagedDaemon = func(got *daemon.RuntimeInfo) error {
		assert.Same(t, info, got)
		calls = append(calls, "drain")
		return nil
	}
	startDaemonService = func(_ context.Context, unit string) error {
		assert.Equal(t, owner.unit, unit)
		calls = append(calls, "start")
		return nil
	}
	serviceMainPID = func(context.Context, string) (int, error) { return 200, nil }
	getAnyRunningDaemonForStart = func(context.Context) (*daemon.RuntimeInfo, error) { return &daemon.RuntimeInfo{PID: 200}, nil }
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
		{name: "unreadable roborev unit is refused", unit: "roborev.service", lookupErr: &managedRecoveryError{"roborev.service", errors.New("show failed")}, wantError: "systemd service roborev.service: show failed"},
		{name: "unreadable unrelated unit restarts detached", unit: "terminal.service", lookupErr: &managedRecoveryError{"terminal.service", errors.New("show failed")}, wantCalls: []string{"drain", "ensure"}},
		{name: "unreadable unit of another name restarts detached", unit: "roborev-work.service", lookupErr: &managedRecoveryError{"roborev-work.service", errors.New("show failed")}, wantCalls: []string{"drain", "ensure"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stubServiceRecovery(t)
			info := &daemon.RuntimeInfo{PID: os.Getpid()}
			oldList := listAllRuntimes
			t.Cleanup(func() { listAllRuntimes = oldList })
			listAllRuntimes = func() ([]*daemon.RuntimeInfo, error) { return []*daemon.RuntimeInfo{info}, nil }
			owner := ownedDaemonService(t)
			owner.unit = tc.unit
			if tc.wrapper {
				owner.mainPID = os.Getppid()
			}
			if tc.forking {
				owner.serviceType = "forking"
			}
			findDaemonService = func(context.Context, int) (*daemonService, error) {
				if tc.lookupErr != nil {
					return nil, tc.lookupErr
				}
				return owner, nil
			}
			var calls []string
			drainManagedDaemon = func(*daemon.RuntimeInfo) error { calls = append(calls, "drain"); return nil }
			startDaemonService = func(context.Context, string) error { calls = append(calls, "start"); return nil }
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
		self      func(*testing.T) *daemonService
		holder    *daemonService
		wantDrain bool
	}{
		{
			name: "holder wrapper child of accepted unit is owned", self: ownedDaemonService,
			holder: &daemonService{unit: "roborev-work.service", mainPID: -1},
		},
		{name: "self wrapper child of accepted unit proceeds", self: func(t *testing.T) *daemonService {
			s := ownedDaemonService(t)
			s.unit, s.mainPID, s.serviceType = "roborev-work.service", -1, "exec"
			return s
		}, holder: &daemonService{unit: "terminal.service", mainPID: -1}, wantDrain: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				stubServiceRecovery(t)
				unitRunsRoborev = func(unit string) bool {
					return unit == "roborev.service" || unit == "roborev-work.service"
				}
				oldList := listAllRuntimes
				t.Cleanup(func() { listAllRuntimes = oldList })
				listAllRuntimes = func() ([]*daemon.RuntimeInfo, error) {
					return []*daemon.RuntimeInfo{{PID: os.Getppid()}}, nil
				}
				findDaemonService = func(_ context.Context, pid int) (*daemonService, error) {
					if pid == os.Getpid() {
						return tc.self(t), nil
					}
					return tc.holder, nil
				}
				drained := false
				drainManagedDaemon = func(*daemon.RuntimeInfo) error {
					drained = true
					return nil
				}
				err := takeOverUnmanagedDaemons(t.Context(), drainManagedDaemon)
				if tc.wantDrain {
					require.NoError(t, err)
				} else {
					require.Error(t, err)
					assert.Contains(t, err.Error(), tc.holder.unit)
				}
				assert.Equal(t, tc.wantDrain, drained)
			})
		})
	}
}
