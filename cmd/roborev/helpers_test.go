package main

import (
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/cmd/roborev/clitest"
)

// runShowCmd executes showCmd() with the given args and returns captured stdout.
func runShowCmd(t *testing.T, args ...string) string {
	t.Helper()
	cmd := showCmd()
	cmd.SetArgs(args)
	return clitest.CaptureStdout(t, func() {
		err := cmd.Execute()
		require.NoError(t, err)
	})
}

func runForStdout(t *testing.T, cmd *cobra.Command, args ...string) string {
	t.Helper()
	cmd.SetArgs(args)
	var err error
	out, stderr := clitest.CaptureStdoutStderr(t, func() { err = cmd.ExecuteContext(t.Context()) })
	require.NoError(t, err)
	assert.Empty(t, stderr)
	return out
}
