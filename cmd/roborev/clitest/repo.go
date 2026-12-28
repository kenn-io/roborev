package clitest

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/testutil"
)

type GitRepo = testutil.TestGitRepo

func NewGitRepo(t *testing.T) *GitRepo {
	t.Helper()
	return testutil.NewTestGitRepo(t)
}

// chdir changes to dir and registers a t.Cleanup to restore the original directory.
func Chdir(t *testing.T, dir string) {
	t.Helper()
	orig, err := os.Getwd()
	require.NoError(t, err, "Failed to getwd: %v")

	err = os.Chdir(dir)
	require.NoError(t, err, "Failed to chdir: %v")
	t.Cleanup(func() { _ = os.Chdir(orig) })
}

// CreateTestRepo creates a temporary git repository with the given files
// committed. It returns the GitRepo.
func CreateTestRepo(t *testing.T, files map[string]string) *GitRepo {
	t.Helper()

	r := NewGitRepo(t)
	r.CommitFiles(files, "initial")
	return r
}

// WriteTestFiles creates files in a directory without git. Returns the directory.
func WriteTestFiles(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	testutil.WriteFiles(t, dir, files)
	return dir
}

func NewPlanTestRepo(t *testing.T, files map[string]string) *GitRepo {
	t.Helper()
	repo := CreateTestRepo(t, files)
	repo.Run("config", "core.autocrlf", "false")
	return repo
}

// ChdirToLinkedWorktree adds a linked worktree of repo, changes into it, and
// returns its path.
func ChdirToLinkedWorktree(t *testing.T, repo *testutil.TestRepo) string {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	repo.Run("worktree", "add", resolved, "-b", "wt")
	Chdir(t, resolved)
	return resolved
}

// SetupWorktree creates a main repo with a commit and a worktree, returning
// the main repo and the worktree directory path.
func SetupWorktree(t *testing.T) (mainRepo *GitRepo, worktreeDir string) {
	t.Helper()
	repo := NewGitRepo(t)
	repo.CommitFile("file.txt", "content", "initial")

	wtDir := t.TempDir()
	os.Remove(wtDir)
	repo.Run("worktree", "add", "-b", "wt-branch", wtDir)
	return repo, wtDir
}
