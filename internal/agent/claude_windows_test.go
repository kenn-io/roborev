//go:build windows

package agent

import (
	"encoding/json/jsontext"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/pkg/structuredreview"
)

const fakeClaudeSource = `package main

import (
	"fmt"
	"os"
	"slices"
)

func main() {
	args := os.Args[1:]
	if slices.Contains(args, "--help") {
		fmt.Println("usage: claude --tools --bare")
		return
	}
	for i, a := range args {
		if a == "--json-schema" && i+1 < len(args) {
			_ = os.WriteFile(os.Getenv("FAKE_CLAUDE_OUT"), []byte(args[i+1]), 0o644)
		}
	}
	fmt.Println("{\"type\":\"result\",\"result\":\"{}\"}")
}
`

// TestClaudeWindowsNpmLauncherKeepsSchema runs the default "claude" through an
// npm-generated claude.cmd shim and asserts the multi-line schema arrives whole.
func TestClaudeWindowsNpmLauncherKeepsSchema(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(t.TempDir(), "fake.go")
	require.NoError(t, os.WriteFile(src, []byte(fakeClaudeSource), 0o644))
	exe := filepath.Join(dir, "node_modules", "@anthropic-ai", "claude-code", "bin", "claude.exe")
	require.NoError(t, os.MkdirAll(filepath.Dir(exe), 0o755))
	out, err := exec.CommandContext(t.Context(), "go", "build", "-o", exe, src).CombinedOutput()
	require.NoError(t, err, "build fake claude: %s", out)

	require.NoError(t, os.WriteFile(filepath.Join(dir, "claude.cmd"), []byte(npmClaudeShim), 0o755))
	record := filepath.Join(t.TempDir(), "schema.json")
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FAKE_CLAUDE_OUT", record)

	for name, run := range map[string]func() (jsontext.Value, error){
		"ReviewWithSchema": func() (jsontext.Value, error) {
			return NewClaudeAgent("").ReviewWithSchema(t.Context(), t.TempDir(), "HEAD", "review", structuredreview.Schema, nil)
		},
		"ClassifyWithSchema": func() (jsontext.Value, error) {
			return NewClaudeAgent("").ClassifyWithSchema(t.Context(), t.TempDir(), "HEAD", "classify", structuredreview.Schema, nil)
		},
	} {
		t.Run(name, func(t *testing.T) {
			_ = os.Remove(record)
			result, err := run()
			require.NoError(t, err)
			assert.JSONEq(t, "{}", string(result))
			got, err := os.ReadFile(record)
			require.NoError(t, err)
			assert.Equal(t, string(structuredreview.Schema), string(got))
		})
	}
}

// TestClaudeRunCommandKeepsExplicitCommand sets up a swappable npm layout, so
// only the explicit command keeps runCommand from rewriting it to claude.exe.
func TestClaudeRunCommandKeepsExplicitCommand(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "node_modules", "@anthropic-ai", "claude-code", "bin", "claude.exe")
	require.NoError(t, os.MkdirAll(filepath.Dir(exe), 0o755))
	require.NoError(t, os.WriteFile(exe, nil, 0o755))
	cmd := filepath.Join(dir, "claude.cmd")
	require.NoError(t, os.WriteFile(cmd, []byte(npmClaudeShim), 0o755))
	assert.Equal(t, cmd, NewClaudeAgent(cmd).runCommand())
}
