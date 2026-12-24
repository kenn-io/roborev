package agent

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/agent/agenttest"
)

// MockCLIOpts controls the behavior of a mock agent CLI script.
type MockCLIOpts struct {
	HelpOutput   string
	ExitCode     int
	CaptureArgs  bool
	CaptureStdin bool
	CaptureEnv   bool
	StdoutLines  []string
	StderrLines  []string
	Version      string // --version output; default "0.34.0"
}

// MockCLIResult holds paths to the mock command and any capture files.
type MockCLIResult struct {
	CmdPath   string
	ArgsFile  string // NUL-terminated arguments; empty when invoked without arguments.
	StdinFile string
	EnvFile   string
}

func mockCLIVersionBlock(version string) string {
	return fmt.Sprintf("if [ \"$1\" = \"--version\" ]; then echo %q; exit 0; fi\n", version)
}

// readMockArgs decodes the NUL-terminated argument vector from a mock CLI.
func readMockArgs(t *testing.T, path string) []string {
	t.Helper()
	content, err := os.ReadFile(path)
	require.NoError(t, err)
	if len(content) == 0 {
		return []string{}
	}
	require.Equal(t, byte(0), content[len(content)-1], "argument capture must end with NUL")
	return strings.Split(string(content[:len(content)-1]), "\x00")
}

// readMockEnv reads the captured env from a mock CLI's EnvFile.
// Returns each env var as a "KEY=VALUE" string.
func readMockEnv(t *testing.T, path string) []string {
	t.Helper()
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("failed to read env file %s: %v", path, err)
	}
	trimmed := strings.TrimRight(string(content), "\n")
	if trimmed == "" {
		return nil
	}
	return strings.Split(trimmed, "\n")
}

// assertArgsContainContiguous checks that want appears as a contiguous subsequence of args.
func assertArgsContainContiguous(t *testing.T, args, want []string) {
	t.Helper()
	require.Condition(t, func() bool {
		for i := 0; i+len(want) <= len(args); i++ {
			if slices.Equal(args[i:i+len(want)], want) {
				return true
			}
		}
		return false
	}, "args %v does not contain contiguous subsequence %v", args, want)
}

// assertContainsArg checks that args contains target, failing with a descriptive message.
func assertContainsArg(t *testing.T, args []string, target string) {
	t.Helper()
	if !containsString(args, target) {
		t.Fatalf("expected %q in args, got %v", target, args)
	}
}

// assertNotContainsArg checks that args does not contain target.
func assertNotContainsArg(t *testing.T, args []string, target string) {
	t.Helper()
	if containsString(args, target) {
		t.Fatalf("unexpected %q in args %v", target, args)
	}
}

// mockAgentCLI creates a temporary shell script that simulates an agent CLI.
// It handles --help output, argument/stdin capture, and exit codes.
func mockAgentCLI(t *testing.T, opts MockCLIOpts) *MockCLIResult {
	t.Helper()
	agenttest.SkipIfWindows(t)

	tmpDir := t.TempDir()
	result := &MockCLIResult{}

	var script strings.Builder
	script.WriteString("#!/bin/sh\n")

	if opts.HelpOutput != "" {
		helpFile := filepath.Join(tmpDir, "help_output.txt")
		if err := os.WriteFile(helpFile, []byte(opts.HelpOutput), 0o644); err != nil {
			t.Fatalf("write help output file: %v", err)
		}
		script.WriteString(fmt.Sprintf(`case "$*" in *--help*) cat %q; exit 0;; esac`, helpFile) + "\n")
	}

	version := opts.Version
	if version == "" {
		version = "0.34.0"
	}
	script.WriteString(mockCLIVersionBlock(version))

	if opts.CaptureArgs {
		result.ArgsFile = filepath.Join(tmpDir, "args.txt")
		fmt.Fprintf(&script, "{ for arg do printf '%%s\\0' \"$arg\"; done; } > %q\n", result.ArgsFile)
	}

	if opts.CaptureStdin {
		result.StdinFile = filepath.Join(tmpDir, "stdin.txt")
		fmt.Fprintf(&script, "cat > %q\n", result.StdinFile)
	}

	if opts.CaptureEnv {
		result.EnvFile = filepath.Join(tmpDir, "env.txt")
		fmt.Fprintf(&script, "env > %q\n", result.EnvFile)
	}

	if len(opts.StdoutLines) > 0 {
		stdoutFile := filepath.Join(tmpDir, "stdout.txt")
		content := strings.Join(opts.StdoutLines, "\n")
		if !strings.HasSuffix(content, "\n") {
			content += "\n"
		}
		if err := os.WriteFile(stdoutFile, []byte(content), 0o644); err != nil {
			t.Fatalf("write stdout file: %v", err)
		}
		script.WriteString(fmt.Sprintf(`cat %q`, stdoutFile) + "\n")
	}

	if len(opts.StderrLines) > 0 {
		stderrFile := filepath.Join(tmpDir, "stderr.txt")
		content := strings.Join(opts.StderrLines, "\n")
		if !strings.HasSuffix(content, "\n") {
			content += "\n"
		}
		if err := os.WriteFile(stderrFile, []byte(content), 0o644); err != nil {
			t.Fatalf("write stderr file: %v", err)
		}
		script.WriteString(fmt.Sprintf(`cat %q >&2`, stderrFile) + "\n")
	}

	script.WriteString("exit " + strings.TrimSpace(fmt.Sprintf("%d", opts.ExitCode)) + "\n")

	result.CmdPath = agenttest.WriteTempCommand(t, script.String())
	return result
}

// ScriptBuilder helps construct shell scripts for mocking CLI output in tests.
type ScriptBuilder struct {
	lines []string
}

// NewScriptBuilder creates a new ScriptBuilder with the shebang line.
func NewScriptBuilder() *ScriptBuilder {
	return &ScriptBuilder{lines: []string{"#!/bin/sh"}}
}

// AddOutput adds a line that echoes the given string to stdout.
func (b *ScriptBuilder) AddOutput(s string) *ScriptBuilder {
	b.lines = append(b.lines, fmt.Sprintf("echo %q", s))
	return b
}

// AddRaw adds a raw shell line to the script.
func (b *ScriptBuilder) AddRaw(line string) *ScriptBuilder {
	b.lines = append(b.lines, line)
	return b
}

// Build returns the complete shell script as a string.
func (b *ScriptBuilder) Build() string {
	return strings.Join(b.lines, "\n") + "\n"
}
