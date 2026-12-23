package daemon

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/stacktest"

	"go.kenn.io/roborev/internal/config"
)

// StaticConfig is a ConfigGetter that always returns the same config.
type StaticConfig struct{ cfg *config.Config }

func NewStaticConfig(cfg *config.Config) *StaticConfig { return &StaticConfig{cfg: cfg} }

func (sc *StaticConfig) Config() *config.Config { return sc.cfg }

// configWatcherHarness encapsulates the watcher, broadcaster, temp paths, and event channel.
type configWatcherHarness struct {
	Watcher     *ConfigWatcher
	Broadcaster Broadcaster
	ConfigPath  string
	EventCh     <-chan Event
	dir         string
}

const (
	eventConfigReloaded = "config.reloaded"
	reloadTimeout       = 2 * time.Second
)

func newConfigWatcherHarness(t *testing.T, initialConfig string) *configWatcherHarness {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")

	writeTestFile(t, path, initialConfig)

	cfg, err := config.LoadGlobalFrom(path)
	require.NoError(t, err, "Failed to load config")

	bc := NewBroadcaster()
	_, ch := bc.Subscribe("")
	cw := NewConfigWatcher(path, cfg, bc, nil)

	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)

	require.NoError(t, cw.Start(ctx))
	t.Cleanup(cw.Stop)

	return &configWatcherHarness{
		Watcher:     cw,
		Broadcaster: bc,
		ConfigPath:  path,
		EventCh:     ch,
		dir:         dir,
	}
}

func setupUnstartedWatcher(t *testing.T, configPath string) *ConfigWatcher {
	t.Helper()
	cfg := &config.Config{DefaultAgent: "test"}
	broadcaster := NewBroadcaster()
	return NewConfigWatcher(configPath, cfg, broadcaster, nil)
}

func (h *configWatcherHarness) updateConfig(t *testing.T, content string) {
	t.Helper()
	writeTestFile(t, h.ConfigPath, content)
}

func (h *configWatcherHarness) updateConfigAndWait(t *testing.T, content string) {
	t.Helper()
	h.updateConfig(t, content)
	h.waitForReload(t)
}

func (h *configWatcherHarness) waitForReload(t *testing.T) {
	t.Helper()
	timeout := time.After(reloadTimeout)
	for {
		select {
		case event := <-h.EventCh:
			if event.Type == eventConfigReloaded {
				return
			}
		case <-timeout:
			stacktest.Dump(t)
			require.Condition(t, func() bool {
				return false
			}, "Timeout waiting for config.reloaded event")
		}
	}
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
}

func requireNever(t *testing.T, condition func() bool, duration, interval time.Duration) {
	t.Helper()
	timeout := time.After(duration)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-timeout:
			return
		case <-ticker.C:
			require.False(t, condition(), "condition evaluated to true within %v", duration)
		}
	}
}

func TestConfigWatcher_NoConfigPath(t *testing.T) {
	cw := setupUnstartedWatcher(t, "")

	ctx := t.Context()

	err := cw.Start(ctx)
	require.NoError(t, err, "Start with empty configPath should not error")

	// Stop should not panic
	cw.Stop()
}

func TestConfigWatcher_Reloads(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name          string
		initialConfig string
		updateConfig  string
		validate      func(*testing.T, *config.Config)
	}{
		{
			name: "Update Agent and Workers",
			initialConfig: `
default_agent = "codex"
max_workers = 2
`,
			updateConfig: `
default_agent = "gemini"
max_workers = 4
`,
			validate: func(t *testing.T, c *config.Config) {
				assert.Equal(t, "gemini", c.DefaultAgent)
				assert.Equal(t, 4, c.MaxWorkers)
			},
		},
		{
			name: "Update Hot Reloadable Settings",
			initialConfig: `
default_agent = "codex"
review_context_count = 3
job_timeout_minutes = 10
`,
			updateConfig: `
default_agent = "claude-code"
review_context_count = 7
job_timeout_minutes = 30
`,
			validate: func(t *testing.T, c *config.Config) {
				assert.Equal(t, 7, c.ReviewContextCount)
				assert.Equal(t, 30, c.JobTimeoutMinutes)
				assert.Equal(t, "claude-code", c.DefaultAgent)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newConfigWatcherHarness(t, tt.initialConfig)

			// Verify initial state
			assert.True(t, h.Watcher.LastReloadedAt().IsZero(), "LastReloadedAt should be zero initially, got %v", h.Watcher.LastReloadedAt())

			before := time.Now()
			h.updateConfigAndWait(t, tt.updateConfig)
			after := time.Now()

			tt.validate(t, h.Watcher.Config())

			// Verify LastReloadedAt was recorded during the reload.
			reloadedAt := h.Watcher.LastReloadedAt()
			assert.False(t, reloadedAt.IsZero(), "LastReloadedAt should not be zero after reload")
			assert.False(t, reloadedAt.Before(before), "LastReloadedAt %v should not predate reload start %v", reloadedAt, before)
			assert.False(t, reloadedAt.After(after), "LastReloadedAt %v should not postdate reload completion %v", reloadedAt, after)
		})
	}
}

