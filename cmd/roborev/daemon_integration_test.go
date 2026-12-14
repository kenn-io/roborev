//go:build integration

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/daemon"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

func TestDaemonRunStartsAndShutdownsCleanly(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("skipping daemon integration test on Windows due to file locking differences")
	}

	// Mock setupSignalHandler to verify cleanup
	var cleanupCalled bool
	origSetupSignalHandler := setupSignalHandler
	setupSignalHandler = func() (chan os.Signal, func()) {
		// Return a dummy channel that will never fire signals
		sigCh := make(chan os.Signal, 1)
		return sigCh, func() {
			cleanupCalled = true
		}
	}
	defer func() { setupSignalHandler = origSetupSignalHandler }()

	dbPath, configPath := setupTestDaemon(t)

	// Create context for cancellation
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	// Create the daemon run command with custom flags
	// Use an ephemeral port (0) to avoid conflicts with production.
	cmd := daemonRunCmd()
	cmd.SetContext(ctx)
	cmd.SetArgs([]string{
		"--db", dbPath,
		"--config", configPath,
		"--addr", "127.0.0.1:0",
	})

	// Run daemon in goroutine
	errCh := make(chan error, 1)
	go func() {
		errCh <- cmd.Execute()
	}()

	// Wait for daemon to start (check if DB file is created)
	if !waitFor(t, 5*time.Second, func() bool {
		_, err := os.Stat(dbPath)
		return err == nil
	}) {
		require.Condition(t, func() bool {
			return false
		}, "timed out waiting for database creation")
	}

	// Verify DB was created (redundant with waitFor success, but keeps original intent)
	if _, err := os.Stat(dbPath); os.IsNotExist(err) {
		require.Condition(t, func() bool {
			return false
		}, "expected database to be created")
	}

	// Check that daemon didn't exit early with an error
	select {
	case err := <-errCh:
		require.Condition(t, func() bool {
			return false
		}, "daemon exited unexpectedly: %v", err)
	case <-time.After(100 * time.Millisecond):
		// Daemon is still running - good
	}

	// Wait for daemon to be fully started and responsive.
	// Use longer timeout for race detector which adds significant overhead.
	myPID := os.Getpid()

	if !waitForDaemonReady(t, 30*time.Second, myPID) {
		// Provide more context for debugging CI failures
		runtimes, _ := daemon.ListAllRuntimes()
		require.Condition(t, func() bool {
			return false
		}, "daemon did not create runtime file or is not responding (myPID=%d, found %d runtimes)", myPID, len(runtimes))
	}

	// Trigger shutdown via context cancellation instead of sending OS signal
	cancel()

	// Wait for daemon to exit (longer timeout for race detector)
	select {
	case <-errCh:
		// Daemon exited - good
		if !cleanupCalled {
			assert.Condition(t, func() bool {
				return false
			}, "expected signal.Stop (cleanup) to be called")
		}
	case <-time.After(10 * time.Second):
		require.Condition(t, func() bool {
			return false
		}, "daemon did not exit within 10 second timeout")
	}
}

func setupTestDaemon(t *testing.T) (string, string) {
	t.Helper()

	// Use temp directories for isolation
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "test.db")
	configPath := filepath.Join(tmpDir, "config.toml")

	// Isolate runtime dir to avoid writing to the real daemon runtime store.
	t.Setenv("ROBOREV_DATA_DIR", tmpDir)

	// Write minimal config
	if err := os.WriteFile(configPath, []byte(`max_workers = 1`), 0o644); err != nil {
		require.Condition(t, func() bool {
			return false
		}, "write config: %v", err)
	}

	return dbPath, configPath
}

func waitFor(t *testing.T, timeout time.Duration, check func() bool) bool {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if check() {
			return true
		}
		time.Sleep(50 * time.Millisecond) //nolint:kennlint // sleeptest: daemon startup shows only through its files and HTTP endpoint
	}
	return false
}

func waitForDaemonReady(t *testing.T, timeout time.Duration, pid int) bool {
	t.Helper()
	return waitFor(t, timeout, func() bool {
		runtimes, err := daemon.ListAllRuntimes()
		if err == nil {
			for _, rt := range runtimes {
				if rt.PID == pid && daemon.IsDaemonAlive(rt.Endpoint()) {
					return true
				}
			}
		}
		return false
	})
}

