//go:build !windows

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

	"github.com/danielgtaylor/huma/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon/browser"
	"go.kenn.io/roborev/internal/daemon/events"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

func TestRecheckAgentsRepeatedLoginProfile(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("SHELL", "/bin/sh")
	t.Setenv("PATH", "/usr/bin:/bin")
	bin := filepath.Join(home, "bin")
	require.NoError(t, os.Mkdir(bin, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(home, ".profile"), []byte("export PATH=\"$HOME/bin:$PATH\"\n"), 0o600))
	c := newAgentHealthCache()
	t.Cleanup(c.stop)
	c.run = func(context.Context, *config.Config) (storage.ComponentHealth, agentAvailability) {
		return storage.ComponentHealth{}, agentAvailability{}
	}
	for range 2 {
		result, ok := c.startRecheck(config.DefaultConfig)
		require.True(t, ok)
		<-result
	}
	count := 0
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		if dir == bin {
			count++
		}
	}
	require.Equal(t, 1, count)
}

func TestRecheckAgentsUsesLoginRuntimeForReview(t *testing.T) {
	oldBin, loginBin, home := t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CODEX_HOME", filepath.Join(home, "codex"))
	t.Setenv("PATH", oldBin)
	require.NoError(t, os.WriteFile(filepath.Join(oldBin, "node"), []byte("#!/bin/sh\necho old-node >&2\nexit 1\n"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(loginBin, "codex"), []byte("#!/bin/sh\nexec node \"$@\"\n"), 0o755))
	newNode := "#!/bin/sh\ncase \" $* \" in *' --help '*) echo --sandbox ;; *) echo '{\"type\":\"item.completed\",\"item\":{\"type\":\"agent_message\",\"text\":\"new-node\"}}' ;; esac\n"
	require.NoError(t, os.WriteFile(filepath.Join(loginBin, "node"), []byte(newNode), 0o755))
	c := newAgentHealthCache()
	t.Cleanup(c.stop)
	c.probePATH = func(context.Context) (string, error) { return loginBin, nil }
	c.run = func(context.Context, *config.Config) (storage.ComponentHealth, agentAvailability) {
		return storage.ComponentHealth{}, agentAvailability{manual: true}
	}
	result, started := c.startRecheck(config.DefaultConfig)
	require.True(t, started)
	require.True(t, (<-result).availability.manual)
	output, err := agent.NewCodexAgent("codex").Review(t.Context(), t.TempDir(), "HEAD", "review", nil)
	require.NoError(t, err)
	require.Equal(t, "new-node", output)
	require.Contains(t, filepath.SplitList(os.Getenv("PATH")), oldBin)
}

func TestRecheckAgentsOrdersResults(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	dir := t.TempDir()
	c := newAgentHealthCache()
	t.Cleanup(c.stop)
	firstStarted, firstRelease := make(chan struct{}), make(chan struct{})
	seen := make(chan string, 1)
	var calls atomic.Int32
	c.run = func(context.Context, *config.Config) (storage.ComponentHealth, agentAvailability) {
		if calls.Add(1) == 1 {
			close(firstStarted)
			<-firstRelease
			return storage.ComponentHealth{Name: "old"}, agentAvailability{}
		}
		seen <- os.Getenv("PATH")
		return storage.ComponentHealth{Name: "new", Healthy: true}, agentAvailability{manual: true, automatic: true}
	}
	c.probePATH = func(context.Context) (string, error) { return dir, nil }
	cfg := config.DefaultConfig()
	c.start(cfg)
	<-firstStarted
	result, ok := c.startRecheck(func() *config.Config { return cfg })
	require.True(t, ok)
	require.True(t, (<-result).availability.manual)
	require.Contains(t, filepath.SplitList(<-seen), dir)
	close(firstRelease)
	c.wait()
	c.mu.Lock()
	defer c.mu.Unlock()
	require.Equal(t, "new", c.latest.Name)
	require.True(t, c.availability.manual)
}

func TestRecheckAgentsProbeError(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	before := os.Getenv("PATH")
	for _, tc := range []struct {
		name              string
		manual, automatic bool
	}{
		{"unavailable", false, false},
		{"available", true, true},
		{"automatic unavailable", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newAgentHealthCache()
			t.Cleanup(c.stop)
			c.probePATH = func(context.Context) (string, error) { return "/ignored", errors.New("failed") }
			c.run = func(context.Context, *config.Config) (storage.ComponentHealth, agentAvailability) {
				return storage.ComponentHealth{Name: "actual", Healthy: tc.manual && tc.automatic}, agentAvailability{manual: tc.manual, automatic: tc.automatic}
			}
			server := &Server{agentHealth: c, configWatcher: events.NewConfigWatcher("", config.DefaultConfig(), nil, nil), recheckBudget: time.Second}
			ctx := context.WithValue(t.Context(), browserPrincipalContextKey{}, browser.BrowserPrincipal{Local: true})
			out, err := server.humaRecheckAgents(ctx, &struct{}{})
			if tc.manual && tc.automatic {
				require.NoError(t, err)
				require.True(t, out.Body.ReviewAgentsAvailable)
			} else {
				var status huma.StatusError
				require.ErrorAs(t, err, &status)
				require.Equal(t, 502, status.GetStatus())
			}
			c.mu.Lock()
			name, availability := c.latest.Name, c.availability
			c.mu.Unlock()
			require.Equal(t, "actual", name)
			require.Equal(t, agentAvailability{manual: tc.manual, automatic: tc.automatic}, availability)
			require.Equal(t, before, os.Getenv("PATH"))
		})
	}
}