func TestConfigWatcher_InvalidConfigDoesNotCrash(t *testing.T) {
	t.Parallel()
	h := newConfigWatcherHarness(t, `default_agent = "codex"`)

	// Write invalid TOML - this should not crash the watcher
	h.updateConfig(t, `this is not valid toml [[[`)

	// Wait for debounce (200ms) plus margin for the reload attempt (no event fired for failure)
	requireNever(t, func() bool {
		return h.Watcher.Config().DefaultAgent != "codex"
	}, 300*time.Millisecond, 50*time.Millisecond)

	// Config should still be the original value
	assert.Equal(t, "codex", h.Watcher.Config().DefaultAgent, "Config should not change on invalid TOML, DefaultAgent = %q", h.Watcher.Config().DefaultAgent)

	// Watcher should still be working - fix the config
	h.updateConfigAndWait(t, `default_agent = "gemini"`)

	// Now config should be updated
	assert.Equal(t, "gemini", h.Watcher.Config().DefaultAgent, "After fix, DefaultAgent = %q, want %q", h.Watcher.Config().DefaultAgent, "gemini")
}

func TestConfigWatcherPreservesRestartRequiredWebConfig(t *testing.T) {
	h := newConfigWatcherHarness(t, `[web]
listen = "127.0.0.1:7400"
public_origin = "https://reviews.example.com"
auth_token = "MDEyMzQ1Njc4OWFiY2RlZmdoaWprbG1ub3BxcnN0dXY"
`)

	h.updateConfigAndWait(t, `[web]
listen = "127.0.0.1:7500"
public_origin = "https://review-ui.example.com"
auth_token = "YWJjZGVmZ2hpamtsbW5vcHFyc3R1dnd4eXowMTIzNDU"
`)

	web := h.Watcher.Config().Web
	assert.Equal(t, "127.0.0.1:7400", web.Listen)
	assert.Equal(t, "https://reviews.example.com", web.PublicOrigin)
	assert.Equal(t, testBrowserAuthToken, web.AuthToken)
}

func TestConfigWatcherPreservesRestartRequiredMCPConfig(t *testing.T) {
	h := newConfigWatcherHarness(t, `[mcp]
enabled = true
`)

	h.updateConfigAndWait(t, `[mcp]
enabled = false
`)

	assert.True(t, h.Watcher.Config().MCP.Enabled, "the mounted MCP endpoint cannot change until restart")
}

func TestConfigWatcherPreservesRestartRequiredEmbeddingSearchConfig(t *testing.T) {
	h := newConfigWatcherHarness(t, `[search.embeddings]
base_url = "https://api.example.test/v1"
model = "embed-old"
dims = 1024
`)

	h.updateConfigAndWait(t, `[search.embeddings]
base_url = "https://api.example.test/v1"
model = "embed-new"
dims = 768
`)

	require.NotNil(t, h.Watcher.Config().Search.Embeddings)
	assert.Equal(t, "embed-old", h.Watcher.Config().Search.Embeddings.Model)
	assert.Equal(t, 1024, h.Watcher.Config().Search.Embeddings.Dims)
}

