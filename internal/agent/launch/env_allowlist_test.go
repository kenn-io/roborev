package launch

import (
	"os/exec"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAgentEnvAllowlistRestrictsInheritedEnvironment(t *testing.T) {
	t.Setenv("MY_SHELL_SECRET", "shell-token")
	t.Setenv("MY_ALLOWED_VAR", "allowed-value")
	t.Setenv("GITHUB_TOKEN", "ghp-secret")
	t.Setenv("ROBOREV_AUTH_KEY", "daemon-secret")
	t.Setenv("LD_PRELOAD", "/tmp/evil.so")

	// Even if a user mistakenly allowlists a forge/daemon credential or preload
	// hook, stripUntrustedEnv still removes it.
	allowlist := []string{"PATH", "HOME", "MY_ALLOWED_VAR", "GITHUB_TOKEN", "ROBOREV_AUTH_KEY", "LD_PRELOAD"}
	ctx := WithEnvAllowlist(t.Context(), allowlist)

	cmd := exec.CommandContext(ctx, "does-not-run")
	ConfigureSubprocess(ctx, cmd)

	keys := envKeys(cmd.Env)
	assert.Contains(t, keys, "MY_ALLOWED_VAR")
	assert.Contains(t, keys, "GIT_OPTIONAL_LOCKS")
	assert.Contains(t, keys, HookSuppressEnv)
	assert.NotContains(t, keys, "MY_SHELL_SECRET", "unallowlisted shell variable must be dropped")
	assert.NotContains(t, keys, "GITHUB_TOKEN", "forge credentials must still be stripped")
	assert.NotContains(t, keys, "ROBOREV_AUTH_KEY", "daemon credentials must still be stripped")
	assert.NotContains(t, keys, "LD_PRELOAD", "preload hooks must still be stripped")

	// Capability probes obey the same allowlist.
	probe := exec.CommandContext(ctx, "does-not-run")
	ConfigureCapabilityProbe(ctx, probe)
	probeKeys := envKeys(probe.Env)
	assert.Contains(t, probeKeys, "MY_ALLOWED_VAR")
	assert.NotContains(t, probeKeys, "MY_SHELL_SECRET")
	assert.NotContains(t, probeKeys, "GITHUB_TOKEN")

	// Global registration (used by daemon startup/reload) applies when ctx has no override.
	SetAgentEnvAllowlist([]string{"PATH", "MY_ALLOWED_VAR"})
	t.Cleanup(func() { SetAgentEnvAllowlist(nil) })

	base := BaseEnv(t.Context())
	require.NotEmpty(t, base)
	assert.Contains(t, envKeys(base), "MY_ALLOWED_VAR")
	assert.NotContains(t, envKeys(base), "MY_SHELL_SECRET")
	assert.Equal(t, "allowed-value", EnvValue(t.Context(), "MY_ALLOWED_VAR"))
	assert.Empty(t, EnvValue(t.Context(), "MY_SHELL_SECRET"))

	// An all-blank allowlist must fail closed instead of restoring unrestricted inheritance.
	blankCtx := WithEnvAllowlist(t.Context(), []string{"   "})
	assert.Empty(t, ApplyEnvAllowlist(blankCtx, []string{"MY_SHELL_SECRET=shell-token"}))

	// When the home variable is excluded by the allowlist, EffectiveHomeDir must
	// not return an excluded custom parent home directory.
	homeKey := "HOME"
	if runtime.GOOS == "windows" {
		homeKey = "USERPROFILE"
	}
	customHome := t.TempDir()
	t.Setenv(homeKey, customHome)
	noHomeCtx := WithEnvAllowlist(t.Context(), []string{"PATH"})
	assert.NotEqual(t, customHome, EffectiveHomeDir(noHomeCtx))
	withHomeCtx := WithEnvAllowlist(t.Context(), []string{"PATH", homeKey})
	assert.Equal(t, customHome, EffectiveHomeDir(withHomeCtx))
}
