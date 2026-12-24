package agent

import (
	"fmt"
	"sort"
	"strings"

	"go.kenn.io/kit/pathenv"

	"go.kenn.io/roborev/internal/agentname"
	"go.kenn.io/roborev/internal/config"
)

// ACPConfigName returns the configuration key represented by an agent name.
// Named ACP agents have exactly one identity: acp.<name>.
func ACPConfigName(name string) string {
	if configName, ok := agentname.ACPConfigName(name); ok {
		return configName
	}
	return ""
}

func namedACPAgentName(configName string) string {
	configName = strings.TrimSpace(configName)
	if configName == "" {
		return ""
	}
	return agentname.NamedACP(configName)
}

// StorageNameFromConfig returns the durable database identity for an agent.
// Named ACP entries are namespaced so stored jobs never confuse a configured
// entry with a built-in agent identity.
func StorageNameFromConfig(
	name string,
	repoCfg *config.RepoConfig,
	cfg *config.Config,
) string {
	name = strings.TrimSpace(name)
	if configName := ACPConfigName(name); configName != "" &&
		isConfiguredACPAgentNameFromConfig(name, cfg, repoCfg) {
		return namedACPAgentName(configName)
	}
	return name
}

func loadRepoConfig(repoPath string) *config.RepoConfig {
	if strings.TrimSpace(repoPath) == "" {
		return nil
	}
	repoCfg, _ := config.LoadRepoConfig(repoPath)
	return repoCfg
}

func isConfiguredACPAgentName(name string, cfg *config.Config, repoPath string) bool {
	return isConfiguredACPAgentNameFromConfig(name, cfg, loadRepoConfig(repoPath))
}

func isConfiguredACPAgentNameFromConfig(name string, cfg *config.Config, repoCfg *config.RepoConfig) bool {
	rawName := ACPConfigName(name)
	if rawName == "" {
		return false
	}
	_, ok := config.ResolveACPAgentConfigFromConfig(rawName, repoCfg, cfg)
	return ok
}

func configuredACPAgentFromConfig(
	name string,
	repoCfg *config.RepoConfig,
	cfg *config.Config,
) (*ACPAgent, error) {
	configName := ACPConfigName(name)
	acpCfg, ok := config.ResolveACPAgentConfigFromConfig(configName, repoCfg, cfg)
	if !ok {
		return nil, fmt.Errorf("ACP agent %q is not configured", configName)
	}
	return configuredACPAgentWithConfig(configName, &acpCfg)
}

func configuredACPAgentWithConfig(name string, acpCfg *config.ACPAgentConfig) (*ACPAgent, error) {
	name = strings.TrimSpace(name)
	candidate := config.ACPAgentConfig{}
	if acpCfg != nil {
		candidate = *acpCfg
	}
	if err := config.ValidateACPAgentConfig(name, candidate); err != nil {
		return nil, err
	}
	return NewACPAgentFromConfig(namedACPAgentName(name), &candidate), nil
}

// resolveAvailableBackupWithConfig returns the first backup agent whose
// command resolves to an available binary. Named ACP backups resolve through
// their own configuration entry.
func resolveAvailableBackupWithConfig(
	preferred string,
	backups []string,
	repoCfg *config.RepoConfig,
	cfg *config.Config,
) (Agent, bool, error) {
	for _, backup := range backups {
		raw := strings.TrimSpace(backup)
		if raw == "" {
			continue
		}
		if isConfiguredACPAgentNameFromConfig(raw, cfg, repoCfg) {
			acpAgent, err := configuredACPAgentFromConfig(raw, repoCfg, cfg)
			if err != nil {
				return nil, false, err
			}
			if _, err := pathenv.LookPath(acpAgent.CommandName()); err == nil {
				return acpAgent, true, nil
			}
			continue
		}
		backup = resolveAlias(raw)
		if backup == preferred {
			continue
		}
		registryMu.RLock()
		_, inReg := registry[backup]
		registryMu.RUnlock()
		if inReg && isAvailableWithConfig(backup, cfg) {
			agent, _ := Get(backup)
			return applyAvailableCommand(agent, cfg), true, nil
		}
	}
	return nil, false, nil
}

