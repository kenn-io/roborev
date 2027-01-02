package daemon

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/testenv"
	"go.kenn.io/roborev/internal/testutil"
)

func writeMutualTLSClientConfig(t *testing.T, key string, settings config.DaemonTLSConfig) {
	t.Helper()
	contents := fmt.Sprintf(
		"auth_key = %q\n[daemon_tls]\nca_file = %q\nclient_cert_file = %q\nclient_key_file = %q\n",
		key, settings.CAFile, settings.ClientCertFile, settings.ClientKeyFile,
	)
	require.NoError(t, os.WriteFile(config.GlobalConfigPath(), []byte(contents), 0o600))
}

func TestAuthMutualTLSOnTCPListener(t *testing.T) {
	testenv.SetDataDir(t)
	testutil.ShortRuntimeDir(t)
	const key = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	daemonPKI := testutil.NewDaemonTLSFiles(t)
	writeMutualTLSClientConfig(t, key, daemonPKI)
	db, _ := testutil.OpenTestDBWithDir(t)
	cfg := config.DefaultConfig()
	cfg.AuthKey = key
	cfg.DaemonTLS = daemonPKI
	cfg.ServerAddr = "127.0.0.1:0"
	cfg.Web.Enabled = false
	server := NewServer(db, cfg, "")
	errCh, info := startServerAndWaitForRuntime(t, server)
	t.Cleanup(func() { stopTestServer(t, server, errCh) })
	tcp := info.Endpoints()[0]
	require.Equal(t, "tcp", tcp.Network)

	ping, err := daemonapi.ProbeDaemon(tcp, time.Second)
	require.NoError(t, err, "a client with the configured certificates sends the key over TCP")
	assert.True(t, ping.OK)

	t.Run("client trusting another CA", func(t *testing.T) {
		writeMutualTLSClientConfig(t, key, testutil.NewDaemonTLSFiles(t))
		_, err := daemonapi.ProbeDaemon(tcp, time.Second)
		var verifyErr *tls.CertificateVerificationError
		require.ErrorAs(t, err, &verifyErr)
		assert.True(t, daemonapi.IsDaemonAccessError(err), "a certificate problem must not look like a stopped daemon")
	})

	t.Run("client without a certificate reaches only liveness routes", func(t *testing.T) {
		pool := x509.NewCertPool()
		caPEM, err := os.ReadFile(daemonPKI.CAFile)
		require.NoError(t, err)
		require.True(t, pool.AppendCertsFromPEM(caPEM))
		client := &http.Client{Timeout: time.Second, Transport: &http.Transport{
			TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
		}}
		get := func(path string) int {
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://"+tcp.Address+path, nil)
			require.NoError(t, err)
			// The key alone does not stand in for the client certificate.
			req.Header.Set("Authorization", "Bearer "+key)
			resp, err := client.Do(req)
			require.NoError(t, err)
			resp.Body.Close()
			return resp.StatusCode
		}
		assert.Equal(t, http.StatusOK, get("/api/ping"))
		assert.Equal(t, http.StatusOK, get("/api/health"))
		assert.Equal(t, http.StatusUnauthorized, get("/api/status"))
	})

	t.Run("discovery over TCP reports a certificate problem", func(t *testing.T) {
		// Without the socket, discovery can only reach the TLS listener.
		require.Len(t, info.Endpoints(), 2)
		require.NoError(t, os.Remove(info.Endpoints()[1].Address))
		writeMutualTLSClientConfig(t, key, testutil.NewDaemonTLSFiles(t))
		_, err := daemonapi.GetAnyRunningDaemon()
		require.Error(t, err)
		assert.True(t, daemonapi.IsDaemonAccessError(err))
		assert.ErrorContains(t, err, "certificate")
	})
}

func TestTLSKeyFilesAreRefused(t *testing.T) {
	check := func(t *testing.T, setting, keyFile, reason string, load func() error) {
		t.Helper()
		err := load()
		require.ErrorContains(t, err, setting+": secretref: file: "+reason)
		assert.NotContains(t, err.Error(), keyFile)
	}
	settings := map[string]func(pki config.DaemonTLSConfig, keyFile string) error{
		"daemon_tls.key_file": func(pki config.DaemonTLSConfig, keyFile string) error {
			pki.KeyFile = keyFile
			return daemonapi.CheckTLSFiles(pki)
		},
		"daemon_tls.client_key_file": func(pki config.DaemonTLSConfig, keyFile string) error {
			pki.ClientKeyFile = keyFile
			return daemonapi.CheckTLSFiles(pki)
		},
		"remote.tls_key_file": func(pki config.DaemonTLSConfig, keyFile string) error {
			_, err := prepareRemoteStartup(config.RemoteConfig{
				Enabled: true, ExternalURL: "https://127.0.0.1:7443", Listen: "127.0.0.1:7443",
				CertFile: pki.CertFile, TLSKeyFile: keyFile,
				MaxHeaderBytes: 8192, MaxConcurrent: 2,
				ReadHeaderTimeout: "5s", ReadTimeout: "30s", RequestTimeout: "1m",
				Keys: []config.RemoteSigningKey{{
					ID: "reader", SecretEnv: "ROBOREV_TEST_SIGNING_KEY",
					Grants: []string{"history:read"}, AllRepos: true,
				}},
			})
			return err
		},
	}
	t.Setenv("ROBOREV_TEST_SIGNING_KEY", strings.Repeat("ab", 64))
	for setting, load := range settings {
		t.Run(setting+" missing", func(t *testing.T) {
			if runtime.GOOS == "windows" && setting == "remote.tls_key_file" {
				t.Skip("remote listener requires POSIX permissions")
			}
			pki := testutil.NewDaemonTLSFiles(t)
			keyFile := filepath.Join(filepath.Dir(pki.CAFile), "absent-key.pem")
			check(t, setting, keyFile, "file is missing", func() error { return load(pki, keyFile) })
		})
		t.Run(setting+" world-readable", func(t *testing.T) {
			if runtime.GOOS == "windows" || os.Geteuid() == 0 {
				t.Skip("needs POSIX modes on a file not owned by root")
			}
			pki := testutil.NewDaemonTLSFiles(t)
			keyFile := pki.KeyFile
			if setting == "daemon_tls.client_key_file" {
				keyFile = pki.ClientKeyFile
			}
			require.NoError(t, os.Chmod(keyFile, 0o644))
			check(t, setting, keyFile, "file must be", func() error { return load(pki, keyFile) })
		})
	}
}
