package setup

import (
	"net/url"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/cmd/roborev/clitest"
	"go.kenn.io/roborev/cmd/roborev/lifecycle"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/testenv"
)

func TestDaemonStartAdvice(t *testing.T) {
	const escaped = `roborev@my\x2dproject.service`
	for _, tc := range []struct{ name, unit, command, advice string }{
		{"unmanaged", "", "roborev daemon start", "run roborev daemon start"},
		{"server", "", "", "--server"},
		{"managed", "", "", "start the daemon through its service manager"},
		{"plain unit", "example.service", lifecycle.ServiceStartCommand + " " + lifecycle.ServiceUnit("example.service"), ""},
		{"escaped unit", escaped, lifecycle.ServiceStartCommand + " '" + lifecycle.ServiceUnit(escaped) + "'", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clitest.ManagedNoRuntime(t, tc.unit)
			if tc.name == "unmanaged" {
				t.Setenv("ROBOREV_NO_AUTOSTART", "")
			}
			if tc.name == "server" {
				lifecycle.ServerAddr = "http://127.0.0.1:1"
			}
			command, advice := lifecycle.DaemonStartAdvice()
			assert.Equal(t, tc.command, command)
			if tc.unit != "" {
				assert.Equal(t, "run "+tc.command, advice)
			} else {
				assert.Contains(t, advice, tc.advice)
			}
			if tc.name == "unmanaged" || tc.name == "managed" {
				q := checkDaemon(lifecycle.ErrDaemonNotRunning)
				assert.Equal(t, tc.command, q.FixCommand)
				fix := checkDoctorDaemon(&doctorEnv{pingErr: lifecycle.ErrDaemonNotRunning})[0].Fix
				if command == "" {
					assert.Contains(t, q.Details, advice)
					assert.Equal(t, advice, fix)
				} else {
					assert.Equal(t, command, fix)
				}
			}
		})
	}
	t.Run("refused key", func(t *testing.T) {
		clitest.IsolateDaemonSelection(t)
		t.Setenv("ROBOREV_NO_AUTOSTART", "")
		lifecycle.ServerAddr = "http://127.0.0.1:7373"
		q := checkDaemon(&url.Error{Op: "Get", URL: lifecycle.ServerAddr + "/api/ping", Err: daemonapi.ErrDaemonAccessDenied})
		assert.Contains(t, q.Details, "refused the key")
		assert.NotContains(t, q.Details, "/api/ping")
		assert.Equal(t, daemonapi.LocalAuthKeyHint, q.FixCommand)
	})
}

func TestDoctorNamesStoppedDaemonStartupLog(t *testing.T) {
	testenv.SetDataDir(t)
	t.Setenv("ROBOREV_NO_AUTOSTART", "")
	logPath := lifecycle.DaemonStderrLogPath()
	require.NoError(t, os.MkdirAll(filepath.Dir(logPath), 0o700))
	require.NoError(t, os.WriteFile(logPath, []byte("Error: synthetic startup failure\n"), 0o600))

	checks := checkDoctorDaemon(loadDoctorEnv(t.Context(), "", newDoctorDaemon(lifecycle.GetDaemonEndpoint())))

	require.Len(t, checks, 1)
	assert.Contains(t, checks[0].Details, "startup log: "+logPath)
}
