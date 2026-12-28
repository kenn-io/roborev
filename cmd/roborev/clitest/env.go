package clitest

import (
	"os"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func AssertSameDirectory(t *testing.T, expected, actual string) {
	t.Helper()
	wantInfo, err := os.Stat(expected)
	require.NoError(t, err, "stat expected dir %q", expected)
	gotInfo, err := os.Stat(actual)
	require.NoError(t, err, "stat actual dir %q", actual)
	assert.True(t, os.SameFile(wantInfo, gotInfo), "expected directory %q, got %q", expected, actual)
}

func EnvLookup(env []string, key string) (string, bool) {
	for _, entry := range env {
		k, v, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		if (runtime.GOOS == "windows" && strings.EqualFold(k, key)) || k == key {
			return v, true
		}
	}
	return "", false
}