func TestRecheckAgentsUsesConfigAfterProbe(t *testing.T) {
	c := newAgentHealthCache()
	t.Cleanup(c.stop)
	probeStarted, releaseProbe := make(chan struct{}), make(chan struct{})
	c.probePATH = func(context.Context) (string, error) {
		close(probeStarted)
		<-releaseProbe
		return "", nil
	}
	oldCfg, newCfg := config.DefaultConfig(), config.DefaultConfig()
	oldCfg.DefaultAgent, newCfg.DefaultAgent = "old", "new"
	var current atomic.Pointer[config.Config]
	current.Store(oldCfg)
	refreshed := make(chan struct{})
	c.run = func(_ context.Context, cfg *config.Config) (storage.ComponentHealth, agentAvailability) {
		if cfg == newCfg {
			select {
			case <-refreshed:
			default:
				close(refreshed)
			}
		}
		return storage.ComponentHealth{Name: cfg.DefaultAgent}, agentAvailability{manual: cfg == newCfg}
	}
	result, ok := c.startRecheck(current.Load)
	require.True(t, ok)
	<-probeStarted
	current.Store(newCfg)
	c.refresh(newCfg)
	<-refreshed
	close(releaseProbe)
	require.True(t, (<-result).availability.manual)
	c.wait()
	c.mu.Lock()
	defer c.mu.Unlock()
	require.Equal(t, "new", c.latest.Name)
	require.True(t, c.availability.manual)
}

func TestRecheckAgentsWaitsForSlowSuccessfulProbeAndHealth(t *testing.T) {
	db := testutil.OpenTestDB(t)
	configured := newServerWithLogs(db, config.DefaultConfig(), "", events.NewMemoryErrorLog(), events.NewMemoryActivityLog())
	budget := configured.recheckBudget
	require.NoError(t, configured.Close())
	synctest.Test(t, func(t *testing.T) {
		c := newAgentHealthCache()
		defer c.stop()
		c.probePATH = func(context.Context) (string, error) {
			time.Sleep(6 * time.Second) // Account lookup and login shell.
			return "", nil
		}
		c.run = func(context.Context, *config.Config) (storage.ComponentHealth, agentAvailability) {
			time.Sleep(4 * time.Second) // Busy repository health check.
			return storage.ComponentHealth{Healthy: true}, agentAvailability{manual: true, automatic: true}
		}
		server := &Server{agentHealth: c, configWatcher: events.NewConfigWatcher("", config.DefaultConfig(), nil, nil), recheckBudget: budget}
		ctx := context.WithValue(t.Context(), browserPrincipalContextKey{}, browser.BrowserPrincipal{Local: true})
		out, err := server.humaRecheckAgents(ctx, &struct{}{})
		require.NoError(t, err)
		require.True(t, out.Body.ReviewAgentsAvailable)
		require.True(t, out.Body.AutomaticReviewAgentsAvailable)
	})
}

func TestRecheckAgentsTimeoutAndLateResult(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newAgentHealthCache()
		defer c.stop()
		started, release := make(chan struct{}), make(chan struct{})
		var probes atomic.Int32
		c.probePATH = func(context.Context) (string, error) { probes.Add(1); return "", nil }
		c.run = func(context.Context, *config.Config) (storage.ComponentHealth, agentAvailability) {
			close(started)
			<-release
			return storage.ComponentHealth{Name: "late"}, agentAvailability{manual: true, automatic: true}
		}
		server := &Server{agentHealth: c, configWatcher: events.NewConfigWatcher("", config.DefaultConfig(), nil, nil), recheckBudget: time.Second}
		ctx := context.WithValue(t.Context(), browserPrincipalContextKey{}, browser.BrowserPrincipal{Local: true})
		_, err := server.humaRecheckAgents(ctx, &struct{}{})
		var status huma.StatusError
		require.ErrorAs(t, err, &status)
		require.Equal(t, 504, status.GetStatus())
		<-started
		_, err = server.humaRecheckAgents(ctx, &struct{}{})
		require.ErrorAs(t, err, &status)
		require.Equal(t, 504, status.GetStatus())
		require.EqualValues(t, 1, probes.Load())
		c.mu.Lock()
		require.False(t, c.checked)
		c.mu.Unlock()
		close(release)
		c.wait()
		c.mu.Lock()
		defer c.mu.Unlock()
		require.Equal(t, "late", c.latest.Name)
		require.True(t, c.availability.manual)
	})
}

