package jobtest

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/config"
)

func RegisterGoalReviewPi(t *testing.T, cfg *config.Config) {
	t.Helper()
	original, err := agent.Get("pi")
	require.NoError(t, err)
	executable, err := os.Executable()
	require.NoError(t, err)
	agent.Register(agent.NewPiAgent(executable))
	t.Cleanup(func() { agent.Register(original) })
	cfg.PiCmd = executable
}

func GoalArtifacts(t *testing.T, root string) {
	t.Helper()
	for name, text := range map[string]string{"docs/superpowers/specs/feature-design.md": "# Feature\n", "docs/superpowers/plans/feature.md": "**Spec:** `docs/superpowers/specs/feature-design.md`\n**Goal:** Feature\n### Task 1: Change\n"} {
		require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(root, name)), 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(root, name), []byte(text), 0o600))
	}
}
