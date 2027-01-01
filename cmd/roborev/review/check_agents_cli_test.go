package review

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/cmd/roborev/clitest"
	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/agent/launch"
)

func TestCheckAgentsRejectsUnknownAgent(t *testing.T) {
	clitest.SetupConfigEnv(t, missingGooseConfig(t), "")
	cmd := CheckAgentsCmd()
	cmd.SetArgs([]string{"--agent", "claud"})

	var unknown *agent.UnknownAgentError
	require.ErrorAs(t, cmd.Execute(), &unknown)
	assert.Equal(t, "claud", unknown.Name)
	assert.Contains(t, unknown.Known, "claude-code")
	assert.Contains(t, unknown.Known, "acp.goose")
}

func TestCheckAgentsOmittedAgent(t *testing.T) {
	// Windows can refresh PATH on a lookup miss. Keep only a built-in
	// and a configured agent, both pointing at nonexistent files.
	for _, name := range agent.Available() {
		if name == "codex" || name == "test" {
			continue
		}
		a, err := agent.Get(name)
		require.NoError(t, err)
		agent.Unregister(name)
		t.Cleanup(func() { agent.Register(a) })
	}
	cfg := fmt.Sprintf("codex_cmd = %q\n", filepath.Join(t.TempDir(), "missing-codex"))
	clitest.SetupConfigEnv(t, cfg+missingGooseConfig(t), "")

	cmd := CheckAgentsCmd()
	cmd.SetArgs([]string{})
	output := clitest.CaptureOutput(t, cmd.Execute)
	for _, name := range []string{"codex", "acp.goose"} {
		assert.Contains(t, output, "  - "+name+" ")
	}
}

func TestCheckAgentsHonorsAgentEnvAllowlist(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture is a POSIX shell script")
	}
	t.Cleanup(func() { launch.SetAgentEnvAllowlist(nil) })

	envLog := filepath.Join(t.TempDir(), "probe-env.txt")
	fakePi := filepath.Join(t.TempDir(), "fake-pi")
	script := fmt.Sprintf("#!/bin/sh\nenv > %q\necho 'OK'\n", envLog)
	require.NoError(t, os.WriteFile(fakePi, []byte(script), 0o700))

	t.Setenv("ALLOWED_CHECK_VAR", "keep-me")
	t.Setenv("BLOCKED_CHECK_VAR", "hide-me")

	cfg := fmt.Sprintf("pi_cmd = %q\nagent_env_allowlist = [\"ALLOWED_CHECK_VAR\"]\n", fakePi)
	clitest.SetupConfigEnv(t, cfg+missingGooseConfig(t), "")

	cmd := CheckAgentsCmd()
	cmd.SetArgs([]string{"--agent", "pi", "--timeout", "10"})
	_ = clitest.CaptureOutput(t, cmd.Execute)

	got, err := os.ReadFile(envLog)
	require.NoError(t, err)
	assert.Contains(t, string(got), "ALLOWED_CHECK_VAR=keep-me")
	assert.NotContains(t, string(got), "BLOCKED_CHECK_VAR")
}
