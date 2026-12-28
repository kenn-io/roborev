package setup

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/cmd/roborev/cli"
	"go.kenn.io/roborev/cmd/roborev/clitest"
)

func TestSkillsInstallPathDefaultsToClaude(t *testing.T) {
	skillsDir := filepath.Join(t.TempDir(), "pi", "skills")
	cmd := SkillsCmd()
	cmd.SetArgs([]string{"install", "--path", skillsDir})

	require.NoError(t, cmd.Execute())

	_, err := os.Stat(filepath.Join(skillsDir, "roborev-review", "SKILL.md"))
	require.NoError(t, err)
	_, err = os.Stat(filepath.Join(skillsDir, "roborev-review", "agents", "openai.yaml"))
	assert.ErrorIs(t, err, os.ErrNotExist)
}

func TestSkillsInstallPathSupportsExplicitAgent(t *testing.T) {
	skillsDir := filepath.Join(t.TempDir(), "codex", "skills")
	cmd := SkillsCmd()
	cmd.SetArgs([]string{"install", "--path", skillsDir, "--agent", "codex"})

	require.NoError(t, cmd.Execute())

	_, err := os.Stat(filepath.Join(skillsDir, "roborev-review", "agents", "openai.yaml"))
	require.NoError(t, err)
}

func TestSkillsInstallRejectsAgentWithoutPath(t *testing.T) {
	cmd := SkillsCmd()
	cmd.SetArgs([]string{"install", "--agent", "codex"})

	err := cmd.Execute()
	require.EqualError(t, err, "--agent requires --path")
}

func TestSkillsInstallRetryWindowsQuotesPathForPowerShell(t *testing.T) {
	command := skillsInstallRetry(`C:\Users\%NAME%\$profile's skills`, "codex", true)
	assert.Equal(t, `PowerShell: roborev agent skills install --path 'C:\Users\%NAME%\$profile''s skills' --agent 'codex'`, command)
}

func TestSkillsInstallRejectsEmptyPath(t *testing.T) {
	cmd := SkillsCmd()
	cmd.SetArgs([]string{"install", "--path="})

	err := cmd.Execute()
	require.EqualError(t, err, "--path cannot be empty")
}

func TestSkillsInstallRejectsUnsupportedAgentWithoutCreatingPath(t *testing.T) {
	skillsDir := filepath.Join(t.TempDir(), "skills")
	cmd := SkillsCmd()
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
			require.Equal(t, 0, cli.Execute(groupRootCmd(), install))
			file := filepath.Join(dir, "roborev-review", "SKILL.md")
			require.NoError(t, os.WriteFile(file, []byte("personal"), 0o644))
			args := install
			want := skillsInstallRetry(dir, agent, runtime.GOOS == "windows") + " --mcp=true --replace"
			if operation == "update" {
				args = []string{"skills", "update", "--mcp=true"}
				want = "roborev agent skills update --mcp=true --replace"
			}
			var stderr strings.Builder
			root := groupRootCmd()
			root.SetErr(&stderr)
			output := clitest.CaptureStdout(t, func() {
				require.Equal(t, 1, cli.Execute(root, args))
			})
			if operation == "install" {
				assert.True(t, strings.HasSuffix(output, "\n\n"), "a blank line separates the list from the error")
				assert.NotContains(t, output, "Skills installed! Try:")
			}
			lines := strings.Split(strings.TrimSpace(stderr.String()), "\n")
			last := lines[len(lines)-1]
			assert.Contains(t, last, agent+" roborev-review")
			assert.True(t, strings.HasSuffix(last, want), last)
			assert.NotContains(t, last, "'roborev")
			require.Equal(t, 0, cli.Execute(groupRootCmd(), append(args, "--replace")))
			data, err := os.ReadFile(file)
			require.NoError(t, err)
			assert.NotEqual(t, "personal", string(data))
		})
	}
}

func TestSkillsReportsKeptAfterWriteFailure(t *testing.T) {
	dir := t.TempDir()
	require.Equal(t, 0, cli.Execute(groupRootCmd(), []string{"skills", "install", "--path", dir}))
	kept := filepath.Join(dir, "roborev-review", "SKILL.md")
	require.NoError(t, os.WriteFile(kept, []byte("personal"), 0o644))
	blocked := filepath.Join(dir, "roborev-design-review", "SKILL.md")
	require.NoError(t, os.Chmod(blocked, 0o444))
	if os.WriteFile(blocked, nil, 0o444) == nil {
		t.Skip("file permissions do not prevent writes")
	}
	var stderr strings.Builder
	root := groupRootCmd()
	root.SetErr(&stderr)
	assert.Equal(t, 1, cli.Execute(root, []string{"skills", "install", "--path", dir}))
	assert.Contains(t, stderr.String(), "roborev-design-review/SKILL.md")
	assert.Contains(t, stderr.String(), "claude roborev-review")
	assert.Contains(t, stderr.String(), "--replace")
}
