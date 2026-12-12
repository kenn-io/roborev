//go:build windows

package main

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"unicode/utf16"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/agentsetup"
)

func init() {
	if os.Getenv("ROBOREV_TEST_ECHO_ARGS") == "1" {
		fmt.Println(strings.Join(os.Args[1:], "\n"))
		os.Exit(0)
	}
}

func TestAgentSetupWindowsRetryPreservesExecutablePath(t *testing.T) {
	t.Setenv("ROBOREV_TEST_EXPANSION", "expanded")
	system := os.Getenv("SystemRoot") + `\System32\`
	shells := map[string]string{
		"cmd":        system + `cmd.exe`,
		"powershell": system + `WindowsPowerShell\v1.0\powershell.exe`,
	}
	for _, name := range []string{"my codex", "my %ROBOREV_TEST_EXPANSION% codex"} {
		for _, shell := range []string{"cmd", "powershell"} {
			t.Run(name+"/"+shell, func(t *testing.T) {
				home, executable := foreignCodexHookFixture(t)
				path := filepath.Join(filepath.Dir(executable), name+filepath.Ext(executable))
				if path != executable {
					require.NoError(t, os.Rename(executable, path))
				}
				out, err := runSetup("--json", "--agent", "codex", "--codex-executable", path, "--approve-new-codex-hooks")
				require.ErrorIs(t, err, agentsetup.ErrNotReady)
				var report agentsetup.Report
				require.NoError(t, json.Unmarshal([]byte(out), &report))
				var next string
				for _, row := range report.Rows {
					if row.Piece == "hooks" {
						next = row.NextStep
					}
				}
				_, retry, found := strings.Cut(next, ", then run ")
				require.True(t, found, next)

				bin := t.TempDir()
				self, err := os.ReadFile(os.Args[0])
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(filepath.Join(bin, "roborev.exe"), self, 0o700))
				t.Setenv("PATH", strings.Join([]string{bin, filepath.Dir(shells["powershell"]), os.Getenv("PATH")}, string(os.PathListSeparator)))
				t.Setenv("ROBOREV_TEST_ECHO_ARGS", "1")
				cmd := exec.CommandContext(t.Context(), shells[shell])
				line := ` /d /c ` + retry
				if shell == "powershell" {
					// Encoded, so PowerShell parses the retry as pasted text rather than argv.
					units := utf16.Encode([]rune(retry))
					raw := make([]byte, 0, 2*len(units))
					for _, u := range units {
						raw = append(raw, byte(u), byte(u>>8))
					}
					line = ` -NoProfile -EncodedCommand ` + base64.StdEncoding.EncodeToString(raw)
				}
				cmd.SysProcAttr = &syscall.SysProcAttr{CmdLine: `"` + shells[shell] + `"` + line}
				output, err := cmd.CombinedOutput()
				require.NoError(t, err, "%s\n%s", retry, output)
				args := strings.Split(strings.TrimSpace(strings.ReplaceAll(string(output), "\r\n", "\n")), "\n")
				require.Equal(t, []string{"agent", "setup"}, args[:2], retry)
				args = args[2:]
				i := slices.Index(args, "--codex-executable")
				require.GreaterOrEqual(t, i, 0, retry)
				got := args[i+1]
				if encoded, ok := strings.CutPrefix(got, executableBase64Prefix); ok {
					decoded, err := base64.StdEncoding.DecodeString(encoded)
					require.NoError(t, err)
					got = string(decoded)
				}
				assert.Equal(t, path, got, retry)

				t.Setenv("ROBOREV_TEST_ECHO_ARGS", "")
				require.NoError(t, os.Remove(filepath.Join(home, "hooks.json")))
				stdout, stderr, err := runSetupWithStderr(args...)
				require.NoError(t, err, "args: %q\nstdout: %s\nstderr: %s", args, stdout, stderr)
			})
		}
	}
}
