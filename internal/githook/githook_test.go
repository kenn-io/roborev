package githook

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/testutil"
)

const (
	shebang         = "#!/bin/sh\n"
	hookPostCommit  = "post-commit"
	hookPostRewrite = "post-rewrite"
	hookPrePush     = "pre-push"
)

func TestGeneratePostCommit(t *testing.T) {
	t.Parallel()
	content := GeneratePostCommit()
	lines := strings.Split(content, "\n")

	t.Run("has shebang", func(t *testing.T) {
		t.Parallel()
		assert.True(t, strings.HasPrefix(content, shebang), "hook should start with #!/bin/sh")
	})

	t.Run("has roborev comment", func(t *testing.T) {
		t.Parallel()
		assert.Contains(t, content, "# roborev", "hook should contain roborev comment")
	})

	t.Run("baked path comes first", func(t *testing.T) {
		t.Parallel()
		assertSubstringsInOrder(t, content, "ROBOREV=\"", "command -v roborev")
	})

	t.Run("post-commit line without background", func(t *testing.T) {
		t.Parallel()
		require.Contains(t, content, "\"$ROBOREV\" post-commit\n", "hook should show post-commit warnings to the committer")

		idx := strings.Index(content, "\" post-commit")
		if idx != -1 {
			lineEnd := strings.Index(content[idx:], "\n")
			if lineEnd == -1 {
				lineEnd = len(content[idx:])
			}
			line := strings.TrimSpace(content[idx : idx+lineEnd])
			assert.False(t, strings.HasSuffix(line, "&"), "post-commit line should not have trailing &")
		}
	})

	t.Run("has version marker", func(t *testing.T) {
		t.Parallel()
		assert.Contains(t, content, PostCommitVersionMarker, "hook should contain %q", PostCommitVersionMarker)
	})

	t.Run("baked path is quoted", func(t *testing.T) {
		t.Parallel()
		for _, line := range lines {
			if strings.HasPrefix(line, "ROBOREV=") &&
				!strings.Contains(line, "command -v") {
				assert.Contains(t, line, `ROBOREV="`, "baked path should be quoted: %s", line)
				break
			}
		}
	})

	t.Run("baked path is absolute", func(t *testing.T) {
		t.Parallel()
		for _, line := range lines {
			if strings.HasPrefix(line, "ROBOREV=") &&
				!strings.Contains(line, "command -v") {
				start := strings.Index(line, `"`)
				end := strings.LastIndex(line, `"`)
				if start != -1 && end > start {
					path := line[start+1 : end]
					assert.True(t, filepath.IsAbs(path), "baked path should be absolute: %s", path)
				}
				break
			}
		}
	})
}

func TestGenerateHooks(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		content string
		marker  string
		command string
	}{
		{hookPostRewrite, GeneratePostRewrite(), PostRewriteVersionMarker, "remap --quiet"},
		{hookPrePush, GeneratePrePushWithBinary("/usr/local/bin/roborev"), PrePushVersionMarker, "post-commit --flush-push"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.True(t, strings.HasPrefix(tc.content, shebang), "hook should start with #!/bin/sh")
			assert.Contains(t, tc.content, tc.marker, "hook should contain version marker")
			assert.Contains(t, tc.content, tc.command)
		})
	}
}

func TestPostCommitSkipsRebase(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires a POSIX shell")
	}
	for _, state := range []string{"normal", "rebase-merge", "rebase-apply"} {
		t.Run(state, func(t *testing.T) {
			t.Parallel()
			repo := testutil.NewTestRepo(t)
			fake := filepath.Join(repo.Root, "roborev")
			require.NoError(t, os.WriteFile(fake, []byte("#!/bin/sh\necho \"$1\"\n"), 0o755))
			want := "post-commit\n"
			if state != "normal" {
				require.NoError(t, os.Mkdir(filepath.Join(repo.Root, ".git", state), 0o755))
				want = ""
			}
			run := func(script string) string {
				t.Helper()
				cmd := exec.CommandContext(t.Context(), "sh", "-ec", script)
				cmd.Dir = repo.Root
				out, err := cmd.CombinedOutput()
				require.NoError(t, err, "%s", out)
				return string(out)
			}
			assert.Equal(t, want+"appended\n", run(GeneratePostCommitWithBinary(fake)+"echo appended\n"))
			embedded := embedSnippet("#!/bin/sh\necho existing\n", generateEmbeddableWithBinary(hookPostCommit, fake))
			assert.Equal(t, want+"existing\n", run(embedded))
			if state == "rebase-apply" {
				standalone := generateContentWithBinary("post-applypatch", fake)
				embedded := embedSnippet("#!/bin/sh\necho existing\n", generateEmbeddableWithBinary("post-applypatch", fake))
				assert.Empty(t, run(standalone))
				assert.Equal(t, "existing\n", run(embedded))
				require.NoError(t, os.WriteFile(filepath.Join(repo.Root, ".git", state, "applying"), nil, 0o644))
				assert.Equal(t, "post-commit\n", run(standalone))
				// post-applypatch can point to post-commit.
				assert.Equal(t, "post-commit\n", run(GeneratePostCommitWithBinary(fake)))
				assert.Equal(t, "post-commit\nexisting\n", run(embedded))
			}
		})
	}
}

func TestHookReplaysStdinToFollowingCommands(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires a POSIX shell")
	}

	for _, name := range []string{hookPrePush, hookPostRewrite} {
		for _, standalone := range []bool{false, true} {
			mode := "embedded"
			if standalone {
				mode = "standalone"
			}
			t.Run(name+"/"+mode, func(t *testing.T) {
				tmpDir := t.TempDir()
				roborevCapture := filepath.Join(tmpDir, "roborev-input")
				downstreamCapture := filepath.Join(tmpDir, "downstream-input")
				fakeRoborev := filepath.Join(tmpDir, "roborev")
				require.NoError(t, os.WriteFile(fakeRoborev, []byte(
					"#!/bin/sh\ncat > \"$ROBOREV_CAPTURE\"\n",
				), 0o755))

				hook := generateContentWithBinary(name, fakeRoborev)
				if !standalone {
					hook = embedSnippet("#!/bin/sh\ncat > \"$DOWNSTREAM_CAPTURE\"\n", generateEmbeddableWithBinary(name, fakeRoborev))
				}
				hookPath := filepath.Join(tmpDir, name)
				require.NoError(t, os.WriteFile(hookPath, []byte(hook), 0o755))

				input := "refs/heads/feature abc refs/heads/feature def\n"
				cmd := exec.CommandContext(t.Context(), "sh", hookPath)
				cmd.Stdin = strings.NewReader(input)
				cmd.Env = append(os.Environ(),
					"ROBOREV_CAPTURE="+roborevCapture,
					"DOWNSTREAM_CAPTURE="+downstreamCapture,
				)
				if standalone {
					cmd.Env = append(cmd.Env, "TMPDIR="+fakeRoborev)
				}
				require.NoError(t, cmd.Run())

				roborevInput, err := os.ReadFile(roborevCapture)
				require.NoError(t, err)
				assert.Equal(t, input, string(roborevInput))
				if standalone {
					return
				}
				downstreamInput, err := os.ReadFile(downstreamCapture)
				require.NoError(t, err)
				assert.Equal(t, input, string(downstreamInput))
			})
		}
	}
}

func TestUninstallStandaloneRewriteV3(t *testing.T) {
	path := filepath.Join(t.TempDir(), hookPostRewrite)
	user := "ROBOREV=/custom/path\nreturn 0\nroborev remap\n"
	old := `#!/bin/sh
# roborev post-rewrite hook v3 - remaps reviews after rebase/amend
ROBOREV="/usr/local/bin/roborev"
"$ROBOREV" remap --quiet 2>/dev/null
` + user
	require.NoError(t, os.WriteFile(path, []byte(old), 0o755))
	require.NoError(t, Uninstall(path))
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, "#!/bin/sh\n"+user, string(data))
}