// isAvailableWithConfig checks whether the named agent can be resolved
// to an executable command, considering config command overrides. If a
// config override points to an available binary, the agent is considered
// available even when the default command isn't in PATH.
//
// Overrides use the same identity validation as default commands (e.g.
// cursor_cmd must not resolve to Grok's agent alias).
func isAvailableWithConfig(name string, cfg *config.Config) bool {
	name = resolveAlias(name)
	registryMu.RLock()
	a, ok := registry[name]
	registryMu.RUnlock()
	if !ok {
		return false
	}
	ca, ok := a.(CommandAgent)
	if !ok {
		return true // non-command agents (e.g. test) are always available
	}
	// Check the configured command first — it takes priority.
	if override := commandOverrideForAgent(name, cfg); override != "" {
		return availableCommandForAgent(ca, override)
	}
	// Fall back to the default (hardcoded) command.
	return firstAvailableCommand(ca) != ""
}

type resolveMode uint8

const (
	resolveExact resolveMode = iota
	resolveBackupsOnly
	resolveAllowFallback
)

func resolveAgent(
	repoCfg *config.RepoConfig,
	cfg *config.Config,
	preferred string,
	backups []string,
	mode resolveMode,
) (Agent, error) {
	rawPreferred := strings.TrimSpace(preferred)
	if mode == resolveExact && rawPreferred == "" {
		return nil, fmt.Errorf("empty agent name")
	}

	var skipPreferred string
	errPreferred := rawPreferred
	if isConfiguredACPAgentNameFromConfig(rawPreferred, cfg, repoCfg) {
		acpAgent, err := configuredACPAgentFromConfig(rawPreferred, repoCfg, cfg)
		if err != nil {
			return nil, err
		}
		if _, err := pathenv.LookPath(acpAgent.CommandName()); err == nil {
			return acpAgent, nil
		} else if mode == resolveExact {
			return nil, fmt.Errorf("agent %q command %q unavailable: %w", rawPreferred, acpAgent.CommandName(), err)
		}
	} else {
		canonical := resolveAlias(rawPreferred)
		skipPreferred = canonical
		errPreferred = canonical
		if canonical != "" {
			a, err := Get(canonical)
			if err != nil {
				return nil, &UnknownAgentError{
					Name:  canonical,
					Known: AvailableNamesFromConfig(repoCfg, cfg),
				}
			}
			if isAvailableWithConfig(canonical, cfg) {
				return applyAvailableCommand(a, cfg), nil
			}
			if mode == resolveExact {
				if override := commandOverrideForAgent(canonical, cfg); override != "" {
					return nil, fmt.Errorf("agent %q command %q unavailable", canonical, override)
				}
				return nil, fmt.Errorf("agent %q unavailable", canonical)
			}
		}
	}

	backup, ok, err := resolveAvailableBackupWithConfig(skipPreferred, backups, repoCfg, cfg)
	if err != nil {
		return nil, err
	}
	if ok {
		return backup, nil
	}

	if mode == resolveBackupsOnly {
		return nil, unavailablePreferredBackupError(errPreferred, backups)
	}
	return getAvailableFallbackWithConfig(skipPreferred, cfg)
}

// GetPreferredOrBackupWithConfig resolves an available workflow agent while
// honoring runtime ACP config and command overrides. Unlike GetAvailable, it is
// strict: it only considers the preferred agent and explicitly configured
// backups, never the package-wide hardcoded fallback chain.
func GetPreferredOrBackupWithConfig(
	repoPath string,
	preferred string,
	cfg *config.Config,
	backups ...string,
) (Agent, error) {
	return GetPreferredOrBackupWithConfigFromConfig(
		loadRepoConfig(repoPath), preferred, cfg, backups...,
	)
}

// GetPreferredOrBackupWithConfigFromConfig is the config-taking core of
// GetPreferredOrBackupWithConfig; it never reads repo config from disk.
func GetPreferredOrBackupWithConfigFromConfig(
	repoCfg *config.RepoConfig,
	preferred string,
	cfg *config.Config,
	backups ...string,
) (Agent, error) {
	return resolveAgent(repoCfg, cfg, preferred, backups, resolveBackupsOnly)
}

