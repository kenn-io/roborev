package clitest

import (
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	gogit "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/testutil"
)

// GitRepo wraps a temporary git repository for test use. Commits fall
// back to the git CLI when the repository has hooks, so they fire.
type GitRepo struct {
	*testutil.TestRepo
	Dir string
	T   *testing.T
}

// NewGitRepo creates and initializes a temporary git repository.
func NewGitRepo(t *testing.T) *GitRepo {
	t.Helper()
	repo := testutil.NewGitRepo(t)
	return &GitRepo{TestRepo: repo, Dir: repo.Path(), T: t}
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

// Run executes a git command in the repo directory and returns trimmed output.
// It isolates git from the user's global config to prevent flaky tests.
func (r *GitRepo) Run(args ...string) string {
	r.T.Helper()
	cmd := exec.CommandContext(r.T.Context(), "git", args...)
	cmd.Dir = r.Dir
	// Build a clean environment with only the variables git needs,
	// avoiding conflicts from inherited duplicates.
	gitEnv := []string{
		"HOME=" + r.Dir,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=Test",
		"GIT_AUTHOR_EMAIL=test@test.com",
		"GIT_COMMITTER_NAME=Test",
		"GIT_COMMITTER_EMAIL=test@test.com",
	}
	overridden := map[string]bool{
		"HOME":                true,
		"GIT_CONFIG_NOSYSTEM": true,
		"GIT_AUTHOR_NAME":     true,
		"GIT_AUTHOR_EMAIL":    true,
		"GIT_COMMITTER_NAME":  true,
		"GIT_COMMITTER_EMAIL": true,
	}
	for _, env := range os.Environ() {
		if key, _, ok := strings.Cut(env, "="); ok && !overridden[key] {
			gitEnv = append(gitEnv, env)
		}
	}
	cmd.Env = gitEnv
	out, err := cmd.CombinedOutput()
	require.NoError(r.T, err, "git %v failed:\n%s", args, out)
	return strings.TrimSpace(string(out))
}

// CommitFile creates or overwrites a file, stages it, and commits with the
// given message. Returns the full commit SHA.
func (r *GitRepo) CommitFile(name, content, msg string) string {
	r.T.Helper()
	fullPath := filepath.Join(r.Dir, name)
	err := os.MkdirAll(filepath.Dir(fullPath), 0o755)
	require.NoError(r.T, err)
	err = os.WriteFile(fullPath, []byte(content), 0o644)
	require.NoError(r.T, err)
	return commitPaths(r.T, r.Dir, msg, name)
}

func (r *GitRepo) CommitFiles(files map[string]string, msg string) string {
	r.T.Helper()
	r.WriteFiles(files)
	paths := make([]string, 0, len(files))
	for path := range files {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	return commitPaths(r.T, r.Dir, msg, paths...)
}

func (r *GitRepo) SetHeadBranch(branch string) {
	r.T.Helper()
	writeGitFile(r.T, r.Dir, "HEAD", "ref: refs/heads/"+branch+"\n")
}

func (r *GitRepo) DetachHead(sha string) {
	r.T.Helper()
	writeGitFile(r.T, r.Dir, "HEAD", sha+"\n")
}

// SetRef writes the ref file directly. testutil's SetRef opens the repo
// with go-git, which rejects branch config such as a refs/pull merge.
func (r *GitRepo) SetRef(ref, sha string) {
	r.T.Helper()
	writeGitFile(r.T, r.Dir, ref, sha+"\n")
}

func writeGitFile(t *testing.T, repoDir, relPath, content string) {
	t.Helper()
	path := filepath.Join(repoDir, ".git", filepath.FromSlash(relPath))
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
}

func commitPaths(t *testing.T, dir, msg string, paths ...string) string {
	t.Helper()
	if !canCommitInProcess(dir) {
		RunGitForCommit(t, dir, append([]string{"add"}, paths...)...)
		RunGitForCommit(t, dir, "commit", "-m", msg)
		return RunGitForCommit(t, dir, "rev-parse", "HEAD")
	}

	repo, err := gogit.PlainOpen(dir)
	require.NoError(t, err, "open repo %q", dir)
	wt, err := repo.Worktree()
	require.NoError(t, err, "open worktree")
	for _, path := range paths {
		_, err = wt.Add(filepath.ToSlash(path))
		require.NoError(t, err, "git add %s", path)
	}
	hash, err := wt.Commit(msg, &gogit.CommitOptions{
		Author: &object.Signature{
			Name:  testutil.GitUserName,
			Email: testutil.GitUserEmail,
			When:  time.Now(),
		},
	})
	require.NoError(t, err, "commit %q", msg)
	return hash.String()
}

func canCommitInProcess(dir string) bool {
	info, err := os.Stat(filepath.Join(dir, ".git"))
	if err != nil || !info.IsDir() {
		return false
	}
	entries, err := os.ReadDir(filepath.Join(dir, ".git", "hooks"))
	if err != nil {
		return true
	}
	for _, entry := range entries {
		if entry.IsDir() || strings.HasSuffix(entry.Name(), ".sample") {
			continue
		}
		return false
	}
	return true
}

// WriteFiles writes the given files to the repository directory.
func (r *GitRepo) WriteFiles(files map[string]string) {
	r.T.Helper()
	writeFiles(r.T, r.Dir, files)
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
	writeFiles(t, dir, files)
	return dir
}

// writeFiles is a helper to write files to a directory.
func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for path, content := range files {
		fullPath := filepath.Join(dir, path)
		err := os.MkdirAll(filepath.Dir(fullPath), 0o755)
		require.NoError(t, err, "mkdir: %v")
		err = os.WriteFile(fullPath, []byte(content), 0o644)
		require.NoError(t, err, "write %s: %v", path, err)
	}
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
