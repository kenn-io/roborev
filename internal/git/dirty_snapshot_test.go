package git

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCaptureDirtyDiffSetMixedExcludesAndSnapshotIsolation(t *testing.T) {
	ctx := t.Context()
	repo := NewTestRepo(t)
	repo.WriteFile("app.go", "package app\nfunc Old() {}\n")
	repo.WriteFile("gen/secret.go", "package gen\nconst A = 1\n")
	repo.WriteFile("gen/moved.go", "package moved\nconst Moved = 1\n")
	repo.WriteFile("src/to_gen.go", "package src\nconst ToGen = 1\n")
	repo.WriteFile("dir b/weird.go", "package weird\nconst W = 1\n")
	repo.Run("add", "-A")
	repo.Run("commit", "-m", "base")

	objectsBefore := countFilesUnder(t, filepath.Join(repo.Dir, ".git", "objects"))
	indexBefore, err := os.ReadFile(filepath.Join(repo.Dir, ".git", "index"))
	require.NoError(t, err)

	// Mix tracked edits, untracked files, renames into/out of excluded dirs,
	// and a path containing " b/".
	repo.WriteFile("app.go", "package app\nfunc New() {}\n")
	repo.WriteFile("gen/secret.go", "package gen\nconst A = 2\n")
	repo.WriteFile("gen/new.go", "package gen\nconst NewGen = 3\n")
	repo.WriteFile("dir b/weird.go", "package weird\nconst W = 2\n")
	require.NoError(t, os.MkdirAll(filepath.Join(repo.Dir, "src"), 0o755))
	require.NoError(t, os.Rename(
		filepath.Join(repo.Dir, "gen", "moved.go"),
		filepath.Join(repo.Dir, "src", "moved.go"),
	))
	require.NoError(t, os.Rename(
		filepath.Join(repo.Dir, "src", "to_gen.go"),
		filepath.Join(repo.Dir, "gen", "to_gen.go"),
	))

	snap, err := CaptureDirtyDiffSet(ctx, repo.Dir, []string{"gen/"}, nil)
	require.NoError(t, err)

	// Filtered diff includes normal files, path with " b/", and Git-native
	// handling of moves into/out of gen/, while excluding every path under gen/.
	assert.Contains(t, snap.Diff, "app.go")
	assert.Contains(t, snap.Diff, "+func New() {}")
	assert.Contains(t, snap.Diff, "dir b/weird.go")
	assert.Contains(t, snap.Diff, "src/moved.go")
	assert.Contains(t, snap.Diff, "src/to_gen.go")
	assert.NotContains(t, snap.Diff, "gen/secret.go")
	assert.NotContains(t, snap.Diff, "gen/new.go")
	assert.NotContains(t, snap.Diff, "gen/moved.go")
	assert.NotContains(t, snap.Diff, "gen/to_gen.go")
	assert.True(t, snap.HasIncluded)

	// Security diff sees all uncommitted changes from the same snapshot.
	assert.Contains(t, snap.SecurityDiff, "app.go")
	assert.Contains(t, snap.SecurityDiff, "gen/secret.go")
	assert.Contains(t, snap.SecurityDiff, "+const A = 2")
	assert.Contains(t, snap.SecurityDiff, "gen/new.go")
	assert.Contains(t, snap.SecurityDiff, "+const NewGen = 3")
	assert.Contains(t, snap.SecurityDiff, "dir b/weird.go")
	assert.True(t, snap.HasSecurityIncluded)

	// Snapshot must never mutate the repo's index or object database.
	objectsAfter := countFilesUnder(t, filepath.Join(repo.Dir, ".git", "objects"))
	assert.Equal(t, objectsBefore, objectsAfter, "snapshot must not write objects into repo .git/objects")
	indexAfter, err := os.ReadFile(filepath.Join(repo.Dir, ".git", "index"))
	require.NoError(t, err)
	assert.Equal(t, indexBefore, indexAfter, "snapshot must not mutate repo .git/index")
}

func TestCaptureDirtyDiffSetEdgeCases(t *testing.T) {
	ctx := t.Context()

	t.Run("core.safecrlf=true with mixed line endings", func(t *testing.T) {
		repo := NewTestRepo(t)
		repo.WriteFile("file.txt", "line1\nline2\n")
		repo.Run("add", "-A")
		repo.Run("commit", "-m", "base")
		repo.Run("config", "core.autocrlf", "true")
		repo.Run("config", "core.safecrlf", "true")

		repo.WriteFile("file.txt", "line1\r\nline2\nchanged\n")
		repo.WriteFile("untracked.txt", "hello\nworld\r\n")

		snap, err := CaptureDirtyDiffSet(ctx, repo.Dir, nil, nil)
		require.NoError(t, err)
		assert.Contains(t, snap.Diff, "file.txt")
		assert.Contains(t, snap.Diff, "untracked.txt")
	})

	t.Run("unborn branch with staged and untracked files", func(t *testing.T) {
		repo := NewTestRepo(t)
		repo.WriteFile("staged.go", "package s\n")
		repo.Run("add", "staged.go")
		repo.WriteFile("gen/untracked.go", "package g\n")

		snap, err := CaptureDirtyDiffSet(ctx, repo.Dir, []string{"gen/"}, nil)
		require.NoError(t, err)
		assert.Contains(t, snap.Diff, "staged.go")
		assert.NotContains(t, snap.Diff, "gen/untracked.go")
		assert.Contains(t, snap.SecurityDiff, "staged.go")
		assert.Contains(t, snap.SecurityDiff, "gen/untracked.go")
	})

	t.Run("untracked local kata file excluded from both diffs", func(t *testing.T) {
		repo := NewTestRepo(t)
		repo.WriteFile("README.md", "init\n")
		repo.Run("add", "-A")
		repo.Run("commit", "-m", "base")
		repo.WriteFile("nested/.kata.local.toml", "[project]\n")

		snap, err := CaptureDirtyDiffSet(ctx, repo.Dir, nil, nil)
		require.NoError(t, err)
		assert.Equal(t, []string{"nested/.kata.local.toml"}, snap.DirtyFiles)
		assert.Empty(t, snap.Diff)
		assert.Empty(t, snap.SecurityDiff)
		assert.False(t, snap.HasIncluded)
		assert.False(t, snap.HasSecurityIncluded)
	})

	t.Run("repo path containing colon", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("colons are invalid in Windows directory names")
		}
		dir := filepath.Join(t.TempDir(), "repo:with:colons")
		require.NoError(t, os.MkdirAll(dir, 0o755))
		repo := &TestRepo{T: t, Dir: dir}
		repo.Run("init")
		repo.Run("config", "user.email", "test@example.com")
		repo.Run("config", "user.name", "Test")
		repo.WriteFile("a.txt", "v1\n")
		repo.Run("add", "-A")
		repo.Run("commit", "-m", "base")
		repo.WriteFile("a.txt", "v2\n")

		snap, err := CaptureDirtyDiffSet(ctx, repo.Dir, nil, nil)
		require.NoError(t, err)
		assert.Contains(t, snap.Diff, "+v2")
	})
}

func countFilesUnder(t *testing.T, root string) int {
	t.Helper()
	count := 0
	require.NoError(t, filepath.WalkDir(root, func(_ string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			count++
		}
		return nil
	}))
	return count
}
