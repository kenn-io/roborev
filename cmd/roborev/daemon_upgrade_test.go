package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/atomicfile"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testenv"
)

func TestUpgradeRefusesRunningDaemonBeforeStaging(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("ROBOREV_DATA_DIR", dir)
	path := filepath.Join(dir, "reviews.db")
	testenv.CreateV071Database(t, path)
	child := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestUpgradeOtherDaemonHelper$")
	child.Env = append(os.Environ(), "ROBOREV_TEST_OTHER_DAEMON=1", "ROBOREV_TEST_OTHER_DAEMON_DIR="+dir)
	stdout, err := child.StdoutPipe()
	require.NoError(t, err)
	stdin, err := child.StdinPipe()
	require.NoError(t, err)
	require.NoError(t, child.Start())
	t.Cleanup(func() { _ = stdin.Close(); _ = child.Wait() })
	ready, err := bufio.NewReader(stdout).ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, "ready\n", ready)

	_, err = upgradeBeforeOpen(t.Context(), nil, path, &config.Config{ServerAddr: "127.0.0.1:0"}, "")
	require.ErrorContains(t, err, "daemon already running")
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	for _, entry := range entries {
		assert.NotContains(t, entry.Name(), ".reviews.db.tmp-")
	}
}

func TestNoStagedUpgradeDoesNotPrepareListener(t *testing.T) {
	path := filepath.Join(t.TempDir(), "reviews.db")
	prepared, err := upgradeBeforeOpen(t.Context(), nil, path, &config.Config{ServerAddr: "invalid address"}, "")
	require.NoError(t, err)
	assert.Nil(t, prepared)
}

func TestUpgradeBeforeOpen(t *testing.T) {
	for _, tc := range []struct {
		name               string
		stop               bool
		published          bool
		statusDuringCommit bool
	}{
		{name: "stop during staging", stop: true},
		{name: "published result", published: true},
		{name: "status during commit", statusDuringCommit: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("ROBOREV_DATA_DIR", dir)
			path := filepath.Join(dir, "reviews.db")
			testenv.CreateV071Database(t, path)
			original, err := os.ReadFile(path)
			require.NoError(t, err)
			previousStage, previousCommit := stageDatabaseUpgrade, commitDatabaseUpgrade
			t.Cleanup(func() {
				stageDatabaseUpgrade, commitDatabaseUpgrade = previousStage, previousCommit
				daemon.RemoveRuntimeForPID(os.Getpid())
			})
			entered, release := make(chan string, 1), make(chan struct{})
			stageDatabaseUpgrade = func(_ context.Context, path string, _ *storage.DB) (*atomicfile.File, error) {
				data, err := os.ReadFile(path)
				if err != nil {
					return nil, err
				}
				stage, err := atomicfile.Create(path)
				if err != nil {
					return nil, err
				}
				if _, err := stage.Write(data); err != nil {
					_ = stage.Abort()
					return nil, err
				}
				if tc.stop {
					entered <- stage.TempName()
					<-release
				}
				return stage, nil
			}
			commitDatabaseUpgrade = func(stage *atomicfile.File) error {
				if tc.statusDuringCommit {
					entered <- stage.TempName()
					<-release
				}
				err := stage.Commit()
				if err == nil && tc.published {
					return atomicfile.ErrPublished
				}
				return err
			}
			type result struct {
				prepared *preparedUpgradeListener
				err      error
			}
			done := make(chan result, 1)
			go func() {
				p, err := upgradeBeforeOpen(t.Context(), nil, path, &config.Config{ServerAddr: "127.0.0.1:0"}, "")
				done <- result{p, err}
			}()
			if tc.stop || tc.statusDuringCommit {
				stagePath := <-entered
				runtime, err := daemon.ReadRuntime()
				require.NoError(t, err)
				method, route := http.MethodGet, "/api/status"
				if tc.stop {
					method, route = http.MethodPost, "/api/shutdown"
				}
				req, err := http.NewRequestWithContext(t.Context(), method, "http://"+runtime.Address+route, nil)
				require.NoError(t, err)
				client := &http.Client{Timeout: 2 * time.Second}
				resp, err := client.Do(req)
				require.NoError(t, err)
				if tc.stop {
					assert.Equal(t, http.StatusOK, resp.StatusCode)
				} else {
					assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
					assert.Equal(t, "5", resp.Header.Get("Retry-After"))
				}
				require.NoError(t, resp.Body.Close())
				close(release)
				got := <-done
				if tc.stop {
					require.ErrorIs(t, got.err, errUpgradeStopped)
					after, err := os.ReadFile(path)
					require.NoError(t, err)
					assert.Equal(t, original, after)
					_, err = os.Stat(stagePath)
					assert.ErrorIs(t, err, os.ErrNotExist)
				} else {
					require.NoError(t, got.err)
					require.NotNil(t, got.prepared)
					require.NoError(t, got.prepared.upgrade.Drain(t.Context()))
					require.NoError(t, got.prepared.listener.Close())
				}
				return
			}
			got := <-done
			require.NoError(t, got.err)
			require.NotNil(t, got.prepared)
			defer got.prepared.listener.Close()
			runtime, err := daemon.ReadRuntime()
			require.NoError(t, err)
			assert.Equal(t, got.prepared.endpoint.Address, runtime.Address)
			require.NoError(t, got.prepared.upgrade.Drain(t.Context()))
			handoff := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })}
			served := make(chan error, 1)
			go func() { served <- handoff.Serve(got.prepared.listener) }()
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+runtime.Address+"/", nil)
			require.NoError(t, err)
			resp, err := http.DefaultClient.Do(req)
			require.NoError(t, err)
			assert.Equal(t, http.StatusNoContent, resp.StatusCode)
			require.NoError(t, resp.Body.Close())
			require.NoError(t, handoff.Shutdown(t.Context()))
			assert.ErrorIs(t, <-served, http.ErrServerClosed)
		})
	}
}

func TestUpgradeOtherDaemonHelper(t *testing.T) {
	if os.Getenv("ROBOREV_TEST_OTHER_DAEMON") != "1" {
		return
	}
	t.Setenv("ROBOREV_DATA_DIR", os.Getenv("ROBOREV_TEST_OTHER_DAEMON_DIR"))
	old := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/ping" {
			_ = json.NewEncoder(w).Encode(daemon.PingInfo{OK: true, Service: "roborev", PID: os.Getpid(), Version: "0.56.0"})
			return
		}
		http.NotFound(w, r)
	}))
	defer old.Close()
	ep := daemon.DaemonEndpoint{Network: "tcp", Address: old.Listener.Addr().String()}
	require.NoError(t, daemon.WriteRuntime(ep, nil, "0.56.0", nil))
	defer daemon.RemoveRuntimeForPID(os.Getpid())
	fmt.Println("ready")
	_, _ = io.Copy(io.Discard, os.Stdin)
}