func TestDaemonShutdownBySignal(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("skipping signal test on Windows")
	}

	dbPath, configPath := setupTestDaemon(t)
	tmpDir := filepath.Dir(dbPath) // Extract isolated temp dir for binary build

	// 1. Build a test binary
	binPath := filepath.Join(tmpDir, "roborev-test")
	// Use "." since we are in cmd/roborev package. The built daemon runs in a
	// subprocess, so compile kit's test telemetry disable tag into that binary.
	buildCmd := exec.CommandContext(t.Context(), "go", "build", "-o", binPath, ".")
	if out, err := buildCmd.CombinedOutput(); err != nil {
		require.Condition(t, func() bool {
			return false
		}, "failed to build test binary: %v\n%s", err, out)
	}

	// 2. Start daemon in subprocess
	// Use an ephemeral port (0) to avoid conflicts
	cmd := exec.CommandContext(t.Context(), binPath, "daemon", "run",
		"--db", dbPath,
		"--config", configPath,
		"--addr", "127.0.0.1:0",
	)
	// Important: Set ROBOREV_DATA_DIR so it writes runtime files under our tmpDir
	cmd.Env = append(os.Environ(), "ROBOREV_DATA_DIR="+tmpDir)

	// Capture output for debugging. Use syncBuffer: assertion message
	// arguments call String() while the exec copy goroutine still writes.
	outputBuffer := new(syncBuffer)
	cmd.Stdout = outputBuffer
	cmd.Stderr = outputBuffer

	if err := cmd.Start(); err != nil {
		require.Condition(t, func() bool {
			return false
		}, "failed to start daemon: %v", err)
	}

	// Ensure cleanup in case of failure
	done := make(chan error, 1)
	go func() {
		done <- cmd.Wait()
	}()

	t.Cleanup(func() {
		if cmd.ProcessState == nil || !cmd.ProcessState.Exited() {
			_ = cmd.Process.Kill()
			select {
			case <-done:
			case <-time.After(2 * time.Second):
			}
		}
	})

	// 3. Wait for daemon to be ready
	// The daemon writes runtime/daemon.<pid>.json
	daemonJSON := filepath.Join(tmpDir, "runtime", fmt.Sprintf("daemon.%d.json", cmd.Process.Pid))
	// This package runs concurrently with the full repository under the race
	// detector. Daemon startup can spend several seconds opening and migrating
	// its isolated database while the runner is saturated.
	if !waitFor(t, 30*time.Second, func() bool {
		_, err := os.Stat(daemonJSON)
		return err == nil
	}) {
		require.
			// Cleanup handled by defer
			Condition(t, func() bool {
				return false
			}, "timed out waiting for daemon to start (%s not found). Output:\n%s", daemonJSON, outputBuffer.String())
	}

	// 4. Send SIGINT
	if err := cmd.Process.Signal(os.Interrupt); err != nil {
		require.Condition(t, func() bool {
			return false
		}, "failed to send SIGINT: %v", err)
	}

	// 5. Wait for exit

	select {
	case err := <-done:
		if err != nil {
			// Check if it's an exit status error. Ideally exit code 0.
			if exitErr, ok := err.(*exec.ExitError); ok {
				require.Condition(t, func() bool {
					return false
				}, "daemon exited with non-zero status: %v (code %d)", err, exitErr.ExitCode())
			}
			require.Condition(t, func() bool {
				return false
			}, "daemon wait returned error: %v", err)
		}
	case <-time.After(5 * time.Second):
		require.Condition(t, func() bool {
			return false
		}, "timed out waiting for daemon to exit after SIGINT")
	}
}

