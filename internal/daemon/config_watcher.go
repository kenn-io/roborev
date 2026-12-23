package daemon

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/config"
)

// ConfigGetter provides access to the current config
type ConfigGetter interface {
	Config() *config.Config
}

// ConfigWatcher watches config.toml for changes and reloads configuration.
//
// Hot-reloadable settings take effect immediately: default_agent, job_timeout,
// agent_quota_cooldown, allow_unsafe_agents, anthropic_api_key,
// review_context_count, prompt_retention_days, job_log_retention_days,
// max_workers.
//
// Settings requiring restart: auth_key, auth_key_file, ROBOREV_AUTH_KEY,
// ROBOREV_AUTH_KEY_FILE, server_addr, ci.github_api_url,
// [web], [sync] section.
// These are read at startup and the running values are preserved even if the
// config file changes. The config object may show file values after reload,
// but the actual running server address is fixed at startup. CLI flag
// overrides (--addr, --workers) remain in effect for the daemon's lifetime;
// with --workers, file changes to max_workers are ignored.
//
// Note: ConfigWatcher is not restart-safe. Once Stop() is called, Start() will
// return an error. Create a new ConfigWatcher instance if restart is needed.
type ConfigWatcher struct {
	configPath     string
	cfg            *config.Config
	cfgMu          sync.RWMutex
	reloadMu       sync.Mutex // serialize loading, publication, and callbacks
	broadcaster    Broadcaster
	activityLog    *ActivityLog
	watcher        *fsnotify.Watcher
	stopCh         chan struct{}
	stopOnce       sync.Once
	stopped        bool      // True after Stop() is called
	lastReloadedAt time.Time // Time of last successful config reload
	reloadCounter  uint64    // Monotonic counter for reload events (sub-second precision)
	// pinnedMaxWorkers is the --workers flag value; 0 lets the file decide.
	pinnedMaxWorkers int
	// onReload callbacks apply a reloaded config to running components.
	onReload []func(*config.Config)
}

// NewConfigWatcher creates a new config watcher
func NewConfigWatcher(configPath string, cfg *config.Config, broadcaster Broadcaster, activityLog *ActivityLog) *ConfigWatcher {
	return &ConfigWatcher{
		configPath:  configPath,
		cfg:         cfg,
		broadcaster: broadcaster,
		activityLog: activityLog,
		stopCh:      make(chan struct{}),
	}
}

// Start begins watching the config file for changes.
// Returns an error if the watcher has already been stopped.
func (cw *ConfigWatcher) Start(ctx context.Context) error {
	// Check if already stopped (not restart-safe)
	cw.cfgMu.RLock()
	stopped := cw.stopped
	cw.cfgMu.RUnlock()
	if stopped {
		return fmt.Errorf("config watcher already stopped; create a new instance to restart")
	}

	// Skip watching if no config path provided (e.g., in tests)
	if cw.configPath == "" {
		return nil
	}

	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		return err
	}
	cw.cfgMu.Lock()
	cw.watcher = watcher
	cw.cfgMu.Unlock()

	// Watch the directory containing the config file, not the file itself.
	// This handles editors that do atomic writes (delete + create).
	if err := watcher.Add(filepath.Dir(cw.configPath)); err != nil {
		watcher.Close()
		cw.cfgMu.Lock()
		cw.watcher = nil
		cw.cfgMu.Unlock()
		return err
	}

	go cw.watchLoop(ctx, cw.watchTarget())
	return nil
}

// OnReload registers fn to run with the new config after each successful
// reload.
func (cw *ConfigWatcher) OnReload(fn func(*config.Config)) {
	cw.cfgMu.Lock()
	defer cw.cfgMu.Unlock()
	cw.onReload = append(cw.onReload, fn)
}

// Stop stops the config watcher. Safe to call multiple times.
func (cw *ConfigWatcher) Stop() {
	cw.stopOnce.Do(cw.shutdown)
}