func TestConfigWatcher_StopDrainsReload(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	writeTestFile(t, path, "[ci]\nenabled = true\n")
	cw := NewConfigWatcher(path, config.DefaultConfig(), NewBroadcaster(), nil)
	started := make(chan struct{})
	finished := make(chan struct{})
	calls := 0
	cw.OnReload(func(*config.Config) {
		calls++
		if calls == 1 {
			close(started)
			<-cw.stopCh
			close(finished)
		}
	})
	done := make(chan error, 1)
	go func() { done <- cw.reloadConfig() }()
	select {
	case <-started:
	case err := <-done:
		t.Fatalf("reload returned before callback: %v", err)
	}
	cw.Stop()
	select {
	case <-finished:
	default:
		t.Error("Stop returned while a reload callback was running")
	}
	require.NoError(t, <-done)
	_ = cw.reloadConfig()
	assert.Equal(t, 1, calls)
}

func TestConfigWatcher_DoubleStopSafe(t *testing.T) {
	cw := setupUnstartedWatcher(t, "")

	// Multiple Stop() calls should not panic
	cw.Stop()
	cw.Stop()
	cw.Stop()
}

func TestConfigWatcher_StopAfterStart(t *testing.T) {
	h := newConfigWatcherHarness(t, `default_agent = "test"`)

	// Stop multiple times should not panic (cleanup will also call Stop)
	h.Watcher.Stop()
	h.Watcher.Stop()
}

func TestConfigWatcher_StartAfterStopErrors(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(dir, "config.toml")

	writeTestFile(t, configPath, `default_agent = "test"`)

	cfg, _ := config.LoadGlobalFrom(configPath)
	broadcaster := NewBroadcaster()
	cw := NewConfigWatcher(configPath, cfg, broadcaster, nil)

	ctx := t.Context()

	// Start and stop
	require.NoError(t, cw.Start(ctx))
	cw.Stop()

	// Start after Stop should error (not restart-safe)
	err := cw.Start(ctx)
	assert.Error(t, err)
}

func TestConfigWatcher_ReloadCounter(t *testing.T) {
	t.Parallel()
	h := newConfigWatcherHarness(t, `default_agent = "codex"`)

	// Initial counter should be 0
	assert.Equal(t, uint64(0), h.Watcher.ReloadCounter(), "Initial ReloadCounter = %d, want 0", h.Watcher.ReloadCounter())

	// First reload
	h.updateConfigAndWait(t, `default_agent = "gemini"`)
	assert.Equal(t, uint64(1), h.Watcher.ReloadCounter(), "After first reload, ReloadCounter = %d, want 1", h.Watcher.ReloadCounter())

	// Second reload
	h.updateConfigAndWait(t, `default_agent = "claude-code"`)
	assert.Equal(t, uint64(2), h.Watcher.ReloadCounter(), "After second reload, ReloadCounter = %d, want 2", h.Watcher.ReloadCounter())
}

func TestConfigWatcher_ReloadsSymlinkTarget(t *testing.T) {
	t.Parallel()
	for _, state := range []string{"existing", "missing"} {
		t.Run(state, func(t *testing.T) {
			t.Parallel()
			testReloadSymlinkTarget(t, state == "existing")
		})
	}
}

func testReloadSymlinkTarget(t *testing.T, existing bool) {
	t.Helper()
	target := filepath.Join(t.TempDir(), "shared.toml")
	if existing {
		writeTestFile(t, target, `default_agent = "test"`)
	}
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.Symlink(target, path); err != nil {
		t.Skipf("cannot create symlink: %v", err)
	}
	cw := setupUnstartedWatcher(t, path)
	require.NoError(t, cw.Start(t.Context()))
	t.Cleanup(cw.Stop)

	require.NoError(t, config.UpdateGlobalField(path, &config.Config{DefaultAgent: "gemini"}, "default_agent"))
	require.Eventually(t, func() bool {
		return cw.Config().DefaultAgent == "gemini"
	}, reloadTimeout, 10*time.Millisecond)
}

