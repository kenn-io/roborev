package clitest

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/testutil"
)

// StubRepoResolver implements RepoResolver for testing.
type StubRepoResolver struct {
	GitRoot    string
	GitErr     error
	Dir        string
	WorkingErr error
}

func (s *StubRepoResolver) RepoRoot() (string, error) {
	return s.GitRoot, s.GitErr
}

func (s *StubRepoResolver) WorkingDir() (string, error) {
	return s.Dir, s.WorkingErr
}

type configEnv struct {
	DataDir  string
	RepoDir  string
	Resolver *StubRepoResolver
}

func SetupConfigEnv(t *testing.T, globalTOML, localTOML string) configEnv {
	t.Helper()
	dataDir := t.TempDir()
	t.Setenv("ROBOREV_DATA_DIR", dataDir)

	if globalTOML != "" {
		globalPath := filepath.Join(dataDir, "config.toml")
		require.NoError(t, os.WriteFile(globalPath, []byte(globalTOML), 0o644), "write global config")
	}

	repoDir := testutil.NewGitRepo(t).Root
	if localTOML != "" {
		localPath := filepath.Join(repoDir, ".roborev.toml")
		require.NoError(t, os.WriteFile(localPath, []byte(localTOML), 0o644), "write local config")
	}

	resolver := &StubRepoResolver{}
	resolver.GitRoot = repoDir

	return configEnv{DataDir: dataDir, RepoDir: repoDir, Resolver: resolver}
}

// WriteFakeAgentBinary puts an executable named name in a fresh directory
// and returns that directory, for use as PATH.
func WriteFakeAgentBinary(t *testing.T, name string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, name)
	script := "#!/bin/sh\nexit 0\n"
	if runtime.GOOS == "windows" {
		path += ".cmd"
		script = "@echo off\r\nexit /b 0\r\n"
	}
	require.NoError(t, os.WriteFile(path, []byte(script), 0o755))
	return dir
}