// AvailableNamesFromConfig returns built-in and effective named ACP agents.
func AvailableNamesFromConfig(repoCfg *config.RepoConfig, cfg *config.Config) []string {
	known := Available()
	for name := range config.ResolveACPAgentConfigsFromConfig(repoCfg, cfg) {
		known = append(known, namedACPAgentName(name))
	}
	sort.Strings(known)
	return known
}

func unavailablePreferredBackupError(preferred string, backups []string) error {
	return fmt.Errorf(
		"no configured agent available (preferred: %q, backups: %s)\nAfter installing an agent, retry; if it still isn't found, run 'roborev daemon restart' from a shell where it runs",
		preferred,
		strings.Join(nonEmptyResolvedAgentNames(backups), ", "),
	)
}

func nonEmptyResolvedAgentNames(names []string) []string {
	out := make([]string, 0, len(names))
	for _, name := range names {
		if s := strings.TrimSpace(name); s != "" {
			out = append(out, resolveAlias(s))
		}
	}
	return out
}

// GetAvailableWithConfig resolves an available agent while honoring named
// runtime ACP configuration and applying its command, mode, and model at
// resolution time instead of package-init time.
// It also applies command overrides for other agents (codex, claude, cursor, pi).
//
// The repoPath parameter is used to resolve repo-level ACP configuration,
// which takes precedence over global ACP configuration.
//
// Optional backup agent names are tried after the preferred agent but
// before the hardcoded fallback chain (see GetAvailable).
func GetAvailableWithConfig(repoPath string, preferred string, cfg *config.Config, backups ...string) (Agent, error) {
	return GetAvailableWithConfigFromConfig(loadRepoConfig(repoPath), preferred, cfg, backups...)
}

// GetAvailableExactWithConfig resolves exactly the requested agent while
// honoring command overrides and configured ACP names. Unlike
// GetAvailableWithConfig, it never falls through to backup agents or the global
// fallback chain.
func GetAvailableExactWithConfig(repoPath string, name string, cfg *config.Config) (Agent, error) {
	return GetAvailableExactWithConfigFromConfig(loadRepoConfig(repoPath), name, cfg)
}

// GetAvailableExactWithConfigFromConfig is like GetAvailableExactWithConfig,
// but uses an already-loaded repo config.
func GetAvailableExactWithConfigFromConfig(repoCfg *config.RepoConfig, name string, cfg *config.Config) (Agent, error) {
	return resolveAgent(repoCfg, cfg, name, nil, resolveExact)
}

// GetAvailableWithConfigFromConfig resolves an available agent using already
// loaded repo config, never reading repo config from the working tree.
func GetAvailableWithConfigFromConfig(repoCfg *config.RepoConfig, preferred string, cfg *config.Config, backups ...string) (Agent, error) {
	return resolveAgent(repoCfg, cfg, preferred, backups, resolveAllowFallback)
}

func getAvailableFallbackWithConfig(preferred string, cfg *config.Config) (Agent, error) {
	for _, name := range fallbackAgentOrder {
		if name == preferred {
			continue
		}
		if !isAvailableWithConfig(name, cfg) {
			continue
		}
		a, _ := Get(name)
		return applyAvailableCommand(a, cfg), nil
	}

	var available []string
	for _, name := range Available() {
		if name != "test" && isAvailableWithConfig(name, cfg) {
			available = append(available, name)
		}
	}

	if len(available) == 0 {
		return nil, fmt.Errorf("no agents available (install one of: %s)\nAfter installing an agent, retry; if it still isn't found, run 'roborev daemon restart' from a shell where it runs", strings.Join(installHintAgentNames(), ", "))
	}

	a, _ := Get(available[0])
	return applyAvailableCommand(a, cfg), nil
}

func applyAvailableCommand(a Agent, cfg *config.Config) Agent {
	if a == nil {
		return nil
	}
	var resolved Agent
	if commandOverrideForAgent(a.Name(), cfg) != "" {
		resolved = applyCommandOverrides(a, cfg)
	} else {
		resolved = applyResolvedCommand(a)
	}
	return applyAgentConfigOverrides(resolved, cfg)
}

func init() {
	Register(NewACPAgent(""))
}
