//go:build linux && integration

package main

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
	"go.kenn.io/roborev/internal/daemon"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

func serviceMainPIDForTest(t *testing.T, unit string) int {
	t.Helper()
	output, err := exec.CommandContext(t.Context(), "systemctl", "--user", "show", "--property=MainPID", "--value", unit).CombinedOutput()
	require.NoError(t, err, "%s", output)
	pid, err := strconv.Atoi(strings.TrimSpace(string(output)))
	require.NoError(t, err)
	return pid
}

func TestBadSelectedDatabaseKeepsRunningDaemonIntegration(t *testing.T) {
	stubServiceRecovery(t)
	dataDir := os.Getenv("ROBOREV_DATA_DIR")
	binary, err := buildVersionedUpdateDaemon(t.Context(), dataDir, "roborev", "test")
	require.NoError(t, err)
	configPath := filepath.Join(dataDir, "config.toml")
	require.NoError(t, os.WriteFile(configPath, nil, 0o600))
	original := startIsolatedUpdateDaemon(t, binary, dataDir, filepath.Join(dataDir, "reviews.db"), configPath)
	badPath := filepath.Join(dataDir, "bad.db")
	require.NoError(t, os.WriteFile(badPath, []byte("invalid database contents"), 0o600))
	findDaemonService = func(_ context.Context, pid int) (*daemonService, error) {
		if pid == os.Getpid() {
			return ownedDaemonService(t), nil
		}
		return nil, nil
	}
	cmd := daemonRunCmd()
	cmd.SetArgs([]string{"--db", badPath, "--config", configPath})
	require.ErrorContains(t, cmd.ExecuteContext(t.Context()), "failed to open database")
	assert.True(t, daemon.IsDaemonAlive(original.endpoint))
}

func TestHeldDatabaseTakeoverStartsDaemonIntegration(t *testing.T) {
	stubServiceRecovery(t)
	dataDir := os.Getenv("ROBOREV_DATA_DIR")
	binary, err := buildVersionedUpdateDaemon(t.Context(), dataDir, "roborev", "test")
	require.NoError(t, err)
	configPath := filepath.Join(dataDir, "config.toml")
	require.NoError(t, os.WriteFile(configPath, nil, 0o600))
	dbPath := filepath.Join(dataDir, "reviews.db")
	original := startIsolatedUpdateDaemon(t, binary, dataDir, dbPath, configPath)
	findDaemonService = func(_ context.Context, pid int) (*daemonService, error) {
		if pid == os.Getpid() {
			return ownedDaemonService(t), nil
		}
		return nil, nil
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	cmd := daemonRunCmd()
	cmd.SetArgs([]string{"--db", dbPath, "--config", configPath, "--addr", "127.0.0.1:0"})
	go func() { done <- cmd.ExecuteContext(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			assert.NoError(t, err)
		case <-time.After(10 * time.Second):
			assert.Fail(t, "daemon did not stop")
		}
	})
	// The old and replacement daemons run in separate processes.
	require.Eventually(t, func() bool {
		info, err := daemon.ReadRuntimeForPID(os.Getpid())
		return err == nil && daemon.IsDaemonAlive(info.Endpoint())
	}, 30*time.Second, 50*time.Millisecond)
	waitForIsolatedUpdateDaemonExit(t, original, 10*time.Second)
}