// shutdown stops watching and waits for any reload in flight to finish.
func (cw *ConfigWatcher) shutdown() {
	cw.cfgMu.Lock()
	cw.stopped = true
	w := cw.watcher
	cw.cfgMu.Unlock()
	close(cw.stopCh)
	if w != nil {
		w.Close()
	}
	cw.reloadMu.Lock()
	defer cw.reloadMu.Unlock()
}

// loadConfig reads the config file, refusing once the watcher has stopped.
func (cw *ConfigWatcher) loadConfig() (*config.Config, error) {
	cw.cfgMu.RLock()
	defer cw.cfgMu.RUnlock()
	if cw.stopped {
		return nil, fmt.Errorf("config watcher stopped")
	}
	return config.LoadGlobalFrom(cw.configPath)
}

// Config returns the current config with read lock
func (cw *ConfigWatcher) Config() *config.Config {
	cw.cfgMu.RLock()
	defer cw.cfgMu.RUnlock()
	return cw.cfg
}

// LastReloadedAt returns the time of the last successful config reload
func (cw *ConfigWatcher) LastReloadedAt() time.Time {
	cw.cfgMu.RLock()
	defer cw.cfgMu.RUnlock()
	return cw.lastReloadedAt
}

// ReloadCounter returns a monotonic counter incremented on each reload.
// Use this instead of timestamp comparison to detect reloads that happen
// within the same second.
func (cw *ConfigWatcher) ReloadCounter() uint64 {
	cw.cfgMu.RLock()
	defer cw.cfgMu.RUnlock()
	return cw.reloadCounter
}

func (cw *ConfigWatcher) watchTarget() string {
	target, err := resolveTarget(cw.configPath)
	if err != nil || filepath.Dir(target) == filepath.Dir(cw.configPath) {
		return target
	}
	if err := cw.watcher.Add(filepath.Dir(target)); err != nil {
		log.Printf("Failed to watch config target directory: %v", err)
	}
	return target
}

// resolveTarget is filepath.EvalSymlinks, except that a link to a file that
// doesn't exist yet resolves to where that file will appear.
func resolveTarget(path string) (string, error) {
	target, err := filepath.EvalSymlinks(path)
	if !errors.Is(err, fs.ErrNotExist) {
		return target, err
	}
	dest, linkErr := os.Readlink(path)
	if linkErr != nil {
		return "", err
	}
	if !filepath.IsAbs(dest) {
		dest = filepath.Join(filepath.Dir(path), dest)
	}
	if next, nextErr := resolveTarget(dest); nextErr == nil {
		return next, nil
	}
	return dest, nil
}

func (cw *ConfigWatcher) watchLoop(ctx context.Context, target string) {
	// Debounce timer to handle rapid file changes
	var debounceTimer *time.Timer
	debounceDelay := 200 * time.Millisecond

	for {
		select {
		case <-ctx.Done():
			return
		case <-cw.stopCh:
			return
		case event, ok := <-cw.watcher.Events:
			if !ok {
				return
			}

			// Include renames for editors that save atomically.
			if event.Op&(fsnotify.Write|fsnotify.Create|fsnotify.Rename) == 0 {
				continue
			}
			if event.Name == filepath.Clean(cw.configPath) {
				target = cw.watchTarget()
			} else if event.Name != target {
				continue
			}

			// Debounce: reset timer on each event
			if debounceTimer != nil {
				debounceTimer.Stop()
			}
			debounceTimer = time.AfterFunc(debounceDelay, func() {
				if err := cw.reloadConfig(); err != nil {
					log.Printf("Failed to reload config: %v", err)
				}
			})

		case err, ok := <-cw.watcher.Errors:
			if !ok {
				return
			}
			log.Printf("Config watcher error: %v", err)
		}
	}
}

