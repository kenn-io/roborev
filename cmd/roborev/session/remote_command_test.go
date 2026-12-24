package session

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/cmd/roborev/lifecycle"
	"go.kenn.io/roborev/internal/config"
)

func TestRemoteCommandsRejectLocalOperations(t *testing.T) {
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	require.NoError(t, os.WriteFile(config.GlobalConfigPath(), []byte("[remote_client]\nexternal_url='https://reviews.example.com/history'\n"), 0o600))
	old := lifecycle.ServerAddr
	lifecycle.ServerAddr = "https://reviews.example.com/history"
	t.Cleanup(func() { lifecycle.ServerAddr = old; lifecycle.ParsedServerEndpoint = nil })
	for _, name := range []string{"fix", "refine", "review", "daemon", "doctor"} {
		require.Error(t, validateRemoteCommand(name))
	}
	for _, name := range []string{"list", "show", "wait"} {
		require.NoError(t, validateRemoteCommand(name))
	}
}
