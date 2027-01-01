package launch

import (
	"context"
	"os"
	"os/user"
	"runtime"
	"slices"
	"strings"
	"sync"
)

type envAllowlistContextKey struct{}

var agentEnvAllowlistState struct {
	mu   sync.RWMutex
	keys []string
}

// SetAgentEnvAllowlist configures the global allowlist of inherited
// environment variable names for agent subprocesses. An empty slice disables
// allowlist filtering (all inherited variables pass except stripped secrets).
func SetAgentEnvAllowlist(keys []string) {
	agentEnvAllowlistState.mu.Lock()
	agentEnvAllowlistState.keys = slices.Clone(keys)
	agentEnvAllowlistState.mu.Unlock()
}

func registeredAgentEnvAllowlist() []string {
	agentEnvAllowlistState.mu.RLock()
	defer agentEnvAllowlistState.mu.RUnlock()
	return slices.Clone(agentEnvAllowlistState.keys)
}

// WithEnvAllowlist attaches an inherited environment variable allowlist to ctx
// for agent subprocesses launched under ctx.
func WithEnvAllowlist(ctx context.Context, keys []string) context.Context {
	if len(keys) == 0 {
		return ctx
	}
	return context.WithValue(ctx, envAllowlistContextKey{}, slices.Clone(keys))
}

// EffectiveEnvAllowlist returns a copy of the active allowlist for ctx (or the
// globally registered allowlist if ctx has none).
func EffectiveEnvAllowlist(ctx context.Context) []string {
	return slices.Clone(effectiveEnvAllowlist(ctx))
}

func effectiveEnvAllowlist(ctx context.Context) []string {
	if ctx != nil {
		if keys, ok := ctx.Value(envAllowlistContextKey{}).([]string); ok && len(keys) > 0 {
			return keys
		}
	}
	return registeredAgentEnvAllowlist()
}

// BaseEnv returns os.Environ filtered by the active agent environment
// allowlist (when configured). Agents that construct custom cmd.Env slices
// start from BaseEnv(ctx) before appending agent-specific overrides.
func BaseEnv(ctx context.Context) []string {
	return ApplyEnvAllowlist(ctx, os.Environ())
}

// EnvValue returns the value of key from the effective agent environment
// (after applying any configured agent_env_allowlist). Probes and helper
// lookups use this so they agree with what the agent subprocess receives.
func EnvValue(ctx context.Context, key string) string {
	return EnvValueFrom(BaseEnv(ctx), key)
}

// EnvValueFrom returns the value of key from env, respecting platform
// environment variable name case sensitivity. When key appears more than once,
// the last entry wins to match process environment precedence.
func EnvValueFrom(env []string, key string) string {
	want := key
	if envKeysAreCaseInsensitive {
		want = strings.ToUpper(want)
	}
	val := ""
	for _, entry := range env {
		k, v, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		if envKeysAreCaseInsensitive {
			k = strings.ToUpper(k)
		}
		if k == want {
			val = v
		}
	}
	return val
}

// EffectiveHomeDir returns the home directory an agent subprocess launched
// under ctx will observe. When HOME (or USERPROFILE on Windows) is in the
// effective allowlisted environment, it returns that value; otherwise it falls
// back to the OS account home directory so an excluded parent HOME is not used.
func EffectiveHomeDir(ctx context.Context) string {
	if runtime.GOOS == "windows" {
		if home := EnvValue(ctx, "USERPROFILE"); home != "" {
			return home
		}
		if drive, p := EnvValue(ctx, "HOMEDRIVE"), EnvValue(ctx, "HOMEPATH"); drive != "" && p != "" {
			return drive + p
		}
	} else {
		if home := EnvValue(ctx, "HOME"); home != "" {
			return home
		}
	}
	if u, err := user.Current(); err == nil && u.HomeDir != "" {
		return u.HomeDir
	}
	if len(effectiveEnvAllowlist(ctx)) == 0 {
		home, _ := os.UserHomeDir()
		return home
	}
	return ""
}

// ApplyEnvAllowlist filters env to only the keys named in the active
// allowlist. When no allowlist is configured, env is returned unchanged.
// A non-empty allowlist containing only blank entries fails closed.
func ApplyEnvAllowlist(ctx context.Context, env []string) []string {
	allowlist := effectiveEnvAllowlist(ctx)
	if len(allowlist) == 0 {
		return env
	}
	allowed := make(map[string]struct{}, len(allowlist))
	for _, key := range allowlist {
		key = strings.TrimSpace(key)
		if key == "" {
			continue
		}
		if envKeysAreCaseInsensitive {
			key = strings.ToUpper(key)
		}
		allowed[key] = struct{}{}
	}
	if len(allowed) == 0 {
		return []string{}
	}
	filtered := make([]string, 0, len(allowed))
	for _, entry := range env {
		key, _, _ := strings.Cut(entry, "=")
		cmpKey := key
		if envKeysAreCaseInsensitive {
			cmpKey = strings.ToUpper(key)
		}
		if _, ok := allowed[cmpKey]; ok {
			filtered = append(filtered, entry)
		}
	}
	return filtered
}