func TestServiceTakeoverRacesCLIStartIntegration(t *testing.T) {
	stubServiceRecovery(t)
	dataDir := os.Getenv("ROBOREV_DATA_DIR")
	binary, err := buildVersionedUpdateDaemon(t.Context(), dataDir, "roborev", "test")
	require.NoError(t, err)
	configPath := filepath.Join(dataDir, "config.toml")
	require.NoError(t, os.WriteFile(configPath, []byte("server_addr = \"127.0.0.1:0\"\n"), 0o600))
	dbPath := filepath.Join(dataDir, "reviews.db")
	original := startIsolatedUpdateDaemon(t, binary, dataDir, dbPath, configPath)
	findDaemonService = func(_ context.Context, pid int) (*daemonService, error) {
		if pid == os.Getpid() {
			return ownedDaemonService(t), nil
		}
		return nil, nil
	}
	launched := make(chan struct{})
	startDaemonDetached = func(ctx context.Context, opts detachedDaemonOptions) error {
		opts.Executable = binary
		opts.RefuseEphemeral = false
		err := startDetachedDaemon(ctx, opts)
		close(launched)
		return err
	}
	cliDone := make(chan error, 1)
	drainManagedDaemon = func(info *daemon.RuntimeInfo) error {
		if err := daemon.KillDaemon(info); err != nil {
			return err
		}
		go func() { cliDone <- startDaemon() }()
		select {
		case <-launched:
		case <-time.After(10 * time.Second):
			return fmt.Errorf("CLI did not launch a daemon")
		}
		// The competing start runs in another process and may acquire the locks.
		select {
		case err := <-cliDone:
			cliDone <- err
		case <-time.After(2 * time.Second):
		}
		return nil
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	cmd := daemonRunCmd()
	cmd.SetArgs([]string{"--db", dbPath, "--config", configPath, "--addr", "127.0.0.1:0"})
	go func() { done <- cmd.ExecuteContext(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			assert.Fail(t, "service daemon did not stop")
		}
		if info, err := daemon.GetAnyRunningDaemon(); err == nil && info.PID != os.Getpid() {
			_ = daemon.KillDaemon(info)
		}
	})
	// The service publishes a runtime only after taking the database and log locks.
	require.Eventually(t, func() bool {
		info, err := daemon.ReadRuntimeForPID(os.Getpid())
		return err == nil && daemon.IsDaemonAlive(info.Endpoint())
	}, 15*time.Second, 50*time.Millisecond)
	require.NoError(t, <-cliDone)
	waitForIsolatedUpdateDaemonExit(t, original, 10*time.Second)
}

func TestSystemdTakeOverUnmanagedDaemonIntegration(t *testing.T) {
	if _, err := exec.LookPath("systemctl"); err != nil {
		t.Skip("systemctl unavailable")
	}
	if err := exec.CommandContext(t.Context(), "systemctl", "--user", "show-environment").Run(); err != nil {
		t.Skip("user manager unavailable")
	}
	dataDir := t.TempDir()
	t.Setenv("ROBOREV_DATA_DIR", dataDir)
	binary, err := buildVersionedUpdateDaemon(t.Context(), dataDir, "roborev", "test")
	require.NoError(t, err)
	script := writeSlowUpdateAgent(t, dataDir)
	release := filepath.Join(dataDir, "release")
	holdUpdateAgent(t, script, release)
	configPath := filepath.Join(dataDir, "config.toml")
	require.NoError(t, os.WriteFile(configPath, []byte("max_workers = 1\ncodex_cmd = "+strconv.Quote(script)+"\n"), 0o600))
	socketDir, err := os.MkdirTemp(os.Getenv("XDG_RUNTIME_DIR"), "roborev-socket-")
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, os.RemoveAll(socketDir)) })
	addr := "unix://" + filepath.Join(socketDir, "daemon.sock")
	original := startIsolatedUpdateDaemon(t, binary, dataDir, filepath.Join(dataDir, "reviews.db"), configPath, addr)
	repo := testutil.NewGitRepo(t)
	active := enqueueUpdateJob(t, original.endpoint, repo.Path(), repo.CommitFile("first.txt", "first\n", "first"))
	waitForUpdateJobStatus(t, original.endpoint, active.ID, storage.JobStatusRunning, 10*time.Second)
	queued := enqueueUpdateJob(t, original.endpoint, repo.Path(), repo.CommitFile("second.txt", "second\n", "second"))
	_, err = original.endpoint.APIClient(0).PauseQueueWithResponse(t.Context())
	require.NoError(t, err)
	unit := fmt.Sprintf("roborev-test-takeover-%d.service", os.Getpid())
	unitDir := filepath.Join(os.Getenv("XDG_RUNTIME_DIR"), "systemd", "user")
	if !filepath.IsAbs(unitDir) {
		t.Skip("XDG_RUNTIME_DIR unavailable")
	}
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
	require.NoError(t, os.WriteFile(release, nil, 0o600))
	require.NoError(t, starter.Wait(), "%s", output.String())
	waitForIsolatedUpdateDaemonExit(t, original, 10*time.Second)
	info, err := daemon.GetAnyRunningDaemon()
	require.NoError(t, err)
	assert.Equal(t, serviceMainPIDForTest(t, unit), info.PID)
	out, err := exec.CommandContext(t.Context(), "systemctl", "--user", "show", "--property=NRestarts", "--value", unit).Output()
	require.NoError(t, err)
	assert.Equal(t, "0", strings.TrimSpace(string(out)))
	waitForUpdateJobStatus(t, info.Endpoint(), active.ID, storage.JobStatusDone, 10*time.Second)
	waitForUpdateJobStatus(t, info.Endpoint(), queued.ID, storage.JobStatusQueued, 10*time.Second)
}

