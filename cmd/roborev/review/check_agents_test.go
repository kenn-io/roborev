package review

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/cmd/roborev/clitest"
	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/testutil"
)

func missingGooseConfig(t *testing.T) string {
	return fmt.Sprintf("[acp.goose]\ncommand = %q\n", filepath.Join(t.TempDir(), "missing-goose-acp"))
}

func TestCheckAgentsHonorsConfiguredCodexCommand(t *testing.T) {
	clitest.SetupConfigEnv(t, "codex_cmd = 'codex-proxy'\n", "")
	t.Cleanup(testutil.MockExecutable(t, "codex", 1))
	t.Cleanup(testutil.MockExecutable(t, "codex-proxy", 1))

	cmd := CheckAgentsCmd()
	cmd.SetArgs([]string{"--agent", "codex", "--timeout", "1"})
	output := clitest.CaptureOutput(t, cmd.Execute)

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
			clitest.SetupConfigEnv(t, "", "")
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

			cmd := CheckAgentsCmd()
			cmd.SetArgs([]string{"--agent", "claude", "--timeout", "10"})
			var execErr error
			output := clitest.CaptureOutput(t, func() error {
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
	clitest.SetupConfigEnv(t, missingGooseConfig(t), "")

	cmd := CheckAgentsCmd()
	cmd.SetArgs([]string{"--agent", "acp.goose", "--timeout", "1"})
	output := clitest.CaptureOutput(t, cmd.Execute)

	assert.Regexp(t, `(?m)^  - acp\.goose\s+agent "acp\.goose" command ".*missing-goose-acp" unavailable:`, output)
	assert.Contains(t, output, "1 skipped")
}

func TestCheckAgentsDiscoversRepoACPAgentFromNestedDirectory(t *testing.T) {
	env := clitest.SetupConfigEnv(t, "", "[acp.goose]\ncommand = 'missing-nested-goose-acp'\n")
	nested := filepath.Join(env.RepoDir, "nested", "directory")
	require.NoError(t, os.MkdirAll(nested, 0o755))
	t.Chdir(nested)

	cmd := CheckAgentsCmd()
	cmd.SetArgs([]string{"--agent", "acp.goose", "--timeout", "1"})
	output := clitest.CaptureOutput(t, cmd.Execute)

	assert.Regexp(t, `(?m)^  - acp\.goose\s+agent "acp\.goose" command "missing-nested-goose-acp" unavailable:`, output)
	assert.Contains(t, output, "1 skipped")
}

func TestCheckAgentsAlignsWideNames(t *testing.T) {
	// Each Japanese character fills two terminal columns. The short name fills
	// 10 and pads to the column's minimum of 14; the long one fills 18 and
	// widens the column for every name.
	const short, long = "acp.日本語", "acp.日本語レビュー"
	commands := []string{"short-acp", "long-acp"}
	clitest.SetupConfigEnv(t, "[acp.\"日本語\"]\ncommand = 'short-acp'\n"+
		"[acp.\"日本語レビュー\"]\ncommand = 'long-acp'\n", "")
	check := func(args ...string) string {
		cmd := CheckAgentsCmd()
		cmd.SetArgs(append([]string{"--timeout", "1"}, args...))
		return clitest.CaptureOutput(t, func() error {
			_ = cmd.Execute() // the fake agents fail their health checks
			return nil
		})
	}
	// Only the fake agents are on PATH.
	t.Setenv("PATH", t.TempDir())

	assert.Contains(t, check("--agent", short), "  - acp.日本語     agent ")

	output := check()
	assert.Contains(t, output, "  - acp.日本語         agent ")
	assert.Contains(t, output, "  - acp.日本語レビュー agent ")

	for _, command := range commands {
		t.Cleanup(testutil.MockExecutable(t, command, 1))
	}
	output = check()
	assert.Contains(t, output, "  ? acp.日本語         short-acp (")
	assert.Contains(t, output, "  ? acp.日本語レビュー long-acp (")
}

func TestCheckAgentsLongPlainNamePushesOutOnlyItsRow(t *testing.T) {
	clitest.SetupConfigEnv(t, "[acp.goose]\ncommand = 'short-acp'\n"+
		"[acp.averylongagentname]\ncommand = 'long-acp'\n", "")
	t.Setenv("PATH", t.TempDir())

	cmd := CheckAgentsCmd()
	cmd.SetArgs([]string{"--timeout", "1"})
	output := clitest.CaptureOutput(t, cmd.Execute)

	assert.Contains(t, output, "  - acp.goose      agent ")
	assert.Contains(t, output, "  - acp.averylongagentname agent ")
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
			clitest.SetupConfigEnv(t, tt.config, "")
			agent.SetAllowUnsafeAgents(false)
			agent.SetCodexSandboxDisabled(false)
			log := mockCodexArgs(t, `case "$*" in
  *--ignore-user-config*) echo '{"type":"item.completed","item":{"type":"agent_message","text":"{\"ok\":true}"}}';;
  *) exit 1;;
esac
`)
			cmd := CheckAgentsCmd()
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
	clitest.SetupConfigEnv(t, "disable_codex_sandbox = true\n", "")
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

// A deployment gates on this command, so a sandbox or Codex that cannot be
// checked must fail it, and Codex must never run outside the sandbox instead.
func TestCheckAgentsSandboxFailsWithoutRunningCodexUnconfined(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture is a POSIX shell script")
	}
	for _, tt := range []struct {
		name, wantOutput, wantErr string
		codex                     bool
		args                      []string
	}{
		{name: "unusable sandbox", codex: true, wantOutput: "sandbox nono checksum mismatch", wantErr: "1 agent(s) failed health check"},
		{name: "missing Codex", wantErr: "codex"},
		{name: "another agent", codex: true, args: []string{"--agent", "claude"}, wantErr: "--sandbox checks only codex, not claude"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			clitest.SetupConfigEnv(t, "", "")
			login := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(login, "auth.json"), []byte(`{"tokens":{"access_token":"token"}}`), 0o600))
			t.Setenv("CODEX_HOME", login)
			bin := t.TempDir()
			ran := filepath.Join(bin, "codex-ran")
			git, err := exec.LookPath("git")
			require.NoError(t, err)
			require.NoError(t, os.Symlink(git, filepath.Join(bin, "git")))
			require.NoError(t, os.WriteFile(filepath.Join(bin, "nono"), []byte("#!/bin/sh\nexit 0\n"), 0o755))
			if tt.codex {
				require.NoError(t, os.WriteFile(filepath.Join(bin, "codex"), []byte("#!/bin/sh\n: > '"+ran+"'\n"), 0o755))
			}
			t.Setenv("PATH", bin)

			cmd := CheckAgentsCmd()
			cmd.SetArgs(append([]string{"--sandbox"}, tt.args...))
			var execErr error
			output := clitest.CaptureOutput(t, func() error {
				execErr = cmd.Execute()
				return nil
			})

			require.ErrorContains(t, execErr, tt.wantErr)
			assert.Contains(t, output, tt.wantOutput)
			assert.NoFileExists(t, ran)
		})
	}
}

// The sandbox check covers the host's CI reviews, so it must give the same
// answer whichever repository it runs in.
func TestCheckAgentsSandboxIgnoresRepositoryModel(t *testing.T) {
	env := clitest.SetupConfigEnv(t, "default_model = 'host-model'\n", "model = 'repo-model'\n")
	t.Chdir(env.RepoDir)
	t.Cleanup(testutil.MockExecutable(t, "codex", 1))
	original := checkCIReviewSandbox
	t.Cleanup(func() { checkCIReviewSandbox = original })
	var model string
	checkCIReviewSandbox = func(_ context.Context, a agent.Agent, _ string) (string, error) {
		codex, ok := a.(*agent.CodexAgent)
		require.True(t, ok)
		model = codex.Model
		return "read", nil
	}

	cmd := CheckAgentsCmd()
	cmd.SetArgs([]string{"--sandbox"})
	require.NoError(t, cmd.Execute())

	assert.Equal(t, "host-model", model)
}
