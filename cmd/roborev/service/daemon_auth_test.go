package service

import (
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemonapi"
)

func TestAuthDaemonRunRejectsBrokenConfig(t *testing.T) {
	for _, tc := range []struct{ name, contents string }{
		{"syntax", `auth_key = secret-never-print`},
		{"invalid key", `auth_key = "bad key"`},
		{"short key", `auth_key = "a"`},
		{"missing", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("ROBOREV_DATA_DIR", dir)
			path := filepath.Join(dir, "daemon.toml")
			if tc.name != "missing" {
				require.NoError(t, os.WriteFile(path, []byte(tc.contents), 0o600))
			}
			cmd := daemonRunCmd()
			cmd.SetArgs([]string{"--config", path, "--db", dir}) // Directory prevents starting if config is ignored.
			err := cmd.Execute()
			require.Error(t, err)
			assert.Contains(t, err.Error(), "config")
			assert.NotContains(t, err.Error(), "secret-never-print")
		})
	}
}

func TestAuthStatusReportsConfigFailure(t *testing.T) {
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	require.NoError(t, os.WriteFile(config.GlobalConfigPath(), []byte(`auth_key = broken-secret`), 0o600))
	cmd := StatusCmd()
	cmd.SilenceUsage = true
	cmd.SilenceErrors = true
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	require.ErrorIs(t, cmd.Execute(), daemonapi.ErrClientConfig)
}
