//go:build linux

package lifecycle

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"go.kenn.io/roborev/internal/testutil"
)

func TestIsPIDAliveForUpdateRejectsUnreapedChild(t *testing.T) {
	pid, exit := testutil.StartLivenessChild(t)
	assert.Equal(t, updatePIDRoborev, identifyPIDForUpdate(pid))
	assert.True(t, isPIDAliveForUpdateDefault(pid))
	exit()
	assert.False(t, isPIDAliveForUpdateDefault(pid))
}
