//go:build linux && integration

package service

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	kitdaemon "go.kenn.io/kit/daemon"

	"go.kenn.io/roborev/cmd/roborev/clitest"
	"go.kenn.io/roborev/cmd/roborev/lifecycle"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
	"go.kenn.io/roborev/internal/update"
)

func serviceMainPIDForTest(t *testing.T, unit string) int {
	t.Helper()
	output, err := exec.CommandContext(t.Context(), "systemctl", "--user", "show", "--property=MainPID", "--value", unit).CombinedOutput()
	require.NoError(t, err, "%s", output)
	pid, err := strconv.Atoi(strings.TrimSpace(string(output)))
	require.NoError(t, err)
	return pid
}

func TestSystemdTakeOverUnmanagedDaemonIntegration(t *testing.T) {
	if _, err := exec.LookPath("systemctl"); err != nil {
		t.Skip("systemctl unavailable")
	}
	if err := exec.CommandContext(t.Context(), "systemctl", "--user", "show-environment").Run(); err != nil {
		t.Skip("user manager unavailable")
	}
	runtimeDir := os.Getenv("XDG_RUNTIME_DIR")
	if !filepath.IsAbs(runtimeDir) {
		t.Skip("XDG_RUNTIME_DIR unavailable")
	}
	unitDir := filepath.Join(runtimeDir, "systemd", "user")
	dataDir := t.TempDir()
	t.Setenv("ROBOREV_DATA_DIR", dataDir)
	binary := clitest.WriteRoborev(t, dataDir, "roborev", "test")
	script := writeSlowUpdateAgent(t, dataDir)
	release := filepath.Join(dataDir, "release")
	holdUpdateAgent(t, script, release)
	configPath := filepath.Join(dataDir, "config.toml")
	require.NoError(t, os.WriteFile(configPath, []byte("max_workers = 1\ncodex_cmd = "+strconv.Quote(script)+"\n"), 0o600))
	socketDir, err := os.MkdirTemp(os.Getenv("XDG_RUNTIME_DIR"), "roborev-socket-")
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, os.RemoveAll(socketDir)) })
	addr := "unix://" + filepath.Join(socketDir, "daemon.sock")
	original := clitest.StartIsolatedUpdateDaemon(t, binary, dataDir, filepath.Join(dataDir, "reviews.db"), configPath, addr)
	repo := testutil.NewGitRepo(t)
	active := enqueueUpdateJob(t, original.Endpoint, repo.Path(), repo.CommitFile("first.txt", "first\n", "first"))
	waitForUpdateJobStatus(t, original.Endpoint, active.ID, storage.JobStatusRunning, 10*time.Second)
	unit := fmt.Sprintf("roborev-test-takeover-%d.service", os.Getpid())
	require.NoError(t, os.MkdirAll(unitDir, 0o700))
	unitPath := filepath.Join(unitDir, unit)
	body := "[Service]\nType=notify\nRestart=on-failure\nRestartSec=1s\n"
	for _, name := range []string{"HOME", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME", "XDG_CACHE_HOME"} {
		dir := filepath.Join(dataDir, name)
		require.NoError(t, os.MkdirAll(dir, 0o700))
		body += "Environment=" + strconv.Quote(name+"="+dir) + "\n"
	}
	gitConfig := filepath.Join(dataDir, "gitconfig")
	require.NoError(t, os.WriteFile(gitConfig, nil, 0o600))
	for _, env := range []string{"ROBOREV_DATA_DIR=" + dataDir, "XDG_RUNTIME_DIR=" + os.Getenv("XDG_RUNTIME_DIR"), "GIT_CONFIG_GLOBAL=" + gitConfig, "GIT_CONFIG_NOSYSTEM=1"} {
		body += "Environment=" + strconv.Quote(env) + "\n"
	}
	body += fmt.Sprintf("ExecStart=%s daemon run --addr %s\n", strconv.Quote(binary), strconv.Quote(addr))
	require.NoError(t, os.WriteFile(unitPath, []byte(body), 0o600))
	t.Cleanup(func() {
		ctx := context.WithoutCancel(t.Context())
		_ = os.WriteFile(release, nil, 0o600)
		out, err := exec.CommandContext(ctx, "systemctl", "--user", "stop", unit).CombinedOutput()
		assert.NoError(t, err, "%s", out)
		assert.NoError(t, os.Remove(unitPath))
		assert.NoError(t, exec.CommandContext(ctx, "systemctl", "--user", "daemon-reload").Run())
	})
	require.NoError(t, exec.CommandContext(t.Context(), "systemctl", "--user", "daemon-reload").Run())
	starter := exec.CommandContext(t.Context(), "systemctl", "--user", "start", unit)
	var output bytes.Buffer
	starter.Stdout, starter.Stderr = &output, &output
	require.NoError(t, starter.Start())
	t.Cleanup(func() {
		if starter.ProcessState == nil {
			_ = starter.Process.Kill()
			_ = starter.Wait()
		}
	})
	// The service and the review run in separate processes.
	require.Eventually(t, func() bool {
		out, err := exec.CommandContext(t.Context(), "systemctl", "--user", "show", "--property=SubState", "--value", unit).Output()
		return err == nil && strings.TrimSpace(string(out)) == "start"
	}, 10*time.Second, 50*time.Millisecond)
	// The original daemon logs when it enters shutdown and waits for its workers.
	require.Eventually(t, func() bool {
		return strings.Contains(original.Output.String(), "Stopping worker pool...")
	}, 10*time.Second, 50*time.Millisecond, "daemon output:\n%s", original.Output.String())
	job, err := readUpdateJob(t.Context(), original.Endpoint, active.ID)
	require.NoError(t, err)
	assert.Equal(t, storage.JobStatusRunning, job.Status)
	assert.True(t, kitdaemon.ProcessAlive(original.Cmd.Process.Pid))
	require.NoError(t, os.WriteFile(release, nil, 0o600))
	require.NoError(t, starter.Wait(), "%s", output.String())
	clitest.WaitForIsolatedUpdateDaemonExit(t, original, 10*time.Second)
	info, err := daemonapi.GetAnyRunningDaemon()
	require.NoError(t, err)
	assert.Equal(t, serviceMainPIDForTest(t, unit), info.PID)
	out, err := exec.CommandContext(t.Context(), "systemctl", "--user", "show", "--property=NRestarts", "--value", unit).Output()
	require.NoError(t, err)
	assert.Equal(t, "0", strings.TrimSpace(string(out)))
}

