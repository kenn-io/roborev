package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/atomicfile"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon"
	"go.kenn.io/roborev/internal/storage"
)

func TestUpgradeShutdownWaitsForConversionAndAborts(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("ROBOREV_DATA_DIR", dir)
	path := filepath.Join(dir, "reviews.db")
	raw, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	_, err = raw.ExecContext(t.Context(), `CREATE TABLE review_jobs (id INTEGER PRIMARY KEY)`)
	require.NoError(t, err)
	require.NoError(t, raw.Close())
	original, err := os.ReadFile(path)
	require.NoError(t, err)
	entered, release := make(chan string, 1), make(chan struct{})
	previous := stageDatabaseUpgrade
	stageDatabaseUpgrade = func(_ context.Context, path string, _ *storage.DB) (*atomicfile.File, error) {
		stage, err := atomicfile.Create(path)
		if err != nil {
			return nil, err
		}
		entered <- stage.TempName()
		<-release
		return stage, nil
	}
	t.Cleanup(func() { stageDatabaseUpgrade = previous })
	done := make(chan error, 1)
	go func() {
		_, err := upgradeBeforeOpen(t.Context(), nil, path, &config.Config{ServerAddr: "127.0.0.1:0", AuthKey: "test-key"}, "")
		done <- err
	}()
	var stagePath string
	select {
	case stagePath = <-entered:
	case err := <-done:
		require.NoError(t, err)
	}
	require.NotEmpty(t, stagePath)
	runtime, err := daemon.ReadRuntime()
	require.NoError(t, err)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://"+runtime.Address+"/api/shutdown", nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer test-key")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	require.NoError(t, resp.Body.Close())
	returned := false
	select {
	case <-done:
		returned = true
	default:
	}
	require.False(t, returned, "conversion returned before release")
	close(release)
	require.ErrorIs(t, <-done, errUpgradeStopped)
	after, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, original, after)
	_, err = os.Stat(stagePath)
	assert.ErrorIs(t, err, os.ErrNotExist)
}

func TestUpgradeRefusesRunningDaemonBeforeStaging(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("ROBOREV_DATA_DIR", dir)
	path := filepath.Join(dir, "reviews.db")
	raw, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	_, err = raw.ExecContext(t.Context(), `CREATE TABLE review_jobs (id INTEGER PRIMARY KEY)`)
	require.NoError(t, err)
	require.NoError(t, raw.Close())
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
	t.Cleanup(func() { daemon.RemoveRuntimeForPID(os.Getpid()) })
	_, err = upgradeBeforeOpen(t.Context(), nil, path, &config.Config{ServerAddr: "127.0.0.1:0"}, "")
	require.ErrorContains(t, err, "daemon already running")
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	for _, entry := range entries {
		assert.NotContains(t, entry.Name(), ".reviews.db.tmp-")
	}
}

func TestUpgradeKeepsRuntimeServingUntilHandoff(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("ROBOREV_DATA_DIR", dir)
	path := filepath.Join(dir, "reviews.db")
	raw, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	_, err = raw.ExecContext(t.Context(), `CREATE TABLE review_jobs (id INTEGER PRIMARY KEY)`)
	require.NoError(t, err)
	require.NoError(t, raw.Close())
	previous := stageDatabaseUpgrade
	previousCommit := commitDatabaseUpgrade
	commitDatabaseUpgrade = func(stage *atomicfile.File) error {
		if err := stage.Commit(); err != nil {
			return err
		}
		return atomicfile.ErrPublished
	}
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
		return stage, nil
	}
	t.Cleanup(func() { stageDatabaseUpgrade, commitDatabaseUpgrade = previous, previousCommit })
	prepared, err := upgradeBeforeOpen(t.Context(), nil, path, &config.Config{ServerAddr: "127.0.0.1:0"}, "")
	require.NoError(t, err)
	require.NotNil(t, prepared)
	require.NotNil(t, prepared.upgrade)
	defer prepared.listener.Close()
	defer daemon.RemoveRuntimeForPID(os.Getpid())
	runtime, err := daemon.ReadRuntime()
	require.NoError(t, err)
	assert.Equal(t, prepared.endpoint.Address, runtime.Address)
	require.NoError(t, prepared.upgrade.Drain(t.Context()))
	handoff := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })}
	done := make(chan error, 1)
	go func() { done <- handoff.Serve(prepared.listener) }()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+runtime.Address+"/", nil)
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	assert.Equal(t, http.StatusNoContent, resp.StatusCode)
	require.NoError(t, resp.Body.Close())
	require.NoError(t, handoff.Shutdown(t.Context()))
	assert.ErrorIs(t, <-done, http.ErrServerClosed)
}

func TestNoStagedUpgradeDoesNotPrepareListener(t *testing.T) {
	path := filepath.Join(t.TempDir(), "reviews.db")
	prepared, err := upgradeBeforeOpen(t.Context(), nil, path, &config.Config{ServerAddr: "invalid address"}, "")
	require.NoError(t, err)
	assert.Nil(t, prepared)
}

func TestUpgradeServesPingDuringPublication(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("ROBOREV_DATA_DIR", dir)
	path := filepath.Join(dir, "reviews.db")
	raw, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	_, err = raw.ExecContext(t.Context(), `CREATE TABLE review_jobs (id INTEGER PRIMARY KEY)`)
	require.NoError(t, err)
	require.NoError(t, raw.Close())
	previousStage, previousCommit := stageDatabaseUpgrade, commitDatabaseUpgrade
	entered, release := make(chan struct{}), make(chan struct{})
	stageDatabaseUpgrade = func(_ context.Context, path string, _ *storage.DB) (*atomicfile.File, error) {
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		stage, err := atomicfile.Create(path)
		if err != nil {
			return nil, err
		}
		if _, err = stage.Write(data); err != nil {
			_ = stage.Abort()
			return nil, err
		}
		return stage, nil
	}
	commitDatabaseUpgrade = func(file *atomicfile.File) error { close(entered); <-release; return file.Commit() }
	done := make(chan error, 1)
	go func() {
		prepared, err := upgradeBeforeOpen(t.Context(), nil, path, &config.Config{ServerAddr: "127.0.0.1:0"}, "")
		if prepared != nil {
			_ = prepared.upgrade.Drain(context.WithoutCancel(t.Context()))
			_ = prepared.listener.Close()
		}
		done <- err
	}()
	<-entered
	runtime, err := daemon.ReadRuntime()
	require.NoError(t, err)
	client := &http.Client{Timeout: 300 * time.Millisecond}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+runtime.Address+"/api/ping", nil)
	require.NoError(t, err)
	resp, requestErr := client.Do(req)
	statusReq, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+runtime.Address+"/api/status", nil)
	require.NoError(t, err)
	statusResp, statusErr := client.Do(statusReq)
	close(release)
	require.NoError(t, <-done)
	stageDatabaseUpgrade, commitDatabaseUpgrade = previousStage, previousCommit
	daemon.RemoveRuntimeForPID(os.Getpid())
	require.NoError(t, requestErr)
	require.NoError(t, statusErr)
	defer statusResp.Body.Close()
	assert.Equal(t, http.StatusServiceUnavailable, statusResp.StatusCode)
	assert.Equal(t, "5", statusResp.Header.Get("Retry-After"))
	defer resp.Body.Close()
	assert.Equal(t, http.StatusOK, resp.StatusCode)
}
