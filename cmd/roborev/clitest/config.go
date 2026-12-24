package clitest

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testenv"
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

func SetupClaudeKeyRecorder(t *testing.T, result string) string {
	t.Helper()
	t.Setenv("CLAUDE_RESULT", strconv.Quote(result))
	if runtime.GOOS == "windows" {
		t.Skip("test uses a shell script")
	}
	dataDir := testenv.SetDataDir(t)
	t.Setenv("ANTHROPIC_API_KEY", "")
	originalKey := agent.AnthropicAPIKey()
	agent.SetAnthropicAPIKey("")
	t.Cleanup(func() { agent.SetAnthropicAPIKey(originalKey) })

	keyFile := filepath.Join(dataDir, "received-key")
	t.Setenv("CLAUDE_KEY_FILE", keyFile)
	claude := filepath.Join(dataDir, "claude")
	require.NoError(t, os.WriteFile(claude, []byte(`#!/bin/sh
if [ "$1" = "--help" ]; then
  echo 'usage: claude --tools --bare --dangerously-skip-permissions'
  exit 0
fi
cat >/dev/null
printf '%s' "$ANTHROPIC_API_KEY" > "$CLAUDE_KEY_FILE"
printf '{"type":"result","result":%s}\n' "$CLAUDE_RESULT"
`), 0o700))
	require.NoError(t, os.WriteFile(config.GlobalConfigPath(), []byte(
		"claude_code_cmd = "+strconv.Quote(claude)+"\nanthropic_api_key = \"configured-test-key\"\n"), 0o600))
	return keyFile
}

func SetupConfigFile(t *testing.T) string {
	t.Helper()
	return filepath.Join(t.TempDir(), "config.toml")
}

func SetupExperimentServer(t *testing.T) (*storage.DB, *storage.Repo, *httptest.Server) {
	t.Helper()
	db := testutil.OpenTestDB(t)
	repo := testutil.CreateTestRepo(t, db)
	server := daemon.NewServer(db, config.DefaultConfig(), "")
	t.Cleanup(func() { _ = server.Close() })
	httpServer := httptest.NewServer(server.Handler())
	t.Cleanup(httpServer.Close)
	PatchServerAddr(t, httpServer.URL)
	return db, repo, httpServer
}
