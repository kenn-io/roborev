package agent

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func acpScriptsDir(t *testing.T) string {
	t.Helper()
	// go test runs from this package's directory.
	dir, err := filepath.Abs(filepath.Join("..", "..", "scripts"))
	require.NoError(t, err, "failed to resolve scripts directory")
	return dir
}

func writeACPTestCommand(t *testing.T, dir, name, script string) {
	t.Helper()
	path := filepath.Join(dir, name)
	err := os.WriteFile(path, []byte(script), 0o755)
	require.NoError(t, err, "failed to write command %s", name)
}

func runACPWrapperCommand(t *testing.T, commandPath string, env map[string]string, args ...string) (string, string, error) {
	t.Helper()

	cmd := exec.CommandContext(t.Context(), commandPath, args...)
	pathValue := os.Getenv("PATH")
	if customPath, ok := env["PATH"]; ok {
		pathValue = customPath
	}

	cmd.Env = []string{
		"PATH=" + pathValue,
	}
	if home := os.Getenv("HOME"); home != "" {
		cmd.Env = append(cmd.Env, "HOME="+home)
	}
	if tmpDir := os.Getenv("TMPDIR"); tmpDir != "" {
		cmd.Env = append(cmd.Env, "TMPDIR="+tmpDir)
	}

	for k, v := range env {
		if k == "PATH" {
			continue
		}
		cmd.Env = append(cmd.Env, fmt.Sprintf("%s=%s", k, v))
	}

	var stdout bytes.Buffer
	var stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stdout.String(), stderr.String(), err
}

func TestACPWrapperScripts(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("ACP wrapper scripts are POSIX shell scripts")
	}

	wrapper := filepath.Join(acpScriptsDir(t), "acp-agent")
	basePath := os.Getenv("PATH")

	for _, tt := range []struct {
		name    string
		binary  string // fake adapter binary placed first on PATH
		script  string
		adapter string // ROBOREV_ACP_ADAPTER; empty leaves it unset
		args    []string
		want    string
	}{
		{name: "adapter dispatch invokes claude wrapper binary from PATH", binary: "claude-agent-acp", script: "echo ACP_CLAUDE_OK", adapter: "claude", want: "ACP_CLAUDE_OK"},
		{name: "adapter dispatch invokes codex wrapper binary from PATH", binary: "codex-acp", script: "echo ACP_CODEX_OK", adapter: "codex", want: "ACP_CODEX_OK"},
		{name: "default adapter dispatch uses codex when adapter env is unset", binary: "codex-acp", script: "echo ACP_DEFAULT_CODEX_OK", want: "ACP_DEFAULT_CODEX_OK"},
		{
			name: "gemini wrapper appends --experimental-acp flag", binary: "gemini", script: "echo GEMINI_ARGS:$@",
			adapter: "gemini", args: []string{"--test-arg"}, want: "GEMINI_ARGS:--experimental-acp --test-arg",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			fakeBinDir := t.TempDir()
			writeACPTestCommand(t, fakeBinDir, tt.binary, "#!/bin/sh\n"+tt.script+"\n")
			env := map[string]string{"PATH": fakeBinDir + string(os.PathListSeparator) + basePath}
			if tt.adapter != "" {
				env["ROBOREV_ACP_ADAPTER"] = tt.adapter
			}

			stdout, _, err := runACPWrapperCommand(t, wrapper, env, tt.args...)
			require.NoError(t, err)
			assert.Contains(t, stdout, tt.want)
		})
	}

	t.Run("ROBOREV_ACP_ADAPTER_COMMAND override takes precedence", func(t *testing.T) {
		fakeBinDir := t.TempDir()
		writeACPTestCommand(t, fakeBinDir, "override-acp", "#!/bin/sh\necho ACP_OVERRIDE_OK\n")

		stdout, _, err := runACPWrapperCommand(t, wrapper, map[string]string{
			"ROBOREV_ACP_ADAPTER_COMMAND": filepath.Join(fakeBinDir, "override-acp"),
			"ROBOREV_ACP_ADAPTER":         "gemini",
			"PATH":                        fakeBinDir + string(os.PathListSeparator) + basePath,
		})
		require.NoError(t, err, "expected override command to succeed")
		assert.Contains(t, stdout, "ACP_OVERRIDE_OK", "expected override marker in stdout")
	})

	t.Run("unsupported adapter returns error", func(t *testing.T) {
		stdout, stderr, err := runACPWrapperCommand(t, wrapper, map[string]string{
			"ROBOREV_ACP_ADAPTER": "unsupported",
			"PATH":                basePath,
		})
		require.Error(t, err, "expected unsupported adapter to fail")
		assert.NotEmpty(t, stdout+stderr)
		assert.Contains(t, stderr, "unsupported ACP adapter", "expected unsupported adapter error message")
	})
}
