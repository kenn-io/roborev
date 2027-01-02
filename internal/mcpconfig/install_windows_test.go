package mcpconfig

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows"

	"go.kenn.io/roborev/internal/skills"
)

func TestInstallDefaultConfigLinkedToAnotherDrive(t *testing.T) {
	home := t.TempDir()
	t.Setenv("USERPROFILE", home)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("CODEX_HOME", "")
	var dotfiles string
	for drive := 'C'; drive <= 'Z'; drive++ {
		root := string(drive) + ":\\"
		ptr, err := windows.UTF16PtrFromString(root)
		require.NoError(t, err)
		if strings.EqualFold(filepath.VolumeName(home), filepath.VolumeName(root)) || windows.GetDriveType(ptr) != windows.DRIVE_FIXED {
			continue
		}
		if dir, err := os.MkdirTemp(root, "roborev-test-"); err == nil {
			dotfiles = dir
			t.Cleanup(func() { os.RemoveAll(dir) })
			break
		}
	}
	if dotfiles == "" {
		t.Skip("requires a second writable drive")
	}
	for _, agent := range []skills.Agent{skills.AgentClaude, skills.AgentCodex} {
		t.Run(string(agent), func(t *testing.T) {
			opts := Options{Agent: agent}
			path, err := ConfigPath(opts)
			require.NoError(t, err)
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
			target := filepath.Join(dotfiles, filepath.Base(path))
			require.NoError(t, os.WriteFile(target, nil, 0o600))
			if err := os.Symlink(target, path); err != nil {
				t.Skipf("cannot create symlink: %v", err)
			}

			_, err = Install(opts)
			require.NoError(t, err)
			data, err := os.ReadFile(target)
			require.NoError(t, err)
			assert.Contains(t, string(data), "roborev")
		})
	}
}