func TestDaemonSignalCleanup(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("skipping daemon signal test on Windows due to file locking differences")
	}

	// Verify that signal.Stop is called when shutdown
	// is triggered by a signal.
	var cleanupCalled bool
	origSetupSignalHandler := setupSignalHandler
	defer func() { setupSignalHandler = origSetupSignalHandler }()

	// Use a buffered channel so the mock can send sigCh
	// back to the test goroutine without racing.
	sigReady := make(chan chan os.Signal, 1)

	setupSignalHandler = func() (chan os.Signal, func()) {
		sigCh := make(chan os.Signal, 1)
		sigReady <- sigCh
		return sigCh, func() {
			cleanupCalled = true
		}
	}

	dbPath, configPath := setupTestDaemon(t)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	cmd := daemonRunCmd()
	cmd.SetContext(ctx)
	cmd.SetArgs([]string{
		"--db", dbPath,
		"--config", configPath,
		"--addr", "127.0.0.1:0",
	})

	errCh := make(chan error, 1)
	go func() {
		errCh <- cmd.Execute()
	}()

	// The channel establishes that the handler is installed before the signal.
	// Joining Execute establishes that cleanup has finished before inspecting it.
	sigCh := <-sigReady
	sigCh <- os.Interrupt
	require.NoError(t, <-errCh)
	assert.True(t, cleanupCalled, "signal cleanup must run before Execute returns")

}

// syncBuffer is a goroutine-safe bytes.Buffer for capturing subprocess
// output: the exec stdout-copy goroutine writes while assertion message
// arguments read, and those arguments are evaluated even on success.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestDaemonLifecycleEndToEnd exercises the real daemon binary on every OS,
// including Windows: spawn, runtime publication, liveness probe, a
// DB-backed API endpoint, and HTTP shutdown (the production stop path).
// The DB-backed /api/status check is deliberate: a daemon can answer
// /api/ping from memory while every database-backed endpoint hangs, which is
// exactly the "zombie daemon" failure mode from issue #834.
func TestDaemonLifecycleEndToEnd(t *testing.T) {
	dbPath, configPath := setupTestDaemon(t)
	tmpDir := filepath.Dir(dbPath)

	binPath := filepath.Join(tmpDir, "roborev-test")
	if runtime.GOOS == "windows" {
		binPath += ".exe"
	}
	// The built daemon runs in a subprocess, so compile kit's test telemetry
	// disable tag into that binary.
	buildCmd := exec.CommandContext(t.Context(), "go", "build", "-o", binPath, ".")
	out, err := buildCmd.CombinedOutput()
	require.NoError(t, err, "failed to build test binary: %s", out)

	cmd := exec.CommandContext(t.Context(), binPath, "daemon", "run",
		"--db", dbPath,
		"--config", configPath,
		"--addr", "127.0.0.1:0",
	)
	cmd.Env = append(os.Environ(), "ROBOREV_DATA_DIR="+tmpDir)
	outputBuffer := new(syncBuffer)
	cmd.Stdout = outputBuffer
	cmd.Stderr = outputBuffer
	require.NoError(t, cmd.Start(), "failed to start daemon")

	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	t.Cleanup(func() {
		if cmd.ProcessState == nil || !cmd.ProcessState.Exited() {
			_ = cmd.Process.Kill()
			select {
			case <-done:
			case <-time.After(2 * time.Second):
			}
		}
	})

	// Wait for the daemon to publish its runtime record and answer pings.
	pid := cmd.Process.Pid
	startupTimeout := 30 * time.Second
	if runtime.GOOS == "windows" {
		// The Windows CI runner executes all Go packages concurrently. Under that
		// I/O load, opening and migrating the isolated SQLite database can take
		// longer than the normal startup deadline.
		startupTimeout = 2 * time.Minute
	}
	var info *daemon.RuntimeInfo
	require.True(t, waitFor(t, startupTimeout, func() bool {
		read, err := daemon.ReadRuntimeForPID(pid)
		if err != nil {
			return false
		}
		info = read
		return true
	}), "daemon never published a runtime record. Output:\n%s", outputBuffer.String())

	ep := info.Endpoint()
	probe, err := daemon.ProbeDaemon(ep, 5*time.Second)
	require.NoError(t, err, "daemon must answer /api/ping. Output:\n%s", outputBuffer.String())
	assert.Equal(t, pid, probe.PID)

	// A live daemon must serve database-backed endpoints, not just ping.
	client := ep.HTTPClient(10 * time.Second)
	statusRequest, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ep.BaseURL()+"/api/status", nil)
	require.NoError(t, err)
	resp, err := client.Do(statusRequest)
	require.NoError(t, err, "daemon must serve /api/status. Output:\n%s", outputBuffer.String())
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	resp.Body.Close()

	// Stop via HTTP shutdown, the path the CLI uses on every platform.
	shutdownRequest, err := http.NewRequestWithContext(t.Context(), http.MethodPost, ep.BaseURL()+"/api/shutdown", nil)
	require.NoError(t, err)
	shutdownRequest.Header.Set("Content-Type", "application/json")
	resp, err = client.Do(shutdownRequest)
	require.NoError(t, err, "shutdown request failed")
	resp.Body.Close()

	select {
	case <-done:
		// Daemon exited.
	case <-time.After(15 * time.Second):
		require.Fail(t, "daemon did not exit after /api/shutdown", "Output:\n%s", outputBuffer.String())
	}
	assert.False(t, daemon.ProcessExists(pid), "daemon process must be gone after shutdown")
}