func TestSystemdCLIRecoveryIntegration(t *testing.T) {
	if _, err := exec.LookPath("systemctl"); err != nil {
		t.Skip("systemctl unavailable")
	}
	if err := exec.CommandContext(t.Context(), "systemctl", "--user", "show-environment").Run(); err != nil {
		t.Skip("user manager unavailable")
	}
	oldBinary, newBinary := versionedUpdateDaemonBinaries(t)
	for _, scenario := range []string{"path with spaces", "pause", "restart gap", "daemon start", "simple", "missing bus environment", "selection advances", "socket responsive", "socket vanished pause", "daemon restart", "update"} {
		t.Run(scenario, func(t *testing.T) {
			dataDir := t.TempDir()
			t.Setenv("ROBOREV_DATA_DIR", dataDir)
			t.Setenv("ROBOREV_SKIP_VERSION_CHECK", "")
			pausing := strings.HasPrefix(scenario, "pause")
			socketActivated := strings.HasPrefix(scenario, "socket")
			link := filepath.Join(dataDir, "roborev")
			if scenario == "path with spaces" {
				link = filepath.Join(dataDir, "roborev current")
			}
			stableLink := scenario == "path with spaces"
			oldTarget := filepath.Join(dataDir, "roborev-old")
			if stableLink {
				installRoborev(t, oldBinary, oldTarget)
				require.NoError(t, os.Symlink(oldTarget, link))
			} else {
				installRoborev(t, oldBinary, link)
			}
			script := writeSlowUpdateAgent(t, dataDir)
			releaseReview := filepath.Join(dataDir, "finish-review")
			// Hold the active review until released so the single worker
			// cannot claim the queued review while the scenario runs.
			holdUpdateAgent(t, script, releaseReview)
			require.NoError(t, os.WriteFile(filepath.Join(dataDir, "config.toml"), []byte("server_addr = \"127.0.0.1:0\"\nmax_workers = 1\ncodex_cmd = "+strconv.Quote(script)+"\n"), 0o600))
			name := fmt.Sprintf("roborev-test-%d-%d", os.Getpid(), time.Now().UnixNano())
			unit := name + ".service"
			unitDir := filepath.Join(os.Getenv("XDG_RUNTIME_DIR"), "systemd", "user")
			if !filepath.IsAbs(unitDir) {
				t.Skip("XDG_RUNTIME_DIR unavailable")
			}
			require.NoError(t, os.MkdirAll(unitDir, 0o700))
			unitPath := filepath.Join(unitDir, unit)
			socketPath := filepath.Join(unitDir, name+".socket")
			start := strconv.Quote(link) + " daemon run --addr 127.0.0.1:0"
			if socketActivated {
				start = strconv.Quote(link) + " daemon run"
			}
			serviceType := "Type=notify\n"
			if scenario == "restart gap" {
				serviceType += "Restart=always\nRestartSec=1s\n"
			}
			if scenario == "daemon restart" || scenario == "update" {
				// A clean exit leaves this unit inactive, so only an explicit
				// start brings the daemon back under it.
				serviceType += "Restart=on-failure\n"
			}
			if scenario == "simple" {
				serviceType = ""
			}
			if scenario == "daemon start" {
				serviceType = "Type=forking\n"
				start = strconv.Quote(link) + " daemon start"
			}
			body := fmt.Sprintf("[Service]\n%sEnvironment=%s\nEnvironment=%s\nEnvironment=GIT_CONFIG_NOSYSTEM=1\nExecStart=%s\n", serviceType, strconv.Quote("ROBOREV_DATA_DIR="+dataDir), strconv.Quote("GIT_CONFIG_GLOBAL="+os.Getenv("GIT_CONFIG_GLOBAL")), start)
			require.NoError(t, os.WriteFile(unitPath, []byte(body), 0o600))
			// Unix socket paths are limited to 108 bytes, shorter than many test directories.
			socketDir, err := os.MkdirTemp("", "rr")
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, os.RemoveAll(socketDir)) })
			listen := filepath.Join(socketDir, "daemon.sock")
			if socketActivated {
				require.NoError(t, os.WriteFile(socketPath, []byte("[Socket]\nListenStream="+listen+"\nSocketMode=0600\n"), 0o600))
			}
			t.Cleanup(func() {
				// t.Context is already canceled when cleanups run.
				ctx := context.WithoutCancel(t.Context())
				// Release our test agent before asking its service to drain.
				assert.NoError(t, os.WriteFile(releaseReview, nil, 0o600))
				units := []string{unit}
				if socketActivated {
					units = append([]string{name + ".socket"}, units...)
				}
				output, err := exec.CommandContext(ctx, "systemctl", append([]string{"--user", "stop"}, units...)...).CombinedOutput()
				assert.NoError(t, err, "%s", output)
				if info, err := daemonapi.GetAnyRunningDaemon(); err == nil {
					assert.NoError(t, daemonapi.KillDaemon(info))
				}
				assert.NoError(t, os.Remove(unitPath))
				if socketActivated {
					assert.NoError(t, os.Remove(socketPath))
				}
				assert.NoError(t, exec.CommandContext(ctx, "systemctl", "--user", "daemon-reload").Run())
			})
			require.NoError(t, exec.CommandContext(t.Context(), "systemctl", "--user", "daemon-reload").Run())
			starter := exec.CommandContext(t.Context(), "systemctl", "--user", "start", unit)
			if socketActivated {
				starter = exec.CommandContext(t.Context(), "systemctl", "--user", "start", name+".socket", unit)
			}
			output, err := starter.CombinedOutput()
			require.NoError(t, err, "%s", output)
			var original *daemonapi.RuntimeInfo
			// The daemon publishes its runtime record from a separate process.
			require.Eventually(t, func() bool {
				original, err = daemonapi.GetAnyRunningDaemon()
				return err == nil
			}, 15*time.Second, 50*time.Millisecond)
			switch scenario {
			case "daemon restart":
				output, err := exec.CommandContext(t.Context(), link, "daemon", "restart").CombinedOutput()
				require.NoError(t, err, "%s", output)
				assertUnitReplacement(t, original, unit, "v-old")
				return
			case "update":
				assertUpdateThroughUnit(t, original, unit, link, newBinary)
				return
			}
			var active, queued storage.ReviewJob
			if scenario == "selection advances" || pausing || socketActivated {
				repo := testutil.NewGitRepo(t)
				sha := repo.CommitFile("first.txt", "first\n", "first")
				active = enqueueUpdateJob(t, original.Endpoint(), repo.Path(), sha)
				waitForUpdateJobStatus(t, original.Endpoint(), active.ID, storage.JobStatusRunning, 10*time.Second)
				if pausing || socketActivated {
					queued = enqueueUpdateJob(t, original.Endpoint(), repo.Path(), repo.CommitFile("second.txt", "second\n", "second"))
				}
			}
			if socketActivated {
				if scenario == "socket vanished pause" {
					installRoborev(t, newBinary, link)
					assertVanishedSocketPauseRefused(t, original, unit, dataDir, releaseReview, queued)
				} else {
					assertSocketReplacementKept(t, original, unit, listen, dataDir, releaseReview, queued)
				}
				return
			}
			cliBinary := link
			if stableLink {
				require.NoError(t, os.Symlink(newBinary, link+".next"))
				require.NoError(t, os.Rename(link+".next", link))
				require.NoError(t, os.Remove(oldTarget))
				output, err := exec.CommandContext(t.Context(), "systemctl", "--user", "show", "--property=ExecStart", unit).Output()
				require.NoError(t, err)
				assert.Contains(t, string(output), "ExecStart={ path="+link+" ; argv[]=", "systemd must retain the configured link after retargeting")
			} else {
				installRoborev(t, newBinary, link)
			}
			if scenario == "restart gap" {
				command, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", original.PID))
				require.NoError(t, err)
				require.Contains(t, string(command), link)
				process, err := os.FindProcess(original.PID)
				require.NoError(t, err)
				require.NoError(t, process.Kill())
				// Wait for our unit to enter its real RestartSec gap and reap the old PID.
				require.Eventually(t, func() bool {
					state, err := exec.CommandContext(t.Context(), "systemctl", "--user", "show", "--property=SubState", "--value", unit).Output()
					_, statErr := os.Stat(fmt.Sprintf("/proc/%d", original.PID))
					return err == nil && strings.TrimSpace(string(state)) == "auto-restart" && os.IsNotExist(statErr)
				}, time.Second, 10*time.Millisecond)
				oldStart := lifecycle.StartDaemonForEnsure
				t.Cleanup(func() { lifecycle.StartDaemonForEnsure = oldStart })
				detached := 0
				lifecycle.StartDaemonForEnsure = func() error { detached++; return nil }
				require.NoError(t, lifecycle.RecoverDaemon(original, os.ErrNotExist, false))
				assert.Zero(t, detached)
				replacement, err := daemonapi.GetAnyRunningDaemon()
				require.NoError(t, err)
				assert.NotEqual(t, original.PID, replacement.PID)
				assertDaemonUpdateVersion(t, replacement.Endpoint(), "v-new")
				assert.Equal(t, replacement.PID, serviceMainPIDForTest(t, unit))
				return
			}
			// Starting the daemon checks for an upgrade; status only observes it.
			cli := exec.CommandContext(t.Context(), cliBinary, "daemon", "start")
			if pausing {
				cli = exec.CommandContext(t.Context(), cliBinary, "pause")
			} else if scenario == "daemon start" {
				// An unsupported unit must still be readable without recovery.
				cli = exec.CommandContext(t.Context(), cliBinary, "status", "--json")
			}
			if scenario == "missing bus environment" {
				for _, entry := range os.Environ() {
					if !strings.HasPrefix(entry, "DBUS_SESSION_BUS_ADDRESS=") && !strings.HasPrefix(entry, "XDG_RUNTIME_DIR=") {
						cli.Env = append(cli.Env, entry)
					}
				}
			}
			var stdout bytes.Buffer
			var stderr clitest.SyncBuffer
			cli.Stdout, cli.Stderr = &stdout, &stderr
			if scenario == "daemon start" {
				require.NoError(t, cli.Run())
				var result statusJSONResult
				require.NoError(t, json.Unmarshal(stdout.Bytes(), &result))
				assert.True(t, result.Running)
				assert.Empty(t, result.Error)
				pauseOutput, pauseErr := exec.CommandContext(t.Context(), cliBinary, "pause").CombinedOutput()
				require.NoError(t, pauseErr, "%s", pauseOutput)
				assert.Contains(t, string(pauseOutput), "systemctl --user restart "+unit)
				current, err := daemonapi.GetAnyRunningDaemon()
				require.NoError(t, err)
				assert.Equal(t, original.PID, current.PID, "unsupported responsive units keep their daemon")
				status, err := current.Endpoint().APIClient(time.Second).GetStatus(t.Context())
				require.NoError(t, err)
				assert.True(t, status.QueuePaused)
				restartOutput, restartErr := exec.CommandContext(t.Context(), cliBinary, "daemon", "restart").CombinedOutput()
				require.Error(t, restartErr)
				assert.Contains(t, string(restartOutput), "systemctl --user restart "+unit)
				current, err = daemonapi.GetAnyRunningDaemon()
				require.NoError(t, err)
				assert.Equal(t, original.PID, current.PID, "restart refuses an unsupported unit before shutdown")
				return
			}
			if pausing {
				require.NoError(t, cli.Start())
				defer cli.Process.Kill()
				// The pause CLI persists its state before the old daemon drains.
				require.Eventually(t, func() bool { return strings.Contains(stderr.String(), "Waiting for daemon shutdown") }, 10*time.Second, 10*time.Millisecond)
				status, err := original.Endpoint().APIClient(time.Second).GetStatus(t.Context())
				require.NoError(t, err)
				assert.True(t, status.QueuePaused)
				require.NoError(t, os.WriteFile(releaseReview, nil, 0o600))
				require.NoError(t, cli.Wait(), "%s", stderr.String())
			} else if scenario == "selection advances" {
				// Observe graceful shutdown before advancing the shared selection again.
				db, err := storage.OpenReadOnly(filepath.Join(dataDir, "reviews.db"))
				require.NoError(t, err)
				defer db.Close()
				require.NoError(t, cli.Start())
				waitForShutdownDrain(t, db)
				installRoborev(t, oldBinary, link)
				second := exec.CommandContext(t.Context(), link, "daemon", "start")
				require.NoError(t, second.Start())
				defer second.Process.Kill()
				require.NoError(t, os.WriteFile(releaseReview, nil, 0o600))
				require.NoError(t, cli.Wait(), "%s", stderr.String())
				require.NoError(t, second.Wait())
			} else {
				err = cli.Run()
				require.NoError(t, err, "%s", stderr.String())
			}
			replacement, err := daemonapi.GetAnyRunningDaemon()
			require.NoError(t, err)
			assert.NotEqual(t, original.PID, replacement.PID)
			expectedVersion := "v-new"
			if scenario == "selection advances" {
				expectedVersion = "v-old"
			}
			assertDaemonUpdateVersion(t, replacement.Endpoint(), expectedVersion)
			if pausing {
				status, err := replacement.Endpoint().APIClient(time.Second).GetStatus(t.Context())
				require.NoError(t, err)
				assert.True(t, status.QueuePaused)
				assert.Equal(t, storage.JobStatusQueued, getUpdateJob(t, replacement.Endpoint(), queued.ID).Status)
				output, err := exec.CommandContext(t.Context(), link, "unpause").CombinedOutput()
				require.NoError(t, err, "%s", output)
				waitForUpdateJobStatus(t, replacement.Endpoint(), queued.ID, storage.JobStatusDone, 10*time.Second)
			}
			if scenario == "selection advances" {
				waitForUpdateJobStatus(t, replacement.Endpoint(), active.ID, storage.JobStatusDone, 10*time.Second)
			}
			output, err = exec.CommandContext(t.Context(), "systemctl", "--user", "start", unit).CombinedOutput()
			require.NoError(t, err, "%s", output)
			assert.Equal(t, replacement.PID, serviceMainPIDForTest(t, unit))
		})
	}
}

