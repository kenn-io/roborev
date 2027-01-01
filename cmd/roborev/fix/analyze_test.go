package fix

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/pathresolve"

	"go.kenn.io/roborev/cmd/roborev/cli"
	"go.kenn.io/roborev/cmd/roborev/clitest"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/prompt/analyze"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

func TestExpandAndReadFilesGlobSkipsDirectoryLink(t *testing.T) {
	root := clitest.WriteTestFiles(t, map[string]string{"local.go": "package local\n"})
	outside := clitest.WriteTestFiles(t, map[string]string{"other.go": "package other\n"})
	if err := os.Symlink(outside, filepath.Join(root, "external")); err != nil {
		t.Skipf("cannot create directory link: %v", err)
	}
	files, err := expandAndReadFiles(t.Context(), root, root, []string{"*"})
	require.NoError(t, err)
	assert.Equal(t, []string{"local.go"}, normalizeAnalysisFiles(files))
}

func TestExpandAndReadFilesCheckoutCase(t *testing.T) {
	repo := clitest.NewGitRepo(t)
	sha := repo.CommitFile("src/sample.go", "package src\n", "add sample")
	root, err := pathresolve.EvalSymlinks(repo.Dir)
	require.NoError(t, err)
	workDir := strings.ToUpper(root)
	if _, err := os.Stat(workDir); os.IsNotExist(err) {
		t.Skip("case-sensitive filesystem")
	}
	files, err := expandAndReadFiles(t.Context(), workDir, root, []string{"src/sample.go"})
	require.NoError(t, err)
	assert.Equal(t, []string{"src/sample.go"}, normalizeAnalysisFiles(files))
	assert.Equal(t, sha, analysisCommitSHAForFiles(t.Context(), root, files))
}

func TestExpandAndReadFilesLinkedAncestor(t *testing.T) {
	repo := clitest.NewGitRepo(t)
	repo.CommitFile("old/pkg/app.go", "old", "add old")
	repo.WriteFile("app.go", "app")
	require.NoError(t, os.RemoveAll(filepath.Join(repo.Dir, "old")))
	locked := t.TempDir()
	require.NoError(t, os.Chmod(locked, 0o600))
	t.Cleanup(func() { require.NoError(t, os.Chmod(locked, 0o700)) })
	for name, target := range map[string]string{"loop": "old", "inaccessible": locked} {
		t.Run(name, func(t *testing.T) {
			link := filepath.Join(repo.Dir, "old")
			if err := os.Symlink(target, link); err != nil {
				t.Skipf("symlinks unavailable: %v", err)
			}
			t.Cleanup(func() { require.NoError(t, os.Remove(link)) })
			files, err := expandAndReadFiles(t.Context(), repo.Dir, repo.Dir, []string{"."})
			require.NoError(t, err)
			assert.Equal(t, map[string]string{"app.go": "app"}, files)
		})
	}
}

func TestExpandAndReadFilesGitIgnore(t *testing.T) {
	repo := clitest.NewGitRepo(t)
	repo.CommitFile("svc/app.go", "tracked", "add app")
	repo.WriteFile(".gitignore", "app.go\n*.json\nlocal/\n")
	repo.WriteFile("svc/app.go", "edited")
	repo.WriteFile("svc/new.go", "new")
	repo.WriteFile("svc/config.json", "private")
	repo.WriteFile("svc/local/notes.md", "notes")

	for _, pattern := range []string{"svc", "svc/*", "./...", "..."} {
		files, err := expandAndReadFiles(t.Context(), repo.Dir, repo.Dir, []string{pattern})
		require.NoError(t, err)
		assert.Equal(t, map[string]string{
			filepath.Join("svc", "app.go"): "edited",
			filepath.Join("svc", "new.go"): "new",
		}, files, pattern)
	}
	path := filepath.Join("svc", "config.json")
	files, err := expandAndReadFiles(t.Context(), repo.Dir, repo.Dir, []string{"svc", path})
	require.NoError(t, err)
	assert.Equal(t, "private", files[path])
}

func TestExpandAndReadFilesNestedRepos(t *testing.T) {
	repo := clitest.NewGitRepo(t)
	source := clitest.NewGitRepo(t)
	source.CommitFile("app.go", "tracked", "add app")
	repo.Run("-c", "protocol.file.allow=always", "submodule", "add", source.Dir, "sub")
	repo.WriteFile(".gitignore", "clone/\n")
	for _, dir := range []string{"nested", "clone"} {
		repo.Run("init", dir)
		repo.WriteFile(dir+"/app.go", "new")
	}
	for _, dir := range []string{"sub", "nested", "clone"} {
		repo.WriteFile(dir+"/.gitignore", "private.go\n")
		repo.WriteFile(dir+"/private.go", "private")
	}
	files, err := expandAndReadFiles(t.Context(), repo.Dir, repo.Dir, []string{"./..."})
	require.NoError(t, err)
	assert.Equal(t, map[string]string{
		filepath.Join("sub", "app.go"):    "tracked",
		filepath.Join("nested", "app.go"): "new",
	}, files)

	require.NoError(t, os.Remove(filepath.Join(repo.Dir, "sub", ".git")))
	files, err = expandAndReadFiles(t.Context(), repo.Dir, repo.Dir, []string{"./..."})
	require.NoError(t, err)
	assert.Equal(t, map[string]string{filepath.Join("nested", "app.go"): "new"}, files)
}

func TestExpandAndReadFilesSubmoduleWithoutGit(t *testing.T) {
	repo := clitest.NewGitRepo(t)
	source := clitest.NewGitRepo(t)
	source.CommitFile("app.go", "tracked", "add app")
	repo.Run("-c", "protocol.file.allow=always", "submodule", "add", source.Dir, "sub")
	require.NoError(t, os.Remove(filepath.Join(repo.Dir, "sub", ".git")))
	for _, pattern := range []string{"sub/*", "*/*"} {
		files, err := expandAndReadFiles(t.Context(), repo.Dir, repo.Dir, []string{pattern})
		require.NoError(t, err, pattern)
		assert.NotContains(t, files, filepath.Join("sub", "app.go"), pattern)
	}
}

func TestExpandAndReadFilesCheckoutInPlainFolder(t *testing.T) {
	dir := clitest.WriteTestFiles(t, map[string]string{
		"app/.gitignore":       "credentials.json\n",
		"app/app.go":           "app",
		"app/credentials.json": "private",
		"lib/lib.go":           "lib",
	})
	clitest.NewGitRepo(t).Run("init", filepath.Join(dir, "app"))

	for _, pattern := range []string{".", "./..."} {
		files, err := expandAndReadFiles(t.Context(), dir, dir, []string{pattern})
		require.NoError(t, err)
		assert.Equal(t, map[string]string{
			filepath.Join("app", "app.go"): "app",
			filepath.Join("lib", "lib.go"): "lib",
		}, files, pattern)
	}
}

func TestExpandAndReadFilesIgnoredRepoArgument(t *testing.T) {
	repo := clitest.NewGitRepo(t)
	repo.WriteFile(".gitignore", "clone/\n")
	repo.Run("init", "clone")
	repo.WriteFile("clone/app.go", "private")
	repo.WriteFile("clone/pkg/app.go", "private")
	repo.WriteFile("clone/.gitignore", "secret.go\n")
	repo.WriteFile("clone/secret.go", "secret")
	for _, pattern := range []string{"*", "*/*.go", "*/*/*.go"} {
		files, err := expandAndReadFiles(t.Context(), repo.Dir, repo.Dir, []string{pattern})
		require.NoError(t, err)
		assert.NotContains(t, files, filepath.Join("clone", "app.go"), pattern)
		assert.NotContains(t, files, filepath.Join("clone", "pkg", "app.go"), pattern)
	}
	files, err := expandAndReadFiles(t.Context(), repo.Dir, repo.Dir, []string{"clone"})
	require.NoError(t, err)
	assert.Equal(t, "private", files[filepath.Join("clone", "app.go")])
	assert.NotContains(t, files, filepath.Join("clone", "secret.go"))

	clone := filepath.Join(repo.Dir, "clone")
	files, err = expandAndReadFiles(t.Context(), clone, clone, []string{"pkg", "*.go"})
	require.NoError(t, err)
	assert.Len(t, files, 2)
}

func TestExpandAndReadFilesGlobSkipsIgnoredFileReplacingFolder(t *testing.T) {
	repo := clitest.NewGitRepo(t)
	repo.CommitFile("data.json/app.go", "app", "add app")
	require.NoError(t, os.RemoveAll(filepath.Join(repo.Dir, "data.json")))
	repo.WriteFile(".gitignore", "data.json\n")
	repo.WriteFile("data.json", "private")
	repo.WriteFile("public.json", "public")

	files, err := expandAndReadFiles(t.Context(), repo.Dir, repo.Dir, []string{"*.json"})
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"public.json": "public"}, files)
}

func TestExpandAndReadFilesFolderBecameFile(t *testing.T) {
	repo := clitest.NewGitRepo(t)
	repo.CommitFile("old/app.go", "app", "add app")
	repo.CommitFile("old/pkg/app.go", "app", "add pkg")
	require.NoError(t, os.RemoveAll(filepath.Join(repo.Dir, "old")))
	repo.WriteFile("old", "file")
	repo.WriteFile("new.go", "new")

	files, err := expandAndReadFiles(t.Context(), repo.Dir, repo.Dir, []string{"./..."})
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"new.go": "new"}, files)
}

func TestExpandAndReadFilesColon(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("colon in filename")
	}
	repo := clitest.NewGitRepo(t)
	repo.WriteFile(".gitignore", "*.go\n")
	repo.WriteFile(":private.go", "private")
	files, err := expandAndReadFiles(t.Context(), repo.Dir, repo.Dir, []string{"."})
	require.NoError(t, err)
	assert.Empty(t, files)
}