type isolatedUpdateDaemon struct {
	cmd      *exec.Cmd
	endpoint daemon.DaemonEndpoint
	done     chan error
	output   *syncBuffer
	waited   bool
}

func TestUpdateDrainCutoverIntegration(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the synthetic review agent is a POSIX shell script")
	}
	oldBinary, newBinary := versionedUpdateDaemonBinaries(t)

	for _, policy := range []runningReviewPolicy{policyWait, policyInterrupt} {
		t.Run(string(policy), func(t *testing.T) {
			dataDir := t.TempDir()
			t.Setenv("ROBOREV_DATA_DIR", dataDir)
			repo := testutil.NewGitRepo(t)
			firstSHA := repo.CommitFile("first.txt", "first\n", "first")
			script := writeSlowUpdateAgent(t, dataDir)
			configPath := filepath.Join(dataDir, "config.toml")
			configBody := fmt.Sprintf("max_workers = 1\ncodex_cmd = %s\n", strconv.Quote(script))
			require.NoError(t, os.WriteFile(configPath, []byte(configBody), 0o600))
			dbPath := filepath.Join(dataDir, "reviews.db")

			old := startIsolatedUpdateDaemon(t, oldBinary, dataDir, dbPath, configPath, "127.0.0.1:0")
			assertDaemonUpdateVersion(t, old.endpoint, "v-old")
			active := enqueueUpdateJob(t, old.endpoint, repo.Path(), firstSHA)
			waitForUpdateJobStatus(t, old.endpoint, active.ID, storage.JobStatusRunning, 10*time.Second)

			session, err := prepareUpdateDaemon(
				t.Context(), old.endpoint, "integration-owner", policy, io.Discard,
			)
			require.NoError(t, err)
			secondSHA := repo.CommitFile("second.txt", "second\n", "second")
			queued := enqueueUpdateJob(t, old.endpoint, repo.Path(), secondSHA)
			// Wall-clock wait: HTTP status from a separately built daemon process.
			assert.Never(t, func() bool {
				job, err := readUpdateJob(t.Context(), old.endpoint, queued.ID)
				return err != nil || job.Status != storage.JobStatusQueued
			}, 250*time.Millisecond, 25*time.Millisecond)

			drainCtx, cancelDrain := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancelDrain()
			require.NoError(t, waitForPreparedDrain(drainCtx, session, io.Discard))
			require.NoError(t, session.shutdown(t.Context()))
			waitForIsolatedUpdateDaemonExit(t, old, 10*time.Second)

			replacement := startIsolatedUpdateDaemon(t, newBinary, dataDir, dbPath, configPath, "127.0.0.1:0")
			assertDaemonUpdateVersion(t, replacement.endpoint, "v-new")
			waitForUpdateJobStatus(t, replacement.endpoint, active.ID, storage.JobStatusDone, 15*time.Second)
			waitForUpdateJobStatus(t, replacement.endpoint, queued.ID, storage.JobStatusDone, 15*time.Second)
			assert.Equal(t, 0, getUpdateJob(t, replacement.endpoint, active.ID).RetryCount)

			shutdownIsolatedUpdateDaemon(t, replacement)
		})
	}
}

