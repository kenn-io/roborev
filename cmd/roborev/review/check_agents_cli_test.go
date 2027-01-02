package review

import (
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/cmd/roborev/clitest"
	"go.kenn.io/roborev/internal/agent"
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
