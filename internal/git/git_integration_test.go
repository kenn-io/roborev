//go:build integration

package git

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGetMainRepoRoot(t *testing.T) {
	t.Run("regular repo returns same as GetRepoRoot", func(t *testing.T) {
		repo := NewTestRepo(t)

		mainRoot, err := GetMainRepoRoot(repo.Dir)
		require.NoError(t, err, "GetMainRepoRoot failed")

		repoRoot, err := GetRepoRoot(repo.Dir)
		require.NoError(t, err, "GetRepoRoot failed")

		assert.Equal(t, repoRoot, mainRoot, "GetMainRepoRoot returned %s, expected %s (same as GetRepoRoot)", mainRoot, repoRoot)
	})

	t.Run("worktree returns main repo root", func(t *testing.T) {
		repo := NewTestRepo(t)
		repo.CommitFile("file.txt", "content", "initial")

		wt := repo.AddWorktree("worktree-branch")

		// GetRepoRoot from worktree returns the worktree path
		worktreeRoot, err := GetRepoRoot(wt.Dir)
		require.NoError(t, err, "GetRepoRoot on worktree failed")

		mainRepoRoot, err := GetRepoRoot(repo.Dir)
		require.NoError(t, err, "GetRepoRoot on main repo failed")

		if worktreeRoot == mainRepoRoot {
			t.Skip("worktree root equals main repo root - older git version")
		}

		mainRoot, err := GetMainRepoRoot(wt.Dir)
		require.NoError(t, err, "GetMainRepoRoot on worktree failed")

		assert.Equal(t, mainRepoRoot, mainRoot, "GetMainRepoRoot on worktree returned %s, expected %s", mainRoot, mainRepoRoot)
	})

	t.Run("non-repo returns error", func(t *testing.T) {
		nonRepo := t.TempDir()
		_, err := GetMainRepoRoot(nonRepo)
		assert.Error(t, err)
	})

	t.Run("submodule stays distinct from parent", func(t *testing.T) {
		parentRepo := NewTestRepo(t)
		parentRepo.CommitFile("parent.txt", "parent", "parent initial")

		subSource := NewTestRepo(t)
		subSource.CommitFile("sub.txt", "sub", "sub initial")

		// Add submodule to parent
		parentRepo.AddSubmodule(t, subSource.Dir, "mysub")

		submoduleDir := filepath.Join(parentRepo.Dir, "mysub")
		submoduleDirResolved, _ := filepath.EvalSymlinks(submoduleDir)
		if submoduleDirResolved == "" {
			submoduleDirResolved = submoduleDir
		}

		subRoot, err := GetMainRepoRoot(submoduleDir)
		require.NoError(t, err, "GetMainRepoRoot on submodule failed")

		parentRoot, err := GetMainRepoRoot(parentRepo.Dir)
		require.NoError(t, err, "GetMainRepoRoot on parent failed")

		assert.NotEqual(t, parentRoot, subRoot, "submodule root should be distinct from parent: sub=%s parent=%s", subRoot, parentRoot)

		subRootResolved, _ := filepath.EvalSymlinks(subRoot)
		if subRootResolved == "" {
			subRootResolved = subRoot
		}
		assert.Equal(t, submoduleDirResolved, subRootResolved, "GetMainRepoRoot on submodule returned %s, expected %s", subRoot, submoduleDir)
	})

	t.Run("worktree from submodule returns submodule root", func(t *testing.T) {
		parentRepo := NewTestRepo(t)
		parentRepo.CommitFile("parent.txt", "parent", "parent initial")

		subSource := NewTestRepo(t)
		subSource.CommitFile("sub.txt", "sub", "sub initial")

		// Add submodule to parent
		parentRepo.AddSubmodule(t, subSource.Dir, "mysub")
		parentRepo.CommitAll("add submodule")

		submoduleDir := filepath.Join(parentRepo.Dir, "mysub")

		// Create a worktree from within the submodule
		subRepo := &TestRepo{T: t, Dir: submoduleDir}
		wt := subRepo.AddWorktree("sub-wt-branch")
		worktreeDir := wt.Dir

		wtRoot, err := GetMainRepoRoot(worktreeDir)
		require.NoError(t, err, "GetMainRepoRoot on submodule worktree failed")

		subRoot, err := GetMainRepoRoot(submoduleDir)
		require.NoError(t, err, "GetMainRepoRoot on submodule failed")

		assert.Equal(t, subRoot, wtRoot, "worktree from submodule should return submodule root: wt=%s sub=%s", wtRoot, subRoot)

		parentRoot, err := GetMainRepoRoot(parentRepo.Dir)
		require.NoError(t, err, "GetMainRepoRoot on parent failed")

		assert.NotEqual(t, parentRoot, wtRoot, "worktree from submodule should NOT return parent root: wt=%s parent=%s", wtRoot, parentRoot)

		if info, err := os.Stat(wtRoot); err != nil || !info.IsDir() {
			assert.Condition(t, func() bool {
				return false
			}, "GetMainRepoRoot returned invalid path: %s", wtRoot)
		}
	})

	t.Run("worktree HEAD resolves to worktree branch", func(t *testing.T) {
		mainRepo := NewTestRepo(t)
		mainRepo.CommitFile("file.txt", "v1", "commit1")

		mainHead, err := ResolveSHA(mainRepo.Dir, "HEAD")
		require.NoError(t, err, "ResolveSHA main HEAD failed")

		wt := mainRepo.AddWorktree("wt-branch")

		// Make a new commit in the worktree
		wt.CommitFile("file.txt", "v2", "commit2")

		wtHead, err := ResolveSHA(wt.Dir, "HEAD")
		require.NoError(t, err, "ResolveSHA worktree HEAD failed")

		assert.NotEqual(t, mainHead, wtHead, "worktree HEAD should differ from main HEAD after new commit")

		mainHeadAgain, err := ResolveSHA(mainRepo.Dir, "HEAD")
		require.NoError(t, err, "ResolveSHA main HEAD again failed")
		assert.Equal(t, mainHead, mainHeadAgain, "main HEAD changed unexpectedly: was %s, now %s", mainHead, mainHeadAgain)

		mainRoot, _ := GetMainRepoRoot(mainRepo.Dir)
		wtRoot, _ := GetMainRepoRoot(wt.Dir)
		assert.Equal(t, wtRoot, mainRoot, "GetMainRepoRoot should return same root: main=%s wt=%s", mainRoot, wtRoot)
	})
}

