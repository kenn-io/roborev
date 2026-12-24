package githook

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/testutil"
)

func TestAutoInstallHooks(t *testing.T) {
	t.Parallel()
	for _, location := range []string{"default", "relative git dir", "absolute git dir", "relative worktree", "absolute worktree", "external"} {
		for _, linked := range []bool{false, true} {
			for _, state := range []string{"outdated", "companions", "uninstalled"} {
				t.Run(fmt.Sprintf("%s/linked=%t/%s", location, linked, state), func(t *testing.T) {
					t.Parallel()
					repo := testutil.NewTestRepoWithCommit(t)
					hooksDir := repo.HooksDir
					hooksPath := ""
					inside := true
					switch location {
					case "relative git dir":
						hooksPath = ".git/hooks"
					case "absolute git dir":
						hooksPath = hooksDir
					case "relative worktree", "absolute worktree":
						inside = false
						hooksDir = filepath.Join(repo.Root, ".githooks")
						hooksPath = ".githooks"
						if location == "absolute worktree" {
							hooksPath = hooksDir
						}
					case "external":
						inside = false
						hooksDir = t.TempDir()
						hooksPath = hooksDir
					}
					require.NoError(t, os.MkdirAll(hooksDir, 0o755))
					initial := map[string]string{"pre-push": "#!/bin/sh\nprintf '%s\\n' \"custom hook\"\n"}
					switch state {
					case "outdated":
						for _, name := range HookNames {
							initial[name] = "#!/bin/sh\n# roborev " + name + " hook v0\necho custom\n"
						}
					case "companions":
						initial["post-commit"] = GeneratePostCommit()
					}
					for name, content := range initial {
						require.NoError(t, os.WriteFile(filepath.Join(hooksDir, name), []byte(content), 0o755))
					}
					// Disable hooks while committing fixtures, including .git/hooks.
					repo.Run("add", ".")
					repo.Run("-c", "core.hooksPath="+t.TempDir(), "commit", "--allow-empty", "-m", "Add custom hooks")
					root := repo.Root
					if linked {
						root = filepath.Join(t.TempDir(), "wt")
						repo.Run("worktree", "add", "--detach", root)
					}
					if hooksPath != "" {
						repo.Run("config", "core.hooksPath", hooksPath)
					}
					for range 3 {
						AutoInstall(t.Context(), root)
					}
					assert := assert.New(t)
					for _, name := range HookNames {
						content, err := os.ReadFile(filepath.Join(hooksDir, name))
						if inside && state != "uninstalled" {
							require.NoError(t, err)
							assert.Contains(string(content), VersionMarker(name))
						} else if before, exists := initial[name]; exists {
							require.NoError(t, err)
							assert.Equal(before, string(content), name)
						} else {
							require.ErrorIs(t, err, os.ErrNotExist, name)
						}
					}
					assert.Empty(repo.Run("status", "--porcelain"))
					if linked {
						assert.Empty(repo.Run("-C", root, "status", "--porcelain"))
					}
				})
			}
		}
	}
}

func TestAutomaticHookUpgradeKeepsShim(t *testing.T) {
	repo := testutil.NewTestRepo(t)
	shim := filepath.Join(t.TempDir(), "shim")
	require.NoError(t, os.WriteFile(shim, []byte("#!/bin/sh\n"), 0o755))
	repo.WriteHook(strings.Replace(GeneratePostCommitWithBinary(shim), PostCommitVersionMarker, "post-commit hook v0", 1))
	AutoInstall(t.Context(), repo.Root)
	body, err := os.ReadFile(repo.HookPath)
	require.NoError(t, err)
	assert.Contains(t, string(body), PostCommitVersionMarker)
	assert.Contains(t, string(body), fmt.Sprintf("ROBOREV=%q", shim))
}