func TestSystemdCLIRecoveryIntegration(t *testing.T) {
	if _, err := exec.LookPath("systemctl"); err != nil {
		t.Skip("systemctl unavailable")
	}
	if err := exec.CommandContext(t.Context(), "systemctl", "--user", "show-environment").Run(); err != nil {
		t.Skip("user manager unavailable")
	}
	oldBinary, newBinary := versionedUpdateDaemonBinaries(t)
	for _, scenario := range []string{"path with spaces", "pause", "restart gap", "daemon start", "simple", "missing bus environment", "selection advances", "socket responsive", "socket vanished pause"} {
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
			if pausing || scenario == "socket vanished pause" {
				holdUpdateAgent(t, script, releaseReview)
			}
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
				if info, err := daemon.GetAnyRunningDaemon(); err == nil {
					assert.NoError(t, daemon.KillDaemon(info))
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
			var original *daemon.RuntimeInfo
			// The daemon publishes its runtime record from a separate process.
			require.Eventually(t, func() bool {
				original, err = daemon.GetAnyRunningDaemon()
				return err == nil
			}, 15*time.Second, 50*time.Millisecond)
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
					assertSocketReplacementKept(t, original, unit, listen, queued)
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
				oldStart := startDaemonForEnsure
				t.Cleanup(func() { startDaemonForEnsure = oldStart })
				detached := 0
				startDaemonForEnsure = func() error { detached++; return nil }
				require.NoError(t, recoverDaemon(original, os.ErrNotExist, false))
				assert.Zero(t, detached)
				replacement, err := daemon.GetAnyRunningDaemon()
				require.NoError(t, err)
				assert.NotEqual(t, original.PID, replacement.PID)
				assertDaemonUpdateVersion(t, replacement.Endpoint(), "v-new")
				assert.Equal(t, replacement.PID, serviceMainPIDForTest(t, unit))
				return
			}
			cli := exec.CommandContext(t.Context(), cliBinary, "status", "--json")
			if pausing {
				cli = exec.CommandContext(t.Context(), cliBinary, "pause")
			}
			if scenario == "missing bus environment" {
				for _, entry := range os.Environ() {
					if !strings.HasPrefix(entry, "DBUS_SESSION_BUS_ADDRESS=") && !strings.HasPrefix(entry, "XDG_RUNTIME_DIR=") {
						cli.Env = append(cli.Env, entry)
					}
				}
			}
			var stdout bytes.Buffer
			var stderr syncBuffer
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
				current, err := daemon.GetAnyRunningDaemon()
				require.NoError(t, err)
				assert.Equal(t, original.PID, current.PID, "unsupported responsive units keep their daemon")
				status, err := current.Endpoint().APIClient(time.Second).GetStatus(t.Context())
				require.NoError(t, err)
				assert.True(t, status.QueuePaused)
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
				require.NoError(t, cli.Start())
				require.Eventually(t, func() bool { return strings.Contains(stderr.String(), "Waiting for daemon shutdown") }, 10*time.Second, 10*time.Millisecond)
				installRoborev(t, oldBinary, link)
				second := exec.CommandContext(t.Context(), link, "status", "--json")
				require.NoError(t, second.Start())
				defer second.Process.Kill()
				require.NoError(t, cli.Wait(), "%s", stderr.String())
				require.NoError(t, second.Wait())
			} else {
				err = cli.Run()
				require.NoError(t, err, "%s", stderr.String())
			}
			if !pausing {
				var result statusJSONOutput
				require.NoError(t, json.Unmarshal(stdout.Bytes(), &result))
				assert.True(t, result.Running)
			}
			replacement, err := daemon.GetAnyRunningDaemon()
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

func assertVanishedSocketPauseRefused(t *testing.T, original *daemon.RuntimeInfo, unit, dataDir, releaseReview string, queued storage.ReviewJob) {
	t.Helper()
	db, err := storage.OpenReadOnly(filepath.Join(dataDir, "reviews.db"))
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, db.Close()) })
	oldFind, oldDiscovery, oldPause := findDaemonService, getAnyRunningDaemonForStart, pendingStartPause
	t.Cleanup(func() {
		findDaemonService, getAnyRunningDaemonForStart, pendingStartPause = oldFind, oldDiscovery, oldPause
	})
	findDaemonService = func(ctx context.Context, pid int) (*daemonService, error) {
		owner, err := lookupDaemonService(ctx, pid)
		if owner != nil {
			owner.executable = "/proc/self/exe"
		}
		return owner, err
	}
	missed := false
	getAnyRunningDaemonForStart = func(ctx context.Context) (*daemon.RuntimeInfo, error) {
		if !missed {
			// The real daemon exits after ownership is captured. Its socket
			// remains active, and its queued review has not been claimed.
			killed := make(chan error, 1)
			go func() { killed <- daemon.KillDaemon(original) }()
			// The daemon is a separate process that closes its SQLite claim
			// gate before draining. Release the active review only after
			// that, so the worker cannot claim the queued review.
			require.Eventually(t, func() bool {
				draining, err := db.IsShutdownDraining()
				return err == nil && draining
			}, 15*time.Second, 10*time.Millisecond)
			require.NoError(t, os.WriteFile(releaseReview, nil, 0o600))
			require.NoError(t, <-killed)
			missed = true
			return nil, os.ErrNotExist
		}
		return daemon.GetAnyRunningDaemonContext(ctx)
	}
	paused := true
	pendingStartPause = &paused
	err = recoverDaemon(original, nil, false)
	assert.ErrorContains(t, err, "run systemctl --user start "+unit+", then retry roborev pause")
	assert.Zero(t, serviceMainPIDForTest(t, unit), "failed pause must leave the activation socket untouched")
	job, err := db.GetJobByID(queued.ID)
	require.NoError(t, err)
	assert.Equal(t, storage.JobStatusQueued, job.Status, "pause failure must leave the queued review unclaimed")
}