func TestRecheckAgentsStopCancelsProbe(t *testing.T) {
	c := newAgentHealthCache()
	started := make(chan struct{})
	c.probePATH = func(ctx context.Context) (string, error) { close(started); <-ctx.Done(); return "", ctx.Err() }
	c.run = func(context.Context, *config.Config) (storage.ComponentHealth, agentAvailability) {
		return storage.ComponentHealth{}, agentAvailability{}
	}
	_, ok := c.startRecheck(config.DefaultConfig)
	require.True(t, ok)
	<-started
	c.stop()
	c.mu.Lock()
	checked := c.checked
	c.mu.Unlock()
	require.False(t, checked)
	_, ok = c.startRecheck(config.DefaultConfig)
	require.False(t, ok)
}

func TestRecheckAgentsConcurrentCallersShareProbe(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newAgentHealthCache()
		defer c.stop()
		started, release := make(chan struct{}), make(chan struct{})
		var probes atomic.Int32
		c.probePATH = func(context.Context) (string, error) {
			if probes.Add(1) == 1 {
				close(started)
			}
			<-release
			return "", nil
		}
		c.run = func(context.Context, *config.Config) (storage.ComponentHealth, agentAvailability) {
			return storage.ComponentHealth{}, agentAvailability{manual: true, automatic: true}
		}
		server := &Server{agentHealth: c, configWatcher: events.NewConfigWatcher("", config.DefaultConfig(), nil, nil), recheckBudget: 5 * time.Second}
		ctx := context.WithValue(t.Context(), browserPrincipalContextKey{}, browser.BrowserPrincipal{Local: true})
		type response struct {
			out *daemonapi.RecheckAgentsOutput
			err error
		}
		results := make(chan response, 10)
		call := func() { out, err := server.humaRecheckAgents(ctx, &struct{}{}); results <- response{out, err} }
		go call()
		<-started
		for range 9 {
			go call()
		}
		synctest.Wait()
		close(release)
		for range 10 {
			r := <-results
			if assert.NoError(t, r.err) {
				assert.True(t, r.out.Body.ReviewAgentsAvailable)
				assert.True(t, r.out.Body.AutomaticReviewAgentsAvailable)
			}
		}
		require.EqualValues(t, 1, probes.Load())
	})
}

func TestRecheckAgentsConcurrentClick(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	dir := t.TempDir()
	c := newAgentHealthCache()
	t.Cleanup(c.stop)
	started, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	c.probePATH = func(context.Context) (string, error) {
		if calls.Add(1) == 1 {
			close(started)
			<-release
		}
		return dir, nil
	}
	c.run = func(context.Context, *config.Config) (storage.ComponentHealth, agentAvailability) {
		return storage.ComponentHealth{}, agentAvailability{manual: true}
	}
	cfg := config.DefaultConfig()
	first, ok := c.startRecheck(func() *config.Config { return cfg })
	require.True(t, ok)
	<-started
	joined, ok := c.startRecheck(func() *config.Config { return cfg })
	require.True(t, ok)
	close(release)
	require.True(t, (<-first).availability.manual)
	require.True(t, (<-joined).availability.manual)
	c.wait()
	second, ok := c.startRecheck(func() *config.Config { return cfg })
	require.True(t, ok)
	require.True(t, (<-second).availability.manual)
	c.wait()
	require.EqualValues(t, 2, calls.Load())
	count := 0
	for _, entry := range filepath.SplitList(os.Getenv("PATH")) {
		if entry == dir {
			count++
		}
	}
	require.Equal(t, 1, count)
}

func TestRecheckAgentsStopCancelsCheck(t *testing.T) {
	c := newAgentHealthCache()
	started := make(chan struct{})
	c.probePATH = func(context.Context) (string, error) { return "", nil }
	c.run = func(ctx context.Context, _ *config.Config) (storage.ComponentHealth, agentAvailability) {
		close(started)
		<-ctx.Done()
		return storage.ComponentHealth{}, agentAvailability{}
	}
	_, ok := c.startRecheck(config.DefaultConfig)
	require.True(t, ok)
	<-started
	c.stop()
	c.mu.Lock()
	checked := c.checked
	c.mu.Unlock()
	require.False(t, checked)
	_, ok = c.startRecheck(config.DefaultConfig)
	require.False(t, ok)
}
