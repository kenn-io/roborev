package setup

import (
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/cmd/roborev/clitest"
)

func TestInitBadGlobalConfigHint(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		args       []string
	}{
		{"default", "[broken", []string{}},
		{"no daemon", "[broken", []string{"--no-daemon"}},
		{"missing key", fmt.Sprintf("auth_key_file = %q", filepath.Join(t.TempDir(), "missing")), []string{"--no-daemon"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clitest.InitNoDaemonSetup(t)
			path := clitest.SetupBadGlobalConfig(t, tc.body)
			output := clitest.CaptureStdout(t, func() {
				require.NoError(t, runInit(tc.args...))
			})
			assert.Contains(t, output, "Hint: fix "+path)
			assert.Contains(t, output, "Fix the problem above, then run the same 'roborev init' command again.")
			assert.NotContains(t, output, "roborev daemon start")
		})
	}
}
