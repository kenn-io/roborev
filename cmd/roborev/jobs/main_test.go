package jobs

// NOTE: Tests in this package mutate package-level variables (ServerAddr,
// PollStartInterval, PollMaxInterval) and environment variables (ROBOREV_DATA_DIR).
// Do not use t.Parallel() in this package as it will cause race conditions.

import (
	"bytes"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/cmd/roborev/clitest"
	"go.kenn.io/roborev/internal/version"
)

func TestShowJobFlagRequiresArgument(t *testing.T) {
	// Setup mock daemon that responds to /api/status with version info
	md := clitest.NewMockDaemon(t, clitest.MockRefineHooks{
		OnStatus: func(w http.ResponseWriter, r *http.Request, state *clitest.MockRefineState) bool {
			json.NewEncoder(w).Encode(map[string]string{"version": version.Version})
			return true
		},
	})
	defer md.Close()

	// Create the show command and execute with --job but no argument
	cmd := ShowCmd()
	cmd.SetArgs([]string{"--job"})

	// Capture stderr where cobra writes errors
	var errBuf bytes.Buffer
	cmd.SetErr(&errBuf)
	cmd.SetOut(&errBuf)

	err := cmd.Execute()
	require.Error(t, err, "expected error when --job used without argument")
	assert.Contains(t, err.Error(), "--job requires a job ID argument")
}