// assertSocketReplacementKept triggers socket activation after the old daemon
// exits and before recovery starts the unit.
func assertSocketReplacementKept(t *testing.T, original *daemon.RuntimeInfo, unit, listen string, queued storage.ReviewJob) {
	t.Helper()
	// The test binary is not the service executable; accept its installation.
	oldFind, oldDrain := findDaemonService, drainManagedDaemon
	t.Cleanup(func() { findDaemonService, drainManagedDaemon = oldFind, oldDrain })
	findDaemonService = func(ctx context.Context, pid int) (*daemonService, error) {
		owner, err := lookupDaemonService(ctx, pid)
		if owner != nil {
			owner.executable = "/proc/self/exe"
		}
		return owner, err
	}
	var activated int
	drainManagedDaemon = func(info *daemon.RuntimeInfo) error {
		if err := daemon.KillDaemon(info); err != nil {
			return err
		}
		conn, err := (&net.Dialer{}).DialContext(t.Context(), "unix", listen)
		require.NoError(t, err)
		defer conn.Close()
		// systemd starts the replacement in a separate process.
		require.Eventually(t, func() bool {
			activated = serviceMainPIDForTest(t, unit)
			return activated != 0 && activated != original.PID
		}, 15*time.Second, 10*time.Millisecond)
		require.Eventually(t, func() bool {
			current, err := daemon.GetAnyRunningDaemon()
			return err == nil && current.PID == activated
		}, 15*time.Second, 10*time.Millisecond)
		return nil
	}
	require.NoError(t, recoverDaemon(original, nil, false))
	assert.Equal(t, activated, serviceMainPIDForTest(t, unit), "recovery must keep the activated replacement")
	replacement, err := daemon.GetAnyRunningDaemon()
	require.NoError(t, err)
	assert.Equal(t, activated, replacement.PID)
	waitForUpdateJobStatus(t, replacement.Endpoint(), queued.ID, storage.JobStatusDone, 15*time.Second)
	assert.Equal(t, activated, serviceMainPIDForTest(t, unit))
}