var updateDaemonBinaries struct {
	once      sync.Once
	oldBinary string
	newBinary string
	err       error
}

func TestPostCommitKeepsBusyOldDaemon(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the synthetic review agent is a POSIX shell script")
	}
	oldBinary, newBinary := versionedUpdateDaemonBinaries(t)
	dataDir := t.TempDir()
	t.Setenv("ROBOREV_DATA_DIR", dataDir)
	t.Setenv("ROBOREV_SKIP_VERSION_CHECK", "")
	repo := testutil.NewGitRepo(t)
	firstSHA := repo.CommitFile("first.txt", "first\n", "first")
	release := filepath.Join(dataDir, "release")
	script := writeSlowUpdateAgent(t, dataDir)
	holdUpdateAgent(t, script, release)
	configPath := filepath.Join(dataDir, "config.toml")
	require.NoError(t, os.WriteFile(configPath, []byte(fmt.Sprintf("max_workers = 1\ncodex_cmd = %s\n", strconv.Quote(script))), 0o600))
	old := startIsolatedUpdateDaemon(t, oldBinary, dataDir, filepath.Join(dataDir, "reviews.db"), configPath, "127.0.0.1:0")
	t.Cleanup(func() {
		_ = os.WriteFile(release, nil, 0o600)
	})
	active := enqueueUpdateJob(t, old.endpoint, repo.Path(), firstSHA)
	waitForUpdateJobStatus(t, old.endpoint, active.ID, storage.JobStatusRunning, 10*time.Second)
	repo.WriteHook("#!/bin/sh\nexec " + strconv.Quote(newBinary) + " post-commit\n")
	repo.WriteFile("busy.txt", "busy\n")
	repo.Run("add", "busy.txt")
	repo.Run("commit", "-m", "busy")
	busySHA := repo.HeadSHA()
	assertDaemonUpdateVersion(t, old.endpoint, "v-old")
	// Job IDs are sequential in the fresh database: the hook's job follows active.
	busy := getUpdateJob(t, old.endpoint, active.ID+1)
	assert.Equal(t, busySHA, busy.GitRef)
	assert.Equal(t, storage.JobStatusQueued, busy.Status)
	require.NoError(t, os.WriteFile(release, nil, 0o600))
	for _, id := range []int64{active.ID, busy.ID} {
		waitForUpdateJobStatus(t, old.endpoint, id, storage.JobStatusDone, 15*time.Second)
	}
}

func versionedUpdateDaemonBinaries(t *testing.T) (string, string) {
	t.Helper()
	updateDaemonBinaries.once.Do(func() {
		buildDir, err := os.MkdirTemp(os.Getenv("ROBOREV_DATA_DIR"), "roborev-update-binaries-*")
		if err != nil {
			updateDaemonBinaries.err = err
			return
		}
		updateDaemonBinaries.oldBinary, updateDaemonBinaries.err = buildVersionedUpdateDaemon(t.Context(), buildDir, "roborev-old", "v-old")
		if updateDaemonBinaries.err != nil {
			return
		}
		updateDaemonBinaries.newBinary, updateDaemonBinaries.err = buildVersionedUpdateDaemon(t.Context(), buildDir, "roborev-new", "v-new")
	})
	require.NoError(t, updateDaemonBinaries.err, "build versioned daemons")
	return updateDaemonBinaries.oldBinary, updateDaemonBinaries.newBinary
}

func buildVersionedUpdateDaemon(ctx context.Context, dir, name, version string) (string, error) {
	path := filepath.Join(dir, name)
	cmd := exec.CommandContext(ctx,
		"go", "build",
		"-ldflags", "-X go.kenn.io/roborev/internal/version.Version="+version,
		"-o", path, ".",
	)
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("build %s daemon: %w\n%s", version, err, out)
	}
	return path, nil
}

