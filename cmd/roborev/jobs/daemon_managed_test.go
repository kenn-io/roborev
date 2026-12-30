package jobs

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/cmd/roborev/clitest"
	"go.kenn.io/roborev/cmd/roborev/lifecycle"
)

func TestListManagedDaemonDownStillFails(t *testing.T) {
	// The push and checkout gates read review state through `roborev list`.
	starts, _ := clitest.ManagedNoRuntime(t, "")
	cmd := ListCmd()
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs([]string{"--json"})
	require.ErrorIs(t, cmd.Execute(), lifecycle.ErrManagedDaemonDown)
	assert.Zero(t, *starts)
}
