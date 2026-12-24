package main

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/cmd/roborev/lifecycle"
	"go.kenn.io/roborev/cmd/roborev/session"
	"go.kenn.io/roborev/internal/config"
)

func TestRemoteCLIPureCommandsDoNotNeedDaemonCredentials(t *testing.T) {
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	require.NoError(t, os.WriteFile(config.GlobalConfigPath(), []byte("[remote_client]\nexternal_url='https://reviews.example.com/history'\n"), 0o600))
	oldAddr, oldEndpoint := lifecycle.ServerAddr, lifecycle.ParsedServerEndpoint
	t.Cleanup(func() { lifecycle.ServerAddr, lifecycle.ParsedServerEndpoint = oldAddr, oldEndpoint })
	for _, args := range [][]string{{"help", "version"}, {"version"}, {"completion", "bash"}, {"completion", "zsh"}, {"completion", "fish"}, {"completion", "powershell"}} {
		t.Run(strings.Join(args, "_"), func(t *testing.T) {
			root := &cobra.Command{Use: "roborev", PersistentPreRunE: func(cmd *cobra.Command, _ []string) error {
				return session.ValidateRemoteCommandFor(cmd)
			}}
			root.PersistentFlags().StringVar(&lifecycle.ServerAddr, "server", "", "daemon endpoint")
			root.AddCommand(versionCmd())
			var output bytes.Buffer
			root.SetOut(&output)
			root.SetErr(&output)
			root.SetArgs(append([]string{"--server", "https://reviews.example.com/history"}, args...))
			require.NoError(t, root.Execute())
			assert.NotEmpty(t, output.String())
		})
	}
}

func TestSigningInitWritesPrivateNewFiles(t *testing.T) {
	key := filepath.Join(t.TempDir(), "reader.key")
	cmd := signingInitCmd()
	cmd.SetArgs([]string{"--secret-file", key})
	if runtime.GOOS == "windows" {
		require.Error(t, cmd.Execute())
		assert.NoFileExists(t, key)
		return
	}
	require.NoError(t, cmd.Execute())
	info, err := os.Stat(key)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	require.Error(t, cmd.Execute(), "an existing key file is never overwritten")
}
