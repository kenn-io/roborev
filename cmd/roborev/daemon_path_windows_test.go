package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestExtendDaemonPATHFindsAgentsInstalledLaterOnWindows(t *testing.T) {
	home := t.TempDir()
	local := t.TempDir()
	roaming := t.TempDir()
	programs := t.TempDir()
	t.Setenv("USERPROFILE", home)
	t.Setenv("LOCALAPPDATA", local)
	t.Setenv("APPDATA", roaming)
	t.Setenv("ProgramFiles", programs)
	t.Setenv("PATH", t.TempDir())

	extendDaemonPATH()

	assert.True(t, slices.Contains(filepath.SplitList(os.Getenv("PATH")), filepath.Join(programs, "nodejs")))
	for _, agent := range []struct{ name, path string }{
		{"claude", filepath.Join(home, ".local", "bin", "claude.exe")},
		{"codex", filepath.Join(local, "Programs", "OpenAI", "Codex", "bin", "codex.exe")},
		{"codex", filepath.Join(roaming, "npm", "codex.cmd")},
	} {
		require.NoError(t, os.MkdirAll(filepath.Dir(agent.path), 0o755))
		require.NoError(t, os.WriteFile(agent.path, []byte{}, 0o755))
		found, err := exec.LookPath(agent.name)
		require.NoError(t, err)
		assert.Equal(t, agent.path, found)
		require.NoError(t, os.Remove(agent.path))
	}
}
