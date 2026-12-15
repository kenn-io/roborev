package daemon

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDiscoverPATHKeepsConcurrentWindowsRefresh(t *testing.T) {
	initial, first, second := t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("PATH", initial)
	current := strings.Join([]string{initial, second, first}, string(os.PathListSeparator))
	cache := &agentHealthCache{probePATH: func(context.Context) (string, error) {
		// The first refresh returns its snapshot after a second refresh has added a directory.
		require.NoError(t, os.Setenv("PATH", current))
		return initial + string(os.PathListSeparator) + first, nil
	}}
	require.NoError(t, cache.discoverPATH(t.Context()))
	assert.Equal(t, current, os.Getenv("PATH"))
}
