package agent

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/agent/agenttest"
	"go.kenn.io/roborev/internal/agent/launch"
)

func TestCIAgentEnvironment(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	agenttest.SkipIfWindows(t)
	for _, factory := range []func(string) Agent{
		func(p string) Agent { return NewCodexAgent(p) },
		func(p string) Agent { return NewClaudeAgent(p) },
		func(p string) Agent { return NewGeminiAgent(p) },
		func(p string) Agent { return NewCopilotAgent(p) },
		func(p string) Agent { return NewOpenCodeAgent(p) },
		func(p string) Agent { return NewCursorAgent(p) },
		func(p string) Agent { return NewKiroAgent(p) },
		func(p string) Agent { return NewKiloAgent(p) },
		func(p string) Agent { return NewDroidAgent(p) },
		func(p string) Agent { return NewGrokAgent(p) },
		func(p string) Agent { return NewMuseAgent(p) },
	} {
		t.Run(factory("").Name(), func(t *testing.T) {
			capture := filepath.Join(t.TempDir(), "env")
			t.Setenv("CI_ENV_CAPTURE", capture)
			t.Setenv("GH_TOKEN", "publisher-sentinel")
			t.Setenv("GITHUB_TOKEN", "publisher-sentinel")
			t.Setenv("OPENAI_API_KEY", "provider-sentinel")
			t.Setenv("COPILOT_GITHUB_TOKEN", "copilot-provider-sentinel")
			t.Setenv("GIT_ASKPASS", "askpass-sentinel")
			t.Setenv("SSH_AUTH_SOCK", "ssh-sentinel")
			command := agenttest.WriteTempCommand(t, `#!/bin/sh
for arg in "$@"; do
  case "$arg" in *etxtbsy*) exit 0;; esac
  if [ "$arg" = --help ]; then
    echo '--sandbox --full-auto --tools --effort --allow-all-tools --stream --output-format --disable-builtin-mcps --ignore-user-config'
    exit 0
  fi
done
env > "$CI_ENV_CAPTURE"
echo '> No issues found.'
`)
			ctx, cleanup, err := launch.WithCIReview(t.Context())
			require.NoError(t, err)
			t.Cleanup(cleanup)
			_, runErr := factory(command).Review(ctx, t.TempDir(), "HEAD", "review", nil)
			// The fixture only captures environment; each CLI's output parser
			// has its own tests. Require that the actual subprocess ran.
			out, err := os.ReadFile(capture)
			require.NoError(t, err, "agent launch: %v", runErr)
			assert := assert.New(t)
			assert.NotContains(string(out), "publisher-sentinel")
			assert.NotContains(string(out), "askpass-sentinel")
			assert.NotContains(string(out), "ssh-sentinel")
			assert.Contains(string(out), "OPENAI_API_KEY=provider-sentinel")
			assert.Contains(string(out), "COPILOT_GITHUB_TOKEN=copilot-provider-sentinel")
			assert.Equal("publisher-sentinel", os.Getenv("GH_TOKEN"), "parent keeps publishing auth")
			if structured, ok := AsStructuredReviewAgent(factory(command)); ok {
				require.NoError(t, os.Remove(capture))
				_, runErr = structured.ReviewWithSchema(ctx, t.TempDir(), "HEAD", "review", []byte(`{"type":"object"}`), nil)
				out, err = os.ReadFile(capture)
				require.NoError(t, err, "structured agent launch: %v", runErr)
				assert.NotContains(string(out), "publisher-sentinel")
				assert.NotContains(string(out), "askpass-sentinel")
			}
		})
	}
}

func TestCIProbeEnvironment(t *testing.T) {
	agenttest.SkipIfWindows(t)
	t.Setenv("GH_TOKEN", "publisher-sentinel")
	t.Setenv("GIT_ASKPASS", "askpass-sentinel")
	t.Setenv("SSH_AUTH_SOCK", "ssh-sentinel")
	t.Setenv("OPENAI_API_KEY", "provider-sentinel")
	ctx, cleanup, err := launch.WithCIReview(t.Context())
	require.NoError(t, err)
	t.Cleanup(cleanup)
	cmd := exec.CommandContext(ctx, "sh", "-c", "env")
	launch.ConfigureCapabilityProbe(ctx, cmd)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err)
	assert := assert.New(t)
	assert.NotContains(string(out), "publisher-sentinel")
	assert.NotContains(string(out), "askpass-sentinel")
	assert.NotContains(string(out), "ssh-sentinel")
	assert.Contains(string(out), "OPENAI_API_KEY=provider-sentinel")
	command := agenttest.WriteTempCommand(t, `#!/bin/sh
case "$1" in *etxtbsy*) exit 0;; esac
test -z "$GH_TOKEN$GIT_ASKPASS$SSH_AUTH_SOCK" || exit 1
echo 'fixture version'
`)
	assert.Equal(identityNotGrok, probeVersionIdentity(command), "identity probes do not inherit a review context")
}