func TestExpandAndReadFilesLinks(t *testing.T) {
	repo := clitest.NewGitRepo(t)
	repo.CommitFile("old/app.go", "app", "add app")
	repo.WriteFile(".gitignore", "private/\n")
	repo.WriteFile("private/app.go", "secret")
	repo.WriteFile("src/app.go", "app")
	require.NoError(t, os.RemoveAll(filepath.Join(repo.Dir, "old")))
	if err := os.Symlink("src", filepath.Join(repo.Dir, "alias")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	require.NoError(t, os.Symlink("private", filepath.Join(repo.Dir, "old")))
	require.NoError(t, os.Symlink(filepath.Join("private", "app.go"), filepath.Join(repo.Dir, "link.go")))
	for _, pattern := range []string{".", "./...", "alias", "link.go"} {
		files, err := expandAndReadFiles(t.Context(), repo.Dir, repo.Dir, []string{pattern})
		require.NoError(t, err)
		switch pattern {
		case "alias":
			assert.Equal(t, map[string]string{filepath.Join("alias", "app.go"): "app"}, files)
		case "link.go":
			assert.Equal(t, map[string]string{"link.go": "secret"}, files)
		default:
			assert.Equal(t, map[string]string{filepath.Join("src", "app.go"): "app"}, files)
		}
	}
}

func TestExpandAndReadFilesGlobbedLinks(t *testing.T) {
	repo := clitest.NewGitRepo(t)
	repo.WriteFile(".gitignore", "private/\n")
	repo.WriteFile("private/app.go", "secret")
	repo.WriteFile("app.go", "app")
	if err := os.Symlink(filepath.Join("private", "app.go"), filepath.Join(repo.Dir, "link.go")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	require.NoError(t, os.Symlink("private", filepath.Join(repo.Dir, "alias")))
	repo.Run("init", "private")
	files, err := expandAndReadFiles(t.Context(), repo.Dir, repo.Dir, []string{"*.go", "al*", "al*/*.go"})
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"app.go": "app"}, files)
}

func TestExpandAndReadFilesDirectoryCase(t *testing.T) {
	repo := clitest.NewGitRepo(t)
	repo.CommitFile("src/app.go", "app", "add app")
	want := map[string]string{filepath.Join("SRC", "app.go"): "app"}
	if _, err := os.Stat(filepath.Join(repo.Dir, "SRC")); os.IsNotExist(err) {
		repo.WriteFile("SRC/other.go", "other")
		want = map[string]string{filepath.Join("SRC", "other.go"): "other"}
	} else {
		require.NoError(t, err)
	}
	files, err := expandAndReadFiles(t.Context(), repo.Dir, repo.Dir, []string{"SRC"})
	require.NoError(t, err)
	assert.Equal(t, want, files)
}

func TestExpandAndReadFilesExcludedPermissions(t *testing.T) {
	dir := clitest.WriteTestFiles(t, map[string]string{"app.go": "app", "vendor/lib.go": "lib"})
	locked := filepath.Join(dir, "vendor")
	require.NoError(t, os.Chmod(locked, 0))
	t.Cleanup(func() { require.NoError(t, os.Chmod(locked, 0o700)) })
	files, err := expandAndReadFiles(t.Context(), dir, dir, []string{"./..."})
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"app.go": "app"}, files)
}

func TestExpandAndReadFilesPlainLinks(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "data")
	require.NoError(t, os.WriteFile(target, []byte("secret"), 0o600))
	if err := os.Symlink(target, filepath.Join(dir, "link.go")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	files, err := expandAndReadFiles(t.Context(), dir, dir, []string{"./..."})
	require.NoError(t, err)
	assert.Empty(t, files)
}

func TestExpandAndReadFilesUnrelatedPaths(t *testing.T) {
	repo := clitest.NewGitRepo(t)
	repo.CommitFile("locked/app.go", "locked", "add locked")
	repo.WriteFile("svc/app.go", "app")
	repo.Run("init", "broken")
	repo.WriteFile("broken/.git/config", "[")
	plain := clitest.WriteTestFiles(t, map[string]string{"svc/app.go": "app", "locked/app.go": "locked"})
	for _, dir := range []string{repo.Dir, plain} {
		locked := filepath.Join(dir, "locked")
		require.NoError(t, os.Chmod(locked, 0))
		t.Cleanup(func() { require.NoError(t, os.Chmod(locked, 0o700)) })
		for _, pattern := range []string{"svc", "s*"} {
			files, err := expandAndReadFiles(t.Context(), dir, dir, []string{pattern})
			require.NoError(t, err, pattern)
			assert.Equal(t, map[string]string{filepath.Join("svc", "app.go"): "app"}, files, pattern)
		}
	}
}

func TestExpandAndReadFilesInaccessibleLiteral(t *testing.T) {
	const path = "pages/[id]/index.tsx"
	dir := clitest.WriteTestFiles(t, map[string]string{path: "literal", "pages/i/index.tsx": "other"})
	locked := filepath.Join(dir, "pages/[id]")
	require.NoError(t, os.Chmod(locked, 0))
	t.Cleanup(func() { require.NoError(t, os.Chmod(locked, 0o700)) })
	if _, err := os.Stat(filepath.Join(dir, path)); err == nil {
		t.Skip("directory permissions don't prevent access")
	}

	_, err := expandAndReadFiles(t.Context(), dir, dir, []string{path})
	require.ErrorIs(t, err, os.ErrPermission)
}

func TestExpandAndReadFiles(t *testing.T) {
	tmpDir := clitest.WriteTestFiles(t, map[string]string{
		"pages/[id]/index.tsx": "literal",
		"pages/i/index.tsx":    "other",
		"pages/d/index.tsx":    "third",
		"main.go":              "package main\n",
		"util.go":              "package main\n// util\n",
		"sub/helper.go":        "package sub\n",
		"sub/helper_test.go":   "package sub\n// test\n",
		"data.json":            `{"key": "value"}`,
		"README.md":            "# README\n",
		".hidden/secret.go":    "package hidden\n",
	})

	tests := []struct {
		name     string
		patterns []string
		wantKeys []string
		wantErr  bool
	}{
		{
			name:     "literal bracketed path",
			patterns: []string{"pages/[id]/index.tsx"},
			wantKeys: []string{"pages/[id]/index.tsx"},
		},
		{
			name:     "shell expanded pages",
			patterns: []string{"pages/[id]/index.tsx", "pages/i/index.tsx"},
			wantKeys: []string{"pages/[id]/index.tsx", "pages/i/index.tsx"},
		},
		{
			name:     "quoted pages glob",
			patterns: []string{"pages/*/index.tsx"},
			wantKeys: []string{"pages/[id]/index.tsx", "pages/i/index.tsx", "pages/d/index.tsx"},
		},
		{
			name:     "single file",
			patterns: []string{"main.go"},
			wantKeys: []string{"main.go"},
		},
		{
			name:     "glob pattern",
			patterns: []string{"*.go"},
			wantKeys: []string{"main.go", "util.go"},
		},
		{
			name:     "subdirectory file",
			patterns: []string{"sub/helper.go"},
			wantKeys: []string{"sub/helper.go"},
		},
		{
			name:     "subdirectory glob",
			patterns: []string{"sub/*.go"},
			wantKeys: []string{"sub/helper.go", "sub/helper_test.go"},
		},
		{
			name:     "multiple patterns",
			patterns: []string{"main.go", "sub/helper.go"},
			wantKeys: []string{"main.go", "sub/helper.go"},
		},
		{
			name:     "non-source file",
			patterns: []string{"data.json"},
			wantKeys: []string{"data.json"},
		},
		{
			name:     "directory as pattern",
			patterns: []string{"sub"},
			wantKeys: []string{"sub/helper.go", "sub/helper_test.go"},
		},
		{
			name:     "no match",
			patterns: []string{"nonexistent.go"},
			wantErr:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			files, err := expandAndReadFiles(t.Context(), tmpDir, tmpDir, tt.patterns)
			if tt.wantErr {
				require.Error(t, err, "expected error, got nil")
				return
			}
			require.NoError(t, err)

			assertFilesExist(t, files, tt.wantKeys)
		})
	}
}

func TestExpandAndReadFilesDanglingBracketedLink(t *testing.T) {
	dir := clitest.WriteTestFiles(t, map[string]string{"i.go": "other"})
	if err := os.Symlink("missing.go", filepath.Join(dir, "[id].go")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	files, err := expandAndReadFiles(t.Context(), dir, dir, []string{"[id].go"})
	require.ErrorIs(t, err, os.ErrNotExist)
	assert.Empty(t, files)
}

func TestExpandAndReadFilesGlobInBracketedDir(t *testing.T) {
	dir := clitest.WriteTestFiles(t, map[string]string{
		"[id]/index.tsx": "literal",
		"i/index.tsx":    "other",
	})
	root := filepath.Join(dir, "[id]")
	files, err := expandAndReadFiles(t.Context(), root, root, []string{"*.tsx"})
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"index.tsx": "literal"}, files)
}

func TestExpandAndReadFilesGlobInEscapedDir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows uses backslashes as separators")
	}
	dir := clitest.WriteTestFiles(t, map[string]string{"my dir/main.go": "source"})
	files, err := expandAndReadFiles(t.Context(), dir, dir, []string{`my\ dir/*.go`})
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"my dir/main.go": "source"}, files)
}

func TestExpandAndReadFilesGlobInLiteralDir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows forbids these directory names")
	}
	for name, workDir := range map[string]string{
		"question":  "a?c",
		"star":      "a*c",
		"backslash": "a\\bc",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := clitest.WriteTestFiles(t, map[string]string{
				workDir + "/main.go": "literal",
				"abc/other.go":       "other",
			})
			root := filepath.Join(dir, workDir)
			files, err := expandAndReadFiles(t.Context(), root, root, []string{"*.go"})
			require.NoError(t, err)
			assert.Equal(t, map[string]string{"main.go": "literal"}, files)
		})
	}
}

