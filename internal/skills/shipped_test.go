package skills

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An update replaces a skill from an old release, but not one that someone
// changed after installing it.
func TestInstallReplacesOldSkillUnlessEdited(t *testing.T) {
	old, err := os.ReadFile("testdata/roborev-respond-v0.10.0.md")
	require.NoError(t, err)
	for _, tc := range []struct {
		name string
		text string
		kept []string
	}{
		{"untouched", string(old), nil},
		{"edited", string(old) + "Answer in French.\n", []string{"roborev-respond"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "roborev-respond", "SKILL.md")
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
			require.NoError(t, os.WriteFile(path, []byte(tc.text), 0o644))

			result, err := InstallToPath(AgentClaude, dir, nil)
			require.NoError(t, err)

			assert.Equal(t, tc.kept, result.Kept)
			got, err := os.ReadFile(path)
			require.NoError(t, err)
			if tc.kept != nil {
				assert.Equal(t, tc.text, string(got))
				return
			}
			assert.Contains(t, string(got), "roborev job comment")
		})
	}
}

// A file missing from the list would count as edited in every later release.
func TestShippedFilesAreListed(t *testing.T) {
	sums, err := currentFileSums(os.DirFS("."))
	require.NoError(t, err)
	for sum := range sums {
		assert.Contains(t, shippedFileSet(), sum, "run `go generate ./internal/skills`")
	}
}