func setupBranchOriginTest(t *testing.T) (*TestRepo, *TestRepo) {
	t.Helper()
	bareRepo := NewBareTestRepo(t)
	bareRepo.Run("symbolic-ref", "HEAD", "refs/heads/main")

	seedRepo := NewTestRepo(t)
	seedRepo.Run("checkout", "-b", "main")
	seedRepo.CommitFile("file.txt", "base", "initial")
	seedRepo.Run("remote", "add", "origin", bareRepo.Dir)
	seedRepo.Run("push", "-u", "origin", "main")

	return bareRepo, seedRepo
}

func TestGetDefaultBranchOriginHead(t *testing.T) {
	t.Run("missing local branch uses origin ref", func(t *testing.T) {
		bareRepo, _ := setupBranchOriginTest(t)
		clone := CloneTestRepo(t, bareRepo.Dir)
		clone.Run("remote", "set-head", "origin", "-a")
		clone.Run("checkout", "--detach")
		clone.Run("branch", "-D", "main")

		branch, err := GetDefaultBranch(clone.Dir)
		require.NoError(t, err, "GetDefaultBranch failed")
		require.Equal(t, "origin/main", branch)
	})

	t.Run("stale local branch uses origin ref", func(t *testing.T) {
		bareRepo, seedRepo := setupBranchOriginTest(t)
		clone := CloneTestRepo(t, bareRepo.Dir)
		clone.Run("remote", "set-head", "origin", "-a")

		seedRepo.CommitFile("file2.txt", "new", "update")
		seedRepo.Run("push")
		clone.Run("fetch", "origin")

		branch, err := GetDefaultBranch(clone.Dir)
		require.NoError(t, err, "GetDefaultBranch failed")
		require.Equal(t, "origin/main", branch)
	})

	t.Run("origin/HEAD points to missing remote ref, falls back to local branch", func(t *testing.T) {
		bareRepo, _ := setupBranchOriginTest(t)
		clone := CloneTestRepo(t, bareRepo.Dir)
		clone.Run("remote", "set-head", "origin", "-a")

		// Delete the remote-tracking branch while keeping origin/HEAD symbolic ref intact
		clone.Run("update-ref", "-d", "refs/remotes/origin/main")

		// Local main branch should still exist
		localBranchOut := clone.Run("rev-parse", "--verify", "main")
		require.NotEqual(t, "", localBranchOut)

		branch, err := GetDefaultBranch(clone.Dir)
		require.NoError(t, err, "GetDefaultBranch failed")
		require.Equal(t, "main", branch)
	})
}