func TestExpandAndReadFilesHiddenRoot(t *testing.T) {
	dir := clitest.WriteTestFiles(t, map[string]string{
		".dotfiles/main.go":           "package main",
		".dotfiles/.hidden/secret.go": "package hidden",
	})
	root := filepath.Join(dir, ".dotfiles")
	files, err := expandAndReadFiles(t.Context(), root, root, []string{"./..."})
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"main.go": "package main"}, files)
}

func TestExpandAndReadFilesJavaScriptModules(t *testing.T) {
	tmpDir := clitest.WriteTestFiles(t, map[string]string{
		"lib/index.mjs": "export default 1",
		"lib/index.cjs": "module.exports = 1",
	})
	for _, pattern := range []string{"lib", "./..."} {
		files, err := expandAndReadFiles(t.Context(), tmpDir, tmpDir, []string{pattern})
		require.NoError(t, err)
		assertFilesExist(t, files, []string{"lib/index.mjs", "lib/index.cjs"})
	}
}

func TestExpandAndReadFilesRecursive(t *testing.T) {
	tmpDir := clitest.WriteTestFiles(t, map[string]string{
		"main.go":           "package main",
		"cmd/app/app.go":    "package app",
		"internal/util.go":  "package internal",
		"vendor/dep/dep.go": "package dep", // Should be skipped
		".git/config":       "[core]",      // Should be skipped
	})

	result, err := expandAndReadFiles(t.Context(), tmpDir, tmpDir, []string{"./..."})
	require.NoError(t, err, "expandAndReadFiles error")

	// Should include main.go, cmd/app/app.go, internal/util.go
	// Should NOT include vendor/dep/dep.go or .git/config
	assertFilesExist(t, result, []string{"main.go", "cmd/app/app.go", "internal/util.go"})

	noWant := []string{"vendor/dep/dep.go", ".git/config"}
	for _, nw := range noWant {
		nativeNW := filepath.FromSlash(nw)
		_, exists := result[nativeNW]
		assert.False(t, exists, "should not include %q", nativeNW)
	}
}

func TestExpandAndReadFiles_ShellExpanded(t *testing.T) {
	// Simulate shell-expanded globs: the shell expands *.go in a subdirectory
	// into individual relative file paths like "helper.go", "helper_test.go".
	// workDir is the subdirectory where the shell ran; repoRoot is the repo root.
	tmpDir := clitest.WriteTestFiles(t, map[string]string{
		"main.go":            "package main\n",
		"sub/helper.go":      "package sub\n",
		"sub/helper_test.go": "package sub\n// test\n",
	})

	repoRoot := tmpDir
	workDir := filepath.Join(tmpDir, "sub")

	// Shell in sub/ expands *.go → ["helper.go", "helper_test.go"]
	files, err := expandAndReadFiles(t.Context(), workDir, repoRoot, []string{"helper.go", "helper_test.go"})
	require.NoError(t, err)

	// Keys should be relative to repoRoot
	assertFilesExist(t, files, []string{"sub/helper.go", "sub/helper_test.go"})
}

func TestExpandAndReadFiles_RecursiveFromSubdir(t *testing.T) {
	// ./... should walk from repoRoot and return all source files,
	// even when workDir is a subdirectory.
	tmpDir := clitest.WriteTestFiles(t, map[string]string{
		"main.go":       "package main\n",
		"sub/helper.go": "package sub\n",
	})

	repoRoot := tmpDir
	workDir := filepath.Join(tmpDir, "sub")

	files, err := expandAndReadFiles(t.Context(), workDir, repoRoot, []string{"./..."})
	require.NoError(t, err)

	// Should find files across the entire repo, not just the subdirectory
	assertFilesExist(t, files, []string{"main.go", "sub/helper.go"})
}

func TestIsSourceFile(t *testing.T) {
	tests := []struct {
		path string
		want bool
	}{
		{"main.go", true},
		{"script.py", true},
		{"app.js", true},
		{"app.ts", true},
		{"app.tsx", true},
		{"lib.rs", true},
		{"config.yaml", true},
		{"config.yml", true},
		{"data.json", true},
		{"readme.md", true},
		{"binary.exe", false},
		{"image.png", false},
		{"archive.tar.gz", false},
		{".gitignore", false},
		{"Makefile", false},
	}

	for _, tt := range tests {
		t.Run(tt.path, func(t *testing.T) {
			got := isSourceFile(tt.path)
			assert.Equal(t, tt.want, got, "isSourceFile(%q)", tt.path)
		})
	}
}

func TestBuildFixPrompt(t *testing.T) {
	analysisType := &analyze.AnalysisType{
		Name:        "refactor",
		Description: "Suggest refactoring opportunities",
	}
	analysisOutput := `## CODE SMELLS
- Long function in main.go:50
- Duplicated logic in utils.go

## REFACTORING SUGGESTIONS
- Extract method for repeated code`

	prompt := buildFixPromptWithMetadata(analysisType, analysisOutput, config.FixCommitMetadata{})

	clitest.AssertContains(t, prompt, "refactor", "prompt should include analysis type name")
	clitest.AssertContains(t, prompt, "CODE SMELLS", "prompt should include analysis output")
	clitest.AssertContains(t, prompt, "Long function in main.go", "prompt should include specific findings")
	clitest.AssertContains(t, prompt, "apply the suggested changes", "prompt should include fix instructions")
	clitest.AssertContains(t, prompt, "compiles", "prompt should mention verification steps")
	clitest.AssertContains(t, prompt, "tests", "prompt should mention verification steps")
	clitest.AssertContains(t, prompt, "inspect the relevant repository history", "prompt should include restoration guidance")
	clitest.AssertContains(t, prompt, "schema object names", "prompt should preserve established identities")
}

func TestBuildFixPromptWithCommitMetadata(t *testing.T) {
	analysisType := &analyze.AnalysisType{
		Name:        "refactor",
		Description: "Suggest refactoring opportunities",
	}
	metadata := config.FixCommitMetadata{
		Author:    "Fix Author <fix-author@example.com>",
		CoAuthors: []string{"Reviewer One <one@example.com>"},
	}

	prompt := buildFixPromptWithMetadata(analysisType, "Found bug", metadata)

	clitest.AssertContains(t, prompt, "## Commit Metadata", "prompt should include commit metadata section")
	clitest.AssertContains(t, prompt, "Use this commit author: `Fix Author <fix-author@example.com>`", "prompt should include author instruction")
	clitest.AssertContains(t, prompt, "Co-authored-by: Reviewer One <one@example.com>", "prompt should include co-author trailer")
}

func TestBuildFixPromptOmitsEmptyCommitMetadata(t *testing.T) {
	analysisType := &analyze.AnalysisType{
		Name:        "refactor",
		Description: "Suggest refactoring opportunities",
	}

	prompt := buildFixPromptWithMetadata(analysisType, "Found bug", config.FixCommitMetadata{})

	assert.NotContains(t, prompt, "## Commit Metadata")
}

func TestWaitForAnalysisJob_Timeout(t *testing.T) {
	// Test that context timeout is respected
	// JobIDStart: 43 means the initial job ID (without enqueue) is 42.
	// DoneAfterPolls: 999 ensures it stays "queued" long enough for timeout.
	ts, _ := clitest.NewMockServer(t, clitest.MockServerOpts{
		JobIDStart:     43,
		DoneAfterPolls: 999,
	})
	// PatchServerAddr not strictly needed as we pass ts.URL to waitForAnalysisJob,
	// but good practice if waitForAnalysisJob used the global.
	// Here waitForAnalysisJob takes the url arg.

	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond) //nolint:kennlint // deadlinetest: the deadline is the expected result; the job stays queued, so only the context ends the poll
	defer cancel()

	_, err := waitForAnalysisJob(ctx, clitest.MustParseEndpoint(t, ts.URL), 42, nil)
	require.Error(t, err, "expected timeout error")
	require.ErrorContains(t, err, "context deadline exceeded", "expected context deadline error")
}

func mockCloseServer(t *testing.T, expectedID int64, statusCode int) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/review/close", r.URL.Path, "unexpected path")
		assert.Equal(t, http.MethodPost, r.Method, "unexpected method")

		var req map[string]any
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&req), "failed to decode body")
		gotJobID := int64(req["job_id"].(float64))
		gotClosed := req["closed"].(bool)

		assert.Equal(t, expectedID, gotJobID, "job_id")
		assert.True(t, gotClosed, "closed should be true")

		w.WriteHeader(statusCode)
	}))
}

func TestMarkJobClosed(t *testing.T) {
	tests := []struct {
		name       string
		statusCode int
		wantErr    bool
	}{
		{"success", http.StatusOK, false},
		{"server error", http.StatusInternalServerError, true},
		{"not found", http.StatusNotFound, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ts := mockCloseServer(t, 123, tt.statusCode)
			defer ts.Close()
			clitest.PatchServerAddr(t, ts.URL)

			err := markJobClosed(t.Context(), ts.URL, 123)

			if tt.wantErr {
				require.Error(t, err, "expected error, got nil")
				return
			}

			require.NoError(t, err)
		})
	}
}

func TestRunFixAgent(t *testing.T) {
	env := clitest.SetupConfigEnv(t, `fix_agent = "test"`, "")
	cmd, output := clitest.NewTestCmd(t)

	_, err := runFixAgent(cmd, env.RepoDir, "", "", "fast", "Fix the issues", false, true)
	require.NoError(t, err, "runFixAgent failed: %v")

	assert.Contains(t, output.String(), "Running fix agent (test) to apply changes...")
	require.NotZero(t, output.Len(), "expected output from test agent")
}

