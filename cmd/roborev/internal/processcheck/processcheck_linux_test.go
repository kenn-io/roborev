//go:build linux

package processcheck

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"go.kenn.io/roborev/internal/testutil"
)

func TestIsPIDAliveForUpdateRejectsUnreapedChild(t *testing.T) {
	pid, exit := testutil.StartLivenessChild(t)
	assert.Equal(t, updatePIDRoborev, identifyPIDForUpdate(pid))
	assert.True(t, IsDaemonAlive(pid))
	exit()
	assert.False(t, IsDaemonAlive(pid))
}