// assertUnitReplacement checks that a new daemon runs as the unit's main
// process, so it outlives the command that restarted it.
func assertUnitReplacement(t *testing.T, original *daemonapi.RuntimeInfo, unit, version string) {
	t.Helper()
	replacement, err := daemonapi.GetAnyRunningDaemon()
	require.NoError(t, err)
	assert.NotEqual(t, original.PID, replacement.PID)
	assert.Equal(t, replacement.PID, serviceMainPIDForTest(t, unit))
	assertDaemonUpdateVersion(t, replacement.Endpoint(), version)
	runtimes, err := daemonapi.ListJudgedRuntimes()
	require.NoError(t, err)
	assert.Len(t, runtimes, 1)
}

// assertUpdateThroughUnit runs the update command in process with the release
// download replaced by installing newBinary at the unit's ExecStart path.
func assertUpdateThroughUnit(t *testing.T, original *daemonapi.RuntimeInfo, unit, link, newBinary string) {
	t.Helper()
	info := stubUpdateCommand(t)
	info.LatestVersion = "v-new"
	lifecycle.ListAllRuntimes = daemonapi.ListJudgedRuntimes
	performUpdateForCommand = func(context.Context, *update.UpdateInfo, update.Reporter) error {
		installRoborev(t, newBinary, link)
		return nil
	}
	oldFind := lifecycle.FindDaemonService
	t.Cleanup(func() { lifecycle.FindDaemonService = oldFind })
	// The test executable stands in for the installed CLI at this seam.
	lifecycle.FindDaemonService = func(ctx context.Context, pid int) (*lifecycle.DaemonService, error) {
		owner, err := lifecycle.LookupDaemonService(ctx, pid)
		if owner != nil {
			path, pathErr := os.Executable()
			require.NoError(t, pathErr)
			owner.Executable = path
		}
		return owner, err
	}
	var out bytes.Buffer
	require.NoError(t, runControlledUpdate(t.Context(), strings.NewReader(""), &out, info, filepath.Dir(link), policyWait, true, false), "%s", out.String())
	assert.Contains(t, out.String(), "restarted (v-new)")
	assertUnitReplacement(t, original, unit, "v-new")
}

