package main

import (
	"fmt"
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

func missingGooseConfig(t *testing.T) string {
	return fmt.Sprintf("[acp.goose]\ncommand = %q\n", filepath.Join(t.TempDir(), "missing-goose-acp"))
}

func TestCheckAgentsRejectsUnknownAgent(t *testing.T) {
	setupConfigEnv(t, missingGooseConfig(t), "")
	cmd := checkAgentsCmd()
	cmd.SetArgs([]string{"--agent", "claud"})

	var unknown *agent.UnknownAgentError
	require.ErrorAs(t, cmd.Execute(), &unknown)
	assert.Equal(t, "claud", unknown.Name)
	assert.Contains(t, unknown.Known, "claude-code")
	assert.Contains(t, unknown.Known, "acp.goose")
}

func TestCheckAgentsEmptyAndOmittedAgent(t *testing.T) {
	// Windows can refresh PATH on a lookup miss. Keep only a built-in
	// and a configured agent, both pointing at nonexistent files.
	for _, name := range agent.Available() {
		if name == "codex" || name == "test" {
			continue
		}
		a, err := agent.Get(name)
		require.NoError(t, err)
		agent.Unregister(name)
		t.Cleanup(func() { agent.Register(a) })
	}
	cfg := fmt.Sprintf("codex_cmd = %q\n", filepath.Join(t.TempDir(), "missing-codex"))
	setupConfigEnv(t, cfg+missingGooseConfig(t), "")

	cmd := checkAgentsCmd()
	cmd.SetArgs([]string{"--agent="})
	var unknown *agent.UnknownAgentError
	require.ErrorAs(t, cmd.Execute(), &unknown)
	assert.Empty(t, unknown.Name)
	require.ElementsMatch(t, []string{"codex", "acp.goose"}, unknown.Known)

	cmd = checkAgentsCmd()
	cmd.SetArgs([]string{})
	output := captureOutput(t, cmd.Execute)
	for _, name := range unknown.Known {
		assert.Contains(t, output, "  - "+name+" ")
	}
}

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
			// The fake's --help lists no flags, so the run must not be in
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
			cmd.SetArgs([]string{"--agent", "claude", "--timeout", "10"})
			var execErr error
			output := captureOutput(t, func() error {
				execErr = cmd.Execute()
				return nil
			})

			assert.Contains(t, output, tt.wantOutput)
			assert.Contains(t, output, "? claude-code")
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
	setupConfigEnv(t, missingGooseConfig(t), "")

	cmd := checkAgentsCmd()
	cmd.SetArgs([]string{"--agent", "acp.goose", "--timeout", "1"})
	output := captureOutput(t, cmd.Execute)

	assert.Regexp(t, `(?m)^  - acp\.goose\s+agent "acp\.goose" command ".*missing-goose-acp" unavailable:`, output)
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

func mockCodexArgs(t *testing.T, response string) string {
	t.Helper()
	log := filepath.Join(t.TempDir(), "args")
	t.Setenv("CODEX_ARGS_FILE", log)
	t.Cleanup(testutil.MockBinaryInPath(t, "codex", `#!/bin/sh
case "$*" in
  *--help*) echo "usage --sandbox --ignore-user-config --dangerously-bypass-approvals-and-sandbox"; exit 0;;
esac
printf '%s\n' "$@" > "$CODEX_ARGS_FILE"
`+response))
	return log
}

func TestCheckAgentsCodexReviewSettings(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture is a POSIX shell script")
	}
	unsafe, sandboxDisabled := agent.AllowUnsafeAgents(), agent.CodexSandboxDisabled()
	t.Cleanup(func() {
		agent.SetAllowUnsafeAgents(unsafe)
		agent.SetCodexSandboxDisabled(sandboxDisabled)
	})
	for _, tt := range []struct {
		name, config   string
		ignore, bypass bool
	}{
		{"use user config", "[agent.codex]\nignore_review_user_config = false\n", false, false},
		{"disable sandbox", "disable_codex_sandbox = true\n", true, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			setupConfigEnv(t, tt.config, "")
			agent.SetAllowUnsafeAgents(false)
			agent.SetCodexSandboxDisabled(false)
			log := mockCodexArgs(t, `case "$*" in
  *--ignore-user-config*) echo '{"type":"item.completed","item":{"type":"agent_message","text":"{\"ok\":true}"}}';;
  *) exit 1;;
esac
`)
			cmd := checkAgentsCmd()
			cmd.SetArgs([]string{"--agent", "codex"})
			err := cmd.Execute()
			if tt.ignore {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
			args, err := os.ReadFile(log)
			require.NoError(t, err)
			flags := strings.Fields(string(args))
			assert.Equal(t, tt.ignore, slices.Contains(flags, "--ignore-user-config"))
			assert.Equal(t, tt.bypass, slices.Contains(flags, "--dangerously-bypass-approvals-and-sandbox"))
		})
	}
}

func TestLocalReviewCodexSandboxDisabled(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture is a POSIX shell script")
	}
	setupConfigEnv(t, "disable_codex_sandbox = true\n", "")
	original := agent.CodexSandboxDisabled()
	t.Cleanup(func() { agent.SetCodexSandboxDisabled(original) })
	agent.SetCodexSandboxDisabled(false)
	log := mockCodexArgs(t, `echo '{"type":"item.completed","item":{"type":"agent_message","text":"No findings."}}'
`)
	h := newReviewHarness(t)
	_ = h.run(runOpts{Agent: "codex"})
	args, err := os.ReadFile(log)
	require.NoError(t, err)
	assert.Contains(t, strings.Fields(string(args)), "--dangerously-bypass-approvals-and-sandbox")
}
