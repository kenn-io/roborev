package daemonapi

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/testutil"
)

func TestCheckTLSFiles(t *testing.T) {
	pki := testutil.NewDaemonTLSFiles(t)
	require.NoError(t, CheckTLSFiles(pki))
	require.NoError(t, CheckTLSFiles(config.DaemonTLSConfig{}), "nothing to load without ca_file")

	mismatched := pki
	mismatched.KeyFile = pki.ClientKeyFile
	require.ErrorContains(t, CheckTLSFiles(mismatched), "load daemon_tls server certificate")

	notPEM := pki
	notPEM.CAFile = filepath.Join(t.TempDir(), "ca.pem")
	require.NoError(t, os.WriteFile(notPEM.CAFile, []byte("not a certificate"), 0o600))
	require.ErrorContains(t, CheckTLSFiles(notPEM), "contains no PEM certificates")
}

func TestTLSFilesUnderHome(t *testing.T) {
	pki := testutil.NewDaemonTLSFiles(t)
	home := filepath.Dir(pki.KeyFile)
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	pki.KeyFile = "~/" + filepath.Base(pki.KeyFile)
	pki.ClientKeyFile = "~/" + filepath.Base(pki.ClientKeyFile)

	require.NoError(t, CheckTLSFiles(pki))

	_, err := LoadKeyPair("remote.cert_file", "~/"+filepath.Base(pki.CertFile),
		"remote.tls_key_file", pki.KeyFile)
	require.NoError(t, err)
}