func assertVanishedSocketPauseRefused(t *testing.T, original *daemonapi.RuntimeInfo, unit, dataDir, releaseReview string, queued storage.ReviewJob) {
	t.Helper()
	db, err := storage.OpenReadOnly(filepath.Join(dataDir, "reviews.db"))
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, db.Close()) })
	oldFind, oldDiscovery, oldPause := lifecycle.FindDaemonService, lifecycle.GetAnyRunningDaemonForStart, lifecycle.PendingStartPause
	t.Cleanup(func() {
		lifecycle.FindDaemonService, lifecycle.GetAnyRunningDaemonForStart, lifecycle.PendingStartPause = oldFind, oldDiscovery, oldPause
	})
	lifecycle.FindDaemonService = func(ctx context.Context, pid int) (*lifecycle.DaemonService, error) {
		owner, err := lifecycle.LookupDaemonService(ctx, pid)
		if owner != nil {
			owner.Executable = "/proc/self/exe"
		}
		return owner, err
	}
	missed := false
	lifecycle.GetAnyRunningDaemonForStart = func(ctx context.Context) (*daemonapi.RuntimeInfo, error) {
		if !missed {
			// The real daemon exits after ownership is captured. Its socket
			// remains active, and its queued review has not been claimed.
			stopDuringHeldReview(t, db, original, releaseReview)
			missed = true
			return nil, os.ErrNotExist
		}
		return daemonapi.GetAnyRunningDaemonContext(ctx)
	}
	paused := true
	lifecycle.PendingStartPause = &paused
	err = lifecycle.RecoverDaemon(original, nil, false)
	assert.ErrorContains(t, err, "run systemctl --user start "+unit+", then retry roborev pause")
	assert.Zero(t, serviceMainPIDForTest(t, unit), "failed pause must leave the activation socket untouched")
	job, err := db.GetJobByID(queued.ID)
	require.NoError(t, err)
	assert.Equal(t, storage.JobStatusQueued, job.Status, "pause failure must leave the queued review unclaimed")
}