func writeSlowUpdateAgent(t *testing.T, dir string) string {
	t.Helper()
	path := filepath.Join(dir, "slow-codex")
	body := `#!/bin/sh
case "$*" in
  *--help*) echo "usage: codex exec --json --sandbox --ignore-user-config"; exit 0 ;;
esac
sleep 2
printf '%s\n' '{"type":"thread.started","thread_id":"integration-session"}'
printf '%s\n' '{"type":"item.completed","item":{"type":"agent_message","text":"{\"schema_version\":4,\"summary\":\"No issues found.\",\"verdict\":\"pass\",\"findings\":[]}"}}'
`
	require.NoError(t, os.WriteFile(path, []byte(body), 0o755))
	return path
}

func holdUpdateAgent(t *testing.T, script, release string) {
	t.Helper()
	body, err := os.ReadFile(script)
	require.NoError(t, err)
	require.Contains(t, string(body), "sleep 2")
	body = bytes.Replace(body, []byte("sleep 2"), []byte("while [ ! -f "+strconv.Quote(release)+" ]; do sleep 0.05; done"), 1)
	require.NoError(t, os.WriteFile(script, body, 0o755))
}

func startIsolatedUpdateDaemon(
	t *testing.T, binary, dataDir, dbPath, configPath, addr string,
) *isolatedUpdateDaemon {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), binary, "daemon", "run",
		"--db", dbPath,
		"--config", configPath,
		"--addr", addr,
	)
	cmd.Env = append(os.Environ(), "ROBOREV_DATA_DIR="+dataDir)
	output := new(syncBuffer)
	cmd.Stdout = output
	cmd.Stderr = output
	require.NoError(t, cmd.Start())
	instance := &isolatedUpdateDaemon{
		cmd: cmd, done: make(chan error, 1), output: output,
	}
	go func() { instance.done <- cmd.Wait() }()
	t.Cleanup(func() {
		if !instance.waited {
			_ = cmd.Process.Kill()
			select {
			case <-instance.done:
			case <-time.After(2 * time.Second):
			}
		}
	})
	// Wall-clock wait: update daemon subprocess exit.
	require.Eventually(t, func() bool {
		info, err := daemon.ReadRuntimeForPID(cmd.Process.Pid)
		if err != nil || !daemon.IsDaemonAlive(info.Endpoint()) {
			return false
		}
		instance.endpoint = info.Endpoint()
		return true
	}, 30*time.Second, 50*time.Millisecond, "daemon startup output:\n%s", output.String())
	return instance
}

func waitForIsolatedUpdateDaemonExit(
	t *testing.T, instance *isolatedUpdateDaemon, timeout time.Duration,
) {
	t.Helper()
	exited := false
	var exitErr error
	select {
	case exitErr = <-instance.done:
		exited = true
		instance.waited = true
	case <-time.After(timeout):
	}
	require.True(t, exited, "daemon exit timed out; output:\n%s", instance.output.String())
	require.NoError(t, exitErr, "daemon output:\n%s", instance.output.String())
}

func shutdownIsolatedUpdateDaemon(t *testing.T, instance *isolatedUpdateDaemon) {
	t.Helper()
	client := instance.endpoint.HTTPClient(5 * time.Second)
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, instance.endpoint.BaseURL()+"/api/shutdown", nil)
	require.NoError(t, err)
	request.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(request)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	waitForIsolatedUpdateDaemonExit(t, instance, 10*time.Second)
}

func enqueueUpdateJob(
	t *testing.T, endpoint daemon.DaemonEndpoint, repoPath, gitRef string,
) storage.ReviewJob {
	t.Helper()
	body, err := json.Marshal(daemon.EnqueueRequest{
		RepoPath: repoPath,
		GitRef:   gitRef,
		Agent:    "codex",
	})
	require.NoError(t, err)
	client := endpoint.HTTPClient(5 * time.Second)
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, endpoint.BaseURL()+"/api/enqueue", bytes.NewReader(body))
	require.NoError(t, err)
	request.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(request)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	var job storage.ReviewJob
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&job))
	return job
}

func getUpdateJob(
	t *testing.T, endpoint daemon.DaemonEndpoint, jobID int64,
) storage.ReviewJob {
	t.Helper()
	job, err := readUpdateJob(t.Context(), endpoint, jobID)
	require.NoError(t, err)
	return job
}

