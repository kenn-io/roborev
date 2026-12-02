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

	previousStage := stageDatabaseUpgrade
	t.Cleanup(func() { stageDatabaseUpgrade = previousStage })
	stageDatabaseUpgrade = func(context.Context, string, *storage.DB) (*atomicfile.File, error) {
		t.Error("staging called while another daemon is running")
		return nil, nil
	}
	_, err = upgradeBeforeOpen(t.Context(), nil, path, &config.Config{ServerAddr: "127.0.0.1:0"}, "")
	require.ErrorContains(t, err, "daemon already running")
}

func TestNoStagedUpgradeDoesNotPrepareListener(t *testing.T) {
	path := filepath.Join(t.TempDir(), "reviews.db")
	prepared, err := upgradeBeforeOpen(t.Context(), nil, path, &config.Config{ServerAddr: "invalid address"}, "")
	require.NoError(t, err)
	assert.Nil(t, prepared)
}

func TestUpgradeBeforeOpenServesWhileHistoricalReviewsConvert(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("ROBOREV_DATA_DIR", dir)
	path := filepath.Join(dir, "reviews.db")
	testenv.CreateV071Database(t, path)
	db, err := storage.Open(path)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `DELETE FROM sync_state WHERE key = ?`, storage.SyncStateHistoricalReviewsMigrated)
	require.NoError(t, err)
	require.NoError(t, db.Close())
	previousStage := stageDatabaseUpgrade
	t.Cleanup(func() {
		stageDatabaseUpgrade = previousStage
		daemon.RemoveRuntimeForPID(os.Getpid())
	})
	entered := make(chan struct{})
	stageDatabaseUpgrade = func(ctx context.Context, _ string, _ *storage.DB) (*atomicfile.File, error) {
		close(entered)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		_, err := upgradeBeforeOpen(ctx, nil, path, &config.Config{ServerAddr: "127.0.0.1:0"}, "")
		done <- err
	}()
	defer func() { cancel(); <-done }()
	select {
	case <-entered:
	case <-time.After(10 * time.Second): // Staging and the HTTP server run outside synctest.
		t.Fatal("staging did not start")
	}
	runtime, err := daemon.ReadRuntime()
	require.NoError(t, err)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+runtime.Address+"/api/review?job_id=7", nil)
	require.NoError(t, err)
	resp, err := (&http.Client{Timeout: 2 * time.Second}).Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, http.StatusOK, resp.StatusCode)
}

func TestUpgradeBeforeOpenStopsDuringStaging(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("ROBOREV_DATA_DIR", dir)
	path := filepath.Join(dir, "reviews.db")
	testenv.CreateV071Database(t, path)
	stage, err := atomicfile.Create(path)
	require.NoError(t, err)
	stagePath := stage.TempName()
	previousStage := stageDatabaseUpgrade
	t.Cleanup(func() {
		stageDatabaseUpgrade = previousStage
		daemon.RemoveRuntimeForPID(os.Getpid())
	})
	entered := make(chan struct{})
	release := make(chan struct{})
	finished := make(chan struct{})
	ctx, cancel := context.WithCancel(t.Context())
	stageDatabaseUpgrade = func(ctx context.Context, _ string, _ *storage.DB) (*atomicfile.File, error) {
		close(entered)
		<-ctx.Done()
		<-release
		defer close(finished)
		return stage, nil
	}
	done := make(chan error, 1)
	go func() {
		_, err := upgradeBeforeOpen(ctx, nil, path, &config.Config{ServerAddr: "127.0.0.1:0"}, "")
		done <- err
	}()
	returned := false
	released := false
	defer func() {
		cancel()
		if !released {
			close(release)
		}
		if !returned {
			<-done
		}
		<-finished
	}()
	<-entered
	runtime, err := daemon.ReadRuntime()
	require.NoError(t, err)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://"+runtime.Address+"/api/shutdown", nil)
	require.NoError(t, err)
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Do(req)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	select {
	case err := <-done:
		returned = true
		require.Equal(t, errUpgradeStopped, err)
	case <-time.After(2 * time.Second): // The HTTP server and staging goroutine run outside synctest.
		t.Fatal("shutdown waited for staging to finish")
	}
	needed, err := storage.NeedsStagedUpgrade(t.Context(), path)
	require.NoError(t, err)
	assert.True(t, needed)
	close(release)
	released = true
	<-finished
	// The staging goroutine removes the temporary file after it returns.
	require.Eventually(t, func() bool {
		_, err := os.Stat(stagePath)
		return os.IsNotExist(err)
	}, 2*time.Second, 10*time.Millisecond)
}

func TestUpgradeBeforeOpenCommit(t *testing.T) {
	for _, tc := range []struct {
		name               string
		published          bool
		statusDuringCommit bool
	}{
		{name: "published result", published: true},
		{name: "status during commit", statusDuringCommit: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("ROBOREV_DATA_DIR", dir)
			path := filepath.Join(dir, "reviews.db")
			testenv.CreateV071Database(t, path)
			previousCommit := commitDatabaseUpgrade
			t.Cleanup(func() {
				commitDatabaseUpgrade = previousCommit
				daemon.RemoveRuntimeForPID(os.Getpid())
			})
			entered, release := make(chan struct{}), make(chan struct{})
			commitDatabaseUpgrade = func(stage *atomicfile.File) error {
				if tc.statusDuringCommit {
					close(entered)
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
			if tc.statusDuringCommit {
				<-entered
				runtime, err := daemon.ReadRuntime()
				require.NoError(t, err)
				req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+runtime.Address+"/api/status", nil)
				require.NoError(t, err)
				client := &http.Client{Timeout: 2 * time.Second}
				resp, err := client.Do(req)
				require.NoError(t, err)
				assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
				require.NoError(t, resp.Body.Close())
				close(release)
			}
			got := <-done
			require.NoError(t, got.err)
			require.NotNil(t, got.prepared)
			needed, err := storage.NeedsStagedUpgrade(t.Context(), path)
			require.NoError(t, err)
			assert.False(t, needed)
			require.NoError(t, got.prepared.upgrade.Drain(t.Context()))
			require.NoError(t, got.prepared.listener.Close())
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
