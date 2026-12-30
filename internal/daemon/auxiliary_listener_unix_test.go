//go:build !windows

package daemon

import (
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/testutil"
)

func TestListenAuxiliaryEndpointForTCP(t *testing.T) {
	testutil.ShortRuntimeDir(t)

	listener, endpoint, err := listenAuxiliaryEndpoint(t.Context(), daemonapi.DaemonEndpoint{
		Network: "tcp",
		Address: "127.0.0.1:7373",
	})
	require.NoError(t, err)
	require.NotNil(t, listener)
	require.NotNil(t, endpoint)
	t.Cleanup(func() { require.NoError(t, listener.Close()) })

	assert.Equal(t, "unix", endpoint.Network)
	info, err := os.Stat(endpoint.Address)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())

	dirInfo, err := os.Stat(filepath.Dir(endpoint.Address))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o700), dirInfo.Mode().Perm())
}

func TestListenUnixEndpointKeepsRegularFile(t *testing.T) {
	path := filepath.Join(testutil.ShortRuntimeDir(t), "notes.txt")
	require.NoError(t, os.WriteFile(path, []byte("my notes"), 0o600))

	_, err := listenUnixEndpoint(t.Context(), daemonapi.DaemonEndpoint{Network: "unix", Address: path})

	require.ErrorContains(t, err, path)
	content, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, "my notes", string(content))
}

func TestListenUnixEndpointKeepsLiveSocket(t *testing.T) {
	path := filepath.Join(testutil.ShortRuntimeDir(t), "daemon.sock")
	first, err := listenUnixEndpoint(t.Context(), daemonapi.DaemonEndpoint{Network: "unix", Address: path})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, first.Close()) })

	_, err = listenUnixEndpoint(t.Context(), daemonapi.DaemonEndpoint{Network: "unix", Address: path})

	require.ErrorContains(t, err, path)
	conn, err := (&net.Dialer{}).DialContext(t.Context(), "unix", path)
	require.NoError(t, err, "the first daemon must stay reachable")
	require.NoError(t, conn.Close())
}

func TestListenUnixEndpointThroughSymlinkedDirectory(t *testing.T) {
	dir := testutil.ShortRuntimeDir(t)
	target, link := filepath.Join(dir, "private"), filepath.Join(dir, "link")
	require.NoError(t, os.Mkdir(target, 0o700))
	require.NoError(t, os.Symlink(target, link))
	ep := daemonapi.DaemonEndpoint{Network: "unix", Address: filepath.Join(link, "daemon.sock")}
	cfg := config.DefaultConfig()
	cfg.ServerAddr = "unix://" + ep.Address
	_, err := PrepareStartup(cfg)
	require.NoError(t, err)

	listener, err := listenUnixEndpoint(t.Context(), ep)
	require.NoError(t, err)

	conn, err := (&net.Dialer{}).DialContext(t.Context(), "unix", ep.Address)
	require.NoError(t, err, "clients use the configured path")
	require.NoError(t, conn.Close())
	require.NoError(t, listener.Close())
	assert.NoFileExists(t, ep.Address)
}

func TestListenUnixEndpointReplacesStaleSocket(t *testing.T) {
	path := filepath.Join(testutil.ShortRuntimeDir(t), "daemon.sock")
	crashed, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	require.NoError(t, err)
	crashed.SetUnlinkOnClose(false)
	require.NoError(t, crashed.Close())
	require.FileExists(t, path)

	listener, err := listenUnixEndpoint(t.Context(), daemonapi.DaemonEndpoint{Network: "unix", Address: path})

	require.NoError(t, err)
	require.NoError(t, listener.Close())
}

func TestListenAuxiliaryEndpointSkipsUnixPrimary(t *testing.T) {
	testutil.ShortRuntimeDir(t)

	listener, endpoint, err := listenAuxiliaryEndpoint(t.Context(), daemonapi.DaemonEndpoint{
		Network: "unix",
		Address: daemonapi.DefaultSocketPath(),
	})

	require.NoError(t, err)
	assert.Nil(t, listener)
	assert.Nil(t, endpoint)
}

func TestListenAuxiliaryEndpointIsolatesDataDirectories(t *testing.T) {
	testutil.ShortRuntimeDir(t)
	primary := daemonapi.DaemonEndpoint{Network: "tcp", Address: "127.0.0.1:7373"}

	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	firstListener, firstEndpoint, err := listenAuxiliaryEndpoint(t.Context(), primary)
	require.NoError(t, err)
	require.NotNil(t, firstListener)
	require.NotNil(t, firstEndpoint)
	t.Cleanup(func() { require.NoError(t, firstListener.Close()) })

	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	secondListener, secondEndpoint, err := listenAuxiliaryEndpoint(t.Context(), primary)
	require.NoError(t, err)
	require.NotNil(t, secondListener)
	require.NotNil(t, secondEndpoint)
	t.Cleanup(func() { require.NoError(t, secondListener.Close()) })

	assert.NotEqual(t, firstEndpoint.Address, secondEndpoint.Address)
}