func TestBuildCommitPrompt(t *testing.T) {
	analysisType := &analyze.AnalysisType{
		Name:        "duplication",
		Description: "Find code duplication",
	}

	prompt := buildCommitPromptWithMetadata(analysisType, config.FixCommitMetadata{}, "")

	// Should mention the analysis type
	assert.Contains(t, prompt, "duplication", "prompt should reference the analysis type")

	// Should have instructions for committing
	assert.Contains(t, prompt, "git commit", "prompt should mention git commit")

	// Should ask for a descriptive message
	assert.Contains(t, prompt, "descriptive", "prompt should request a descriptive message")
}

func TestBuildCommitPromptWithCommitMetadata(t *testing.T) {
	analysisType := &analyze.AnalysisType{
		Name:        "duplication",
		Description: "Find code duplication",
	}
	metadata := config.FixCommitMetadata{
		Author:    "Fix Author <fix-author@example.com>",
		CoAuthors: []string{"Reviewer One <one@example.com>"},
	}

	prompt := buildCommitPromptWithMetadata(analysisType, metadata, "")

	assert.Contains(t, prompt, "## Commit Metadata")
	assert.Contains(t, prompt, "Use this commit author: `Fix Author <fix-author@example.com>`")
	assert.Contains(t, prompt, "Co-authored-by: Reviewer One <one@example.com>")
}

func TestListAnalysisTypes(t *testing.T) {
	outputStr := clitest.RunForStdout(t, AnalyzeCmd(), "--list")

	clitest.AssertContains(t, outputStr, "Available analysis types", "output should contain header")

	// Should list all types
	expectedTypes := []string{
		"test-fixtures",
		"duplication",
		"refactor",
		"complexity",
		"api-design",
		"dead-code",
		"architecture",
		"security",
	}

	for _, typ := range expectedTypes {
		clitest.AssertContains(t, outputStr, typ, "output should contain analysis type")
	}
}

func TestShowAnalysisPrompt(t *testing.T) {
	outputStr := clitest.RunForStdout(t, AnalyzeCmd(), "--show-prompt", "test-fixtures")

	assert.Contains(t, outputStr, "# test-fixtures", "output should contain type name header")
	assert.Contains(t, outputStr, "Description:", "output should contain description")
	assert.Contains(t, outputStr, "## Prompt Template", "output should contain prompt template section")

	// Verify there's substantial content after the template header
	// (the prompt templates are all multi-line with instructions)
	_, after, ok := strings.Cut(outputStr, "## Prompt Template")
	assert.True(t, ok, "should have prompt template section")
	if ok {
		afterHeader := after
		assert.GreaterOrEqual(t, len(strings.TrimSpace(afterHeader)), 50, "prompt template section should have substantial content")
	}
}

func TestShowAnalysisPromptUnknown(t *testing.T) {
	cmd, _ := clitest.NewTestCmd(t)

	err := showAnalysisPrompt(cmd, "unknown-type")
	require.Error(t, err, "expected error for unknown type")
	assert.Contains(t, err.Error(), "unknown analysis type", "error should mention 'unknown analysis type'")
}

func TestShowPromptRequiresType(t *testing.T) {
	cmd := AnalyzeCmd()
	cmd.SetArgs([]string{"--show-prompt"})
	err := cmd.Execute()
	require.Error(t, err, "expected error when --show-prompt used without type")
	assert.Contains(t, err.Error(), "requires an analysis type", "error should mention 'requires an analysis type'")
}

func perFileJobs(t *testing.T, first, second storage.JobStatus) http.HandlerFunc {
	t.Helper()
	var polled [2]atomic.Bool
	t.Cleanup(func() {
		for i := range polled {
			assert.True(t, polled[i].Load(), "job %d was never polled", i+1)
		}
	})
	return func(w http.ResponseWriter, r *http.Request) {
		var job storage.ReviewJob
		switch r.URL.Query().Get("id") {
		case "1":
			job.ID, job.Status = 1, first
		case "2":
			job.ID, job.Status = 2, second
		default:
			http.Error(w, "unexpected job ID", http.StatusBadRequest)
			return
		}
		polled[job.ID-1].Store(true)
		clitest.WriteJobs(w, []storage.ReviewJob{job})
	}
}

func TestPerFileAnalysisWait(t *testing.T) {
	for _, tc := range []struct {
		first   storage.JobStatus
		quiet   bool
		wantErr string
	}{
		{storage.JobStatusFailed, false, "job 1: prompt failed"},
		{storage.JobStatusCanceled, true, "job 1: prompt was canceled"},
	} {
		t.Run(string(tc.first), func(t *testing.T) {
			ts, _ := clitest.NewMockServer(t, clitest.MockServerOpts{
				OnJobs: perFileJobs(t, tc.first, storage.JobStatusDone),
			})
			clitest.PatchServerAddr(t, ts.URL)
			cmd, output := clitest.NewTestCmd(t)
			files := map[string]string{"a.go": "package a", "b.go": "package b"}
			opts := analyzeOptions{wait: true, quiet: tc.quiet}
			err := runPerFileAnalysis(t.Context(), cmd, clitest.MustParseEndpoint(t, ts.URL), t.TempDir(), analyze.GetType("refactor"), files, opts, config.DefaultMaxPromptSize)

			require.ErrorContains(t, err, tc.wantErr)
			assert.NotContains(t, err.Error(), "job 2")
			if tc.quiet {
				assert.NotContains(t, output.String(), "Warning:")
			} else {
				assert.Contains(t, output.String(), "Result (by test)")
			}
		})
	}
}

func TestAnalysisResultStdout(t *testing.T) {
	repo, _ := clitest.SetupTestEnvironment(t)
	repo.CommitFile("a.go", "package a", "initial")
	ts, _ := clitest.NewMockServer(t, clitest.MockServerOpts{ReviewOutput: "analysis answer"})
	cmd, _ := clitest.NewTestCmd(t)
	cmd.SetOut(nil)
	out, progress := clitest.CaptureStdoutStderr(t, func() {
		require.NoError(t, runAnalyzeAndFix(cmd, clitest.MustParseEndpoint(t, ts.URL), repo.Dir, 1, analyze.GetType("refactor"), analyzeOptions{fixAgent: "test"}))
	})
	assert.Contains(t, out, "analysis answer")
	assert.Contains(t, progress, "Waiting for analysis")
}

func TestPerFileAnalysisFix(t *testing.T) {
	ts, _ := clitest.NewMockServer(t, clitest.MockServerOpts{
		OnJobs: perFileJobs(t, storage.JobStatusFailed, storage.JobStatusCanceled),
	})
	clitest.PatchServerAddr(t, ts.URL)
	cmd, output := clitest.NewTestCmd(t)
	files := map[string]string{"a.go": "package a", "b.go": "package b"}
	err := runPerFileAnalysis(t.Context(), cmd, clitest.MustParseEndpoint(t, ts.URL), t.TempDir(), analyze.GetType("refactor"), files, analyzeOptions{fix: true}, config.DefaultMaxPromptSize)

	require.ErrorContains(t, err, "job 1 (a.go): analysis failed")
	require.ErrorContains(t, err, "job 2 (b.go): analysis failed")
	assert.Contains(t, output.String(), "Warning: fix for job 1 failed")
}

func TestPerFileAnalysis(t *testing.T) {
	ts, state := clitest.NewMockServer(t, clitest.MockServerOpts{})

	tmpDir := clitest.WriteTestFiles(t, map[string]string{
		"a.go": "package a\n",
		"b.go": "package b\n",
		"c.go": "package c\n",
	})

	files, err := expandAndReadFiles(t.Context(), tmpDir, tmpDir, []string{"*.go"})
	require.NoError(t, err, "expandAndReadFiles")

	cmd, output := clitest.NewTestCmd(t)

	analysisType := analyze.GetType("refactor")
	err = runPerFileAnalysis(t.Context(), cmd, clitest.MustParseEndpoint(t, ts.URL), tmpDir, analysisType, files, analyzeOptions{quiet: false}, config.DefaultMaxPromptSize)
	require.NoError(t, err, "runPerFileAnalysis")

	// Should have created 3 jobs (one per file)
	assert.Equal(t, int32(3), atomic.LoadInt32(&state.EnqueueCount), "expected 3 jobs")

	// Output should mention all job IDs
	outputStr := output.String()
	assert.Contains(t, outputStr, "Created 3 jobs", "output should mention 3 jobs created")
}

func TestEnqueueAnalysisJob(t *testing.T) {
	for _, fix := range []bool{false, true} {
		t.Run(fmt.Sprintf("fix=%t", fix), func(t *testing.T) {
			ts, _ := clitest.NewMockServer(t, clitest.MockServerOpts{
				JobIDStart: 42,
				OnEnqueue: func(w http.ResponseWriter, r *http.Request) {
					var req daemonapi.EnqueueRequest
					_ = json.NewDecoder(r.Body).Decode(&req)
					assert.False(t, req.Agentic, "analysis must not request edit access")
					assert.NotEmpty(t, req.CustomPrompt, "custom_prompt should be set")

					w.WriteHeader(http.StatusCreated)
					_ = json.NewEncoder(w).Encode(storage.ReviewJob{
						ID:     42,
						Agent:  "test",
						Status: storage.JobStatusQueued,
					})
				},
			})

			job, err := enqueueAnalysisJob(t.Context(), clitest.MustParseEndpoint(t, ts.URL), "/repo", "test prompt", "", "test-fixtures", nil, analyzeOptions{agentName: "test", fix: fix})
			require.NoError(t, err, "enqueueAnalysisJob")

			assert.Equal(t, int64(42), job.ID, "job.ID")
		})
	}

	for _, code := range []int{http.StatusUnauthorized, http.StatusServiceUnavailable} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			ts, _ := clitest.NewMockServer(t, clitest.MockServerOpts{
				OnEnqueue: func(w http.ResponseWriter, r *http.Request) {
					http.Error(w, "enqueue rejected", code)
				},
			})
			_, err := enqueueAnalysisJob(t.Context(), clitest.MustParseEndpoint(t, ts.URL), "/repo", "prompt", "", "refactor", nil, analyzeOptions{})
			if code == http.StatusUnauthorized {
				require.ErrorIs(t, err, daemonapi.ErrDaemonAccessDenied)
				return
			}
			var status *daemonapi.StatusError
			require.ErrorAs(t, err, &status)
			assert.Equal(t, code, status.Code)
		})
	}
}

