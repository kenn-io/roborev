package main

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/testutil"
)

func TestCheckAgentsHonorsConfiguredCodexCommand(t *testing.T) {
	setupConfigEnv(t, "codex_cmd = 'codex-proxy'\n", "")
	t.Cleanup(testutil.MockExecutable(t, "codex", 1))
	t.Cleanup(testutil.MockExecutable(t, "codex-proxy", 1))

	cmd := checkAgentsCmd()
	cmd.SetArgs([]string{"--agent", "codex", "--timeout", "1"})
	output := captureOutput(t, cmd.Execute)

	assert.Regexp(t, `(?m)^  \? codex\s+codex-proxy \(`, output)
}

// TestCheckAgentsRunsStructuredAgentsThroughSchemaMode fakes a claude CLI that
// logs its arguments and either answers a schema call or, as an install
// without schema support does, rejects --json-schema while still answering a
// plain prompt.
func TestCheckAgentsRunsStructuredAgentsThroughSchemaMode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture is a POSIX shell script")
	}

	tests := []struct {
		name         string
		rejectSchema bool
		wantOutput   string
		wantErr      bool
	}{
		{name: "schema mode works", wantOutput: "OK ("},
		{name: "schema mode rejected", rejectSchema: true, wantOutput: "FAIL", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// The fake answers no capability probes, so the run must not be in
			// unsafe mode, which probes claude for --dangerously-skip-permissions.
			// Other tests in this package change the process-wide setting.
			originalUnsafe := agent.AllowUnsafeAgents()
			t.Cleanup(func() { agent.SetAllowUnsafeAgents(originalUnsafe) })
			agent.SetAllowUnsafeAgents(false)
			setupConfigEnv(t, "", "")
			binDir := t.TempDir()
			argsFile := filepath.Join(binDir, "args.log")
			script := "#!/bin/sh\n" +
				"cat >/dev/null\n" +
				"printf '%s\\n' \"$@\" >> '" + argsFile + "'\n" +
				"for a in \"$@\"; do\n" +
				"  if [ \"$a\" = --json-schema ]; then\n"
			if tt.rejectSchema {
				script += "    echo 'unknown option --json-schema' >&2\n    exit 1\n"
			} else {
				script += "    echo '{\"type\":\"result\",\"result\":\"{\\\"ok\\\":true}\"}'\n    exit 0\n"
			}
			script += "  fi\n" +
				"done\n" +
				"echo '{\"type\":\"result\",\"result\":\"OK\"}'\n"
			require.NoError(t, os.WriteFile(filepath.Join(binDir, "claude"), []byte(script), 0o755))
			t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

			cmd := checkAgentsCmd()
			cmd.SetArgs([]string{"--agent", "claude-code", "--timeout", "10"})
			var execErr error
			output := captureOutput(t, func() error {
				execErr = cmd.Execute()
				return nil
			})

			assert.Contains(t, output, tt.wantOutput)
			if tt.rejectSchema {
				assert.Contains(t, output, "unknown option --json-schema")
			}
			if tt.wantErr {
				require.Error(t, execErr)
			} else {
				require.NoError(t, execErr)
			}
			args, err := os.ReadFile(argsFile)
			require.NoError(t, err)
			lines := strings.Split(string(args), "\n")
			idx := slices.Index(lines, "--json-schema")
			require.GreaterOrEqual(t, idx, 0)
			require.Less(t, idx+1, len(lines))
			assert.JSONEq(t, string(smokeSchema), lines[idx+1])
		})
	}
}

func TestCheckAgentsDiscoversConfiguredACPAgent(t *testing.T) {
	setupConfigEnv(t, "[acp.goose]\ncommand = 'missing-goose-acp'\n", "")

	cmd := checkAgentsCmd()
	cmd.SetArgs([]string{"--agent", "acp.goose", "--timeout", "1"})
	output := captureOutput(t, cmd.Execute)

	assert.Regexp(t, `(?m)^  - acp\.goose\s+agent "acp\.goose" command "missing-goose-acp" unavailable:`, output)
	assert.Contains(t, output, "1 skipped")
}

func TestCheckAgentsDiscoversRepoACPAgentFromNestedDirectory(t *testing.T) {
	env := setupConfigEnv(t, "", "[acp.goose]\ncommand = 'missing-nested-goose-acp'\n")
	nested := filepath.Join(env.RepoDir, "nested", "directory")
	require.NoError(t, os.MkdirAll(nested, 0o755))
	t.Chdir(nested)

	cmd := checkAgentsCmd()
	cmd.SetArgs([]string{"--agent", "acp.goose", "--timeout", "1"})
	output := captureOutput(t, cmd.Execute)

	assert.Regexp(t, `(?m)^  - acp\.goose\s+agent "acp\.goose" command "missing-nested-goose-acp" unavailable:`, output)
	assert.Contains(t, output, "1 skipped")
}
