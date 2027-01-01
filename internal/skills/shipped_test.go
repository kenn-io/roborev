package skills

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An update replaces a skill from an old release, but not one that someone
// changed after installing it.
func TestInstallReplacesOldSkillUnlessEdited(t *testing.T) {
	old, err := os.ReadFile("testdata/roborev-respond-v0.62.1.md")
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
			assert.Equal(t, tc.kept != nil, string(got) == tc.text)
		})
	}
}

// People choose whether an agent may run a skill on its own. The changed file
// can equal one that roborev wrote for another skill, agent or release.
func TestInstallKeepsInvocationChoice(t *testing.T) {
	const manual = "disable-model-invocation: true\n"
	for _, tc := range []struct {
		name, skill, file string
		shared            bool
		edit              func(string) string
	}{
		{"allow a skill", "roborev-refine", "SKILL.md", false, func(s string) string { return strings.Replace(s, manual, "", 1) }},
		{"allow a shared skill", "roborev-refine", "SKILL.md", true, func(s string) string { return strings.Replace(s, manual, "", 1) }},
		{"stop a shared skill", "roborev-fix", "SKILL.md", true, func(s string) string { return strings.Replace(s, "\n---\n", "\n"+manual+"---\n", 1) }},
		{"stop a Codex skill", "roborev-fix", "agents/openai.yaml", true, func(s string) string { return strings.Replace(s, "true", "false", 1) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := setupTestEnv(t)
			dir := filepath.Join(home, ".claude", "skills")
			require.NoError(t, os.MkdirAll(dir, 0o755))
			if tc.shared {
				require.NoError(t, os.MkdirAll(filepath.Join(home, ".codex"), 0o755))
				if err := os.Symlink(dir, filepath.Join(home, ".codex", "skills")); err != nil {
					t.Skipf("symlink unavailable: %v", err)
				}
			}
			_, err := Install(nil)
			require.NoError(t, err)
			path := filepath.Join(dir, tc.skill, tc.file)
			before, err := os.ReadFile(path)
			require.NoError(t, err)
			chosen := tc.edit(string(before))
			require.NotEqual(t, string(before), chosen)
			require.NoError(t, os.WriteFile(path, []byte(chosen), 0o644))

			results, err := Install(nil)
			require.NoError(t, err)
			assert.Equal(t, []string{tc.skill}, findResultByAgent(t, results, AgentClaude).Kept)
			after, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, chosen, string(after))
		})
	}
}

// A file missing from the list would count as edited in every later release.
func TestShippedFilesAreListed(t *testing.T) {
	lines, err := currentShippedLines(os.DirFS("."))
	require.NoError(t, err)
	for line := range lines {
		assert.Contains(t, shippedFileSet(), line, "run `go generate ./internal/skills`")
	}
}