func TestEnqueueAnalysisJobRecordsMetadata(t *testing.T) {
	var got daemonapi.EnqueueRequest
	ts, _ := clitest.NewMockServer(t, clitest.MockServerOpts{
		OnEnqueue: func(w http.ResponseWriter, r *http.Request) {
			assert.NoError(t, json.NewDecoder(r.Body).Decode(&got))
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(storage.ReviewJob{ID: 42, Agent: "test", Status: storage.JobStatusQueued})
		},
	})

	_, err := enqueueAnalysisJob(
		t.Context(), clitest.MustParseEndpoint(t, ts.URL), "/repo", "prompt", "", "refactor",
		[]string{filepath.Join("pkg", "b.go"), filepath.Join("pkg", "a.go")},
		analyzeOptions{analysisCommitSHA: "head-sha"},
	)
	require.NoError(t, err)
	assert.Equal(t, "refactor", got.AnalysisType)
	assert.Equal(t, []string{"pkg/a.go", "pkg/b.go"}, got.AnalysisFiles)
	assert.Equal(t, "head-sha", got.AnalysisCommitSHA)

	repo := clitest.NewGitRepo(t)
	sha := repo.CommitFile("a.go", "package a\n", "add a")
	assert.Equal(t, sha, analysisCommitSHAForFiles(t.Context(), repo.Dir, map[string]string{
		"a.go": "package a\n",
	}))
	require.NoError(t, os.WriteFile(filepath.Join(repo.Dir, "a.go"), []byte("dirty\n"), 0o644))
	assert.Empty(t, analysisCommitSHAForFiles(t.Context(), repo.Dir, map[string]string{
		"a.go": "dirty\n",
	}))
	assert.Empty(t, analysisCommitSHAForFiles(t.Context(), repo.Dir, map[string]string{
		"untracked.go": "package untracked\n",
	}))
}

func TestRunAnalysisFromSymlinkedSubdir(t *testing.T) {
	repo := clitest.NewGitRepo(t)
	sha := repo.CommitFile("src/app.go", "package app\n", "add app")
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(filepath.Join(repo.Dir, "src"), link); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	t.Chdir(link)

	var got daemonapi.EnqueueRequest
	clitest.NewMockDaemon(t, clitest.MockDaemonHooks{
		OnEnqueue: func(w http.ResponseWriter, r *http.Request, _ *clitest.MockDaemonState) bool {
			if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
				http.Error(w, "invalid request", http.StatusBadRequest)
				return true
			}
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(storage.ReviewJob{ID: 42, Agent: "test", Status: storage.JobStatusQueued})
			return true
		},
	})
	cmd, _ := clitest.NewTestCmd(t)
	cmd.SetContext(t.Context())
	require.NoError(t, runAnalysis(cmd, "refactor", []string{"app.go"}, analyzeOptions{quiet: true}))
	assert.Equal(t, []string{"src/app.go"}, got.AnalysisFiles)
	assert.Equal(t, sha, got.AnalysisCommitSHA)
}

func TestAnalysisAttributionModes(t *testing.T) {
	capture := func(t *testing.T, run func(daemonapi.DaemonEndpoint) error) []daemonapi.EnqueueRequest {
		t.Helper()
		requests := make([]daemonapi.EnqueueRequest, 0, 2)
		ts, _ := clitest.NewMockServer(t, clitest.MockServerOpts{
			OnEnqueue: func(w http.ResponseWriter, r *http.Request) {
				var req daemonapi.EnqueueRequest
				if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&req)) {
					http.Error(w, "invalid request", http.StatusBadRequest)
					return
				}
				assert.False(t, req.Agentic, "analysis must not request edit access")
				requests = append(requests, req)
				w.WriteHeader(http.StatusCreated)
				_ = json.NewEncoder(w).Encode(storage.ReviewJob{ID: int64(len(requests)), Agent: "test", Status: storage.JobStatusQueued})
			},
		})
		require.NoError(t, run(clitest.MustParseEndpoint(t, ts.URL)))
		return requests
	}

	t.Run("single embedded", func(t *testing.T) {
		repo := clitest.NewGitRepo(t)
		sha := repo.CommitFile("a.go", "package a\n", "add a")
		requests := capture(t, func(ep daemonapi.DaemonEndpoint) error {
			cmd, _ := clitest.NewTestCmd(t)
			return runSingleAnalysis(t.Context(), cmd, ep, repo.Dir, analyze.GetType("refactor"), map[string]string{"a.go": "package a\n"}, analyzeOptions{quiet: true}, config.DefaultMaxPromptSize)
		})
		require.Len(t, requests, 1)
		assert.Equal(t, []string{"a.go"}, requests[0].AnalysisFiles)
		assert.Equal(t, sha, requests[0].AnalysisCommitSHA)
	})

	t.Run("per-file embedded", func(t *testing.T) {
		repo := clitest.NewGitRepo(t)
		repo.CommitFile("a.go", "package a\n", "add a")
		repo.CommitFile("b.go", "package b\n", "add b")
		sha := repo.HeadSHA()
		requests := capture(t, func(ep daemonapi.DaemonEndpoint) error {
			cmd, _ := clitest.NewTestCmd(t)
			return runPerFileAnalysis(t.Context(), cmd, ep, repo.Dir, analyze.GetType("refactor"), map[string]string{
				"a.go": "package a\n",
				"b.go": "package b\n",
			}, analyzeOptions{quiet: true}, config.DefaultMaxPromptSize)
		})
		require.Len(t, requests, 2)
		for _, req := range requests {
			assert.Equal(t, sha, req.AnalysisCommitSHA)
		}
	})

	t.Run("large branch prompts", func(t *testing.T) {
		repo := setupBranchTestRepo(t)
		sha := repo.HeadSHA()
		repo.Checkout("main")

		cmd, _ := clitest.NewTestCmd(t)
		opts := analyzeOptions{branch: "feature", baseBranch: "main", quiet: true}
		files, revision, _, err := getBranchFiles(t.Context(), cmd, repo.Dir, opts)
		require.NoError(t, err)
		opts.analysisCommitSHA = revision
		for _, perFile := range []bool{false, true} {
			run := runSingleAnalysis
			if perFile {
				run = runPerFileAnalysis
			}
			requests := capture(t, func(ep daemonapi.DaemonEndpoint) error {
				return run(t.Context(), cmd, ep, repo.Dir, analyze.GetType("refactor"), files, opts, 128)
			})
			require.Len(t, requests, 1)
			req := requests[0]
			assert.Equal(t, "feature", req.Branch)
			assert.Equal(t, sha, req.AnalysisCommitSHA)
			assert.NotContains(t, req.CustomPrompt, repo.Dir)
			assert.Equal(t, []string{"new.go"}, req.AnalysisFiles)
			assert.Contains(t, req.CustomPrompt, files["new.go"])
		}
	})

	t.Run("dirty and path-only inputs leave SHA empty", func(t *testing.T) {
		repo := clitest.NewGitRepo(t)
		sha := repo.CommitFile("a.go", "package a\n", "add a")
		require.NoError(t, os.WriteFile(filepath.Join(repo.Dir, "a.go"), []byte("dirty\n"), 0o644))
		for _, tc := range []struct {
			name  string
			files map[string]string
			max   int
		}{
			{name: "dirty", files: map[string]string{"a.go": "dirty\n"}, max: config.DefaultMaxPromptSize},
			{name: "path-only", files: map[string]string{"a.go": strings.Repeat("x", 1024)}, max: 1},
		} {
			t.Run(tc.name, func(t *testing.T) {
				requests := capture(t, func(ep daemonapi.DaemonEndpoint) error {
					cmd, _ := clitest.NewTestCmd(t)
					return runSingleAnalysis(t.Context(), cmd, ep, repo.Dir, analyze.GetType("refactor"), tc.files, analyzeOptions{analysisCommitSHA: sha, quiet: true}, tc.max)
				})
				require.Len(t, requests, 1)
				assert.Empty(t, requests[0].AnalysisCommitSHA)
			})
		}
	})
}

func TestEnqueueSecurityAnalysisJobUsesSecurityReviewType(t *testing.T) {
	repo := clitest.NewGitRepo(t)
	repo.CommitFile("main.go", "package main", "initial")

	var gotReviewType string
	ts, _ := clitest.NewMockServer(t, clitest.MockServerOpts{
		OnEnqueue: func(w http.ResponseWriter, r *http.Request) {
			var req daemonapi.EnqueueRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			gotReviewType = req.ReviewType

			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(storage.ReviewJob{
				ID:     42,
				Agent:  "test",
				Status: storage.JobStatusQueued,
			})
		},
	})

	_, err := enqueueAnalysisJob(t.Context(), clitest.MustParseEndpoint(t, ts.URL), repo.Dir, "test prompt", "", "security", nil, analyzeOptions{agentName: "test"})
	require.NoError(t, err, "enqueueAnalysisJob")

	assert.Equal(t, "security", gotReviewType, "security analysis should resolve security workflow config")
}

