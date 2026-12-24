package main

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/cmd/roborev/clitest"
	"go.kenn.io/roborev/cmd/roborev/lifecycle"
)

func TestNewMockDaemonReplacesEndpointFromEarlierServerFlag(t *testing.T) {
	origServerAddr, origParsedServerEndpoint := lifecycle.ServerAddr, lifecycle.ParsedServerEndpoint
	t.Cleanup(func() {
		lifecycle.ServerAddr, lifecycle.ParsedServerEndpoint = origServerAddr, origParsedServerEndpoint
	})
	// An earlier command run with --server leaves its parsed endpoint behind.
	root := newRootCmd()
	root.SetArgs([]string{"--server", "http://127.0.0.1:1", "version"})
	require.NoError(t, root.Execute())
	require.NotNil(t, lifecycle.ParsedServerEndpoint)

	md := clitest.NewMockDaemon(t, clitest.MockRefineHooks{})

	assert.Equal(t, md.Server.URL, lifecycle.GetDaemonEndpoint().BaseURL())
}