func TestInstallUpgradeRewriteV3(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, hookPostRewrite)
	user := "#!/bin/sh\nROBOREV=/custom/path\nroborev remap\nreturn 0\ncat > rewritten\n"
	old := embedSnippet(user, `# roborev post-rewrite hook v3 - remaps reviews after rebase/amend
_roborev_remap() {
ROBOREV="/usr/local/bin/roborev"
if [ ! -x "$ROBOREV" ]; then
    ROBOREV=$(command -v roborev 2>/dev/null) || true
    [ -z "$ROBOREV" ] || [ ! -x "$ROBOREV" ] && return 0
fi
"$ROBOREV" remap --quiet 2>/dev/null
}
_roborev_remap
`)
	require.NoError(t, os.WriteFile(path, []byte(old), 0o755))
	require.NoError(t, Install(dir, hookPostRewrite, false))
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Contains(t, string(data), "post-rewrite hook v4")
	require.NoError(t, Uninstall(path))
	data, err = os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, user, string(data))
}

func TestPrePushHookMasksFlushFailure(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires a POSIX shell")
	}

	tmpDir := t.TempDir()
	fakeRoborev := filepath.Join(tmpDir, "roborev")
	require.NoError(t, os.WriteFile(fakeRoborev, []byte(
		"#!/bin/sh\nexit 7\n",
	), 0o755))
	hookPath := filepath.Join(tmpDir, "pre-push")
	require.NoError(t, os.WriteFile(
		hookPath, []byte(GeneratePrePushWithBinary(fakeRoborev)), 0o755,
	))

	cmd := exec.CommandContext(t.Context(), "sh", hookPath)
	cmd.Stdin = strings.NewReader(
		"refs/heads/feature abc refs/heads/feature def\n",
	)
	assert.NoError(t, cmd.Run(),
		"a failing roborev binary must not abort the push")
}

func TestEmbeddablePrePushMasksFlushFailureUnderSetE(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires a POSIX shell")
	}

	tmpDir := t.TempDir()
	fakeRoborev := filepath.Join(tmpDir, "roborev")
	require.NoError(t, os.WriteFile(fakeRoborev, []byte(
		"#!/bin/sh\nexit 7\n",
	), 0o755))
	downstreamCapture := filepath.Join(tmpDir, "downstream-ran")
	hook := embedSnippet(
		"#!/bin/sh\nset -e\ntouch \"$DOWNSTREAM_CAPTURE\"\n",
		generateEmbeddableWithBinary(hookPrePush, fakeRoborev),
	)
	hookPath := filepath.Join(tmpDir, "pre-push")
	require.NoError(t, os.WriteFile(hookPath, []byte(hook), 0o755))

	cmd := exec.CommandContext(t.Context(), "sh", hookPath)
	cmd.Stdin = strings.NewReader(
		"refs/heads/feature abc refs/heads/feature def\n",
	)
	cmd.Env = append(os.Environ(), "DOWNSTREAM_CAPTURE="+downstreamCapture)
	require.NoError(t, cmd.Run(),
		"a failing roborev binary must not abort a set -e host hook")
	assert.FileExists(t, downstreamCapture,
		"the host hook must still run after a flush failure")
}

func TestResolveRoborevPathPrefersVersionManagerShim(t *testing.T) {
	tests := []struct {
		name        string
		executable  string
		pathRoborev string
		manager     string
	}{
		{
			name:        "mise go backend",
			executable:  "/Users/alice/.local/share/mise/installs/go-go-kenn-io-roborev-cmd-roborev/1.2.3/bin/roborev",
			pathRoborev: "/Users/alice/.local/share/mise/shims/roborev",
			manager:     "mise",
		},
		{
			name:        "mise registry backend",
			executable:  "/Users/alice/.local/share/mise/installs/roborev/1.2.3/bin/roborev",
			pathRoborev: "/Users/alice/.local/share/mise/shims/roborev",
			manager:     "mise",
		},
		{
			name:        "mise github backend",
			executable:  "/Users/alice/.local/share/mise/installs/github-roborev-dev-roborev/1.2.3/roborev",
			pathRoborev: "/Users/alice/.local/share/mise/shims/roborev",
			manager:     "mise",
		},
		{
			name:        "homebrew macos",
			executable:  "/opt/homebrew/Cellar/roborev/1.2.3/bin/roborev",
			pathRoborev: "/opt/homebrew/bin/roborev",
			manager:     "Homebrew",
		},
		{
			name:        "homebrew linux",
			executable:  "/home/linuxbrew/.linuxbrew/Cellar/roborev/1.2.3/bin/roborev",
			pathRoborev: "/home/linuxbrew/.linuxbrew/bin/roborev",
			manager:     "Homebrew",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			deps := stubRoborevPathDeps(t, tt.executable, tt.pathRoborev)

			resolution, err := resolveRoborevPathWithDeps("", deps)
			require.NoError(t, err)
			assert.Equal(t, tt.pathRoborev, resolution.Path)
			assert.Contains(t, resolution.Notice, tt.manager)
			assert.Contains(t, resolution.Notice, "versioned binary")
		})
	}
}

func TestResolveRoborevPathPrefersMiseShimLaterOnPath(t *testing.T) {
	current := "/Users/alice/.local/share/mise/installs/roborev/1.2.3/bin/roborev"
	shim := "/Users/alice/.local/share/mise/shims/roborev"
	deps := binaryResolverDeps{
		executable: func() (string, error) {
			return current, nil
		},
		lookPath: func(file string) (string, error) {
			require.Equal(t, "roborev", file)
			return current, nil
		},
		lookPathAll: func(file string) []string {
			require.Equal(t, "roborev", file)
			return []string{
				current,
				"/usr/local/bin/roborev",
				shim,
			}
		},
		userHomeDir: func() (string, error) {
			return "/Users/alice", nil
		},
	}

	resolution, err := resolveRoborevPathWithDeps("", deps)

	require.NoError(t, err)
	assert.Equal(t, shim, resolution.Path)
	assert.Contains(t, resolution.Notice, "mise")
	assert.Contains(t, resolution.Notice, "versioned binary")
}

func TestLookPathAllFindsExecutableMatchesOnPath(t *testing.T) {
	dir1 := t.TempDir()
	dir2 := t.TempDir()
	bin1 := filepath.Join(dir1, "roborev")
	bin2 := filepath.Join(dir2, "roborev")
	require.NoError(t, os.WriteFile(bin1, []byte("#!/bin/sh\nexit 0\n"), 0o755))
	require.NoError(t, os.WriteFile(bin2, []byte("#!/bin/sh\nexit 0\n"), 0o755))
	t.Setenv("PATH", filepath.Join(t.TempDir(), "missing")+string(os.PathListSeparator)+dir1+string(os.PathListSeparator)+dir2)

	matches := lookPathAll("roborev")

	assert.Equal(t, []string{bin1, bin2}, matches)
}

func TestResolveRoborevPathWarnsForVersionedInstallWithoutShim(t *testing.T) {
	current := "/Users/alice/.local/share/mise/installs/go-go-kenn-io-roborev-cmd-roborev/1.2.3/bin/roborev"
	deps := stubRoborevPathDeps(t, current, "")

	resolution, err := resolveRoborevPathWithDeps("", deps)
	require.NoError(t, err)
	assert.Equal(t, current, resolution.Path)
	assert.Contains(t, resolution.Notice, "Warning")
	assert.Contains(t, resolution.Notice, "mise")
	assert.Contains(t, resolution.Notice, "--binary")
}