// stopDuringHeldReview stops a daemon that is running a held review and leaves
// its queued reviews unclaimed.
func stopDuringHeldReview(t *testing.T, db *storage.DB, info *daemonapi.RuntimeInfo, releaseReview string) {
	t.Helper()
	killed := make(chan error, 1)
	go func() { killed <- daemonapi.KillDaemon(info) }()
	// Release the active review only when the daemon drains, so its worker
	// cannot claim the queued review.
	waitForShutdownDrain(t, db)
	require.NoError(t, os.WriteFile(releaseReview, nil, 0o600))
	require.NoError(t, <-killed)
}

// waitForShutdownDrain waits until the daemon, a separate process, has closed
// its SQLite claim gate, which it does before it waits for running reviews.
func waitForShutdownDrain(t *testing.T, db *storage.DB) {
	t.Helper()
	require.Eventually(t, func() bool {
		draining, err := db.IsShutdownDraining()
		return err == nil && draining
	}, 15*time.Second, 10*time.Millisecond)
}

// assertSocketReplacementKept triggers socket activation after the old daemon
// exits and before recovery starts the unit.
func assertSocketReplacementKept(t *testing.T, original *daemonapi.RuntimeInfo, unit, listen, dataDir, releaseReview string, queued storage.ReviewJob) {
	t.Helper()
	db, err := storage.OpenReadOnly(filepath.Join(dataDir, "reviews.db"))
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, db.Close()) })
	// The test binary is not the service executable; accept its installation.
	oldFind, oldDrain := lifecycle.FindDaemonService, lifecycle.DrainManagedDaemon
	t.Cleanup(func() { lifecycle.FindDaemonService, lifecycle.DrainManagedDaemon = oldFind, oldDrain })
	lifecycle.FindDaemonService = func(ctx context.Context, pid int) (*lifecycle.DaemonService, error) {
		owner, err := lifecycle.LookupDaemonService(ctx, pid)
		if owner != nil {
			owner.Executable = "/proc/self/exe"
		}
		return owner, err
	}
	var activated int
	lifecycle.DrainManagedDaemon = func(info *daemonapi.RuntimeInfo) error {
		stopDuringHeldReview(t, db, info, releaseReview)
		job, err := db.GetJobByID(queued.ID)
		require.NoError(t, err)
		assert.Equal(t, storage.JobStatusQueued, job.Status, "the old daemon must leave the queued review to its replacement")
		conn, err := (&net.Dialer{}).DialContext(t.Context(), "unix", listen)
		require.NoError(t, err)
		defer conn.Close()
		// systemd starts the replacement in a separate process.
		require.Eventually(t, func() bool {
			activated = serviceMainPIDForTest(t, unit)
			return activated != 0 && activated != original.PID
		}, 15*time.Second, 10*time.Millisecond)
		require.Eventually(t, func() bool {
			current, err := daemonapi.GetAnyRunningDaemon()
			return err == nil && current.PID == activated
		}, 15*time.Second, 10*time.Millisecond)
		return nil
	}
	require.NoError(t, lifecycle.RecoverDaemon(original, nil, false))
	assert.Equal(t, activated, serviceMainPIDForTest(t, unit), "recovery must keep the activated replacement")
	replacement, err := daemonapi.GetAnyRunningDaemon()
	require.NoError(t, err)
	assert.Equal(t, activated, replacement.PID)
	waitForUpdateJobStatus(t, replacement.Endpoint(), queued.ID, storage.JobStatusDone, 15*time.Second)
	assert.Equal(t, activated, serviceMainPIDForTest(t, unit))
}
