package testutil

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	gogit "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/stretchr/testify/require"
)

// RunIsolatedGit executes a git command in the repo directory and returns trimmed output.
// It isolates git from the user's global config to prevent flaky tests.
func RunIsolatedGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir = dir
	// Build a clean environment with only the variables git needs,
	// avoiding conflicts from inherited duplicates.
	gitEnv := []string{
		"HOME=" + dir,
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
	require.NoError(t, err, "git %v failed:\n%s", args, out)
	return strings.TrimSpace(string(out))
}

func WriteGitFile(t *testing.T, repoDir, relPath, content string) {
	t.Helper()
	path := filepath.Join(repoDir, ".git", filepath.FromSlash(relPath))
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
}

func CommitPaths(t *testing.T, dir, msg string, paths ...string) string {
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
			Name:  GitUserName,
			Email: GitUserEmail,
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

func RunGitForCommit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %v failed:\n%s", args, out)
	return strings.TrimSpace(string(out))
}

// WriteFiles is a helper to write files to a directory.
func WriteFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for path, content := range files {
		fullPath := filepath.Join(dir, path)
		err := os.MkdirAll(filepath.Dir(fullPath), 0o755)
		require.NoError(t, err, "mkdir: %v")
		err = os.WriteFile(fullPath, []byte(content), 0o644)
		require.NoError(t, err, "write %s: %v", path, err)
	}
}