func TestResolveRoborevPathDoesNotGuessUnsupportedManagers(t *testing.T) {
	tests := []struct {
		name        string
		executable  string
		pathRoborev string
	}{
		{
			name:        "rtx has no standard roborev plugin",
			executable:  "/Users/alice/.local/share/rtx/installs/roborev/1.2.3/bin/roborev",
			pathRoborev: "/Users/alice/.local/share/rtx/shims/roborev",
		},
		{
			name:        "asdf has no standard roborev plugin",
			executable:  "/Users/alice/.asdf/installs/roborev/1.2.3/bin/roborev",
			pathRoborev: "/Users/alice/.asdf/shims/roborev",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			deps := stubRoborevPathDeps(t, tt.executable, tt.pathRoborev)

			resolution, err := resolveRoborevPathWithDeps("", deps)
			require.NoError(t, err)
			assert.Equal(t, tt.executable, resolution.Path)
			assert.Empty(t, resolution.Notice)
		})
	}
}

func TestVersionedManagerInstallRecognizesWindowsMiseExecutable(t *testing.T) {
	path := filepath.FromSlash("C:/Users/alice/.local/share/mise/installs/roborev/1.2.3/bin/roborev.exe")

	manager := versionedManagerInstall(path)

	assert.Equal(t, "mise", manager)
}

func TestResolveRoborevPathUsesExplicitBinary(t *testing.T) {
	binPath := filepath.Join(t.TempDir(), "roborev")
	require.NoError(t, os.WriteFile(binPath, []byte("#!/bin/sh\nexit 0\n"), 0o755))

	resolution, err := ResolveRoborevPath(binPath)
	require.NoError(t, err)
	assert.Equal(t, binPath, resolution.Path)
	assert.Empty(t, resolution.Notice)
}

func stubRoborevPathDeps(t *testing.T, current, pathRoborev string) binaryResolverDeps {
	t.Helper()

	return binaryResolverDeps{
		executable: func() (string, error) {
			return current, nil
		},
		lookPath: func(file string) (string, error) {
			require.Equal(t, "roborev", file)
			if pathRoborev == "" {
				return "", exec.ErrNotFound
			}
			return pathRoborev, nil
		},
		userHomeDir: os.UserHomeDir,
	}
}

func TestGenerateEmbeddableHooks(t *testing.T) {
	t.Parallel()
	cases := []struct {
		hookName string
		funcName string
		marker   string
	}{
		{hookPostCommit, "_roborev_hook", PostCommitVersionMarker},
		{hookPostRewrite, "_roborev_remap", PostRewriteVersionMarker},
	}
	for _, tc := range cases {
		t.Run(tc.hookName, func(t *testing.T) {
			t.Parallel()
			content := generateEmbeddableWithBinary(tc.hookName, "/usr/local/bin/roborev")
			assert.False(t, strings.HasPrefix(content, "#!"), "embeddable should not have shebang")
			assert.Contains(t, content, tc.funcName+"() {", "embeddable should use function wrapper")
			assert.Contains(t, content, "return 0", "embeddable should use return, not exit")
			assert.NotContains(t, content, "exit 0", "embeddable must not use exit 0")
			assert.Contains(t, content, tc.marker, "embeddable should contain version marker")
			content = strings.TrimSuffix(content, roborevHookEndMarker+"\n")
			lines := strings.Split(strings.TrimRight(content, "\n"), "\n")
			assert.Equal(t, tc.funcName, strings.TrimSpace(lines[len(lines)-1]), "embeddable should end with function call")
		})
	}
}

func TestEmbedSnippet(t *testing.T) {
	t.Parallel()
	t.Run("inserts after shebang", func(t *testing.T) {
		t.Parallel()
		existing := "#!/bin/sh\necho 'user code'\nexit 0\n"
		snippet := "# roborev snippet\n_roborev_hook\n"
		result := embedSnippet(existing, snippet)
		assert.True(t, strings.HasPrefix(result, shebang), "should preserve shebang")
		shebangEnd := strings.Index(result, "\n") + 1
		afterShebang := result[shebangEnd:]
		assert.True(t, strings.HasPrefix(afterShebang, "# roborev snippet"), "snippet should come right after shebang, got:\n%s", result)
		assert.Contains(t, result, "echo 'user code'", "user code should be preserved")
	})

	t.Run("snippet before exit 0", func(t *testing.T) {
		t.Parallel()
		existing := "#!/bin/sh\nexit 0\n"
		snippet := "SNIPPET\n"
		result := embedSnippet(existing, snippet)
		snippetIdx := strings.Index(result, "SNIPPET")
		exitIdx := strings.Index(result, "exit 0")
		assert.LessOrEqual(t, snippetIdx, exitIdx, "snippet should appear before exit 0")
	})

	t.Run("no shebang prepends", func(t *testing.T) {
		t.Parallel()
		existing := "echo 'no shebang'\n"
		snippet := "SNIPPET\n"
		result := embedSnippet(existing, snippet)
		assert.True(t, strings.HasPrefix(result, "SNIPPET\n"), "snippet should be prepended, got:\n%s", result)
	})

	t.Run("shebang without trailing newline", func(t *testing.T) {
		t.Parallel()
		existing := "#!/bin/sh"
		snippet := "SNIPPET\n"
		result := embedSnippet(existing, snippet)
		assert.True(t, strings.HasPrefix(result, shebang), "shebang should get trailing newline, got:\n%q", result)
		assert.Contains(t, result, "SNIPPET", "snippet should be present")
	})
}

func TestNeedsUpgrade(t *testing.T) {
	t.Parallel()
	t.Run("outdated hook", func(t *testing.T) {
		t.Parallel()
		repo := setupHooksRepo(t)
		repo.WriteHook(
			"#!/bin/sh\n# roborev post-commit hook\n" +
				"roborev enqueue\n",
		)
		assert.True(t, NeedsUpgrade(t.Context(),
			repo.Root, hookPostCommit, PostCommitVersionMarker,
		), "should detect outdated hook")
	})

	t.Run("current hook", func(t *testing.T) {
		t.Parallel()
		repo := setupHooksRepo(t)
		repo.WriteHook(
			"#!/bin/sh\n# roborev " +
				PostCommitVersionMarker +
				"\nroborev enqueue\n",
		)
		assert.False(t, NeedsUpgrade(t.Context(),
			repo.Root, hookPostCommit, PostCommitVersionMarker,
		), "should not flag current hook")
	})

	t.Run("no hook", func(t *testing.T) {
		t.Parallel()
		repo := setupHooksRepo(t)
		assert.False(t, NeedsUpgrade(t.Context(),
			repo.Root, hookPostCommit, PostCommitVersionMarker,
		), "should not flag missing hook")
	})

	t.Run("non-roborev hook", func(t *testing.T) {
		t.Parallel()
		repo := setupHooksRepo(t)
		repo.WriteHook("#!/bin/sh\necho hello\n")
		assert.False(t, NeedsUpgrade(t.Context(),
			repo.Root, hookPostCommit, PostCommitVersionMarker,
		), "should not flag non-roborev hook")
	})

	t.Run("post-rewrite outdated", func(t *testing.T) {
		t.Parallel()
		repo := setupHooksRepo(t)
		os.WriteFile(
			filepath.Join(repo.HooksDir, hookPostRewrite),
			[]byte("#!/bin/sh\n# roborev hook\n"+
				"roborev remap\n"),
			0o755,
		)
		assert.True(t, NeedsUpgrade(t.Context(),
			repo.Root, hookPostRewrite,
			PostRewriteVersionMarker,
		), "should detect outdated post-rewrite hook")
	})

	t.Run("post-rewrite current", func(t *testing.T) {
		t.Parallel()
		repo := setupHooksRepo(t)
		os.WriteFile(
			filepath.Join(repo.HooksDir, hookPostRewrite),
			[]byte("#!/bin/sh\n# roborev "+
				PostRewriteVersionMarker+
				"\nroborev remap\n"),
			0o755,
		)
		assert.False(t, NeedsUpgrade(t.Context(),
			repo.Root, hookPostRewrite,
			PostRewriteVersionMarker,
		), "should not flag current post-rewrite hook")
	})
}

