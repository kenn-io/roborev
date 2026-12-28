package lifecycle

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
)

func TestManagedDaemonFromConfig(t *testing.T) {
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	t.Setenv("ROBOREV_NO_AUTOSTART", "")
	_, managed := ManagedDaemon()
	assert.False(t, managed)
	require.NoError(t, os.WriteFile(filepath.Join(config.DataDir(), "config.toml"),
		[]byte("daemon_managed = true\ndaemon_service_unit = \"co.example.roborev\"\n"), 0o644))
	label, managed := ManagedDaemon()
	assert.True(t, managed)
	assert.Equal(t, "co.example.roborev", label)
}
