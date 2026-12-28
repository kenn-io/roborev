package lifecycle

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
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

	ExtendDaemonPATH()

	path := filepath.SplitList(os.Getenv("PATH"))
	for _, dir := range []string{
		filepath.Join(home, ".local", "bin"),
		filepath.Join(local, "Programs", "OpenAI", "Codex", "bin"),
		filepath.Join(roaming, "npm"),
		filepath.Join(programs, "nodejs"),
	} {
		assert.True(t, slices.Contains(path, dir), dir)
	}
}
