//go:build windows

package agent

import (
	"encoding/json/jsontext"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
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
// npm-style claude.cmd shim and asserts the multi-line schema arrives whole.
func TestClaudeWindowsNpmLauncherKeepsSchema(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(t.TempDir(), "fake.go")
	require.NoError(t, os.WriteFile(src, []byte(fakeClaudeSource), 0o644))
	exe := filepath.Join(dir, "node_modules", "@anthropic-ai", "claude-code", "bin", "claude.exe")
	require.NoError(t, os.MkdirAll(filepath.Dir(exe), 0o755))
	out, err := exec.CommandContext(t.Context(), "go", "build", "-o", exe, src).CombinedOutput()
	require.NoError(t, err, "build fake claude: %s", out)

	// Mirrors npm's generated shim: dp0 is set from %~dp0, then the captured
	// launch line is used verbatim.
	shim := "@ECHO off\r\nGOTO start\r\n:find_dp0\r\nSET dp0=%~dp0\r\nEXIT /b\r\n" +
		":start\r\nSETLOCAL\r\nCALL :find_dp0\r\n" +
		"\"%dp0%\\node_modules\\@anthropic-ai\\claude-code\\bin\\claude.exe\"   %*\r\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "claude.cmd"), []byte(shim), 0o755))
	record := filepath.Join(t.TempDir(), "schema.json")
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FAKE_CLAUDE_OUT", record)

	multiline := jsontext.Value("{\n  \"type\": \"object\",\n  \"properties\": {}\n}")
	calls := map[string]func() (jsontext.Value, error){
		"ReviewWithSchema": func() (jsontext.Value, error) {
			return NewClaudeAgent("").ReviewWithSchema(t.Context(), t.TempDir(), "HEAD", "review", structuredreview.Schema, nil)
		},
		"ClassifyWithSchema": func() (jsontext.Value, error) {
			return NewClaudeAgent("").ClassifyWithSchema(t.Context(), t.TempDir(), "HEAD", "classify", multiline, nil)
		},
	}
	want := map[string]string{
		"ReviewWithSchema":   string(structuredreview.Schema),
		"ClassifyWithSchema": string(multiline),
	}
	for _, name := range slices.Sorted(func(yield func(string) bool) {
		for k := range calls {
			if !yield(k) {
				return
			}
		}
	}) {
		t.Run(name, func(t *testing.T) {
			_ = os.Remove(record)
			result, err := calls[name]()
			require.NoError(t, err)
			assert.JSONEq(t, "{}", string(result))
			got, err := os.ReadFile(record)
			require.NoError(t, err)
			assert.Equal(t, want[name], string(got))
		})
	}
}
