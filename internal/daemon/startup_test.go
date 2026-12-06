package daemon

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
)

func TestPrepareStartupRejectsMissingCredentials(t *testing.T) {
	t.Run("missing TLS files", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "config.toml")
		body := fmt.Sprintf("[daemon_tls]\nca_file = %q\ncert_file = %q\nkey_file = %q\nclient_cert_file = %q\nclient_key_file = %q\n",
			filepath.Join(dir, "ca.pem"), filepath.Join(dir, "server.pem"), filepath.Join(dir, "server-key.pem"),
			filepath.Join(dir, "client.pem"), filepath.Join(dir, "client-key.pem"))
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
		_, remote, _ := remoteFixture(t)
		remote.Keys[0].SecretFile = filepath.Join(t.TempDir(), "missing.key")
		cfg := config.DefaultConfig()
		cfg.ServerAddr = "127.0.0.1:0"
		cfg.Remote = remote
		prepared, err := PrepareStartup(cfg)
		if prepared != nil {
			t.Cleanup(func() { _ = prepared.Close() })
		}
		require.ErrorContains(t, err, "signing files must be regular owner-only files")
	})
}
