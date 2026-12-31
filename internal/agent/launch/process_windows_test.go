//go:build windows

package launch

import (
	"os/exec"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testCreateNoWindow = 0x08000000

func TestConfigureSubprocessHidesConsole(t *testing.T) {
	cmd := exec.CommandContext(t.Context(), "git", "status")
	_ = ConfigureSubprocess(t.Context(), cmd)
	require.NotNil(t, cmd.SysProcAttr)
	assert.NotZero(t, cmd.SysProcAttr.CreationFlags&testCreateNoWindow)
}
