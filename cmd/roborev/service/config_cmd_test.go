package service

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/cmd/roborev/cli"
	"go.kenn.io/roborev/cmd/roborev/clitest"
)

func TestDaemonRunBadGlobalConfigHint(t *testing.T) {
	path := clitest.SetupConfigFile(t)
	require.NoError(t, os.WriteFile(path, []byte("[broken"), 0o600))
	cmd := daemonRunCmd()
	cmd.SetArgs([]string{"--config", path})
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	var exit *cli.ExitError
	require.ErrorAs(t, cmd.Execute(), &exit)
	assert.Equal(t, "fix "+path+" and try again", exit.Hint)
}
