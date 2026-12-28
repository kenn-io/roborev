package config

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
	"github.com/stretchr/testify/require"
)

// M is a shorthand type for map[string]string to keep test tables compact
type M = map[string]string

// newTempRepo creates a temp directory and writes content to .roborev.toml.
func newTempRepo(t *testing.T, configContent string) string {
	t.Helper()
	dir := t.TempDir()
	if configContent != "" {
		writeRepoConfigStr(t, dir, configContent)
	}
	return dir
}

// writeRepoConfigStr writes a TOML string to .roborev.toml in the given directory.
func writeRepoConfigStr(t *testing.T, dir, content string) {
	t.Helper()
	writeTestFile(t, dir, ".roborev.toml", content)
}

func writeRepoConfig(t *testing.T, dir string, cfg map[string]string) {
	t.Helper()
	if cfg == nil {
		return
	}
	var sb strings.Builder
	require.NoError(t, toml.NewEncoder(&sb).Encode(cfg), "failed to encode repo config")
	writeRepoConfigStr(t, dir, sb.String())
}

// writeTestFile writes content to a file in the given directory.
func writeTestFile(t *testing.T, dir, filename, content string) {
	t.Helper()
	err := os.WriteFile(filepath.Join(dir, filename), []byte(content), 0o644)
	require.NoError(t, err, "failed to write %s", filename)
}

// execGit executes a git command in the given directory and returns its output.
func execGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		if exitError, ok := errors.AsType[*exec.ExitError](err); ok {
			require.NoError(t, err, "git %v failed\nstderr: %s", args, exitError.Stderr)
		}
		require.NoError(t, err, "git %v failed", args)
	}
	return strings.TrimSpace(string(out))
}

// loadGlobalTOML loads content as a global config file.
func loadGlobalTOML(t *testing.T, content string) *Config {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.toml")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	cfg, err := LoadGlobalFrom(path)
	require.NoError(t, err)
	return cfg
}

// newCommittedRepo creates a git repository whose first commit holds one file.
func newCommittedRepo(t *testing.T, name, content string) string {
	t.Helper()
	dir := t.TempDir()
	execGit(t, dir, "init")
	execGit(t, dir, "config", "user.email", "test@example.com")
	execGit(t, dir, "config", "user.name", "Test")
	writeTestFile(t, dir, name, content)
	execGit(t, dir, "add", name)
	execGit(t, dir, "commit", "-m", "initial")
	return dir
}

// newIgnoredConfigWorktree creates a main checkout whose .roborev.toml is
// gitignored, and a linked worktree that therefore has no config of its own.
func newIgnoredConfigWorktree(t *testing.T, config string) (main, wt string) {
	t.Helper()
	main = newCommittedRepo(t, "base.txt", "base\n")
	writeTestFile(t, main, ".gitignore", ".roborev.toml\n")
	writeRepoConfigStr(t, main, config)
	wt = filepath.Join(t.TempDir(), "wt")
	execGit(t, main, "worktree", "add", wt, "HEAD")
	return main, wt
}
