//go:build (darwin && arm64) || ((linux || windows) && (amd64 || arm64))

package skills

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"hegel.dev/go/hegel"
)

func TestMCPGuidesIgnoreInstalledContent(t *testing.T) {
	root := t.TempDir()
	for _, key := range []string{"CODEX_HOME", "CLAUDE_CONFIG_DIR", "PI_CODING_AGENT_DIR"} {
		t.Setenv(key, root)
	}
	installed := filepath.Join(root, "skills", "roborev-fix", "SKILL.md")
	require.NoError(t, os.MkdirAll(filepath.Dir(installed), 0o755))
	expected, err := MCPGuides()
	require.NoError(t, err)
	hegel.Test(t, func(ht *hegel.T) {
		text := hegel.Draw(ht, hegel.Text().MaxSize(49))
		require.NoError(ht, os.WriteFile(installed, []byte(text), 0o600))
		actual, err := MCPGuides()
		require.NoError(ht, err)
		assert.Equal(ht, expected, actual)
	}, hegel.WithTestCases(1000))
}
