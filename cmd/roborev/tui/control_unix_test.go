//go:build !windows

package tui

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestControlSocketPermissions(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	socketPath := filepath.Join(tmpDir, "test.sock")

	cleanup, err := startControlListener(t.Context(),
		socketPath, newTestProgram(t),
	)
	require.NoError(t, err, "startControlListener")
	t.Cleanup(cleanup)

	info, err := os.Stat(socketPath)
	require.NoError(t, err, "stat socket")
	assert.NotZero(t, info.Mode().Type()&os.ModeSocket,
		"expected socket type, got %s", info.Mode().Type())
	perm := info.Mode().Perm()
	assert.Zero(t, perm&0o077,
		"socket permissions %o allow group/other access", perm)
}

func TestEnsureSocketDirTightensExistingDir(t *testing.T) {
	t.Parallel()
	socketDir := t.TempDir()

	// Simulate a pre-existing data directory created with 0755.
	require.NoError(t, os.Chmod(socketDir, 0o755))

	require.NoError(t, ensureSocketDir(socketDir))

	di, err := os.Stat(socketDir)
	require.NoError(t, err, "stat socket dir")
	assert.Equal(t, os.FileMode(0o700), di.Mode().Perm(),
		"socket directory should be tightened to 0700")
}

func TestRemoveStaleSocket_IncompatibleSocketRefused(t *testing.T) {
	t.Parallel()
	path := shortSocketPath(t, "dgram")
	// Create a DGRAM socket -- dial with STREAM will fail with a
	// non-ECONNREFUSED error, which should NOT be treated as stale.
	fd, err := syscall.Socket(
		syscall.AF_UNIX, syscall.SOCK_DGRAM, 0,
	)
	require.NoError(t, err, "create dgram socket fd")
	defer syscall.Close(fd)
	require.NoError(t,
		syscall.Bind(fd, &syscall.SockaddrUnix{Name: path}),
		"bind dgram socket")
	t.Cleanup(func() { os.Remove(path) })

	err = removeStaleSocket(t.Context(), path)
	require.Error(t, err,
		"expected error for incompatible socket")
	assert.FileExists(t, path,
		"incompatible socket should not be deleted")
}