func TestNotInstalled(t *testing.T) {
	t.Parallel()
	t.Run("hook file absent", func(t *testing.T) {
		t.Parallel()
		repo := testutil.NewTestRepo(t)
		assert.True(t, NotInstalled(t.Context(), repo.Root, hookPostCommit), "absent hook should be not installed")
	})

	t.Run("hook without roborev", func(t *testing.T) {
		t.Parallel()
		repo := testutil.NewTestRepo(t)
		repo.WriteHook("#!/bin/sh\necho hello\n")
		assert.True(t, NotInstalled(t.Context(), repo.Root, hookPostCommit), "non-roborev hook should be not installed")
	})

	t.Run("hook with roborev", func(t *testing.T) {
		t.Parallel()
		repo := testutil.NewTestRepo(t)
		repo.WriteHook(GeneratePostCommit())
		assert.False(t, NotInstalled(t.Context(), repo.Root, hookPostCommit), "roborev hook should be installed")
	})

	t.Run(
		"non-ENOENT read error returns false",
		func(t *testing.T) {
			t.Parallel()
			repo := testutil.NewTestRepo(t)
			// Create a directory where the hook file would be.
			// Reading a directory is a non-ENOENT I/O error.
			hookPath := filepath.Join(
				repo.Root, ".git", "hooks", hookPostCommit,
			)
			os.MkdirAll(hookPath, 0o755)
			assert.False(t, NotInstalled(t.Context(), repo.Root, hookPostCommit), "non-ENOENT error should not report "+
				"as not installed")
		},
	)
}

func TestMissing(t *testing.T) {
	t.Parallel()
	t.Run(
		"missing post-rewrite with roborev post-commit",
		func(t *testing.T) {
			t.Parallel()
			repo := testutil.NewTestRepo(t)
			repo.WriteHook(
				"#!/bin/sh\n# roborev " +
					PostCommitVersionMarker + "\n" +
					"roborev enqueue\n",
			)
			assert.True(t, Missing(t.Context(), repo.Root, hookPostRewrite), "should detect missing post-rewrite")
		},
	)

	t.Run("no post-commit hook at all", func(t *testing.T) {
		t.Parallel()
		repo := testutil.NewTestRepo(t)
		assert.False(t, Missing(t.Context(), repo.Root, hookPostRewrite), "should not warn without post-commit")
	})

	t.Run("post-rewrite exists with roborev", func(t *testing.T) {
		t.Parallel()
		repo := testutil.NewTestRepo(t)
		repo.WriteHook(
			"#!/bin/sh\n# roborev " +
				PostCommitVersionMarker + "\n" +
				"roborev enqueue\n",
		)
		hooksDir := filepath.Join(repo.Root, ".git", "hooks")
		os.WriteFile(
			filepath.Join(hooksDir, hookPostRewrite),
			[]byte("#!/bin/sh\n# roborev "+
				PostRewriteVersionMarker+
				"\nroborev remap\n"),
			0o755,
		)
		assert.False(t, Missing(t.Context(), repo.Root, hookPostRewrite), "should not warn when present")
	})

	t.Run("non-roborev post-commit", func(t *testing.T) {
		t.Parallel()
		repo := testutil.NewTestRepo(t)
		repo.WriteHook("#!/bin/sh\necho hello\n")
		assert.False(t, Missing(t.Context(), repo.Root, hookPostRewrite), "should not warn for non-roborev")
	})

	t.Run(
		"non-ENOENT read error returns false",
		func(t *testing.T) {
			t.Parallel()
			if runtime.GOOS == "windows" {
				t.Skip("permission test unreliable on Windows")
			}
			repo := testutil.NewTestRepo(t)
			repo.WriteHook(
				"#!/bin/sh\n# roborev " +
					PostCommitVersionMarker + "\n" +
					"roborev enqueue\n",
			)
			// Create post-rewrite as a directory so ReadFile
			// fails with a non-ENOENT error.
			prPath := filepath.Join(
				repo.Root, ".git", "hooks", hookPostRewrite,
			)
			os.MkdirAll(prPath, 0o755)
			assert.False(t, Missing(t.Context(), repo.Root, hookPostRewrite), "non-ENOENT error should return false")
		},
	)
}

type installTestCase struct {
	name           string
	hookName       string
	initialContent string
	force          bool
	expectedError  error
	expectContent  []string
	expectMissing  []string
	expectPrefix   string
	expectExact    string
	orderedChecks  []string
}

func TestInstall(t *testing.T) {
	t.Parallel()
	tests := []installTestCase{
		{
			name:          "fresh install creates standalone hook",
			hookName:      hookPostCommit,
			expectPrefix:  shebang,
			expectContent: []string{PostCommitVersionMarker},
		},
		{
			name:           "embeds after shebang in existing hook",
			hookName:       hookPostCommit,
			initialContent: "#!/bin/sh\necho 'custom'\n",
			expectPrefix:   shebang,
			expectContent:  []string{"echo 'custom'", PostCommitVersionMarker},
		},
		{
			name:           "function wrapper uses return not exit",
			hookName:       hookPostCommit,
			initialContent: "#!/bin/sh\necho 'custom'\n",
			expectContent:  []string{"return 0", "_roborev_hook() {"},
			expectMissing:  []string{"exit 0"},
		},
		{
			name:     "early exit does not block snippet",
			hookName: hookPostCommit,
			initialContent: shebang +
				". \"$(dirname \"$0\")/_/husky.sh\"\n" +
				"npx lint-staged\n" +
				"exit 0\n",
			expectContent: []string{"_roborev_hook", "exit 0"},
			orderedChecks: []string{"\n_roborev_hook\n", "\nexit 0\n"},
		},
		{
			name:           "skips current version",
			hookName:       hookPostRewrite,
			initialContent: GeneratePostRewrite(),
			expectExact:    GeneratePostRewrite(),
		},
		{
			name:     "upgrades outdated hook",
			hookName: hookPostCommit,
			initialContent: shebang +
				"# roborev post-commit hook\n" +
				"ROBOREV=\"/usr/local/bin/roborev\"\n" +
				"\"$ROBOREV\" enqueue --quiet 2>/dev/null\n",
			expectContent: []string{PostCommitVersionMarker},
			expectMissing: []string{"# roborev post-commit hook\n"},
		},
		{
			name:     "upgrade from v2 to v3",
			hookName: hookPostCommit,
			initialContent: shebang +
				"# roborev post-commit hook v2 - auto-reviews every commit\n" +
				"ROBOREV=\"/usr/local/bin/roborev\"\n" +
				"if [ ! -x \"$ROBOREV\" ]; then\n" +
				"    ROBOREV=$(command -v roborev 2>/dev/null)\n" +
				"    [ -z \"$ROBOREV\" ] || [ ! -x \"$ROBOREV\" ] && exit 0\n" +
				"fi\n" +
				"\"$ROBOREV\" enqueue --quiet 2>/dev/null\n",
			expectContent: []string{PostCommitVersionMarker},
			expectMissing: []string{"hook v2"},
		},
		{
			name:     "upgrades mixed hook preserving user content",
			hookName: hookPostRewrite,
			initialContent: "#!/bin/sh\necho 'user code'\n" +
				"# roborev post-rewrite hook\n" +
				"ROBOREV=\"/usr/bin/roborev\"\n" +
				"\"$ROBOREV\" remap --quiet 2>/dev/null\n",
			expectContent: []string{"echo 'user code'", PostRewriteVersionMarker},
		},
		{
			name:           "refuses non-shell hook",
			hookName:       hookPostCommit,
			initialContent: "#!/usr/bin/env python3\nprint('hello')\n",
			expectedError:  ErrNonShellHook,
			expectExact:    "#!/usr/bin/env python3\nprint('hello')\n",
		},
		{
			name:           "warns without changing a non-shell hook mentioning roborev only in comments",
			expectedError:  ErrNonShellHook,
			hookName:       hookPostCommit,
			initialContent: "#!/usr/bin/env python3\n# reviewed by roborev\nprint('hello')\n",
			expectExact:    "#!/usr/bin/env python3\n# reviewed by roborev\nprint('hello')\n",
		},
		{
			name:           "force overwrites existing hook",
			hookName:       hookPostCommit,
			initialContent: "#!/bin/sh\necho 'custom'\n",
			force:          true,
			expectPrefix:   shebang,
			expectContent:  []string{PostCommitVersionMarker},
			expectMissing:  []string{"echo 'custom'"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			repo := setupHooksRepo(t)
			hookPath := filepath.Join(repo.HooksDir, tc.hookName)

			if tc.initialContent != "" {
				if err := os.WriteFile(hookPath, []byte(tc.initialContent), 0o755); err != nil {
					require.Condition(t, func() bool {
						return false
					}, err)
				}
			}

			err := Install(repo.HooksDir, tc.hookName, tc.force)

			if tc.expectedError != nil {
				require.ErrorIs(t, err, tc.expectedError)
			} else {
				require.NoError(t, err, "Install")
			}

			assertInstallResult(t, hookPath, tc)
		})
	}

	t.Run("appends to hooks with various shell shebangs", func(t *testing.T) {
		t.Parallel()
		shebangs := []string{
			"#!/bin/sh", "#!/usr/bin/env sh",
			"#!/bin/bash", "#!/usr/bin/env bash",
			"#!/usr/bin/bash -e", "#! /bin/sh", "#!/usr/bin/env -S bash -e",
			"#!/bin/zsh", "#!/usr/bin/env zsh",
			"#!/bin/ksh", "#!/usr/bin/env ksh",
			"#!/bin/dash", "#!/usr/bin/env dash",
		}
		for _, shebang := range shebangs {
			t.Run(shebang, func(t *testing.T) {
				t.Parallel()
				repo := setupHooksRepo(t)
				hookPath := filepath.Join(repo.HooksDir, hookPostCommit)
				existing := shebang + "\necho 'custom'\n"
				os.WriteFile(hookPath, []byte(existing), 0o755)

				if err := Install(repo.HooksDir, hookPostCommit, false); err != nil {
					require.Condition(t, func() bool {
						return false
					}, "should append to %s: %v", shebang, err)
				}
				assertFileContains(t, hookPath, "echo 'custom'", PostCommitVersionMarker)
			})
		}
	})
}

