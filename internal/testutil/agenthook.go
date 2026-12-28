package testutil

import (
	"encoding/json/v2"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	kitagenthook "go.kenn.io/kit/agenthook"
)

// AssertQwenHookCommands checks every registered hook's executable and arguments
// in Qwen's native format: separate fields on Windows, a shell command elsewhere.
func AssertQwenHookCommands(t *testing.T, data []byte, executable string, arguments ...string) {
	t.Helper()
	var config struct {
		Hooks map[string][]struct {
			Hooks []struct {
				Command string   `json:"command"`
				Args    []string `json:"args"`
			} `json:"hooks"`
		} `json:"hooks"`
	}
	require.NoError(t, json.Unmarshal(data, &config))
	require.NotEmpty(t, config.Hooks)
	command, err := kitagenthook.BuildCommand(executable, arguments...)
	require.NoError(t, err)
	for event, groups := range config.Hooks {
		require.NotEmpty(t, groups, event)
		for _, group := range groups {
			require.NotEmpty(t, group.Hooks, event)
			for _, hook := range group.Hooks {
				if runtime.GOOS == "windows" {
					assert.Equal(t, executable, hook.Command, event)
					assert.Equal(t, arguments, hook.Args, event)
				} else {
					assert.Equal(t, command.POSIX, hook.Command, event)
					assert.Nil(t, hook.Args, event)
				}
			}
		}
	}
}
