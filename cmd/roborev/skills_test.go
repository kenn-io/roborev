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

func TestSkillsReportsKeptInLastLine(t *testing.T) {
	for _, operation := range []string{"install", "update"} {
		t.Run(operation, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("CLAUDE_CONFIG_DIR", home)
			dir := filepath.Join(home, "skills with spaces")
			agent := "codex"
			if operation == "update" {
				dir = filepath.Join(home, "skills")
				agent = "claude"
			}
			install := []string{"skills", "install", "--path", dir, "--agent", agent, "--mcp=true"}
			require.Equal(t, 0, executeCLI(newRootCmd(), install))
			file := filepath.Join(dir, "roborev-review", "SKILL.md")
			require.NoError(t, os.WriteFile(file, []byte("personal"), 0o644))
			args := install
			want := "roborev skills install --path " + setupArg(dir) + " --agent " + setupArg(agent) + " --mcp=true --replace roborev-review"
			if operation == "update" {
				args = []string{"skills", "update", "--mcp=true"}
				want = "roborev skills update --mcp=true --replace roborev-review"
			}
			var stderr strings.Builder
			root := newRootCmd()
			root.SetErr(&stderr)
			require.Equal(t, 1, executeCLI(root, args))
			lines := strings.Split(strings.TrimSpace(stderr.String()), "\n")
			last := lines[len(lines)-1]
			assert.Contains(t, last, agent+" roborev-review")
			assert.Contains(t, last, want)
			if operation == "update" {
				assert.NotContains(t, last, "--path")
				assert.Contains(t, last, "replaces the named skill for every installed agent")
			}
			require.Equal(t, 0, executeCLI(newRootCmd(), append(args, "--replace", "roborev-review")))
			data, err := os.ReadFile(file)
			require.NoError(t, err)
			assert.NotEqual(t, "personal", string(data))
		})
	}
}

func TestSkillsReportsKeptAfterWriteFailure(t *testing.T) {
	dir := t.TempDir()
	require.Equal(t, 0, executeCLI(newRootCmd(), []string{"skills", "install", "--path", dir}))
	kept := filepath.Join(dir, "roborev-review", "SKILL.md")
	require.NoError(t, os.WriteFile(kept, []byte("personal"), 0o644))
	blocked := filepath.Join(dir, "roborev-design-review", "SKILL.md")
	require.NoError(t, os.Remove(blocked))
	require.NoError(t, os.Mkdir(blocked, 0o755))
	var stderr strings.Builder
	root := newRootCmd()
	root.SetErr(&stderr)
	assert.Equal(t, 1, executeCLI(root, []string{"skills", "install", "--path", dir, "--replace", "roborev-design-review"}))
	assert.Contains(t, stderr.String(), "roborev-design-review/SKILL.md")
	assert.Contains(t, stderr.String(), "claude roborev-review")
	assert.Contains(t, stderr.String(), "--replace roborev-review")
}