func TestInstallSharedApplypatch(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires symlinks")
	}
	for _, name := range []string{hookPostCommit, hookPostRewrite} {
		t.Run(name, func(t *testing.T) {
			repo := setupHooksRepo(t)
			path := filepath.Join(repo.HooksDir, name)
			require.NoError(t, Install(repo.HooksDir, name, false))
			before, err := os.ReadFile(path)
			require.NoError(t, err)
			patch := filepath.Join(repo.HooksDir, "post-applypatch")
			require.NoError(t, os.Symlink(name, patch))
			assert.False(t, NeedsUpgradeInDir(repo.HooksDir, "post-applypatch", PostApplypatchVersionMarker))
			for _, force := range []bool{false, true} {
				require.NoError(t, Install(repo.HooksDir, "post-applypatch", force))
				after, err := os.ReadFile(path)
				require.NoError(t, err)
				assert.Equal(t, before, after)
				info, err := os.Lstat(patch)
				require.NoError(t, err)
				assert.Equal(t, force, info.Mode().IsRegular())
			}
		})
	}
}

func TestInstallPreservesUnreadableHook(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, hookPostCommit)
	require.NoError(t, os.WriteFile(path, []byte("custom hook"), 0o200))
	if _, err := os.ReadFile(path); !errors.Is(err, fs.ErrPermission) {
		t.Skip("cannot enforce write-only permissions")
	}
	require.ErrorIs(t, InstallWithOptions(dir, hookPostCommit, InstallOptions{}), fs.ErrPermission)
	require.NoError(t, os.Chmod(path, 0o600))
	content, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, "custom hook", string(content))
}

func TestInstallWithOptionsUpdatesCurrentHookBinary(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("test checks Unix exec bits")
	}

	newBinary := filepath.Join(t.TempDir(), "roborev")
	require.NoError(t, os.WriteFile(newBinary, []byte("#!/bin/sh\nexit 0\n"), 0o755))

	t.Run("standalone hook", func(t *testing.T) {
		t.Parallel()
		repo := setupHooksRepo(t)
		hookPath := filepath.Join(repo.HooksDir, hookPostCommit)
		require.NoError(t, os.WriteFile(
			hookPath,
			[]byte(GeneratePostCommitWithBinary("/old/roborev")),
			0o755,
		))

		err := InstallWithOptions(repo.HooksDir, hookPostCommit, InstallOptions{
			BinaryPath: newBinary,
		})
		require.NoError(t, err)

		assertFileContains(t, hookPath, fmt.Sprintf("ROBOREV=%q", newBinary))
		assertFileNotContains(t, hookPath, `ROBOREV="/old/roborev"`)
	})

	t.Run("embedded hook preserves user content", func(t *testing.T) {
		t.Parallel()
		repo := setupHooksRepo(t)
		hookPath := filepath.Join(repo.HooksDir, hookPostCommit)
		require.NoError(t, os.WriteFile(
			hookPath,
			[]byte(shebang+
				generateEmbeddableWithBinary(hookPostCommit, "/old/roborev")+
				"echo 'user code'\n"),
			0o755,
		))

		err := InstallWithOptions(repo.HooksDir, hookPostCommit, InstallOptions{
			BinaryPath: newBinary,
		})
		require.NoError(t, err)

		assertFileContains(t, hookPath,
			fmt.Sprintf("ROBOREV=%q", newBinary),
			"echo 'user code'",
			"_roborev_hook() {",
		)
		assertFileNotContains(t, hookPath, `ROBOREV="/old/roborev"`)
	})

	t.Run("embedded pre-push hook replaces the complete block", func(t *testing.T) {
		t.Parallel()
		repo := setupHooksRepo(t)
		hookPath := filepath.Join(repo.HooksDir, hookPrePush)
		require.NoError(t, os.WriteFile(
			hookPath,
			[]byte(shebang+
				generateEmbeddableWithBinary(hookPrePush, "/old/roborev")+
				"cat > downstream-input\n"),
			0o755,
		))

		err := InstallWithOptions(repo.HooksDir, hookPrePush, InstallOptions{
			BinaryPath: newBinary,
		})
		require.NoError(t, err)

		content, err := os.ReadFile(hookPath)
		require.NoError(t, err)
		assert.Equal(t, 1, strings.Count(
			string(content), "_roborev_input=$(mktemp",
		))
		assert.Contains(t, string(content), "cat > downstream-input")
		cmd := exec.CommandContext(t.Context(), "sh", "-n", hookPath)
		assert.NoError(t, cmd.Run())
	})
}

func assertInstallResult(t *testing.T, hookPath string, tc installTestCase) {
	t.Helper()
	if tc.expectExact != "" {
		assertFileEquals(t, hookPath, tc.expectExact)
		return
	}
	if tc.expectPrefix != "" {
		assertFileHasPrefix(t, hookPath, tc.expectPrefix)
	}
	if len(tc.expectContent) > 0 {
		assertFileContains(t, hookPath, tc.expectContent...)
	}
	if len(tc.expectMissing) > 0 {
		assertFileNotContains(t, hookPath, tc.expectMissing...)
	}
	if len(tc.orderedChecks) > 1 {
		content, err := os.ReadFile(hookPath)
		require.NoError(t, err)
		assertSubstringsInOrder(t, string(content), tc.orderedChecks...)
	}
}

