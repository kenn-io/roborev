package agent

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/agent/agenttest"
)

func TestReadOnlyReviewOverridesUnsafeMode(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	SetAllowUnsafeAgents(true)
	t.Cleanup(func() { SetAllowUnsafeAgents(false) })
	for _, name := range []string{"cursor", "codex", "claude", "droid", "gemini", "copilot", "pi", "opencode", "kilo", "grok", "muse", "omp"} {
		t.Run(name, func(t *testing.T) {
			repoPath := newPlanTestRepo(t)
			argsPath := filepath.Join(t.TempDir(), "args")
			script := "#!/bin/sh\ncase \"$*\" in\n*--help*) echo '--sandbox --dangerously-skip-permissions --dangerously-bypass-approvals-and-sandbox --tools --stream --output-format --disable-builtin-mcps --available-tools'; exit 0;;\nesac\nprintf '%s\\n' \"$@\" > '" + argsPath + "'\nexit 1\n"
			if name == "omp" {
				script = strings.Replace(script, "esac\n", "--version) echo "+ompVersionOutput+"; exit 0;;\nesac\n", 1)
			}
			command := agenttest.WriteTempCommand(t, script)
			var a Agent
			switch name {
			case "cursor":
				a = NewCursorAgent(command)
			case "codex":
				a = NewCodexAgent(command)
			case "claude":
				a = NewClaudeAgent(command)
			case "droid":
				a = NewDroidAgent(command)
			case "gemini":
				a = NewGeminiAgent(command)
			case "copilot":
				a = NewCopilotAgent(command)
			case "pi":
				a = NewPiAgent(command)
			case "opencode":
				a = NewOpenCodeAgent(command)
			case "kilo":
				a = NewKiloAgent(command)
			case "muse":
				a = NewMuseAgent(command)
			case "omp":
				a = NewOmpAgent(command)
			case "grok":
				a = NewGrokAgent(command)
			}
			_, err := a.WithAgentic(true).Review(WithReadOnlyReview(t.Context()), repoPath, "HEAD", "plan", io.Discard)
			require.Error(t, err) // The controlled CLI exits after recording its arguments.
			data, err := os.ReadFile(argsPath)
			require.NoError(t, err)
			args := string(data)
			assert.NotContains(t, args, "--dangerously-skip-permissions")
			assert.NotContains(t, args, "--dangerously-bypass-approvals-and-sandbox")
			assert.NotContains(t, args, "--force")
			assert.NotContains(t, args, "--yolo")
			switch name {
			case "cursor":
				assert.Contains(t, args, "--mode\nplan\n")
			case "codex":
				assert.Contains(t, args, "--sandbox\nread-only\n")
			case "claude":
				assert.Contains(t, args, "--permission-mode\nplan\n")
			case "droid":
				assert.NotContains(t, args, "--auto")
			case "pi":
				assert.Contains(t, args, "--tools\nread,grep,find,ls\n")
				assert.Equal(t, 1, strings.Count(args, "--tools\n"))
				assert.Contains(t, args, "--no-extensions")
			case "omp":
				assert.Contains(t, args, "--tools\nread,grep,glob\n--no-tools\n")
				assert.Contains(t, args, "--approval-mode\nalways-ask\n")
				assert.NotContains(t, args, "yolo")
			case "copilot":
				assert.Contains(t, args, "--available-tools=view,glob,grep,skill\n")
			case "kilo":
				assert.NotContains(t, args, "--auto")
				assert.Contains(t, args, "--agent\nplan\n")
			case "opencode":
				assert.Contains(t, args, "--agent\nplan\n")
			case "grok":
				assert.Contains(t, args, "--sandbox\nread-only\n")
				assert.Contains(t, args, "--tools\nread_file,grep,list_dir\n")
				assert.NotContains(t, args, "--always-approve")
			}
			assert.True(t, AllowUnsafeAgents())
		})
	}
}

func TestGrokReadOnlyReviewOverridesWritableSandboxProfiles(t *testing.T) {
	withUnsafeAgents(t, true)
	for _, sandbox := range []string{"workspace", "off"} {
		t.Run(sandbox, func(t *testing.T) {
			repoPath := newPlanTestRepo(t)
			argsPath := filepath.Join(t.TempDir(), "args")
			script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > '" + filepath.ToSlash(argsPath) + "'\n" +
				"printf '%s\\n' '{\"type\":\"text\",\"data\":\"plan\"}'\n" +
				"printf '%s\\n' '{\"type\":\"end\",\"stopReason\":\"end_turn\"}'\n"
			command := agenttest.WriteTempCommand(t, script)
			a := NewGrokAgent(command).WithAgentic(true).(*GrokAgent)
			a.Sandbox = sandbox

			result, err := a.Review(WithReadOnlyReview(t.Context()), repoPath, "HEAD", "plan", io.Discard)
			require.NoError(t, err)
			assert.Equal(t, "plan", result)

			data, err := os.ReadFile(argsPath)
			require.NoError(t, err)
			args := strings.Split(strings.TrimSpace(string(data)), "\n")
			assertGrokPlanReadOnlyArgs(t, args)
			assert.NotContains(t, args, "--always-approve")
			assert.True(t, AllowUnsafeAgents())
		})
	}
}