func (cw *ConfigWatcher) reloadConfig() error {
	cw.reloadMu.Lock()
	defer cw.reloadMu.Unlock()

	newCfg, err := cw.loadConfig()
	if err != nil {
		return err
	}
	cw.cfgMu.Lock()
	oldCfg := cw.cfg
	requestedWeb := newCfg.Web
	newCfg.Web = oldCfg.Web
	requestedMCP := newCfg.MCP
	newCfg.MCP = oldCfg.MCP
	requestedSearch := newCfg.Search
	newCfg.Search = oldCfg.Search
	requestedMaxWorkers := newCfg.MaxWorkers
	if cw.pinnedMaxWorkers > 0 {
		newCfg.MaxWorkers = cw.pinnedMaxWorkers
	}
	cw.cfg = newCfg
	cw.lastReloadedAt = time.Now()
	cw.reloadCounter++
	onReload := slices.Clone(cw.onReload)
	cw.cfgMu.Unlock()

	// Update global agent settings
	agent.SetAllowUnsafeAgents(newCfg.AllowUnsafeAgents != nil && *newCfg.AllowUnsafeAgents)
	agent.SetCodexSandboxDisabled(newCfg.DisableCodexSandbox)
	agent.SetAnthropicAPIKey(newCfg.AnthropicAPIKey)

	// Log what changed (for debugging)
	logConfigChanges(oldCfg, newCfg)
	if !reflect.DeepEqual(requestedWeb, oldCfg.Web) {
		log.Printf("Config change: [web] settings changed (requires daemon restart to take effect)")
	}
	if requestedMCP != oldCfg.MCP {
		log.Printf("Config change: [mcp] settings changed (requires daemon restart to take effect)")
	}
	if !reflect.DeepEqual(requestedSearch, oldCfg.Search) {
		log.Printf("Config change: [search] settings changed (requires daemon restart to take effect)")
	}
	if requestedMaxWorkers != newCfg.MaxWorkers {
		log.Printf("Config change: max_workers = %d ignored because the daemon was started with --workers %d", requestedMaxWorkers, newCfg.MaxWorkers)
	}

	for _, fn := range onReload {
		fn(newCfg)
	}

	// Broadcast config reloaded event to notify connected clients
	cw.broadcaster.Broadcast(Event{
		Type: "config.reloaded",
		TS:   time.Now(),
	})

	if cw.activityLog != nil {
		cw.activityLog.Log(
			"config.reloaded", "config",
			"config reloaded",
			map[string]string{"path": cw.configPath},
		)
	}

	log.Printf("Config reloaded successfully")
	return nil
}

func logConfigChanges(old, new *config.Config) {
	if old.DefaultAgent != new.DefaultAgent {
		log.Printf("Config change: default_agent %q -> %q", old.DefaultAgent, new.DefaultAgent)
	}
	if old.ReviewContextCount != new.ReviewContextCount {
		log.Printf("Config change: review_context_count %d -> %d", old.ReviewContextCount, new.ReviewContextCount)
	}
	if old.JobTimeoutMinutes != new.JobTimeoutMinutes {
		log.Printf("Config change: job_timeout_minutes %d -> %d", old.JobTimeoutMinutes, new.JobTimeoutMinutes)
	}
	if old.AgentQuotaCooldown != new.AgentQuotaCooldown {
		log.Printf("Config change: agent_quota_cooldown %q -> %q", old.AgentQuotaCooldown, new.AgentQuotaCooldown)
	}
	oldUnsafe := old.AllowUnsafeAgents != nil && *old.AllowUnsafeAgents
	newUnsafe := new.AllowUnsafeAgents != nil && *new.AllowUnsafeAgents
	if oldUnsafe != newUnsafe {
		log.Printf("Config change: allow_unsafe_agents %v -> %v", oldUnsafe, newUnsafe)
	}
	if old.MaxWorkers != new.MaxWorkers {
		log.Printf("Config change: max_workers %d -> %d", old.MaxWorkers, new.MaxWorkers)
	}
	if old.ServerAddr != new.ServerAddr {
		log.Printf("Config change: server_addr %q -> %q (requires daemon restart to take effect)", old.ServerAddr, new.ServerAddr)
	}
	if old.CI.GitHubAPIURL != new.CI.GitHubAPIURL {
		log.Printf("Config change: ci.github_api_url %q -> %q (requires daemon restart to take effect)", old.CI.GitHubAPIURL, new.CI.GitHubAPIURL)
	}
}
