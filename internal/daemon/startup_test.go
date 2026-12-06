package daemon

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/roborev/internal/config"
)

func TestPrepareStartupRejectsMissingCredentials(t *testing.T) {
	for _, tc := range []struct {
		name        string
		config      func(string) string
		wantError   string
		skipWindows bool
	}{
		{
			name: "missing TLS files",
			config: func(dir string) string {
				return fmt.Sprintf("[daemon_tls]\nca_file = %q\ncert_file = %q\nkey_file = %q\nclient_cert_file = %q\nclient_key_file = %q\n",
					filepath.Join(dir, "ca.pem"), filepath.Join(dir, "server.pem"), filepath.Join(dir, "server-key.pem"),
					filepath.Join(dir, "client.pem"), filepath.Join(dir, "client-key.pem"))
			},
			wantError: "load daemon_tls server certificate",
		},
		{
			name: "missing remote signing secret",
			config: func(string) string {
				return `[remote]
enabled = true
listen = "127.0.0.1:0"
external_url = "https://reviews.example.test"
trusted_proxy = true
max_header_bytes = 8192
max_concurrent = 2
read_header_timeout = "5s"
read_timeout = "30s"
request_timeout = "1m"

[[remote.keys]]
id = "reader"
secret_env = "ROBOREV_TEST_MISSING_REMOTE_SECRET"
grants = ["history:read"]
all_repos = true
`
			},
			wantError:   "signing secret",
			skipWindows: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.skipWindows && runtime.GOOS == "windows" {
				t.Skip("remote listener requires POSIX signing files")
			}
			dir := t.TempDir()
			t.Setenv("ROBOREV_TEST_MISSING_REMOTE_SECRET", "")
			path := filepath.Join(dir, "config.toml")
			require.NoError(t, os.WriteFile(path, []byte(tc.config(dir)), 0600))
			cfg, err := config.LoadGlobalFrom(path)
			require.NoError(t, err)
			cfg.ServerAddr = "127.0.0.1:0"
			prepared, err := PrepareStartup(cfg)
			if prepared != nil {
				t.Cleanup(func() { _ = prepared.Close() })
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantError)
		})
	}
}
