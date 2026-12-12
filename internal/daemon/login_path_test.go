package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/storage"
)

func TestLoginPathFingerprintAndRetry(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	c := newAgentHealthCache()
	t.Cleanup(c.stop)
	var calls atomic.Int32
	now := time.Now()
	c.now = func() time.Time { return now }
	c.run = func(context.Context, *config.Config) (storage.ComponentHealth, agentAvailability) {
		return storage.ComponentHealth{}, agentAvailability{}
	}
	c.probePATH = func(context.Context) (string, error) {
		if calls.Add(1) == 1 {
			return "", errors.New("shell failed")
		}
		return os.Getenv("PATH"), nil
	}
	check := func() { c.refresh(config.DefaultConfig()); c.wait() }
	check()
	check()
	require.Zero(t, calls.Load())
	require.NoError(t, os.WriteFile(filepath.Join(home, ".profile"), []byte("changed"), 0o600))
	check()
	require.EqualValues(t, 1, calls.Load())
	check()
	require.EqualValues(t, 1, calls.Load())
	now = now.Add(31 * time.Second)
	check()
	require.EqualValues(t, 2, calls.Load())
	check()
	require.EqualValues(t, 2, calls.Load())
}

func TestLoginPathStaleProbeAndSharedRerun(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		c := newAgentHealthCache()
		t.Cleanup(c.stop)
		started := make(chan int, 2)
		release := make(chan struct{})
		var calls atomic.Int32
		c.probePATH = func(ctx context.Context) (string, error) {
			n := int(calls.Add(1))
			started <- n
			if n == 1 {
				select {
				case <-release:
					return "", nil
				case <-ctx.Done():
					return "", ctx.Err()
				}
			}
			return dir, nil
		}
		first := make(chan bool, 1)
		go func() { first <- c.adoptLoginPATH(c.ctx, 5*time.Second, time.Now()) }()
		require.Equal(t, 1, <-started)
		synctest.Wait()
		time.Sleep(time.Nanosecond)
		since := time.Now()
		results := make(chan bool, 2)
		for range 2 {
			go func() { results <- c.adoptLoginPATH(c.ctx, 5*time.Second, since) }()
		}
		synctest.Wait()
		close(release)
		require.True(t, <-first)
		require.Equal(t, 2, <-started)
		require.True(t, <-results)
		require.True(t, <-results)
		require.EqualValues(t, 2, calls.Load())
		require.Contains(t, filepath.SplitList(os.Getenv("PATH")), dir)
	})
}

func TestLoginPathTimeoutAndStop(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		c := newAgentHealthCache()
		started := make(chan struct{})
		release := make(chan struct{})
		c.probePATH = func(ctx context.Context) (string, error) {
			close(started)
			select {
			case <-release:
				return dir, nil
			case <-ctx.Done():
				return "", ctx.Err()
			}
		}
		require.False(t, c.adoptLoginPATH(c.ctx, time.Millisecond, time.Now()))
		<-started
		close(release)
		c.wait()
		require.Contains(t, filepath.SplitList(os.Getenv("PATH")), dir)
		c.stop()

		c = newAgentHealthCache()
		started = make(chan struct{})
		c.probePATH = func(ctx context.Context) (string, error) { close(started); <-ctx.Done(); return "", ctx.Err() }
		require.False(t, c.adoptLoginPATH(c.ctx, time.Millisecond, time.Now()))
		<-started
		c.stop()
	})
}

func TestLoginPathEditDuringProbe(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PATH", t.TempDir())
	c := newAgentHealthCache()
	t.Cleanup(c.stop)
	c.run = func(context.Context, *config.Config) (storage.ComponentHealth, agentAvailability) {
		return storage.ComponentHealth{}, agentAvailability{}
	}
	started := make(chan int, 2)
	firstRelease, secondRelease := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	c.probePATH = func(ctx context.Context) (string, error) {
		n := int(calls.Add(1))
		started <- n
		release := firstRelease
		if n == 2 {
			release = secondRelease
		}
		select {
		case <-release:
			return os.Getenv("PATH"), nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	old := make(chan bool, 1)
	go func() { old <- c.adoptLoginPATH(c.ctx, 5*time.Second, time.Now()) }()
	require.Equal(t, 1, <-started)
	require.NoError(t, os.WriteFile(filepath.Join(home, ".profile"), []byte("new path"), 0o600))
	baseline := c.fingerprint
	c.refresh(config.DefaultConfig())
	require.Eventually(t, func() bool { c.probeMu.Lock(); defer c.probeMu.Unlock(); return c.nextProbe != nil }, time.Second, time.Millisecond)
	close(firstRelease)
	require.True(t, <-old)
	require.Equal(t, 2, <-started)
	require.Equal(t, baseline, c.fingerprint)
	close(secondRelease)
	c.wait()
	require.NotEqual(t, baseline, c.fingerprint)
	c.refresh(config.DefaultConfig())
	c.wait()
	require.EqualValues(t, 2, calls.Load())
}
