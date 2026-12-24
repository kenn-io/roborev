package daemon

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
)

func TestPrepareStartupRejectsMissingCredentials(t *testing.T) {
	t.Run("missing TLS files", func(t *testing.T) {
		dir := t.TempDir()
		clientPKI := newTestPKI(t)
		path := filepath.Join(dir, "config.toml")
		body := fmt.Sprintf("[daemon_tls]\nca_file = %q\ncert_file = %q\nkey_file = %q\nclient_cert_file = %q\nclient_key_file = %q\n",
			clientPKI.CAFile, filepath.Join(dir, "server.pem"), filepath.Join(dir, "server-key.pem"),
			clientPKI.ClientCertFile, clientPKI.ClientKeyFile)
		require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
		cfg, err := config.LoadGlobalFrom(path)
		require.NoError(t, err)
		cfg.ServerAddr = "127.0.0.1:0"
		prepared, err := PrepareStartup(cfg)
		if prepared != nil {
			t.Cleanup(func() { _ = prepared.Close() })
		}
		require.ErrorContains(t, err, "load daemon_tls server certificate")
	})
	t.Run("missing remote signing secret", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("remote signing files require POSIX permissions")
		}
		remote := config.RemoteConfig{
			Enabled:           true,
			ExternalURL:       "https://reviews.example.com",
			TrustedProxy:      true,
			MaxHeaderBytes:    8192,
			MaxConcurrent:     1,
			ReadHeaderTimeout: "5s",
			ReadTimeout:       "30s",
			RequestTimeout:    "1m",
			Keys: []config.RemoteSigningKey{{
				ID:         "reader",
				SecretFile: filepath.Join(t.TempDir(), "missing.key"),
				Grants:     []string{"history:read"},
				AllRepos:   true,
			}},
		}
		cfg := config.DefaultConfig()
		cfg.ServerAddr = "127.0.0.1:0"
		cfg.Remote = remote
		prepared, err := PrepareStartup(cfg)
		if prepared != nil {
			t.Cleanup(func() { _ = prepared.Close() })
		}
		require.ErrorContains(t, err, "signing secret_file")
	})
}

func TestPrepareStartupValidatesClientTLSOnlyForTCP(t *testing.T) {
	t.Run("TCP rejects missing client certificate", func(t *testing.T) {
		dir := t.TempDir()
		cfg := config.DefaultConfig()
		cfg.ServerAddr = "127.0.0.1:0"
		cfg.DaemonTLS = config.DaemonTLSConfig{CAFile: filepath.Join(dir, "ca.pem"), ClientCertFile: filepath.Join(dir, "client.pem"), ClientKeyFile: filepath.Join(dir, "client-key.pem")}
		_, err := PrepareStartup(cfg)
		require.ErrorContains(t, err, "load daemon_tls client certificate")
	})
	t.Run("Unix permits unused client TLS files and missing private directory", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("Unix sockets are not supported on Windows")
		}
		dir, err := os.MkdirTemp("/tmp", "rr-start-*")
		require.NoError(t, err)
		t.Cleanup(func() { _ = os.RemoveAll(dir) })
		socketDir := filepath.Join(dir, "private")
		cfg := config.DefaultConfig()
		cfg.ServerAddr = "unix://" + filepath.Join(socketDir, "daemon.sock")
		cfg.DaemonTLS = config.DaemonTLSConfig{
			CAFile:         filepath.Join(dir, "ca.pem"),
			ClientCertFile: filepath.Join(dir, "client.pem"),
			ClientKeyFile:  filepath.Join(dir, "client-key.pem"),
		}
		prepared, err := PrepareStartup(cfg)
		require.NoError(t, err)
		require.NoError(t, prepared.Close())
		assert.NoDirExists(t, socketDir)
		assert.NoFileExists(t, filepath.Join(socketDir, "daemon.sock"))
	})
}

func TestPrepareStartupRejectsRegularFileAsSocket(t *testing.T) {
	path := filepath.Join(setShortRuntimeDir(t), "notes.txt")
	require.NoError(t, os.WriteFile(path, nil, 0o600))
	cfg := config.DefaultConfig()
	cfg.ServerAddr = "unix://" + path

	_, err := PrepareStartup(cfg)

	require.ErrorContains(t, err, "is not a socket")
}

func TestPrepareStartupRejectsSymlinkedSocketDirectory(t *testing.T) {
	dir := setShortRuntimeDir(t)
	target := filepath.Join(dir, "private")
	require.NoError(t, os.Mkdir(target, 0o700))
	link := filepath.Join(dir, "link")
	require.NoError(t, os.Symlink(target, link))
	cfg := config.DefaultConfig()
	cfg.ServerAddr = "unix://" + filepath.Join(link, "daemon.sock")

	_, err := PrepareStartup(cfg)

	require.ErrorContains(t, err, "is a symlink")
}

func TestPrepareStartupRejectsUnsafeExistingSocketDirectory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix sockets are not supported on Windows")
	}
	dir, err := os.MkdirTemp("/tmp", "rr-start-*")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socketDir := filepath.Join(dir, "shared")
	require.NoError(t, os.Mkdir(socketDir, 0o755))
	require.NoError(t, os.Chmod(socketDir, 0o755))
	t.Cleanup(func() { _ = os.Chmod(socketDir, 0o700) })
	socketPath := filepath.Join(socketDir, "daemon.sock")
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", socketPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close(); _ = os.Remove(socketPath) })
	cfg := config.DefaultConfig()
	cfg.ServerAddr = "unix://" + socketPath
	_, err = PrepareStartup(cfg)
	require.ErrorContains(t, err, "is not mode 0700")
	entries, err := os.ReadDir(socketDir)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	assert.Equal(t, "daemon.sock", entries[0].Name())
	info, err := os.Lstat(socketPath)
	require.NoError(t, err)
	assert.NotZero(t, info.Mode()&os.ModeSocket)
}