func TestEnqueueAnalysisJobAppliesAnalyzeConfig(t *testing.T) {
	repo := clitest.NewGitRepo(t)
	repo.CommitFile("main.go", "package main", "initial")
	require.NoError(t, os.WriteFile(filepath.Join(repo.Dir, ".roborev.toml"), []byte(`
[analyze.refactor]
agent = "gemini"
model = "type-model"
reasoning = "low"
`), 0o644))

	var got daemonapi.EnqueueRequest
	ts, _ := clitest.NewMockServer(t, clitest.MockServerOpts{
		OnEnqueue: func(w http.ResponseWriter, r *http.Request) {
			if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&got)) {
				w.WriteHeader(http.StatusBadRequest)
				return
			}

			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(storage.ReviewJob{
				ID:     42,
				Agent:  "gemini",
				Status: storage.JobStatusQueued,
			})
		},
	})

	_, err := enqueueAnalysisJob(t.Context(), clitest.MustParseEndpoint(t, ts.URL), repo.Dir, "test prompt", "", "refactor", nil, analyzeOptions{})
	require.NoError(t, err)
	assert.Equal(t, "gemini", got.Agent)
	assert.Equal(t, "low", got.Reasoning)
	assert.Empty(t, got.Model)
}

func TestEnqueueAnalysisJobBranchName(t *testing.T) {
	// Create a real git repo so GetCurrentBranch returns a known value
	repo := clitest.NewGitRepo(t)
	repo.SetHeadBranch("test-current")
	repo.CommitFile("init.go", "package main", "initial")

	captureBranch := func(t *testing.T) (mock *httptest.Server, gotBranch *string) {
		t.Helper()
		var branch string
		ts, _ := clitest.NewMockServer(t, clitest.MockServerOpts{
			OnEnqueue: func(w http.ResponseWriter, r *http.Request) {
				var req daemonapi.EnqueueRequest
				_ = json.NewDecoder(r.Body).Decode(&req)
				branch = req.Branch
				w.WriteHeader(http.StatusCreated)
				_ = json.NewEncoder(w).Encode(storage.ReviewJob{ID: 1, Agent: "test", Status: storage.JobStatusQueued})
			},
		})
		return ts, &branch
	}

	t.Run("qualified branch command sends short name", func(t *testing.T) {
		var got daemonapi.EnqueueRequest
		md, _ := clitest.NewCLIUseDaemon(t, clitest.MockDaemonHooks{
			OnEnqueue: func(w http.ResponseWriter, r *http.Request, _ *clitest.MockDaemonState) bool {
				if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
					t.Errorf("decode enqueue request: %v", err)
					w.WriteHeader(http.StatusBadRequest)
					return true
				}
				w.WriteHeader(http.StatusCreated)
				clitest.WriteJSON(w, storage.ReviewJob{ID: 1, Agent: "test", Status: storage.JobStatusQueued})
				return true
			},
		}, nil)
		repo.CheckoutNewBranch("release")
		repo.CommitFile("release.go", "package main", "release")
		repo.CheckoutBranch("test-current")
		clitest.Chdir(t, repo.Dir)

		result := clitest.RunCLI(t, clitest.NewRoot(AnalyzeCmd()), "analyze", "refactor", "--branch=heads/release", "--base=test-current", "--server", md.Server.URL)
		require.NoError(t, result.Err)
		assert.Equal(t, "release", got.Branch)
	})

	t.Run("no branch flag uses current branch", func(t *testing.T) {
		ts, gotBranch := captureBranch(t)

		_, err := enqueueAnalysisJob(t.Context(), clitest.MustParseEndpoint(t, ts.URL), repo.Dir, "prompt", "", "refactor", nil, analyzeOptions{})
		require.NoError(t, err, "enqueueAnalysisJob")
		assert.Equal(t, "test-current", *gotBranch, "expected branch 'test-current'")
	})

	t.Run("branch=HEAD uses current branch", func(t *testing.T) {
		ts, gotBranch := captureBranch(t)

		_, err := enqueueAnalysisJob(t.Context(), clitest.MustParseEndpoint(t, ts.URL), repo.Dir, "prompt", "", "refactor", nil, analyzeOptions{branch: "HEAD"})
		require.NoError(t, err, "enqueueAnalysisJob")
		assert.Equal(t, "test-current", *gotBranch, "expected branch 'test-current'")
	})

	t.Run("full local ref uses short branch name", func(t *testing.T) {
		ts, gotBranch := captureBranch(t)
		_, err := enqueueAnalysisJob(t.Context(), clitest.MustParseEndpoint(t, ts.URL), repo.Dir, "prompt", "", "refactor", nil, analyzeOptions{branch: "refs/heads/topic/foo"})
		require.NoError(t, err)
		assert.Equal(t, "topic/foo", *gotBranch)
	})

	t.Run("named branch overrides current branch", func(t *testing.T) {
		ts, gotBranch := captureBranch(t)

		_, err := enqueueAnalysisJob(t.Context(), clitest.MustParseEndpoint(t, ts.URL), repo.Dir, "prompt", "", "refactor", nil, analyzeOptions{branch: "feature-xyz"})
		require.NoError(t, err, "enqueueAnalysisJob")
		assert.Equal(t, "feature-xyz", *gotBranch, "expected branch 'feature-xyz'")
	})
}

func setupBranchTestRepo(t *testing.T) *clitest.GitRepo {
	repo := clitest.NewGitRepo(t)
	repo.SetHeadBranch("main")
	repo.CommitFile("base.go", "package main", "base")

	repo.CheckoutNewBranch("feature")
	repo.CommitFile("new.go", "package main\nfunc New() {}", "add go file")
	repo.CommitFile("docs.md", "# Docs", "add docs")
	repo.CommitFile("config.yml", "key: val", "add config")
	return repo
}

func TestGetBranchFilesNonUTF8Path(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows cannot pass a non-UTF-8 path to git")
	}
	for _, ext := range []string{".go", ".md"} {
		t.Run(ext, func(t *testing.T) {
			repo := setupBranchTestRepo(t)
			blob := strings.TrimSpace(repo.Run("rev-parse", "HEAD:new.go"))
			repo.Run("update-index", "--add", "--cacheinfo", "100644", blob, "zz\xff"+ext)
			repo.Run("commit", "-m", "add non-UTF-8 name")
			cmd, _ := clitest.NewTestCmd(t)

			files, _, _, err := getBranchFiles(t.Context(), cmd, repo.Dir, analyzeOptions{branch: "HEAD", baseBranch: "main"})
			if ext == ".md" {
				require.NoError(t, err)
				assert.Len(t, files, 1)
				assert.Contains(t, files, "new.go")
				return
			}
			require.ErrorContains(t, err, "UTF-8")
			require.ErrorContains(t, err, `zz\xff`+ext)
			assert.Empty(t, files)
		})
	}
}

