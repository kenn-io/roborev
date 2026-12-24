//go:build linux

package daemonapi

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/testenv"
	"go.kenn.io/roborev/internal/testutil"
)

func TestSandboxCleanupKeepsHostRuntime(t *testing.T) {
	if dataDir := os.Getenv("ROBOREV_TEST_HOST_RUNTIME_DATA"); dataDir != "" {
		t.Setenv("ROBOREV_DATA_DIR", dataDir)
		assert.Zero(t, CleanupZombieDaemons(DaemonEndpoint{}))
		return
	}

	t.Setenv("HOME", t.TempDir())
	dataDir := testenv.SetDataDir(t)
	testutil.ShortRuntimeDir(t)
	require.NoError(t, WriteRuntime(DaemonEndpoint{Network: "tcp", Address: "127.0.0.1:1"}, nil, "test", nil))
	path := RuntimePath()
	before, err := os.ReadFile(path)
	require.NoError(t, err)
	t.Setenv("ROBOREV_TEST_HOST_RUNTIME_DATA", dataDir)
	testutil.RunPIDNamespaceTest(t, nil, "")
	after, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, before, after)
}
