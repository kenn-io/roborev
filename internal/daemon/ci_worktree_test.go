package daemon

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// staleCIWorktreeDirs returns candidate CI worktree directory paths under
// parentDir.
func staleCIWorktreeDirs(parentDir string) ([]string, error) {
	candidates, err := staleCIWorktreeCandidates(parentDir)
	if err != nil {
		return nil, err
	}
	dirs := make([]string, len(candidates))
	for i, c := range candidates {
		dirs[i] = c.path
	}
	return dirs, nil
}

func TestCIWorktreeRepoDir_NestsByRepoBasename(t *testing.T) {
	got := ciWorktreeRepoDir("/srv/clones/acme/widget")
	assert.Equal(t, "widget", filepath.Base(got))
	assert.Equal(t, ciWorktreeParentDir(), filepath.Dir(got))
}

func TestCIWorktreeRepoDir_FlatFallbackForEmptyRepo(t *testing.T) {
	assert.Equal(t, ciWorktreeParentDir(), ciWorktreeRepoDir(""))
	assert.Equal(t, ciWorktreeParentDir(), ciWorktreeRepoDir("/"))
	assert.Equal(t, ciWorktreeParentDir(), ciWorktreeRepoDir("   "))
}

func TestStaleCIWorktreeDirs_HandlesNestedAndLegacyLayouts(t *testing.T) {
	parent := t.TempDir()
	// Legacy flat layout left by older daemons.
	legacy := filepath.Join(parent, ciWorktreePrefix+"1-aaa")
	require.NoError(t, os.MkdirAll(legacy, 0o755))
	// Current repo-nested layout.
	nested := filepath.Join(parent, "widget", ciWorktreePrefix+"2-bbb")
	require.NoError(t, os.MkdirAll(nested, 0o755))
	// Dirs that must be ignored: a non-worktree child of a repo dir, and a
	// repo dir holding no CI worktrees.
	require.NoError(t, os.MkdirAll(filepath.Join(parent, "widget", "not-a-worktree"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(parent, "empty-repo"), 0o755))

	dirs, err := staleCIWorktreeDirs(parent)
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{legacy, nested}, dirs)
}

func TestStaleCIWorktreeDirs_RepoNamedLikeWorktreePrefix(t *testing.T) {
	parent := t.TempDir()
	// A repository whose basename starts with the CI worktree prefix produces
	// a repo-named parent that also matches the prefix. Its nested worktrees
	// must be collected individually, never the parent itself, which would be
	// deleted wholesale without closing the worktrees underneath it.
	repoParent := filepath.Join(parent, ciWorktreePrefix+"tools")
	nested := filepath.Join(repoParent, ciWorktreePrefix+"3-ccc")
	require.NoError(t, os.MkdirAll(nested, 0o755))

	dirs, err := staleCIWorktreeDirs(parent)
	require.NoError(t, err)
	assert.Equal(t, []string{nested}, dirs)
	assert.NotContains(t, dirs, repoParent)
}

func TestStaleCIWorktreeDirs_LinkedWorktreeNotRecursed(t *testing.T) {
	parent := t.TempDir()
	// A real legacy flat worktree (a .git link file) whose checkout happens to
	// contain a directory matching the worktree prefix. The worktree itself
	// must be returned for cleanup, not the inner directory.
	worktree := filepath.Join(parent, ciWorktreePrefix+"4-ddd")
	require.NoError(t, os.MkdirAll(filepath.Join(worktree, ciWorktreePrefix+"inner"), 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(worktree, ".git"),
		[]byte("gitdir: /some/repo/.git/worktrees/x\n"),
		0o600,
	))

	dirs, err := staleCIWorktreeDirs(parent)
	require.NoError(t, err)
	assert.Equal(t, []string{worktree}, dirs)
}

func TestStaleCIWorktreeDirs_MissingParentReturnsNotExist(t *testing.T) {
	_, err := staleCIWorktreeDirs(filepath.Join(t.TempDir(), "does-not-exist"))
	assert.ErrorIs(t, err, os.ErrNotExist)
}

func TestCleanupStaleCIWorktreeCandidatesPreservesNewlyPopulatedPrefixedRepoParent(t *testing.T) {
	assert := assert.New(t)
	parent := t.TempDir()

	// Repo-named parent whose basename matches the CI worktree prefix and holds
	// an unrelated file at startup (no initial checkout).
	prefixedRepoParent := filepath.Join(parent, ciWorktreePrefix+"tools")
	require.NoError(t, os.MkdirAll(prefixedRepoParent, 0o755))
	unrelatedFile := filepath.Join(prefixedRepoParent, "unrelated.tmp")
	require.NoError(t, os.WriteFile(unrelatedFile, []byte("junk"), 0o644))
	// Another empty roborev-ci-* dir that stays empty and should be removed.
	emptyOrphan := filepath.Join(parent, ciWorktreePrefix+"empty")
	require.NoError(t, os.MkdirAll(emptyOrphan, 0o755))
	// Non-empty orphaned flat dir without .git should still be removed completely.
	nonEmptyOrphan := filepath.Join(parent, ciWorktreePrefix+"orphan")
	require.NoError(t, os.MkdirAll(nonEmptyOrphan, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(nonEmptyOrphan, "leftover.txt"), []byte("stale"), 0o644))

	candidates, err := staleCIWorktreeCandidates(parent)
	require.NoError(t, err)
	require.Len(t, candidates, 3)

	// Simulate a worker populating prefixedRepoParent with a live checkout
	// after startup took the snapshot and before background cleanup runs.
	liveCheckout := filepath.Join(prefixedRepoParent, ciWorktreePrefix+"99-live")
	require.NoError(t, os.MkdirAll(liveCheckout, 0o755))
	liveFile := filepath.Join(liveCheckout, "main.go")
	require.NoError(t, os.WriteFile(liveFile, []byte("package main\n"), 0o644))

	require.NoError(t, cleanupStaleCIWorktreeCandidates(t.Context(), candidates))
	assert.FileExists(liveFile, "live checkout created after startup snapshot must survive")
	assert.NoFileExists(unrelatedFile, "startup-snapshotted file inside unlinked parent is removed")
	assert.NoDirExists(emptyOrphan, "still-empty top-level dir must be removed")
	assert.NoDirExists(nonEmptyOrphan, "non-empty orphaned flat dir must be removed")
}