func TestGetBranchFiles(t *testing.T) {
	cmd, _ := clitest.NewTestCmd(t)

	t.Run("fix refuses another branch", func(t *testing.T) {
		repo := setupBranchTestRepo(t)
		repo.SetHeadBranch("main")

		_, _, _, err := getBranchFiles(t.Context(), cmd, repo.Dir, analyzeOptions{
			branch: "feature", baseBranch: "main", fix: true,
		})
		require.EqualError(t, err, `not on branch "feature" (currently on "main") -- check out a local branch and pass its name to --branch`)
	})

	for _, branch := range []string{"HEAD", "feature"} {
		t.Run("fix accepts "+branch, func(t *testing.T) {
			repo := setupBranchTestRepo(t)
			files, _, _, err := getBranchFiles(t.Context(), cmd, repo.Dir, analyzeOptions{
				branch: branch, baseBranch: "main", fix: true,
			})
			require.NoError(t, err)
			assert.Contains(t, files, "new.go")
		})
	}

	t.Run("named branch and base prefer branches over tags", func(t *testing.T) {
		repo := clitest.NewGitRepo(t)
		repo.SetHeadBranch("main")
		repo.CommitFile("initial.go", "package main", "initial")
		repo.Run("tag", "main")
		repo.CommitFile("common.go", "package main", "common")
		repo.CheckoutNewBranch("staging")
		repo.CommitFile("staging.go", "package main", "staging")
		repo.Run("tag", "staging", "refs/heads/main")
		repo.Run("tag", "release")
		repo.CheckoutNewBranch("release")
		tip := repo.CommitFile("release.go", "package main", "release")
		repo.SetBranchConfig("release", "base", "staging")
		repo.SetHeadBranch("main")

		for _, opts := range []analyzeOptions{{branch: "release", baseBranch: "staging"}, {branch: "heads/release"}} {
			files, sha, branch, err := getBranchFiles(t.Context(), cmd, repo.Dir, opts)
			require.NoError(t, err)
			assert.Equal(t, "release", branch)
			assert.Equal(t, tip, sha)
			assert.Equal(t, map[string]string{"release.go": "package main"}, files)
		}
	})

	t.Run("filters to code files only", func(t *testing.T) {
		repo := setupBranchTestRepo(t)
		files, commitSHA, _, err := getBranchFiles(t.Context(), cmd, repo.Dir, analyzeOptions{
			branch:     "HEAD",
			baseBranch: "main",
		})
		require.NoError(t, err, "getBranchFiles")
		assert.Len(t, files, 1, "expected 1 code file")
		assert.Contains(t, files, "new.go", "expected new.go in results")
		assert.Equal(t, repo.HeadSHA(), commitSHA, "branch analysis should record the selected target SHA")
	})

	t.Run("includes JavaScript modules and skips documentation", func(t *testing.T) {
		repo := clitest.NewGitRepo(t)
		repo.SetHeadBranch("main")
		repo.CommitFile("old.mjs", "export default 0", "add old module")
		repo.CheckoutNewBranch("modules")
		repo.Run("rm", "old.mjs")
		repo.Run("commit", "-m", "remove old module")
		repo.CommitFile("index.mjs", "export default 1", "add ES module")
		repo.CommitFile("index.cjs", "module.exports = 1", "add CommonJS module")
		repo.CommitFile("README.md", "# Modules", "add docs")
		repo.Run("checkout", "main")

		files, _, _, err := getBranchFiles(t.Context(), cmd, repo.Dir, analyzeOptions{branch: "modules", baseBranch: "main"})
		require.NoError(t, err)
		assert.Len(t, files, 2)
		assert.Contains(t, files, "index.mjs")
		assert.Contains(t, files, "index.cjs")
	})

	t.Run("reads from git not working tree", func(t *testing.T) {
		repo := setupBranchTestRepo(t)
		// Modify working tree — should NOT affect branch analysis
		_ = os.WriteFile(filepath.Join(repo.Dir, "new.go"), []byte("DIRTY"), 0o644)

		files, _, _, err := getBranchFiles(t.Context(), cmd, repo.Dir, analyzeOptions{
			branch:     "HEAD",
			baseBranch: "main",
		})
		require.NoError(t, err, "getBranchFiles")
		content := files["new.go"]
		assert.NotContains(t, content, "DIRTY", "getBranchFiles should read from git HEAD, not working tree")
		assert.Contains(t, content, "func New()", "expected committed content")
	})

	t.Run("uses exact paths surviving on the named branch", func(t *testing.T) {
		repo := clitest.NewGitRepo(t)
		repo.SetHeadBranch("main")
		repo.CommitFile("rule.go", "package neighbor", "add unchanged neighbor")
		repo.CommitFile("old.go", "package old", "add old file")
		repo.CheckoutNewBranch("feature")
		repo.Run("rm", "old.go")
		repo.Run("commit", "-m", "remove old file")
		_, _, _, err := getBranchFiles(t.Context(), cmd, repo.Dir, analyzeOptions{branch: "feature", baseBranch: "main"})
		require.ErrorContains(t, err, "no code files changed")

		repo.CommitFile(" rule.go", "package changed", "add spaced name")
		repo.CommitFile("東京.go", "package tokyo", "add Unicode name")
		repo.Run("checkout", "main")
		repo.Run("config", "core.quotePath", "true")

		files, _, _, err := getBranchFiles(t.Context(), cmd, repo.Dir, analyzeOptions{branch: "feature", baseBranch: "main"})
		require.NoError(t, err)
		assert.Equal(t, map[string]string{" rule.go": "package changed", "東京.go": "package tokyo"}, files)
	})

	t.Run("named branch reads from that branch", func(t *testing.T) {
		repo := setupBranchTestRepo(t)
		// Switch back to main, analyze feature branch by name
		repo.SetHeadBranch("main")

		files, _, _, err := getBranchFiles(t.Context(), cmd, repo.Dir, analyzeOptions{
			branch:     "feature",
			baseBranch: "main",
		})
		require.NoError(t, err, "getBranchFiles")
		assert.Contains(t, files, "new.go", "expected new.go from feature branch")
	})

	t.Run("no code files returns error", func(t *testing.T) {
		repo := setupBranchTestRepo(t)
		repo.CheckoutNewBranch("docs-only", "main")
		repo.CommitFile("readme.md", "# Hello", "add readme")

		_, _, _, err := getBranchFiles(t.Context(), cmd, repo.Dir, analyzeOptions{
			branch:     "HEAD",
			baseBranch: "main",
		})
		require.Error(t, err, "expected error for no code files")
		assert.Contains(t, err.Error(), "no code files changed", "unexpected error")
	})

	t.Run("on base branch returns error", func(t *testing.T) {
		repo := setupBranchTestRepo(t)
		repo.SetHeadBranch("main")

		_, _, _, err := getBranchFiles(t.Context(), cmd, repo.Dir, analyzeOptions{
			branch:     "HEAD",
			baseBranch: "main",
		})
		require.Error(t, err, "expected error when on base branch")
		assert.Contains(t, err.Error(), "already on main", "unexpected error")
	})

	t.Run("prefers non-origin upstream as base", func(t *testing.T) {
		// Fork workflow: origin (stale fork) and upstream (real repo).
		// Feature branch tracks upstream/main; merge-base must be taken
		// against upstream/main, not origin/main, so commits already
		// merged upstream aren't re-analyzed.
		repo := clitest.NewGitRepo(t)
		repo.SetHeadBranch("main")
		staleOriginSHA := repo.CommitFile("a.go", "package main", "u1")
		upstreamSHA := repo.CommitFile("b.go", "package main", "u2")
		repo.AddRemote("upstream", "/dev/null")
		repo.SetRef("refs/remotes/upstream/main", upstreamSHA)
		repo.SetBranchConfig("main", "remote", "upstream")
		repo.SetBranchConfig("main", "merge", "refs/heads/main")

		// origin lags upstream by 1 commit.
		repo.AddRemote("origin", "/dev/null")
		repo.SetRef("refs/remotes/origin/main", staleOriginSHA)
		repo.SetRemoteHead("origin", "main")

		repo.CheckoutNewBranch("feature", upstreamSHA)
		repo.SetBranchConfig("feature", "remote", "upstream")
		repo.SetBranchConfig("feature", "merge", "refs/heads/main")
		repo.CommitFile("only-new.go", "package main\nfunc New() {}", "feature work")

		files, _, _, err := getBranchFiles(t.Context(), cmd, repo.Dir, analyzeOptions{branch: "HEAD"})
		require.NoError(t, err)
		// b.go was already merged to upstream/main; must not be analyzed.
		assert.NotContains(t, files, "b.go",
			"already-merged upstream commit must not be analyzed")
		assert.Contains(t, files, "only-new.go",
			"new feature file should be analyzed")
	})

	t.Run("blocks local main tracking non-origin upstream", func(t *testing.T) {
		repo := clitest.NewGitRepo(t)
		repo.SetHeadBranch("main")
		mainSHA := repo.CommitFile("a.go", "package main", "initial")
		repo.AddRemote("upstream", "/dev/null")
		repo.SetRef("refs/remotes/upstream/main", mainSHA)
		repo.SetBranchConfig("main", "remote", "upstream")
		repo.SetBranchConfig("main", "merge", "refs/heads/main")

		_, _, _, err := getBranchFiles(t.Context(), cmd, repo.Dir, analyzeOptions{branch: "HEAD"})
		require.Error(t, err, "expected error when on base branch")
		assert.Contains(t, err.Error(), "already on main", "unexpected error")
	})
}

func TestAnalyzeBranchSpaceSeparated(t *testing.T) {
	// Verify that `--branch feature-xyz` (space-separated) gives a helpful error
	// because NoOptDefVal causes "feature-xyz" to become a positional arg
	cmd := AnalyzeCmd()
	cmd.SetArgs([]string{"refactor", "--branch", "feature-xyz"})
	err := cmd.Execute()
	require.Error(t, err, "expected error")
	assert.Contains(t, err.Error(), "--branch=<name>", "error should suggest --branch=<name> syntax")
}

func TestAnalyzeBranchFlagValidation(t *testing.T) {
	t.Run("base requires branch", func(t *testing.T) {
		cmd := AnalyzeCmd()
		cmd.SetArgs([]string{"refactor", "main.go", "--base", "develop"})

		err := cmd.Execute()
		require.ErrorContains(t, err, "--base requires --branch")
	})

	t.Run("branch requires analysis type", func(t *testing.T) {
		cmd := AnalyzeCmd()
		cmd.SetArgs([]string{"--branch=feature"})

		err := cmd.Execute()
		require.ErrorContains(t, err, "--branch requires an analysis type")
	})

	t.Run("branch cannot be combined with file patterns", func(t *testing.T) {
		cmd := AnalyzeCmd()
		cmd.SetArgs([]string{"refactor", "--branch=feature", "*.go"})

		err := cmd.Execute()
		require.ErrorContains(t, err, "cannot specify file patterns with --branch")
	})
}

func TestAnalyzeSkipped(t *testing.T) {
	const reason = "branch excluded from reviews"
	server, _ := clitest.NewMockServer(t, clitest.MockServerOpts{OnEnqueue: func(w http.ResponseWriter, r *http.Request) {
		clitest.WriteJSON(w, daemonapi.EnqueueSkippedResponse{Skipped: true, Reason: reason})
	}})
	ep := clitest.MustParseEndpoint(t, server.URL)
	files := map[string]string{"a.go": "package a", "b.go": "package a"}
	dir := clitest.WriteTestFiles(t, files)
	for _, tc := range []struct {
		name string
		opts analyzeOptions
	}{
		{"wait", analyzeOptions{wait: true}},
		{"quiet fix", analyzeOptions{quiet: true, fix: true}},
		{"per-file JSON", analyzeOptions{perFile: true, jsonOutput: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd, out := clitest.NewTestCmd(t)
			run := runSingleAnalysis
			if tc.opts.perFile {
				run = runPerFileAnalysis
			}
			require.NoError(t, run(t.Context(), cmd, ep, dir, analyze.GetType("refactor"), files, tc.opts, config.DefaultMaxPromptSize))
			switch {
			case tc.opts.jsonOutput:
				assert.JSONEq(t, `{"skipped":true,"reason":"branch excluded from reviews"}`, out.String())
			case tc.opts.quiet:
				assert.Empty(t, out.String())
			default:
				assert.Contains(t, out.String(), reason)
			}
		})
	}

	t.Run("partial per-file JSON", func(t *testing.T) {
		var calls atomic.Int32
		server, _ := clitest.NewMockServer(t, clitest.MockServerOpts{OnEnqueue: func(w http.ResponseWriter, r *http.Request) {
			if calls.Add(1) == 1 {
				w.WriteHeader(http.StatusCreated)
				fmt.Fprint(w, `{"id":42,"agent":"test"}`)
				return
			}
			fmt.Fprint(w, `{"skipped":true,"reason":"branch excluded"}`)
		}})
		cmd, out := clitest.NewTestCmd(t)
		var stderr strings.Builder
		cmd.SetErr(&stderr)
		opts := analyzeOptions{perFile: true, jsonOutput: true}
		require.NoError(t, runPerFileAnalysis(t.Context(), cmd, clitest.MustParseEndpoint(t, server.URL), dir, analyze.GetType("refactor"), files, opts, config.DefaultMaxPromptSize))
		var result analyzeResult
		require.NoError(t, json.Unmarshal(out.Bytes(), &result))
		assert.Equal(t, []analyzeJobInfo{{ID: 42, Agent: "test", File: "a.go"}}, result.Jobs)
		assert.Equal(t, []string{"a.go"}, result.Files)
		assert.Contains(t, stderr.String(), "branch excluded")
	})
}

