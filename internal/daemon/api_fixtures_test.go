package daemon

import (
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemonapi"
)

func testEndpoint(t *testing.T, rawURL string) daemonapi.DaemonEndpoint {
	t.Helper()
	ep, err := daemonapi.ParseEndpoint(strings.TrimPrefix(rawURL, "http://"))
	require.NoError(t, err)
	return ep
}

func writeAuthKeyConfig(t *testing.T, key string) {
	t.Helper()
	require.NoError(t, os.WriteFile(config.GlobalConfigPath(), []byte(`auth_key = "`+key+`"`), 0o600))
}

func stubIdentifyProcess(t *testing.T, stub func(int) daemonapi.ProcessIdentity) {
	t.Helper()
	orig := daemonapi.IdentifyProcess
	daemonapi.IdentifyProcess = stub
	t.Cleanup(func() { daemonapi.IdentifyProcess = orig })
}
