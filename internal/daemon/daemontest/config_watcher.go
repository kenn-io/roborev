package daemontest

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
)

// StaticConfig is a ConfigGetter that always returns the same config.
type StaticConfig struct{ cfg *config.Config }

func NewStaticConfig(cfg *config.Config) *StaticConfig { return &StaticConfig{cfg: cfg} }

func (sc *StaticConfig) Config() *config.Config { return sc.cfg }

func WriteTestFile(t *testing.T, path, content string) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
}
