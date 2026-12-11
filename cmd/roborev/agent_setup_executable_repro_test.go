package main

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAgentSetupCodexExecutableRequiresCodexAgent(t *testing.T) {
	fakeAgent(t, "claude")
	for _, tc := range []struct {
		name string
		args []string
	}{
		{name: "omitted"},
		{name: "empty", args: []string{"--agent", ""}},
		{name: "other agent", args: []string{"--agent", "claude"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := append([]string{"--check", "--codex-executable", "/example/codex"}, tc.args...)
			_, err := runSetup(args...)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "--codex-executable")
			assert.Contains(t, err.Error(), "--agent")
		})
	}
}