func TestInstall_ReReadError(t *testing.T) {
	repo := setupHooksRepo(t)
	hookPath := filepath.Join(repo.HooksDir, hookPostCommit)
	outdated := shebang +
		"# roborev post-commit hook\n" +
		"ROBOREV=\"/usr/local/bin/roborev\"\n" +
		"\"$ROBOREV\" enqueue --quiet 2>/dev/null\n"
	os.WriteFile(hookPath, []byte(outdated), 0o755)

	origReadFile := ReadFile
	ReadFile = func(string) ([]byte, error) {
		return nil, fs.ErrPermission
	}
	t.Cleanup(func() { ReadFile = origReadFile })

	err := Install(repo.HooksDir, hookPostCommit, false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "re-read", "error should mention re-read: %v", err)
	assert.ErrorIs(t, err, fs.ErrPermission, "should wrap ErrPermission: %v", err)
}

func TestInstallAll(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("test checks Unix exec bits")
	}

	repo := setupHooksRepo(t)

	require.NoError(t, InstallAllWithOptions(repo.HooksDir, InstallOptions{}))

	for _, name := range HookNames {
		path := filepath.Join(repo.HooksDir, name)
		content, err := os.ReadFile(path)
		require.NoError(t, err, "%s hook not created", name)
		assert.Contains(t, string(content), VersionMarker(name), "%s should contain version marker", name)
	}
}

func TestUninstall(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name           string
		hookName       string
		initialContent string
		expectDeleted  bool
		expectContent  []string
		expectMissing  []string
		expectExact    string
	}{
		{
			name:           "generated hook is deleted entirely",
			hookName:       hookPostRewrite,
			initialContent: GeneratePostRewrite(),
			expectDeleted:  true,
		},
		{
			name:     "mixed hook preserves non-roborev content",
			hookName: hookPostRewrite,
			initialContent: "#!/bin/sh\necho 'custom logic'\n" +
				GeneratePostRewrite(),
			expectContent: []string{"echo 'custom logic'"},
			expectMissing: []string{"roborev", "fi"},
		},
		{
			name:     "v3 function wrapper removed",
			hookName: hookPostCommit,
			initialContent: shebang +
				generateEmbeddableWithBinary(hookPostCommit, "roborev") +
				"echo 'user code after'\n",
			expectContent: []string{"echo 'user code after'"},
			expectMissing: []string{"_roborev_hook", "return 0"},
		},
		{
			name:     "v3 mixed hook preserves user content",
			hookName: hookPostCommit,
			initialContent: shebang +
				generateEmbeddableWithBinary(hookPostCommit, "roborev") +
				"echo 'before'\necho 'after'\n",
			expectContent: []string{"echo 'before'", "echo 'after'"},
			expectMissing: []string{"roborev"},
		},
		{
			name:     "embedded pre-push block removed cleanly",
			hookName: hookPrePush,
			initialContent: shebang +
				generateEmbeddableWithBinary(hookPrePush, "/old/roborev") +
				"cat > downstream-input\n",
			expectExact: shebang + "cat > downstream-input\n",
		},
		{
			name:     "unmarked pre-push v1 block removed cleanly",
			hookName: hookPrePush,
			initialContent: shebang + strings.Replace(
				generateEmbeddableWithBinary(hookPrePush, "/old/roborev"),
				roborevHookEndMarker+"\n", "", 1,
			) + "cat > downstream-input\n",
			expectExact: shebang + "cat > downstream-input\n",
		},
		{
			name:           "v0 hook removed",
			hookName:       hookPostCommit,
			initialContent: v0Hook,
			expectDeleted:  true,
		},
		{
			name:           "v0.5 hook removed",
			hookName:       hookPostCommit,
			initialContent: v05Hook,
			expectDeleted:  true,
		},
		{
			name:           "v1 hook removed",
			hookName:       hookPostCommit,
			initialContent: v1Hook,
			expectDeleted:  true,
		},
		{
			name:           "v1 mixed hook removes only roborev block",
			hookName:       hookPostCommit,
			initialContent: "#!/bin/sh\necho 'custom'\n" + strings.TrimPrefix(v1Hook, shebang),
			expectContent:  []string{"echo 'custom'"},
			expectMissing:  []string{"roborev"},
		},
		{
			name:           "no-op for no roborev content",
			hookName:       hookPostRewrite,
			initialContent: "#!/bin/sh\necho 'unrelated'\n",
			expectContent:  []string{"#!/bin/sh\necho 'unrelated'\n"},
		},
		{
			name:     "custom if-block after snippet preserved",
			hookName: hookPostRewrite,
			initialContent: GeneratePostRewrite() +
				"if [ -f .notify ]; then\n" +
				"    echo 'send notification'\n" +
				"fi\n",
			expectExact: shebang +
				"if [ -f .notify ]; then\n" +
				"    echo 'send notification'\n" +
				"fi\n",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			repo := setupHooksRepo(t)
			hookPath := filepath.Join(repo.HooksDir, tc.hookName)

			if err := os.WriteFile(hookPath, []byte(tc.initialContent), 0o755); err != nil {
				require.Condition(t, func() bool {
					return false
				}, err)
			}

			if err := Uninstall(hookPath); err != nil {
				require.Condition(t, func() bool {
					return false
				}, "Uninstall: %v", err)
			}

			if tc.expectDeleted {
				if _, err := os.Stat(hookPath); !os.IsNotExist(err) {
					assert.Condition(t, func() bool {
						return false
					}, "should be deleted entirely")
				}
			} else if tc.expectExact != "" {
				assertFileEquals(t, hookPath, tc.expectExact)
			} else {
				if len(tc.expectContent) > 0 {
					assertFileContains(t, hookPath, tc.expectContent...)
				}
				if len(tc.expectMissing) > 0 {
					assertFileNotContains(t, hookPath, tc.expectMissing...)
				}
			}
		})
	}

	t.Run("missing file is no-op", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(t.TempDir(), "nonexistent")
		if err := Uninstall(path); err != nil {
			assert.Condition(t, func() bool {
				return false
			}, "should be no-op: %v", err)
		}
	})
}

func TestVersionMarker(t *testing.T) {
	t.Parallel()
	if m := VersionMarker(hookPostCommit); m != PostCommitVersionMarker {
		assert.Condition(t, func() bool {
			return false
		}, "got %q, want %q", m, PostCommitVersionMarker)
	}
	if m := VersionMarker(hookPostRewrite); m != PostRewriteVersionMarker {
		assert.Condition(t, func() bool {
			return false
		}, "got %q, want %q", m, PostRewriteVersionMarker)
	}
	if m := VersionMarker("unknown"); m != "" {
		assert.Condition(t, func() bool {
			return false
		}, "unknown should return empty, got %q", m)
	}
}

func TestHasRealErrors(t *testing.T) {
	t.Parallel()
	realErr := errors.New("permission denied")

	t.Run("nil", func(t *testing.T) {
		t.Parallel()
		assert.False(t, HasRealErrors(nil), "nil should return false")
	})

	t.Run("only non-shell", func(t *testing.T) {
		t.Parallel()
		err := fmt.Errorf("hook: %w", ErrNonShellHook)
		assert.False(t, HasRealErrors(err), "single ErrNonShellHook should return false")
	})

	t.Run("only real", func(t *testing.T) {
		t.Parallel()
		assert.True(t, HasRealErrors(realErr), "real error should return true")
	})

	t.Run("joined all non-shell", func(t *testing.T) {
		t.Parallel()
		err := errors.Join(
			fmt.Errorf("a: %w", ErrNonShellHook),
			fmt.Errorf("b: %w", ErrNonShellHook),
		)
		assert.False(t, HasRealErrors(err), "joined non-shell only should return false")
	})

	t.Run("joined mixed", func(t *testing.T) {
		t.Parallel()
		err := errors.Join(
			fmt.Errorf("a: %w", ErrNonShellHook),
			realErr,
		)
		assert.True(t, HasRealErrors(err), "joined with real error should return true")
	})

	t.Run("joined all real", func(t *testing.T) {
		t.Parallel()
		err := errors.Join(realErr, errors.New("disk full"))
		assert.True(t, HasRealErrors(err), "joined real errors should return true")
	})
}