func TestPerFileAnalysisNamesTheBranchToFixOn(t *testing.T) {
	server, _ := clitest.NewMockServer(t, clitest.MockServerOpts{OnEnqueue: func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
		fmt.Fprint(w, `{"id":42,"agent":"test"}`)
	}})
	ep := clitest.MustParseEndpoint(t, server.URL)
	files := map[string]string{"a.go": "package a"}
	for branch, want := range map[string]string{
		"HEAD":  "to fix individual jobs.\n",
		"other": "to fix individual jobs, in a checkout of other.\n",
	} {
		cmd, out := clitest.NewTestCmd(t)
		opts := analyzeOptions{perFile: true, branch: branch}
		require.NoError(t, runPerFileAnalysis(t.Context(), cmd, ep, t.TempDir(), analyze.GetType("refactor"), files, opts, config.DefaultMaxPromptSize))
		assert.Contains(t, out.String(), want)
	}
}

func TestAnalyzeJSONOutput(t *testing.T) {
	t.Run("invalid UTF-8 filename", func(t *testing.T) {
		ts, _ := clitest.NewMockServer(t, clitest.MockServerOpts{Agent: "test-agent"})
		ep := clitest.MustParseEndpoint(t, ts.URL)
		files := map[string]string{"b\xff\xfe.go": "package b"}
		for _, perFile := range []bool{false, true} {
			run := runSingleAnalysis
			if perFile {
				run = runPerFileAnalysis
			}
			cmd, output := clitest.NewTestCmd(t)
			require.NoError(t, run(t.Context(), cmd, ep, t.TempDir(), analyze.GetType("refactor"), files, analyzeOptions{jsonOutput: true}, config.DefaultMaxPromptSize))
			var result analyzeResult
			require.NoError(t, json.Unmarshal(output.Bytes(), &result))
			assert.Equal(t, []string{"b�.go"}, result.Files)
			if perFile {
				require.Len(t, result.Jobs, 1)
				assert.Equal(t, "b�.go", result.Jobs[0].File)
			}
		}
	})

	t.Run("single analysis JSON output", func(t *testing.T) {
		ts, _ := clitest.NewMockServer(t, clitest.MockServerOpts{Agent: "test-agent"})

		tmpDir := clitest.WriteTestFiles(t, map[string]string{"test.go": "package main"})

		files := map[string]string{"test.go": "package main"}
		analysisType := analyze.GetType("refactor")

		cmd, output := clitest.NewTestCmd(t)

		err := runSingleAnalysis(t.Context(), cmd, clitest.MustParseEndpoint(t, ts.URL), tmpDir, analysisType, files, analyzeOptions{jsonOutput: true}, config.DefaultMaxPromptSize)
		require.NoError(t, err, "runSingleAnalysis: %v")

		var result analyzeResult
		require.NoError(t, json.Unmarshal(output.Bytes(), &result), "failed to parse JSON output")

		assert.Len(t, result.Jobs, 1, "expected 1 job")
		assert.Equal(t, int64(1), result.Jobs[0].ID, "job ID")
		assert.Equal(t, "test-agent", result.Jobs[0].Agent, "agent")
		assert.Equal(t, "refactor", result.AnalysisType, "analysis type")
		assert.Equal(t, []string{"test.go"}, result.Files, "files")
	})

	t.Run("per-file analysis JSON output", func(t *testing.T) {
		ts, _ := clitest.NewMockServer(t, clitest.MockServerOpts{Agent: "test-agent"})

		files := map[string]string{
			"a.go": "package a",
			"b.go": "package b",
			"c.go": "package c",
		}
		tmpDir := clitest.WriteTestFiles(t, files)

		analysisType := analyze.GetType("complexity")

		cmd, output := clitest.NewTestCmd(t)

		err := runPerFileAnalysis(t.Context(), cmd, clitest.MustParseEndpoint(t, ts.URL), tmpDir, analysisType, files, analyzeOptions{jsonOutput: true}, config.DefaultMaxPromptSize)
		require.NoError(t, err, "runPerFileAnalysis")

		var result analyzeResult
		require.NoError(t, json.Unmarshal(output.Bytes(), &result), "failed to parse JSON output")

		assert.Len(t, result.Jobs, 3, "expected 3 jobs")
		// Jobs should be in sorted file order
		expectedFiles := []string{"a.go", "b.go", "c.go"}
		for i, info := range result.Jobs {
			assert.Equal(t, expectedFiles[i], info.File, "job %d: expected file", i)
			assert.Equal(t, int64(i+1), info.ID, "job %d: expected ID", i)
		}
		assert.Equal(t, "complexity", result.AnalysisType, "expected analysis type 'complexity'")
		assert.Len(t, result.Files, 3, "expected 3 files")
	})
}

func assertFilesExist(t *testing.T, files map[string]string, wantKeys []string) {
	t.Helper()
	require.Len(t, files, len(wantKeys), "got %d files, want %d: %v", len(files), len(wantKeys), testutil.MapKeys(files))
	for _, key := range wantKeys {
		nativeKey := filepath.FromSlash(key)
		require.Contains(t, files, nativeKey, "missing expected file %q, got keys: %v", nativeKey, testutil.MapKeys(files))
	}
}

func TestEnqueueAnalysisJobInvalidUTF8(t *testing.T) {
	ts, _ := clitest.NewMockServer(t, clitest.MockServerOpts{
		OnEnqueue: func(w http.ResponseWriter, r *http.Request) {
			var req daemonapi.EnqueueRequest
			assert.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			assert.Equal(t, "caf�", req.CustomPrompt)
			assert.Equal(t, []string{"b�.go"}, req.AnalysisFiles)
			assert.Empty(t, req.AnalysisCommitSHA)
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(storage.ReviewJob{ID: 42})
		},
	})
	ep := clitest.MustParseEndpoint(t, ts.URL)
	_, err := enqueueAnalysisJob(t.Context(), ep, "/repo", "caf\xe9", "", "refactor", []string{"b\xe9.go"}, analyzeOptions{agentName: "test", analysisCommitSHA: "head-sha"})
	require.NoError(t, err)
	_, err = enqueueAnalysisJob(t.Context(), ep, "/repo", "prompt", "", "refactor", nil, analyzeOptions{agentName: "test", branch: "caf\xe9"})
	require.ErrorContains(t, err, "encode enqueue request")
}

func TestExpandAndReadFilesLinkedCheckout(t *testing.T) {
	repo := clitest.NewGitRepo(t)
	sha := repo.CommitFile("a.go", "package a\n", "add a")
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(repo.Dir, link); err != nil {
		t.Skipf("cannot create checkout link: %v", err)
	}
	root, err := pathresolve.EvalSymlinks(repo.Dir)
	require.NoError(t, err)
	files, err := expandAndReadFiles(t.Context(), link, root, []string{"a.go"})
	require.NoError(t, err)
	assert.Equal(t, []string{"a.go"}, normalizeAnalysisFiles(files))
	assert.Equal(t, sha, analysisCommitSHAForFiles(t.Context(), repo.Dir, files))
	files, err = expandAndReadFiles(t.Context(), link, root, []string{"."})
	require.NoError(t, err)
	assert.Equal(t, []string{"a.go"}, normalizeAnalysisFiles(files))

	repo.CommitFile("pkg/rule.go", "package pkg\n", "add rule")
	require.NoError(t, os.Symlink("pkg", filepath.Join(root, "alias")))
	require.NoError(t, os.Symlink(".", filepath.Join(root, "back")))
	for pattern, want := range map[string]string{
		"alias/rule.go": "alias/rule.go",
		"alias/*.go":    "alias/rule.go",
		"back/pkg":      "back/pkg/rule.go",
	} {
		files, err := expandAndReadFiles(t.Context(), link, root, []string{pattern})
		require.NoError(t, err)
		assert.Equal(t, []string{want}, normalizeAnalysisFiles(files), pattern)
		assert.Equal(t, want, cli.NormalizeRepoFile(root, filepath.Join(link, want)))
	}
	require.NoError(t, os.Rename(filepath.Join(root, "pkg"), filepath.Join(root, "old")))
	assert.Equal(t, "pkg/rule.go", cli.NormalizeRepoFile(root, filepath.Join(link, "pkg/rule.go")))
}

func TestExpandAndReadFilesLinkedSubdir(t *testing.T) {
	repo := clitest.NewGitRepo(t)
	sha := repo.CommitFile("src/pkg/app.go", "app", "add app")
	root, err := pathresolve.EvalSymlinks(repo.Dir)
	require.NoError(t, err)
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(filepath.Join(root, "src"), link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	path := filepath.Join(link, "pkg", "app.go")
	files, err := expandAndReadFiles(t.Context(), root, root, []string{path})
	require.NoError(t, err)
	assert.Equal(t, []string{"src/pkg/app.go"}, normalizeAnalysisFiles(files))
	assert.Equal(t, sha, analysisCommitSHAForFiles(t.Context(), root, files))
	assert.Equal(t, "src/pkg/app.go", cli.NormalizeRepoFile(root, path))
	require.NoError(t, os.RemoveAll(filepath.Join(root, "src", "pkg")))
	assert.Equal(t, "src/pkg/app.go", cli.NormalizeRepoFile(root, path))
}

func TestExpandAndReadFilesRejectsEmptyPattern(t *testing.T) {
	root := clitest.WriteTestFiles(t, map[string]string{"main.go": "package main\n"})
	for _, patterns := range [][]string{{""}, {"main.go", ""}} {
		_, err := expandAndReadFiles(t.Context(), root, root, patterns)
		require.ErrorContains(t, err, `no files match pattern ""`)
	}
}
