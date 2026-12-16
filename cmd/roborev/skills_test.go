package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSkillsInstallPathDefaultsToClaude(t *testing.T) {
	skillsDir := filepath.Join(t.TempDir(), "pi", "skills")
	cmd := skillsCmd()
	cmd.SetArgs([]string{"install", "--path", skillsDir})

	require.NoError(t, cmd.Execute())

	_, err := os.Stat(filepath.Join(skillsDir, "roborev-review", "SKILL.md"))
	require.NoError(t, err)
	_, err = os.Stat(filepath.Join(skillsDir, "roborev-review", "agents", "openai.yaml"))
	assert.ErrorIs(t, err, os.ErrNotExist)
}

func TestSkillsInstallPathSupportsExplicitAgent(t *testing.T) {
	skillsDir := filepath.Join(t.TempDir(), "codex", "skills")
	cmd := skillsCmd()
	cmd.SetArgs([]string{"install", "--path", skillsDir, "--agent", "codex"})

	require.NoError(t, cmd.Execute())

	_, err := os.Stat(filepath.Join(skillsDir, "roborev-review", "agents", "openai.yaml"))
	require.NoError(t, err)
}

func TestSkillsInstallRejectsAgentWithoutPath(t *testing.T) {
	cmd := skillsCmd()
	cmd.SetArgs([]string{"install", "--agent", "codex"})

	err := cmd.Execute()
	require.EqualError(t, err, "--agent requires --path")
}

func TestSkillsInstallRejectsEmptyPath(t *testing.T) {
	cmd := skillsCmd()
	cmd.SetArgs([]string{"install", "--path="})

	err := cmd.Execute()
	require.EqualError(t, err, "--path cannot be empty")
}

func TestSkillsInstallRejectsUnsupportedAgentWithoutCreatingPath(t *testing.T) {
	skillsDir := filepath.Join(t.TempDir(), "skills")
	cmd := skillsCmd()
	cmd.SetArgs([]string{"install", "--path", skillsDir, "--agent", "unknown"})

	err := cmd.Execute()
	require.EqualError(t, err, `unsupported agent "unknown" (expected a supported hook agent)`)

	_, statErr := os.Stat(skillsDir)
	assert.ErrorIs(t, statErr, os.ErrNotExist)
}

func TestSkillsInstallReportsKeptInLastLine(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "skills with spaces")
	args := []string{"skills", "install", "--path", dir, "--agent", "codex", "--mcp=true"}
	var stderr strings.Builder
	root := newRootCmd()
	root.SetErr(&stderr)
	require.Equal(t, 0, executeCLI(root, args))
	file := filepath.Join(dir, "roborev-review", "SKILL.md")
	require.NoError(t, os.WriteFile(file, []byte("personal"), 0o644))
	stderr.Reset()
	root = newRootCmd()
	root.SetErr(&stderr)
	require.Equal(t, 1, executeCLI(root, args))
	lines := strings.Split(strings.TrimSpace(stderr.String()), "\n")
	last := lines[len(lines)-1]
	assert.Contains(t, last, "codex roborev-review")
	assert.Contains(t, last, "roborev skills install --path "+setupArg(dir)+" --agent "+setupArg("codex")+" --mcp=true --replace")
	data, err := os.ReadFile(file)
	require.NoError(t, err)
	assert.Equal(t, "personal", string(data))
	root = newRootCmd()
	root.SetErr(&stderr)
	require.Equal(t, 0, executeCLI(root, append(args, "--replace")))
	data, err = os.ReadFile(file)
	require.NoError(t, err)
	assert.NotEqual(t, "personal", string(data))
}

func TestSkillsUpdateReportsKeptInLastLine(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", home)
	dir := filepath.Join(home, "skills")
	cmd := skillsCmd()
	cmd.SetArgs([]string{"install", "--path", dir})
	require.NoError(t, cmd.Execute())
	file := filepath.Join(dir, "roborev-review", "SKILL.md")
	require.NoError(t, os.WriteFile(file, []byte("personal"), 0o644))
	var stderr strings.Builder
	root := newRootCmd()
	root.SetErr(&stderr)
	require.Equal(t, 1, executeCLI(root, []string{"skills", "update", "--mcp=true"}))
	lines := strings.Split(strings.TrimSpace(stderr.String()), "\n")
	last := lines[len(lines)-1]
	assert.Contains(t, last, "claude roborev-review")
	assert.Contains(t, last, "roborev skills update --mcp=true --replace")
	assert.NotContains(t, last, "--path")
}

func TestSkillsReportsKeptAfterWriteFailure(t *testing.T) {
	for _, operation := range []string{"install-path", "install", "update"} {
		t.Run(operation, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("CLAUDE_CONFIG_DIR", home)
			dir := filepath.Join(home, "skills")
			cmd := skillsCmd()
			cmd.SetArgs([]string{"install", "--path", dir})
			require.NoError(t, cmd.Execute())
			kept := filepath.Join(dir, "roborev-design-review", "SKILL.md")
			require.NoError(t, os.WriteFile(kept, []byte("personal"), 0o644))
			blocked := filepath.Join(dir, "roborev-design-review-branch", "SKILL.md")
			require.NoError(t, os.Remove(blocked))
			if err := os.Symlink(filepath.Join(home, "missing", "skill"), blocked); err != nil {
				t.Skipf("symlinks unavailable: %v", err)
			}
			args := []string{"skills", operation}
			if operation == "install-path" {
				args = []string{"skills", "install", "--path", dir}
			}
			var stderr strings.Builder
			root := newRootCmd()
			root.SetErr(&stderr)
			require.Equal(t, 1, executeCLI(root, args))
			assert.Contains(t, stderr.String(), "roborev-design-review-branch/SKILL.md")
			assert.Contains(t, stderr.String(), "claude roborev-design-review")
			assert.Contains(t, stderr.String(), "--replace")
			content, err := os.ReadFile(kept)
			require.NoError(t, err)
			assert.Equal(t, "personal", string(content))
		})
	}
}