func TestIsRoborevSnippetLine(t *testing.T) {
	t.Parallel()
	positives := []string{
		`ROBOREV="/usr/local/bin/roborev"`,
		`ROBOREV=$(command -v roborev 2>/dev/null)`,
		`"$ROBOREV" post-commit 2>/dev/null`,
		`"$ROBOREV" enqueue --quiet 2>/dev/null`,
		`"$ROBOREV" remap --quiet 2>/dev/null`,
		`roborev post-commit`,
		`roborev enqueue --quiet`,
		`roborev remap --quiet`,
		`if [ ! -x "$ROBOREV" ]; then`,
		`[ -z "$ROBOREV" ] || [ ! -x "$ROBOREV" ] && exit 0`,
		`return 0`,
		`_roborev_hook() {`,
		`_roborev_hook`,
		`_roborev_remap() {`,
		`_roborev_remap`,
	}
	for _, line := range positives {
		assert.True(t, isRoborevSnippetLine(line), "expected true for %q", line)
	}

	negatives := []string{
		"echo hello",
		"",
		"#!/bin/sh",
		"npm test",
	}
	for _, line := range negatives {
		assert.False(t, isRoborevSnippetLine(line), "expected false for %q", line)
	}
}

// Helpers

func setupHooksRepo(t *testing.T) *testutil.TestRepo {
	t.Helper()
	repo := testutil.NewTestRepo(t)
	if err := os.MkdirAll(repo.HooksDir, 0o755); err != nil {
		require.Condition(t, func() bool {
			return false
		}, err)
	}
	return repo
}

func readFileForAssert(t *testing.T, path string) string {
	t.Helper()
	content, err := os.ReadFile(path)
	require.NoError(t, err, "failed to read %s: %v", path, err)
	return string(content)
}

func assertFileContains(t *testing.T, path string, substrings ...string) {
	t.Helper()
	str := readFileForAssert(t, path)
	for _, sub := range substrings {
		assert.Contains(t, str, sub, "file %s should contain %q", filepath.Base(path), sub)
	}
}

func assertFileNotContains(t *testing.T, path string, substrings ...string) {
	t.Helper()
	content, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return // If file doesn't exist, it doesn't contain the substrings
		}
		require.Condition(t, func() bool {
			return false
		}, "failed to read %s: %v", path, err)
	}
	str := string(content)
	if str == "" {
		return
	}
	for _, sub := range substrings {
		assert.NotContains(t, str, sub, "file %s should NOT contain %q", filepath.Base(path), sub)
	}
}

func assertFileEquals(t *testing.T, path string, expected string) {
	t.Helper()
	str := readFileForAssert(t, path)
	assert.Equal(t, expected, str, "file %s content mismatch.\nGot:\n%q\nWant:\n%q", filepath.Base(path), str, expected)
}

func assertFileHasPrefix(t *testing.T, path string, prefix string) {
	t.Helper()
	str := readFileForAssert(t, path)
	assert.True(t, strings.HasPrefix(str, prefix), "file %s should start with:\n%q\nGot start:\n%q", filepath.Base(path), prefix, str)
}

func TestHookActive(t *testing.T) {
	t.Run("missing hook", func(t *testing.T) {
		repo := testutil.NewGitRepo(t)
		assert.False(t, HookActive(t.Context(), repo.Path(), hookPostCommit))
	})

	t.Run("active roborev shell hook", func(t *testing.T) {
		repo := testutil.NewGitRepo(t)
		repo.WriteNamedHook(hookPostCommit, GeneratePostCommit())
		assert.True(t, HookActive(t.Context(), repo.Path(), hookPostCommit))
	})

	t.Run("non-shell hook without roborev", func(t *testing.T) {
		repo := testutil.NewGitRepo(t)
		repo.WriteNamedHook(hookPostCommit, "#!/usr/bin/env python3\nprint('hi')\n")
		assert.False(t, HookActive(t.Context(), repo.Path(), hookPostCommit))
	})

	t.Run("non-shell hook invoking roborev", func(t *testing.T) {
		repo := testutil.NewGitRepo(t)
		repo.WriteNamedHook(hookPostCommit, "#!/usr/bin/env python3\nimport subprocess\nsubprocess.run(['roborev', 'post-commit'])\n")
		assert.True(t, HookActive(t.Context(), repo.Path(), hookPostCommit))
	})

	t.Run("non-executable hook", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("Windows does not use Unix execute bits")
		}
		repo := testutil.NewGitRepo(t)
		repo.WriteNamedHook(hookPostCommit, GeneratePostCommit())
		require.NoError(t, os.Chmod(filepath.Join(repo.Path(), ".git", "hooks", hookPostCommit), 0o644))
		assert.False(t, HookActive(t.Context(), repo.Path(), hookPostCommit))
	})

	t.Run("external hooksPath overrides default hooks", func(t *testing.T) {
		repo := testutil.NewGitRepo(t)
		repo.WriteNamedHook(hookPostCommit, GeneratePostCommit())
		external := t.TempDir()
		repo.Run("config", "core.hooksPath", external)
		assert.False(t, HookActive(t.Context(), repo.Path(), hookPostCommit))

		require.NoError(t, os.WriteFile(filepath.Join(external, hookPostCommit), []byte(GeneratePostCommit()), 0o755))
		assert.True(t, HookActive(t.Context(), repo.Path(), hookPostCommit))
	})

	t.Run("non-git directory", func(t *testing.T) {
		assert.False(t, HookActive(t.Context(), t.TempDir(), hookPostCommit))
	})

	t.Run("commented-out post-commit command is inactive and reinstalled", func(t *testing.T) {
		repo := testutil.NewGitRepo(t)
		binary := filepath.Join(t.TempDir(), "roborev")
		require.NoError(t, os.WriteFile(binary, []byte("#!/bin/sh\n"), 0o755))
		hook := GeneratePostCommitWithBinary(binary)

		// Only the post-commit invocation line commented out.
		commandOnly := strings.Replace(hook, `"$ROBOREV" post-commit`, `# "$ROBOREV" post-commit`, 1)
		repo.WriteNamedHook(hookPostCommit, commandOnly)
		assert.False(t, HookActive(t.Context(), repo.Path(), hookPostCommit))
		assert.True(t, NotInstalled(t.Context(), repo.Path(), hookPostCommit))

		require.NoError(t, InstallWithOptions(repo.HooksDir, hookPostCommit, InstallOptions{BinaryPath: binary}))
		assert.True(t, HookActive(t.Context(), repo.Path(), hookPostCommit))
		assert.False(t, NotInstalled(t.Context(), repo.Path(), hookPostCommit))

		// Every line after the shebang commented out.
		var allCommented strings.Builder
		for i, line := range strings.SplitAfter(hook, "\n") {
			if i == 0 || line == "" {
				allCommented.WriteString(line)
				continue
			}
			allCommented.WriteString("# ")
			allCommented.WriteString(line)
		}
		repo.WriteNamedHook(hookPostCommit, allCommented.String())
		assert.False(t, HookActive(t.Context(), repo.Path(), hookPostCommit))
		assert.True(t, NotInstalled(t.Context(), repo.Path(), hookPostCommit))

		require.NoError(t, InstallWithOptions(repo.HooksDir, hookPostCommit, InstallOptions{BinaryPath: binary}))
		assert.True(t, HookActive(t.Context(), repo.Path(), hookPostCommit))
		assert.False(t, NotInstalled(t.Context(), repo.Path(), hookPostCommit))
	})

	t.Run("embedded hook with commented-out function call is inactive and reinstalled", func(t *testing.T) {
		repo := testutil.NewGitRepo(t)
		binary := filepath.Join(t.TempDir(), "roborev")
		require.NoError(t, os.WriteFile(binary, []byte("#!/bin/sh\n"), 0o755))
		repo.WriteNamedHook(hookPostCommit, "#!/bin/sh\necho user-hook\n")
		require.NoError(t, InstallWithOptions(repo.HooksDir, hookPostCommit, InstallOptions{BinaryPath: binary}))

		installed, err := os.ReadFile(filepath.Join(repo.HooksDir, hookPostCommit))
		require.NoError(t, err)
		disabled := strings.Replace(string(installed), "\n_roborev_hook\n", "\n# _roborev_hook\n", 1)
		repo.WriteNamedHook(hookPostCommit, disabled)
		assert.False(t, HookActive(t.Context(), repo.Path(), hookPostCommit))
		assert.True(t, NotInstalled(t.Context(), repo.Path(), hookPostCommit))

		require.NoError(t, InstallWithOptions(repo.HooksDir, hookPostCommit, InstallOptions{BinaryPath: binary}))
		assert.True(t, HookActive(t.Context(), repo.Path(), hookPostCommit))
		restored, err := os.ReadFile(filepath.Join(repo.HooksDir, hookPostCommit))
		require.NoError(t, err)
		assert.Contains(t, string(restored), "echo user-hook")
	})
}