func TestGrokReadOnlyReviewSandboxRefusalFallsBackWhenUnsafeEnabled(t *testing.T) {
	withUnsafeAgents(t, true)
	repoPath := newPlanTestRepo(t)
	argsPath := filepath.Join(t.TempDir(), "args")
	refusedPath := filepath.Join(t.TempDir(), "refused")
	script := "#!/bin/sh\ncase \"$1\" in *etxtbsy*) exit 0;; esac\n" +
		"printf '%s\\n' '---attempt---' >> '" + filepath.ToSlash(argsPath) + "'\n" +
		"printf '%s\\n' \"$@\" >> '" + filepath.ToSlash(argsPath) + "'\n" +
		"if [ ! -f '" + filepath.ToSlash(refusedPath) + "' ]; then\n" +
		"  : > '" + filepath.ToSlash(refusedPath) + "'\n" +
		"  printf '%s\\n' 'sandbox: Refusing to start' >&2\n" +
		"  exit 1\n" +
		"fi\n" +
		"printf '%s\\n' '{\"type\":\"text\",\"data\":\"plan\"}'\n" +
		"printf '%s\\n' '{\"type\":\"end\",\"stopReason\":\"end_turn\"}'\n"
	command := agenttest.WriteTempCommand(t, script)
	a := NewGrokAgent(command).WithAgentic(true)

	result, err := a.Review(WithReadOnlyReview(t.Context()), repoPath, "HEAD", "plan", io.Discard)
	require.NoError(t, err)
	assert.Equal(t, "plan", result)

	data, err := os.ReadFile(argsPath)
	require.NoError(t, err)
	attempts := strings.Split(string(data), "---attempt---\n")
	require.Len(t, attempts, 3)
	firstAttempt, secondAttempt := attempts[1], attempts[2]
	assert.Contains(t, firstAttempt, "--sandbox\nread-only\n")
	assert.Contains(t, secondAttempt, "--sandbox\nworkspace\n")
	assert.Contains(t, firstAttempt, "--tools\nread_file,grep,list_dir\n")
	assert.Contains(t, secondAttempt, "--tools\nread_file,grep,list_dir\n")
	assert.NotContains(t, firstAttempt, "--always-approve")
	assert.NotContains(t, secondAttempt, "--always-approve")
	assert.True(t, AllowUnsafeAgents())
}

func assertGrokPlanReadOnlyArgs(t *testing.T, args []string) {
	t.Helper()
	assertArgsContainContiguous(t, args, []string{"--sandbox", "read-only"})
	assertArgsContainContiguous(t, args, []string{"--tools", "read_file,grep,list_dir"})
	assertArgsContainContiguous(t, args, []string{"--no-subagents"})
	assertArgsContainContiguous(t, args, []string{"--disable-web-search"})
	assert.Contains(t, args, "--disallowed-tools")
	disallowedIndex := slices.Index(args, "--disallowed-tools")
	require.Less(t, disallowedIndex+1, len(args))
	disallowed := strings.Split(args[disallowedIndex+1], ",")
	for _, name := range []string{"bash", "run_terminal_cmd", "write", "edit", "search_tool", "use_tool"} {
		assert.Contains(t, disallowed, name)
	}
}

func TestReadOnlyReviewRejectsDisabledCodexSandbox(t *testing.T) {
	SetCodexSandboxDisabled(true)
	t.Cleanup(func() { SetCodexSandboxDisabled(false) })
	repoPath := newPlanTestRepo(t)
	_, err := NewCodexAgent("missing-codex").Review(WithReadOnlyReview(t.Context()), repoPath, "HEAD", "plan", io.Discard)
	require.ErrorContains(t, err, "read-only sandbox")
}

func newPlanTestRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	planGit(t, dir, "init")
	planGit(t, dir, "config", "core.autocrlf", "false")
	planGit(t, dir, "config", "user.name", "Test User")
	planGit(t, dir, "config", "user.email", "test@example.com")
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".gitattributes"), []byte("*.go -text\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "source.go"), []byte("original\n"), 0o600))
	planGit(t, dir, "add", ".gitattributes")
	planGit(t, dir, "add", "source.go")
	planGit(t, dir, "commit", "-m", "initial")
	return dir
}

func planGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir = dir
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", output)
}

func TestReadOnlyReviewCodexConfigReloadKeepsReadOnly(t *testing.T) {
	previous := CodexSandboxDisabled()
	SetCodexSandboxDisabled(false)
	t.Cleanup(func() { SetCodexSandboxDisabled(previous) })
	dir := t.TempDir()
	started := filepath.Join(dir, "started")
	released := filepath.Join(dir, "released")
	argsFile := filepath.Join(dir, "args")
	script := "#!/bin/sh\ncase \"$1\" in *etxtbsy*) exit 0;; esac\ncase \"$*\" in\n*--help*) touch '" + started + "'; while [ ! -f '" + released + "' ]; do sleep 0.01; done; echo '--sandbox --thread-source'; exit 0;;\nesac\nprintf '%s\\n' \"$@\" > '" + argsFile + "'\nexit 1\n"
	command := agenttest.WriteTempCommand(t, script)
	ctx, cancel := context.WithCancel(WithReadOnlyReview(t.Context()))
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := NewCodexAgent(command).Review(ctx, dir, "HEAD", "Plan only", io.Discard)
		done <- err
	}()
	// Wait for the external CLI capability-probe subprocess, then simulate configuration reload.
	require.Eventually(t, func() bool { _, err := os.Stat(started); return err == nil }, 5*time.Second, 10*time.Millisecond)
	SetCodexSandboxDisabled(true)
	require.NoError(t, os.WriteFile(released, []byte("release"), 0o600))
	require.Error(t, <-done)
	args, err := os.ReadFile(argsFile)
	require.NoError(t, err)
	assert.Contains(t, string(args), "--sandbox\nread-only\n")
	assert.NotContains(t, string(args), codexDangerousFlag, "a read-only call cannot acquire unsafe permissions after a config reload")
}
