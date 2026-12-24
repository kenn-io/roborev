package main

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/cmd/roborev/clitest"
)

// runShowCmd executes showCmd() with the given args and returns captured stdout.
func runShowCmd(t *testing.T, args ...string) string {
	t.Helper()
	cmd := showCmd()
	cmd.SetArgs(args)
	return clitest.CaptureStdout(t, func() {
		err := cmd.Execute()
		require.NoError(t, err)
	})
}

func TestShortRef(t *testing.T) {
	const fullSHA = "8ef9037c1d2e3f4a5b6c7d8e9f0a1b2c3d4e5f60"
	tests := []struct {
		name string
		ref  string
		want string
	}{
		{"single SHA", fullSHA, "8ef9037"},
		{"SHA range", fullSHA + "..abcdef1234567890", "8ef9037..abcdef1"},
		{"symbolic endpoint", fullSHA + "..HEAD", "8ef9037..HEAD"},
		{"branch endpoint", fullSHA + "..feature/long-name", "8ef9037..feature/long-name"},
		{"revision suffix", fullSHA + "^..feature/long-name", "8ef9037^..feature/long-name"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, shortRef(tt.ref))
		})
	}
}
