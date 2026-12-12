//go:build !windows

package daemon

import (
	"context"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
)

func TestLoginPathSharedProbe(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		c := newAgentHealthCache()
		t.Cleanup(c.stop)
		started, release := make(chan struct{}), make(chan struct{})
		var calls atomic.Int32
		c.probePATH = func(ctx context.Context) (string, error) {
			calls.Add(1)
			close(started)
			select {
			case <-release:
				return dir, nil
			case <-ctx.Done():
				return "", ctx.Err()
			}
		}
		result := make(chan bool, 2)
		go func() { result <- c.adoptLoginPATH(c.ctx, time.Second) }()
		<-started
		go func() { result <- c.adoptLoginPATH(c.ctx, time.Second) }()
		synctest.Wait()
		close(release)
		require.True(t, <-result)
		require.True(t, <-result)
		require.EqualValues(t, 1, calls.Load())
		require.Contains(t, filepath.SplitList(os.Getenv("PATH")), dir)
	})
}

func TestLoginPathTimeoutAndStop(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		c := newAgentHealthCache()
		started, release := make(chan struct{}), make(chan struct{})
		c.probePATH = func(ctx context.Context) (string, error) {
			close(started)
			select {
			case <-release:
				return dir, nil
			case <-ctx.Done():
				return "", ctx.Err()
			}
		}
		require.False(t, c.adoptLoginPATH(c.ctx, time.Millisecond))
		<-started
		close(release)
		c.wait()
		require.Contains(t, filepath.SplitList(os.Getenv("PATH")), dir)
		c.stop()
		c = newAgentHealthCache()
		started = make(chan struct{})
		c.probePATH = func(ctx context.Context) (string, error) { close(started); <-ctx.Done(); return "", ctx.Err() }
		require.False(t, c.adoptLoginPATH(c.ctx, time.Millisecond))
		<-started
		c.stop()
	})
}

func TestLoginPathBackgroundInterval(t *testing.T) {
	home, tools := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PATH", tools)
	shell := filepath.Join(home, "shell")
	count := filepath.Join(home, "calls")
	require.NoError(t, os.WriteFile(shell, []byte("#!/bin/sh\necho x >> \"$HOME/calls\"\nprintf '__ROBOREV_PATH_BEGIN__%s__ROBOREV_PATH_END__' \"$PATH\"\n"), 0o755))
	t.Setenv("SHELL", shell)
	c := newAgentHealthCache()
	t.Cleanup(c.stop)
	cfg := config.DefaultConfig()
	cfg.DefaultAgent = "test"
	check := func() { c.refresh(cfg); c.wait() }
	check()
	_, err := os.Stat(count)
	require.True(t, os.IsNotExist(err))
	cfg.DefaultAgent = "codex"
	check()
	data, err := os.ReadFile(count)
	require.NoError(t, err)
	require.Equal(t, "x\n", string(data))
	check()
	data, err = os.ReadFile(count)
	require.NoError(t, err)
	require.Equal(t, "x\n", string(data))
	c.nextBackgroundProbe = time.Time{}
	check()
	data, err = os.ReadFile(count)
	require.NoError(t, err)
	require.Equal(t, "x\nx\n", string(data))
}
