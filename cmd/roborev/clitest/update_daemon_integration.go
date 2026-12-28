//go:build integration

package clitest

import (
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/storage"
)

func SetupTestDaemon(t *testing.T) (string, string) {
	t.Helper()

	// Use temp directories for isolation
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "test.db")
	configPath := filepath.Join(tmpDir, "config.toml")

	// Isolate runtime dir to avoid writing to the real daemon runtime store.
	t.Setenv("ROBOREV_DATA_DIR", tmpDir)

	// Write minimal config
	require.NoError(t, os.WriteFile(configPath, []byte(`max_workers = 1`), 0o644), "write config")

	return dbPath, configPath
}

// daemonExit is a started daemon's exit. Read err only after done is closed.
type daemonExit struct {
	Done chan struct{}
	Err  error
}

// WatchDaemonExit waits for cmd in the background and kills it when the test ends.
func WatchDaemonExit(t *testing.T, cmd *exec.Cmd) *daemonExit {
	t.Helper()
	exit := &daemonExit{Done: make(chan struct{})}
	go func() {
		exit.Err = cmd.Wait()
		close(exit.Done)
	}()
	t.Cleanup(func() {
		_ = cmd.Process.Kill() // does nothing once the daemon has exited
		select {
		case <-exit.Done:
		case <-time.After(2 * time.Second):
		}
	})
	return exit
}

type IsolatedUpdateDaemon struct {
	Cmd      *exec.Cmd
	Endpoint daemonapi.DaemonEndpoint
	exit     *daemonExit
	Output   *SyncBuffer
}

func StartIsolatedUpdateDaemon(
	t *testing.T, binary, dataDir, dbPath, configPath, addr string, args ...string,
) *IsolatedUpdateDaemon {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), binary, append([]string{
		"daemon", "run",
		"--db", dbPath,
		"--config", configPath,
		"--addr", addr,
	}, args...)...)
	cmd.Env = append(os.Environ(), "ROBOREV_DATA_DIR="+dataDir)
	output := new(SyncBuffer)
	cmd.Stdout = output
	cmd.Stderr = output
	require.NoError(t, cmd.Start())
	instance := &IsolatedUpdateDaemon{
		Cmd: cmd, exit: WatchDaemonExit(t, cmd), Output: output,
	}
	// Wall-clock wait: update daemon subprocess exit.
	require.Eventually(t, func() bool {
		info, err := daemonapi.ReadRuntimeForPID(cmd.Process.Pid)
		if err != nil || !daemonapi.IsDaemonAlive(info.Endpoint()) {
			return false
		}
		instance.Endpoint = info.Endpoint()
		return true
	}, 30*time.Second, 50*time.Millisecond, "daemon startup output:\n%s", output.String())
	return instance
}

func WaitForIsolatedUpdateDaemonExit(
	t *testing.T, instance *IsolatedUpdateDaemon, timeout time.Duration,
) {
	t.Helper()
	select {
	case <-instance.exit.Done:
	case <-time.After(timeout):
		require.FailNow(t, "daemon exit timed out", "output:\n%s", instance.Output.String())
	}
	require.NoError(t, instance.exit.Err, "daemon output:\n%s", instance.Output.String())
}

func ShutdownIsolatedUpdateDaemon(t *testing.T, instance *IsolatedUpdateDaemon) {
	t.Helper()
	client := instance.Endpoint.HTTPClient(5 * time.Second)
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, instance.Endpoint.BaseURL()+"/api/shutdown", nil)
	require.NoError(t, err)
	request.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(request)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	WaitForIsolatedUpdateDaemonExit(t, instance, 10*time.Second)
}

func EnqueueJob(t *testing.T, endpoint daemonapi.DaemonEndpoint, job daemonapi.EnqueueRequest) storage.ReviewJob {
	t.Helper()
	body, err := json.Marshal(job)
	require.NoError(t, err)
	client := endpoint.HTTPClient(5 * time.Second)
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, endpoint.BaseURL()+"/api/enqueue", bytes.NewReader(body))
	require.NoError(t, err)
	request.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(request)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	var queued storage.ReviewJob
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&queued))
	return queued
}