func assertSubstringsInOrder(t *testing.T, s string, substrings ...string) {
	t.Helper()
	searchFrom := 0
	for i, sub := range substrings {
		idx := strings.Index(s[searchFrom:], sub)
		if idx == -1 {
			t.Errorf("substring %d (%q) not found after offset %d in string", i, sub, searchFrom)
			return
		}
		searchFrom += idx + len(sub)
	}
}

const (
	v0Hook = `#!/bin/sh
# RoboRev post-commit hook - auto-reviews every commit
roborev enqueue --sha HEAD 2>/dev/null &
`
	v05Hook = `#!/bin/sh
# RoboRev post-commit hook - auto-reviews every commit
ROBOREV="/usr/local/bin/roborev"
if [ ! -x "$ROBOREV" ]; then
    ROBOREV=$(command -v roborev) || exit 0
fi
"$ROBOREV" enqueue --quiet &
`
	v1Hook = `#!/bin/sh
# RoboRev post-commit hook - auto-reviews every commit
ROBOREV=$(command -v roborev 2>/dev/null)
if [ -z "$ROBOREV" ] || [ ! -x "$ROBOREV" ]; then
    ROBOREV="/usr/local/bin/roborev"
    [ ! -x "$ROBOREV" ] && exit 0
fi
"$ROBOREV" enqueue --quiet 2>/dev/null &
`
)

func TestHuskyReinstall(t *testing.T) {
	repo := testutil.NewTestRepo(t)
	repo.Run("config", "core.hooksPath", ".husky/_")
	dir := filepath.Join(repo.Root, ".husky")
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "_"), 0o755))
	wrapper := shebang + `. "$(dirname "$0")/h"` + "\n"
	for name := range hookTemplates {
		require.NoError(t, os.WriteFile(filepath.Join(dir, "_", name), []byte(wrapper), 0o755))
	}
	path := filepath.Join(dir, "post-commit")
	require.NoError(t, os.WriteFile(path, []byte("echo existing\n"), 0o644))
	hooks, err := HooksDir(t.Context(), repo.Root)
	require.NoError(t, err)
	require.NoError(t, InstallAllWithOptions(hooks, InstallOptions{}))
	for name := range hookTemplates {
		data, err := os.ReadFile(filepath.Join(dir, "_", name))
		require.NoError(t, err)
		assert.Equal(t, wrapper, string(data))
		assert.True(t, HookActive(t.Context(), repo.Root, name))
	}
	assert.Empty(t, IgnoredHooksWarning(t.Context(), repo.Root))
	inside, err := HooksInsideGitDir(t.Context(), repo.Root)
	require.NoError(t, err)
	assert.False(t, inside)
	require.NoError(t, Uninstall(path))
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, "echo existing\n", string(data))
}

func TestHookActiveQuotedHash(t *testing.T) {
	repo := testutil.NewGitRepo(t)
	repo.WriteNamedHook(hookPostCommit, shebang+`echo "build #1"; roborev post-commit`)
	assert.True(t, HookActive(t.Context(), repo.Path(), hookPostCommit))
}

func TestHuskyWrapperSelection(t *testing.T) {
	repo := testutil.NewTestRepo(t)
	dir := filepath.Join(repo.Root, ".husky")
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "_"), 0o755))
	wrapper := filepath.Join(dir, "_", hookPostCommit)
	repo.Run("config", "core.hooksPath", ".husky/_")
	require.NoError(t, os.WriteFile(wrapper, []byte(shebang+`. "${0%/*}/h"`), 0o755))
	hooks, err := HooksDir(t.Context(), repo.Root)
	require.NoError(t, err)
	want, err := filepath.EvalSymlinks(dir)
	require.NoError(t, err)
	assert.Equal(t, want, hooks)

	require.NoError(t, os.WriteFile(wrapper, []byte(GeneratePostCommit()), 0o755))
	assert.True(t, HookActive(t.Context(), repo.Root, hookPostCommit))

	require.NoError(t, os.WriteFile(wrapper, []byte(shebang+"exit 0\n"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, hookPostCommit), []byte(GeneratePostCommit()), 0o644))
	assert.False(t, HookActive(t.Context(), repo.Root, hookPostCommit))

	if runtime.GOOS != "windows" {
		repo.Run("config", "core.hooksPath", ".husky")
		require.NoError(t, os.WriteFile(wrapper, []byte(shebang+`. "$(dirname "$0")/h"`), 0o755))
		assert.False(t, HookActive(t.Context(), repo.Root, hookPostCommit))
	}
}

func TestHuskyMissingBinary(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("requires sh")
	}
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	missing := filepath.Join(dir, "roborev")
	for _, script := range []string{generateContentWithBinary(hookPrePush, missing), generateEmbeddableWithBinary(hookPrePush, missing)} {
		assert.NoError(t, exec.CommandContext(t.Context(), sh, "-ec", script).Run())
	}
}

func TestRepairHuskyWrapper(t *testing.T) {
	repo := testutil.NewTestRepo(t)
	repo.Run("config", "core.hooksPath", ".husky/_")
	dir := filepath.Join(repo.Root, ".husky")
	generated := filepath.Join(dir, "_")
	require.NoError(t, os.MkdirAll(generated, 0o755))
	wrapper := shebang + `. "$(dirname "$0")/h"` + "\n"
	path := filepath.Join(generated, hookPostCommit)
	require.NoError(t, os.WriteFile(path, []byte(wrapper), 0o755))
	require.NoError(t, InstallWithOptions(generated, hookPostCommit, InstallOptions{}))
	binary := filepath.Join(t.TempDir(), "roborev")
	require.NoError(t, os.WriteFile(binary, []byte(shebang), 0o755))
	user := filepath.Join(dir, hookPostCommit)
	require.NoError(t, os.WriteFile(user, []byte("echo existing\n"), 0o644))

	found, err := RepairRepoHooks(t.Context(), repo.Root, binary, false)
	require.NoError(t, err)
	require.True(t, found)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, wrapper, string(data))
	data, err = os.ReadFile(user)
	require.NoError(t, err)
	assert.Contains(t, string(data), "echo existing")
	assert.True(t, hookUsesBinary(string(data), binary))
}