func TestConfigWatcher_NewSymlinkTarget(t *testing.T) {
	t.Parallel()
	h := newConfigWatcherHarness(t, `default_agent = "codex"`)
	target := filepath.Join(t.TempDir(), "shared.toml")
	writeTestFile(t, target, `default_agent = "test"`)
	require.NoError(t, os.Remove(h.ConfigPath))
	if err := os.Symlink(target, h.ConfigPath); err != nil {
		t.Skipf("cannot create symlink: %v", err)
	}
	h.waitForReload(t)
	require.Equal(t, "test", h.Watcher.Config().DefaultAgent)

	writeTestFile(t, target, `default_agent = "gemini"`)
	// Wait for fsnotify to report the write in the new directory.
	require.Eventually(t, func() bool {
		return h.Watcher.Config().DefaultAgent == "gemini"
	}, reloadTimeout, 10*time.Millisecond)
}

func TestConfigWatcher_UnwatchableSymlinkTarget(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	target := filepath.Join(dir, "shared.toml")
	writeTestFile(t, target, `default_agent = "test"`)
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.Symlink(target, path); err != nil {
		t.Skipf("cannot create symlink: %v", err)
	}
	require.NoError(t, os.Chmod(dir, 0o300))
	t.Cleanup(func() { require.NoError(t, os.Chmod(dir, 0o700)) })
	require.FileExists(t, path)
	cw := setupUnstartedWatcher(t, path)
	t.Cleanup(cw.Stop)
	require.NoError(t, cw.Start(t.Context()))

	require.NoError(t, os.Remove(path))
	writeTestFile(t, path, `default_agent = "gemini"`)
	// Wait for fsnotify to report the replacement in the config directory.
	require.Eventually(t, func() bool {
		return cw.Config().DefaultAgent == "gemini"
	}, reloadTimeout, 10*time.Millisecond)
}

func TestConfigWatcher_AtomicSaveViaRename(t *testing.T) {
	t.Parallel()
	h := newConfigWatcherHarness(t, `default_agent = "codex"`)

	// Simulate atomic save: write to temp file then rename
	tmpFile := filepath.Join(h.dir, "config.toml.tmp")
	writeTestFile(t, tmpFile, `default_agent = "gemini"`)
	require.NoError(t, os.Rename(tmpFile, h.ConfigPath))

	h.waitForReload(t)

	// Verify config was updated
	assert.Equal(t, "gemini", h.Watcher.Config().DefaultAgent, "After atomic save, DefaultAgent = %q, want %q", h.Watcher.Config().DefaultAgent, "gemini")
}

func TestConfigWatcherRejectsUnreadableWebTokenFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	old := config.DefaultConfig()
	old.HookTimeoutSeconds = 17
	watcher := NewConfigWatcher(path, old, NewBroadcaster(), nil)
	require.NoError(t, os.WriteFile(path, []byte("hook_timeout_seconds = 29\n[web]\nauth_token_file = 'missing-token'\n"), 0o600))
	require.Error(t, watcher.reloadConfig())
	assert.Same(t, old, watcher.Config())
	assert.Zero(t, watcher.ReloadCounter())
}

func TestConfigWatcherRejectsNegativeCICommentCap(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	old := config.DefaultConfig()
	old.CI.CommentMaxFindings = 2
	watcher := NewConfigWatcher(path, old, NewBroadcaster(), nil)
	require.NoError(t, os.WriteFile(path, []byte("[ci]\ncomment_max_findings = -1\n"), 0o600))
	watcher.reloadConfig()
	assert.Same(t, old, watcher.Config(), "invalid cap must preserve active configuration")
	assert.Equal(t, 2, watcher.Config().CI.CommentMaxFindings)
	assert.Zero(t, watcher.ReloadCounter())
	require.NoError(t, os.WriteFile(path, []byte("[ci]\ncomment_max_findings = 0\n"), 0o600))
	watcher.reloadConfig()
	assert.Equal(t, 0, watcher.Config().CI.CommentMaxFindings)
	assert.Equal(t, uint64(1), watcher.ReloadCounter(), "an explicit unlimited cap remains a valid reload")
}

func TestConfigWatcherRejectsInvalidSchedule(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	old := config.DefaultConfig()
	watcher := NewConfigWatcher(path, old, NewBroadcaster(), nil)
	writeTestFile(t, path, "[schedule]\nmax_files = -1\n")
	watcher.reloadConfig()
	assert.Same(t, old, watcher.Config())
	assert.Zero(t, watcher.ReloadCounter())
}
