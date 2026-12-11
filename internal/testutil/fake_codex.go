package testutil

import (
	"encoding/json/v2"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// WriteFakeCodex installs a shell script named codex in dir that answers every
// review with ReviewFixtureJSON(summary), which must not contain a single quote.
// The script records its review arguments in argsPath.
func WriteFakeCodex(t testing.TB, dir, summary string) (cmdPath, argsPath string) {
	t.Helper()

	event, err := json.Marshal(map[string]any{
		"type": "item.completed",
		"item": map[string]string{"type": "agent_message", "text": string(ReviewFixtureJSON(summary))},
	})
	require.NoError(t, err)

	cmdPath = filepath.Join(dir, "codex")
	argsPath = filepath.Join(dir, "args.txt")
	// Only shell builtins, so the script runs with a minimal PATH.
	script := fmt.Sprintf(`#!/bin/sh
case "$*" in *--help*) echo 'usage --sandbox --ignore-user-config'; exit 0;; esac
echo "$@" > %q
while read -r _; do :; done
printf '%%s\n' '%s'
`, argsPath, event)
	require.NoError(t, os.WriteFile(cmdPath, []byte(script), 0o755))
	return cmdPath, argsPath
}