func readUpdateJob(
	ctx context.Context, endpoint daemon.DaemonEndpoint, jobID int64,
) (storage.ReviewJob, error) {
	client := endpoint.HTTPClient(5 * time.Second)
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s/api/jobs?id=%d", endpoint.BaseURL(), jobID), nil)
	if err != nil {
		return storage.ReviewJob{}, err
	}
	resp, err := client.Do(request)
	if err != nil {
		return storage.ReviewJob{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return storage.ReviewJob{}, fmt.Errorf("get job: HTTP %d", resp.StatusCode)
	}
	var result struct {
		Jobs []storage.ReviewJob `json:"jobs"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return storage.ReviewJob{}, err
	}
	if len(result.Jobs) != 1 {
		return storage.ReviewJob{}, fmt.Errorf("get job: got %d jobs", len(result.Jobs))
	}
	return result.Jobs[0], nil
}

func waitForUpdateJobStatus(
	t *testing.T,
	endpoint daemon.DaemonEndpoint,
	jobID int64,
	want storage.JobStatus,
	timeout time.Duration,
) {
	t.Helper()
	require.Eventually(t, func() bool {
		job, err := readUpdateJob(t.Context(), endpoint, jobID)
		return err == nil && job.Status == want
	}, timeout, 50*time.Millisecond)
}

func assertDaemonUpdateVersion(
	t *testing.T, endpoint daemon.DaemonEndpoint, want string,
) {
	t.Helper()
	info, err := daemon.ProbeDaemon(endpoint, 5*time.Second)
	require.NoError(t, err)
	assert.Equal(t, want, info.Version)
}

// TestDaemonDoesNotLockCallerWorktree verifies issue #1960 end to end across
// every OS (especially Windows): a linked git worktree from which the daemon
// was auto-started or directly run can be removed while the daemon is still
// running.
func TestDaemonDoesNotLockCallerWorktree(t *testing.T) {
	binDir := t.TempDir()
	binPath := filepath.Join(binDir, "roborev-test")
	if runtime.GOOS == "windows" {
		binPath += ".exe"
	}
	buildCmd := exec.CommandContext(t.Context(), "go", "build", "-o", binPath, ".")
	out, err := buildCmd.CombinedOutput()
	require.NoError(t, err, "failed to build test binary: %s", out)

	repo := testutil.NewGitRepo(t)
	repo.CommitFile("README.md", "hello\n", "initial commit")

	startupTimeout := 30 * time.Second
	if runtime.GOOS == "windows" {
		startupTimeout = 2 * time.Minute
	}

	assertLinuxDaemonCWD := func(t *testing.T, pid int, wantDir string) {
		t.Helper()
		if runtime.GOOS != "linux" {
			return
		}
		cwd, err := os.Readlink(fmt.Sprintf("/proc/%d/cwd", pid))
		require.NoError(t, err)
		wantInfo, err := os.Stat(wantDir)
		require.NoError(t, err)
		gotInfo, err := os.Stat(cwd)
		require.NoError(t, err)
		assert.True(t, os.SameFile(wantInfo, gotInfo), "expected daemon cwd %q, got %q", wantDir, cwd)
	}

	shutdownDaemon := func(t *testing.T, info *daemon.RuntimeInfo) {
		t.Helper()
		ep := info.Endpoint()
		client := ep.HTTPClient(10 * time.Second)
		req, err := http.NewRequestWithContext(context.WithoutCancel(t.Context()), http.MethodPost, ep.BaseURL()+"/api/shutdown", nil)
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err == nil {
			resp.Body.Close()
		}
		// Wall-clock wait: waiting for a separate daemon process to exit after HTTP shutdown.
		require.Eventually(t, func() bool {
			return !daemon.ProcessExists(info.PID)
		}, 15*time.Second, 50*time.Millisecond, "daemon pid %d did not exit after shutdown", info.PID)
	}

	t.Run("auto_start", func(t *testing.T) {
		dataDir := t.TempDir()
		t.Setenv("ROBOREV_DATA_DIR", dataDir)
		require.NoError(t, os.WriteFile(
			filepath.Join(dataDir, "config.toml"),
			[]byte("server_addr = \"127.0.0.1:0\"\nmax_workers = 1\n\n[web]\nenabled = false\n"),
			0o600,
		))
		t.Cleanup(func() {
			runtimes, err := daemon.ListAllRuntimes()
			if err != nil {
				return
			}
			for _, rt := range runtimes {
				if daemon.ProcessExists(rt.PID) {
					shutdownDaemon(t, rt)
				}
			}
		})

		worktreeDir := filepath.Join(t.TempDir(), "wt-autostart")
		repo.Run("worktree", "add", "-b", "wt-autostart", worktreeDir)

		startCmd := exec.CommandContext(t.Context(), binPath, "daemon", "start")
		startCmd.Dir = worktreeDir
		startCmd.Env = append(os.Environ(), "ROBOREV_DATA_DIR="+dataDir)
		startOut, startErr := startCmd.CombinedOutput()
		require.NoError(t, startErr, "daemon start failed:\n%s", startOut)

		info, err := daemon.GetAnyRunningDaemon()
		require.NoError(t, err)

		probe, err := daemon.ProbeDaemon(info.Endpoint(), 5*time.Second)
		require.NoError(t, err)
		assert.Equal(t, info.PID, probe.PID)
		assertLinuxDaemonCWD(t, info.PID, dataDir)

		// Removing the linked worktree while the auto-started daemon is still
		// running must succeed on Windows as well as Unix.
		repo.Run("worktree", "remove", worktreeDir)
		_, statErr := os.Stat(worktreeDir)
		require.ErrorIs(t, statErr, os.ErrNotExist)
	})

	t.Run("direct_run", func(t *testing.T) {
		dataDir := t.TempDir()
		t.Setenv("ROBOREV_DATA_DIR", dataDir)
		configPath := filepath.Join(dataDir, "config.toml")
		dbPath := filepath.Join(dataDir, "reviews.db")
		require.NoError(t, os.WriteFile(
			configPath,
			[]byte("max_workers = 1\n\n[web]\nenabled = false\n"),
			0o600,
		))

		worktreeDir := filepath.Join(t.TempDir(), "wt-direct")
		repo.Run("worktree", "add", "-b", "wt-direct", worktreeDir)

		// Detach from t.Context() so t.Cleanup shuts the daemon down gracefully
		// via HTTP instead of Go's test context canceling and SIGKILLing it first.
		runCmd := exec.CommandContext(context.WithoutCancel(t.Context()), binPath, "daemon", "run",
			"--db", dbPath,
			"--config", configPath,
			"--addr", "127.0.0.1:0",
		)
		runCmd.Dir = worktreeDir
		runCmd.Env = append(os.Environ(), "ROBOREV_DATA_DIR="+dataDir)
		output := new(syncBuffer)
		runCmd.Stdout = output
		runCmd.Stderr = output
		require.NoError(t, runCmd.Start())

		done := make(chan error, 1)
		go func() { done <- runCmd.Wait() }()
		var info *daemon.RuntimeInfo
		t.Cleanup(func() {
			if info != nil {
				shutdownDaemon(t, info)
			} else {
				_ = runCmd.Process.Kill()
			}
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				_ = runCmd.Process.Kill()
				<-done
			}
		})

		pid := runCmd.Process.Pid
		// Wall-clock wait: separate daemon subprocess publishing its runtime file.
		require.Eventually(t, func() bool {
			read, err := daemon.ReadRuntimeForPID(pid)
			if err != nil || !daemon.IsDaemonAlive(read.Endpoint()) {
				return false
			}
			info = read
			return true
		}, startupTimeout, 50*time.Millisecond, "daemon never became ready:\n%s", output.String())

		assertLinuxDaemonCWD(t, pid, dataDir)

		// Removing the linked worktree while the directly started daemon is
		// still running must also succeed.
		repo.Run("worktree", "remove", worktreeDir)
		_, statErr := os.Stat(worktreeDir)
		require.ErrorIs(t, statErr, os.ErrNotExist)
	})
}
