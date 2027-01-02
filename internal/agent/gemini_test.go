package agent

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gofrs/flock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/agent/agenttest"
	"go.kenn.io/roborev/internal/agent/launch"
)

func writeGeminiTempCommand(t *testing.T, script string) string {
	t.Helper()
	parts := strings.SplitN(script, "\n", 2)
	require.Len(t, parts, 2, "Gemini command fixture needs a shebang and body")
	body := parts[1]
	if !strings.Contains(body, `"$1" = "--version"`) {
		body = mockCLIVersionBlock("0.34.0") + body
	}
	return agenttest.WriteTempCommand(t, parts[0]+"\ncase \"$1\" in *etxtbsy*) exit 0;; esac\n"+body)
}

func TestVersionGatesFeatures(t *testing.T) {
	agenttest.SkipIfWindows(t)
	tests := []struct {
		name         string
		cli          string
		version      string
		agentic      bool
		sessionID    string
		resumeFlag   string
		wantStream   bool
		wantResult   string
		wantPrompt   string
		wantStdin    string
		wantPrint    bool
		wantApproval string
	}{
		{name: "Gemini version probe fails", cli: "gemini", version: "unknown", sessionID: "old-session", wantStream: true, wantResult: `{"passed":true,"findings":[]}`, wantStdin: "prompt", wantApproval: "plan"},
		{name: "Gemini 0.11 agentic stream without resume", cli: "gemini", version: "0.11.0", agentic: true, sessionID: "old-session", wantStdin: "prompt", wantStream: true, wantResult: `{"passed":true,"findings":[]}`, wantApproval: "yolo"},
		{name: "Gemini 0.20 agentic resume uses stdin", cli: "gemini", version: "0.20.0", agentic: true, sessionID: "old-session", resumeFlag: "--resume", wantStdin: "prompt", wantStream: true, wantResult: `{"passed":true,"findings":[]}`, wantApproval: "yolo"},
		{name: "Antigravity 1.0.8 without resume", cli: "agy", version: "1.0.8", sessionID: "old-session", wantPrint: true, wantStdin: "prompt\n\n" + readOnlyReviewNotice + "\n", wantResult: "Plain review"},
		{name: "Antigravity 1.1.7 prompt without resume", cli: "agy", version: "1.1.7", sessionID: "old-session", wantPrompt: "prompt", wantResult: "Plain review"},
		{name: "Antigravity 1.1.8 stream", cli: "agy", version: "1.1.8", sessionID: "old-session", resumeFlag: "--conversation", wantStream: true, wantResult: "RESUME_OK", wantPrompt: "prompt"},
		{name: "Antigravity agentic version probe fails", cli: "agy", version: "unknown", agentic: true, sessionID: "old-session", wantPrompt: "prompt", wantResult: "Plain review"},
	}
	testdata, err := filepath.Abs("testdata")
	require.NoError(t, err)
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			argsFile := filepath.Join(t.TempDir(), "args")
			callsFile := filepath.Join(t.TempDir(), "calls")
			t.Setenv("CLI_VERSION", tc.version)
			t.Setenv("ARGS_FILE", argsFile)
			t.Setenv("CALLS_FILE", callsFile)
			t.Setenv("TESTDATA", testdata)
			streamOutput := ""
			if tc.wantStream {
				streamOutput = tc.cli
			}
			t.Setenv("STREAM_OUTPUT", streamOutput)
			stdinFile := filepath.Join(t.TempDir(), "stdin")
			t.Setenv("STDIN_FILE", stdinFile)
			script := writeGeminiTempCommand(t, `#!/bin/sh
if [ "$1" = "--version" ]; then
  echo "$CLI_VERSION"
  if [ "$CLI_VERSION" = "unknown" ]; then exit 1; fi
  exit 0
fi
echo call >> "$CALLS_FILE"
cat > "$STDIN_FILE"
printf '%s\n' "$@" > "$ARGS_FILE"
case "$STREAM_OUTPUT" in
  gemini) cat "$TESTDATA/gemini-stream.jsonl" ;;
  agy) cat "$TESTDATA/antigravity-success-result-capture.jsonl" ;;
  *) echo 'Plain review' ;;
esac
`)
			if tc.cli == "agy" {
				agyPath := filepath.Join(filepath.Dir(script), "agy")
				require.NoError(t, os.Rename(script, agyPath))
				script = agyPath
			}
			a := NewGeminiAgent(script).WithAgentic(tc.agentic).(*GeminiAgent)
			if tc.sessionID != "" {
				a = a.WithSessionID(tc.sessionID).(*GeminiAgent)
			}
			var output bytes.Buffer
			result, err := a.Review(t.Context(), t.TempDir(), "sha", "prompt", &output)
			require.NoError(t, err)
			stdinBytes, readErr := os.ReadFile(stdinFile)
			require.NoError(t, readErr)
			assert.Equal(t, tc.wantStdin, string(stdinBytes))

			argsBytes, readErr := os.ReadFile(argsFile)
			require.NoError(t, readErr)
			args := strings.Split(strings.TrimSpace(string(argsBytes)), "\n")
			if tc.wantStream {
				assertFlagValue(t, args, "--output-format", "stream-json")
			} else {
				assert.NotContains(t, args, "--output-format")
			}
			if tc.resumeFlag != "" {
				assertFlagValue(t, args, tc.resumeFlag, tc.sessionID)
			} else {
				assert.NotContains(t, args, "--resume")
				assert.NotContains(t, args, "--conversation")
				if tc.sessionID != "" {
					calls, readErr := os.ReadFile(callsFile)
					require.NoError(t, readErr)
					assert.Equal(t, "call\n", string(calls))
				}
			}
			if tc.wantPrompt != "" {
				assertFlagValue(t, args, "--prompt", tc.wantPrompt)
			} else {
				assert.NotContains(t, args, "--prompt")
			}
			if tc.wantPrint {
				assert.Contains(t, args, "--print")
			} else {
				assert.NotContains(t, args, "--print")
			}
			if tc.wantApproval != "" {
				assertFlagValue(t, args, "--approval-mode", tc.wantApproval)
			} else {
				assert.NotContains(t, args, "--approval-mode")
			}
			assert.Equal(t, tc.wantResult, result)
		})
	}
}

func TestGeminiAntigravityBuildArgs(t *testing.T) {
	tests := []struct {
		name         string
		agentic      bool
		wantFlags    []string
		unwantedArgs []string
	}{
		{
			name:    "ReviewMode",
			agentic: false,
			// Print-mode reviews omit --sandbox so `pwd` is not gated, and
			// still omit --dangerously-skip-permissions (agentic-only).
			unwantedArgs: []string{
				"--approval-mode",
				"-m",
				"--dangerously-skip-permissions",
				"--sandbox",
				// A bare --print would swallow --print-timeout as the
				// prompt; the prompt is passed via --prompt at run time.
				"--print",
			},
		},
		{
			name:      "AgenticMode",
			agentic:   true,
			wantFlags: []string{"--dangerously-skip-permissions"},
			unwantedArgs: []string{
				"--approval-mode",
				"-m",
				"--sandbox",
				"--print",
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			a := NewGeminiAgent("agy").WithModel("gemini-1.5-pro").(*GeminiAgent)
			args := a.buildArgs(tc.agentic)

			assertFlagValue(t, args, "--print-timeout", "30m")
			assertFlagValue(t, args, "--model", "gemini-1.5-pro")
			for _, flag := range tc.wantFlags {
				assert.Contains(t, args, flag)
			}
			for _, unwanted := range tc.unwantedArgs {
				assert.NotContains(t, args, unwanted)
			}
		})
	}
}

func TestGeminiAntigravityReviewMergesSettings(t *testing.T) {
	agenttest.SkipIfWindows(t)

	settingsPath := filepath.Join(t.TempDir(), "settings.json")
	writeSettings(t, settingsPath, map[string]any{
		"model": "keep-me",
		"permissions": map[string]any{
			"allow": []any{"command(git)"},
			"deny":  []any{"command(rm -rf)"},
		},
	})
	prev := antigravitySettingsPathForTest
	antigravitySettingsPathForTest = func() string { return settingsPath }
	t.Cleanup(func() { antigravitySettingsPathForTest = prev })

	scriptPath := agenttest.WriteTempCommand(t, `#!/bin/sh
if [ "$1" = "--version" ]; then echo "1.1.1"; exit 0; fi
echo "Review after settings merge"
`)
	a := NewGeminiAgent(scriptPath)
	a.Command = filepath.Join(filepath.Dir(scriptPath), "agy")
	require.NoError(t, os.Rename(scriptPath, a.Command))

	res, err := a.Review(t.Context(), t.TempDir(), "sha", "prompt", &bytes.Buffer{})
	require.NoError(t, err)
	assert.Equal(t, "Review after settings merge", res)

	assertSettingsAllow(t, settingsPath, "read_file(*)", "command(wc)", "command(pwd)", "command(git)")
	doc := readSettings(t, settingsPath)
	assert.Equal(t, "keep-me", doc["model"])
	permissions := doc["permissions"].(map[string]any)
	assert.Equal(t, []any{"command(rm -rf)"}, permissions["deny"])
}

// Only these runs need session permissions: agentic runs skip permission
// checks, and a read-only run must keep them even when unsafe agents are on.
func TestGeminiAntigravitySessionPermissions(t *testing.T) {
	agenttest.SkipIfWindows(t)
	const stream = `{"event":"result","result":{"status":"SUCCESS","response":"Review","num_turns":1}}` + "\n"
	const sessionRules = `{"permissions":{"allow":["read_file(*)"],"deny":["command(rm)","command(*)","write_file(*)","execute_url(*)","mcp(*)"]}}`
	for _, tc := range []struct {
		name                      string
		version                   string
		agentic, readOnly, unsafe bool
		wantSession, wantMerged   bool
		wantError                 string
	}{
		{name: "review", version: "1.6.5", wantSession: true},
		{name: "review on older agy", version: "1.6.4", wantMerged: true},
		{name: "review with unknown version", version: "unknown", wantError: "could not read the antigravity CLI version"},
		{name: "agentic", version: "1.6.5", agentic: true},
		{name: "unsafe review", version: "1.6.5", unsafe: true},
		{name: "unsafe review with unknown version", version: "unknown", unsafe: true},
		{name: "read-only with unsafe agents", version: "1.6.5", agentic: true, unsafe: true, readOnly: true, wantSession: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withUnsafeAgents(t, tc.unsafe)
			settingsPath := filepath.Join(t.TempDir(), "settings.json")
			const saved = `{"permissions":{"deny":["command(rm)"]}}`
			require.NoError(t, os.WriteFile(settingsPath, []byte(saved), 0o600))
			prev := antigravitySettingsPathForTest
			antigravitySettingsPathForTest = func() string { return settingsPath }
			t.Cleanup(func() { antigravitySettingsPathForTest = prev })

			agy, argsFile := writeFakeAntigravity(t, tc.version, stream)
			ctx := t.Context()
			if tc.readOnly {
				ctx = WithReadOnlyReview(ctx)
			}
			_, err := NewGeminiAgent(agy).WithAgentic(tc.agentic).Review(ctx, t.TempDir(), "sha", "prompt", io.Discard)
			if tc.wantError != "" {
				require.ErrorContains(t, err, tc.wantError)
				assert.JSONEq(t, saved, string(readRaw(t, settingsPath)))
				return
			}
			require.NoError(t, err)

			args := readFakeAntigravityArgs(t, argsFile)
			if tc.wantSession {
				assertFlagValue(t, args, "--settings", sessionRules)
				assert.NotContains(t, args, "--dangerously-skip-permissions")
			} else {
				assert.NotContains(t, args, "--settings")
			}
			if tc.wantMerged {
				assertSettingsAllow(t, settingsPath, "read_file(*)")
			} else {
				assert.JSONEq(t, saved, string(readRaw(t, settingsPath)))
			}
		})
	}
}

func TestGeminiCheckReadOnlyReview(t *testing.T) {
	agenttest.SkipIfWindows(t)
	for version, wantError := range map[string]string{
		"1.6.5":   "",
		"1.6.4":   "needs agy 1.6.5 or later",
		"unknown": "could not read the antigravity CLI version",
	} {
		t.Run(version, func(t *testing.T) {
			agy, _ := writeFakeAntigravity(t, version, "")
			err := NewGeminiAgent(agy).CheckReadOnlyReview(t.Context())
			if wantError == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, wantError)
			}
		})
	}
	require.ErrorContains(t, NewGeminiAgent("gemini").CheckReadOnlyReview(t.Context()), "legacy gemini CLI")
}

// A rebuttal must judge the finding in the conversation that produced it, so a
// rejected resume fails instead of starting fresh.
func TestGeminiReadOnlyReviewRequiresResumableSession(t *testing.T) {
	agenttest.SkipIfWindows(t)
	callsFile := filepath.Join(t.TempDir(), "calls")
	t.Setenv("CALLS_FILE", callsFile)
	script := agenttest.WriteTempCommand(t, `#!/bin/sh
case "$1" in *etxtbsy*) exit 0;; esac
`+mockCLIVersionBlock("1.6.5")+`printf '%s\n' "$*" >> "$CALLS_FILE"
echo "conversation missing" >&2
exit 1
`)
	agy := filepath.Join(filepath.Dir(script), "agy")
	require.NoError(t, os.Rename(script, agy))

	a := NewGeminiAgent(agy).WithSessionID("old-session")
	_, err := a.Review(WithReadOnlyReview(t.Context()), t.TempDir(), "sha", "prompt", io.Discard)
	require.ErrorContains(t, err, "conversation missing")

	calls, err := os.ReadFile(callsFile)
	require.NoError(t, err)
	assert.Equal(t, 1, strings.Count(string(calls), "--print-timeout"))
	assert.Contains(t, string(calls), "--conversation old-session")

	older, argsFile := writeFakeAntigravity(t, "1.6.4", "")
	_, err = NewGeminiAgent(older).WithSessionID("old-session").Review(WithReadOnlyReview(t.Context()), t.TempDir(), "sha", "prompt", io.Discard)
	require.ErrorContains(t, err, "needs agy 1.6.5 or later")
	assert.NoFileExists(t, argsFile, "agy must not start without per-run permissions")
}

func TestGeminiAntigravityReviewAddsRepositoryWorkspace(t *testing.T) {
	agenttest.SkipIfWindows(t)

	repoPath := filepath.Join(t.TempDir(), "ci-worktree")
	require.NoError(t, os.Mkdir(repoPath, 0o755))
	argsFile := filepath.Join(t.TempDir(), "args")
	pwdFile := filepath.Join(t.TempDir(), "pwd")
	t.Setenv("ARGS_FILE", argsFile)
	t.Setenv("PWD_FILE", pwdFile)

	scriptPath := agenttest.WriteTempCommand(t, `#!/bin/sh
if [ "$1" = "--version" ]; then echo "1.1.1"; exit 0; fi
pwd > "$PWD_FILE"
printf '%s\n' "$@" > "$ARGS_FILE"
echo "Workspace review"
`)
	a := NewGeminiAgent(filepath.Join(filepath.Dir(scriptPath), "agy"))
	require.NoError(t, os.Rename(scriptPath, a.Command))

	res, err := a.Review(t.Context(), repoPath, "sha", "prompt", &bytes.Buffer{})
	require.NoError(t, err)
	assert.Equal(t, "Workspace review", res)

	argsBytes, readErr := os.ReadFile(argsFile)
	require.NoError(t, readErr)
	args := strings.Split(strings.TrimSpace(string(argsBytes)), "\n")
	assertFlagValue(t, args, "--add-dir", repoPath)
	assert.NotContains(t, args, "--project")

	pwdBytes, readErr := os.ReadFile(pwdFile)
	require.NoError(t, readErr)
	assert.Equal(t, repoPath+"\n", string(pwdBytes))
}

func TestGeminiAntigravityReviewStopsWhenSettingsLockCanceled(t *testing.T) {
	agenttest.SkipIfWindows(t)

	settingsPath := filepath.Join(t.TempDir(), "settings.json")
	writeSettings(t, settingsPath, map[string]any{
		"permissions": map[string]any{"allow": []any{}},
	})
	prev := antigravitySettingsPathForTest
	antigravitySettingsPathForTest = func() string { return settingsPath }
	t.Cleanup(func() { antigravitySettingsPathForTest = prev })

	lock := flock.New(settingsPath+".lock", flock.SetPermissions(0o600))
	require.NoError(t, lock.Lock())
	t.Cleanup(func() {
		_ = lock.Unlock()
		require.NoError(t, lock.Close())
	})

	invokedPath := filepath.Join(t.TempDir(), "invoked")
	t.Setenv("INVOKED_PATH", invokedPath)
	scriptPath := writeGeminiTempCommand(t, `#!/bin/sh
if [ "$1" = "--version" ]; then echo "1.1.1"; exit 0; fi
touch "$INVOKED_PATH"
exit 0
`)
	commandPath := filepath.Join(filepath.Dir(scriptPath), "agy")
	require.NoError(t, os.Rename(scriptPath, commandPath))

	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()

		_, reviewErr := NewGeminiAgent(commandPath).Review(ctx, t.TempDir(), "sha", "prompt", &bytes.Buffer{})
		require.ErrorIs(t, reviewErr, context.DeadlineExceeded)
	})

	_, err := os.Stat(invokedPath)
	assert.ErrorIs(t, err, os.ErrNotExist)
}

func TestGeminiDetectsAntigravityCommandNames(t *testing.T) {
	tests := []string{
		"agy",
		"agy.exe",
		"/usr/local/bin/agy",
		`C:\Users\marius\AppData\Local\bin\agy.exe`,
	}

	for _, command := range tests {
		t.Run(command, func(t *testing.T) {
			a := NewGeminiAgent(command)
			assert.True(t, a.usesAntigravity())
		})
	}
}

func assertFlagValue(t *testing.T, args []string, flag, expectedVal string) {
	t.Helper()
	assert := assert.New(t)
	require := require.New(t)

	count := 0
	for _, a := range args {
		if a == flag {
			count++
		}
	}
	require.Equal(1, count, "flag %q count in args %v", flag, args)

	idx := slices.Index(args, flag)
	require.Less(idx+1, len(args), "flag %q is last arg", flag)
	assert.Equal(expectedVal, args[idx+1], "flag %q value", flag)
}

func TestGeminiParseStreamJSON(t *testing.T) {
	geminiCapture, err := os.ReadFile("testdata/gemini-stream.jsonl")
	require.NoError(t, err)
	geminiDeltaCapture, err := os.ReadFile("testdata/gemini-stream-delta-fragments.jsonl")
	require.NoError(t, err)
	tests := []struct {
		name            string
		input           string
		assertResult    func(t *testing.T, res string)
		wantErr         error // if non-nil, expect errors.Is match
		wantOutput      bool  // if true, pass a writer and check it received data
		wantTurnStarted bool
	}{
		{
			name:            "CapturedGeminiOutput",
			input:           string(geminiCapture),
			wantOutput:      true,
			wantTurnStarted: true,
			assertResult: func(t *testing.T, res string) {
				assert.JSONEq(t, `{"passed":true,"findings":[]}`, res)
			},
		},
		{
			name:  "CapturedGeminiOutputWithSplitDeltaChunksAfterToolUse",
			input: string(geminiDeltaCapture),
			assertResult: func(t *testing.T, res string) {
				assert.JSONEq(t, `{"passed":true,"findings":[]}`, res)
			},
			wantTurnStarted: true,
		},
		{
			name: "GeminiResultEvent",
			input: `{"type":"init","session_id":"d91bc4f1-01d9-4c9f-9b07-23ae0ecb39f2"}
{"type":"message","role":"assistant","content":"Working on it..."}
{"type":"result","result":"Done! Review complete."}
`,
			assertResult: func(t *testing.T, res string) {
				assert.Equal(t, "Done! Review complete.", res)
			},
			wantOutput:      true,
			wantTurnStarted: true,
		},
		{
			name: "GeminiErrorResultBeforeTurn",
			input: `{"type":"init","session_id":"d91bc4f1-01d9-4c9f-9b07-23ae0ecb39f2"}
{"type":"result","status":"error","error":{"message":"session not found"}}
`,
			assertResult: func(t *testing.T, res string) {
				assert.Empty(t, res)
			},
		},
		{
			name: "GeminiMessagesWithoutResult",
			input: `{"type":"message","role":"assistant","content":"First message"}
{"type":"message","role":"assistant","content":"Second message"}
`,
			assertResult: func(t *testing.T, res string) {
				assert.Equal(t, "First message\nSecond message", res)
			},
			wantTurnStarted: true,
		},
		{
			name: "Final message after tool result",
			input: `{"type":"message","role":"assistant","content":"## Review Findings\n- **Severity**: Low; **Problem**: Earlier provisional finding."}
{"type":"tool_result","tool_id":"tool-1","status":"success","output":"file contents"}
{"type":"message","role":"assistant","content":"## Review Findings\n- **Severity**: Medium; **Problem**: Final persisted finding."}
`,
			assertResult: func(t *testing.T, res string) {
				assert.Equal(t, "## Review Findings\n- **Severity**: Medium; **Problem**: Final persisted finding.", res)
			},
			wantTurnStarted: true,
		},
		{
			name: "AssistantFallbackPrefersFinalPostToolSegment",
			input: `{"type":"system","subtype":"init"}
{"type":"assistant","message":{"content":"## Review Findings\n- **Severity**: Low; **Problem**: Earlier provisional finding."}}
{"type":"tool","name":"Read"}
{"type":"assistant","message":{"content":"## Review Findings\n- **Severity**: Medium; **Problem**: Final persisted finding."}}
`,
			assertResult: func(t *testing.T, res string) {
				assert.Equal(t, "## Review Findings\n- **Severity**: Medium; **Problem**: Final persisted finding.", res)
			},
			wantTurnStarted: true,
		},
		{
			name: "NoValidEvents",
			input: `This is a plain text review.
No issues found in the code.
`,
			wantErr: errNoStreamJSON,
		},
		{
			name: "EmptyResult",
			input: `{"type":"init","session_id":"d91bc4f1-01d9-4c9f-9b07-23ae0ecb39f2"}
{"type":"message","role":"user","content":"return the requested JSON response"}`,
			assertResult: func(t *testing.T, res string) {
				assert.Empty(t, res)
			},
		},
	}

	a := NewGeminiAgent("gemini")
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)

			var sw *launch.SyncWriter
			var output bytes.Buffer
			if tc.wantOutput {
				sw = launch.NewSyncWriter(&output)
			}

			parsed, err := a.parseStreamJSON(strings.NewReader(tc.input), sw)
			assert.Equal(tc.wantTurnStarted, parsed.turnStarted)

			if tc.wantErr != nil {
				require.Error(err)
				require.ErrorIs(err, tc.wantErr)
				return
			}
			require.NoError(err)

			if tc.assertResult != nil {
				tc.assertResult(t, parsed.result)
			}

			if tc.wantOutput {
				assert.NotZero(output.Len(), "expected output to be written")
			}
		})
	}
}

func TestParseAntigravityStreamJSON(t *testing.T) {
	for _, tc := range []struct {
		name            string
		fixture         string
		wantResponse    string
		wantErrorText   string
		wantError       error
		wantTurnStarted bool
	}{
		{
			name:      "init without result",
			fixture:   "antigravity-init-capture.jsonl",
			wantError: errNoStreamJSON,
		},
		{
			name:            "successful result",
			fixture:         "antigravity-success-result-capture.jsonl",
			wantResponse:    "RESUME_OK",
			wantTurnStarted: true,
		},
		{
			name:            "historical error after completed response",
			fixture:         "antigravity-quota-result-capture.jsonl",
			wantResponse:    "RESUME_OK",
			wantTurnStarted: true,
		},
		{
			name:            "error result before a turn",
			fixture:         "antigravity-preturn-error-capture.jsonl",
			wantErrorText:   `antigravity ended with status "ERROR"`,
			wantTurnStarted: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input, err := os.ReadFile(filepath.Join("testdata", tc.fixture))
			require.NoError(t, err)
			response, turnStarted, err := parseAntigravityStreamJSON(strings.NewReader(string(input)), nil, false)
			assert.Equal(t, tc.wantTurnStarted, turnStarted)
			if tc.wantError != nil {
				require.ErrorIs(t, err, tc.wantError)
				return
			}
			if tc.wantErrorText != "" {
				require.ErrorContains(t, err, tc.wantErrorText)
				assert.Equal(t, tc.wantResponse, response)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.wantResponse, response)
		})
	}
}

func TestResumeFailureStartsFresh(t *testing.T) {
	agenttest.SkipIfWindows(t)
	geminiSessionID := "d91bc4f1-01d9-4c9f-9b07-23ae0ecb39f2"
	antigravitySessionID := "b5f7c102-6dc1-4d94-8296-8ba54ef1d0f4"
	for _, tc := range []struct {
		name           string
		cli            string
		version        string
		agentic        bool
		unsafe         bool
		wantError      bool
		wantErrorText  string
		wantCalls      int
		resumeError    string
		resumeFlag     string
		resumeFixture  string
		resumeLines    int
		editFile       bool
		successFixture string
		initFixture    string
		wantResult     string
		wantSessionID  string
	}{
		{
			name: "Gemini unsafe review retries a rejected resume",
			cli:  "gemini", version: "0.34.0", unsafe: true, resumeError: "session missing",
			resumeFlag: "--resume", resumeFixture: "gemini-stream.jsonl", resumeLines: 2,
			successFixture: "gemini-stream.jsonl", wantResult: `{"passed":true,"findings":[]}`,
			wantSessionID: geminiSessionID,
		},
		{
			name: "Gemini unsafe review does not replay a started turn",
			cli:  "gemini", version: "0.34.0", unsafe: true, wantError: true,
			wantErrorText: "turn failed", resumeError: "turn failed", resumeFlag: "--resume",
			resumeFixture: "gemini-stream.jsonl", resumeLines: 3, editFile: true,
		},
		{
			name:           "Antigravity agentic review retries a rejected resume",
			cli:            "agy",
			version:        "1.2.6",
			agentic:        true,
			unsafe:         true,
			resumeError:    "conversation missing",
			resumeFlag:     "--conversation",
			resumeFixture:  "antigravity-init-capture.jsonl",
			successFixture: "antigravity-success-result-capture.jsonl", initFixture: "antigravity-init-capture.jsonl",
			wantResult: "RESUME_OK", wantSessionID: antigravitySessionID,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withUnsafeAgents(t, tc.unsafe)

			argsFile := filepath.Join(t.TempDir(), "args")
			t.Setenv("CLI_VERSION", tc.version)
			t.Setenv("RESUME_FLAG", tc.resumeFlag)
			t.Setenv("RESUME_ERROR", tc.resumeError)
			t.Setenv("ARGS_FILE", argsFile)
			testdata, err := filepath.Abs("testdata")
			require.NoError(t, err)
			t.Setenv("TESTDATA", testdata)
			t.Setenv("RESUME_FILE", tc.resumeFixture)
			t.Setenv("RESUME_LINES", strconv.Itoa(tc.resumeLines))
			resumeSessionID := tc.wantSessionID
			if resumeSessionID == "" {
				resumeSessionID = "session-id-not-in-fixture"
			}
			t.Setenv("RESUME_SESSION_ID", resumeSessionID)
			t.Setenv("ABANDONED_SESSION_ID", "abandoned-resume-session")
			editFile := ""
			if tc.editFile {
				editFile = filepath.Join(t.TempDir(), "edits")
			}
			t.Setenv("EDIT_FILE", editFile)
			t.Setenv("SUCCESS_FILE", tc.successFixture)
			t.Setenv("INIT_FILE", tc.initFixture)
			script := writeGeminiTempCommand(t, `#!/bin/sh
if [ "$1" = "--version" ]; then echo "$CLI_VERSION"; exit 0; fi
printf '%s\n' "$@" >> "$ARGS_FILE"
for arg in "$@"; do
  if [ "$arg" = "$RESUME_FLAG" ]; then
    if [ -n "$EDIT_FILE" ]; then printf 'edit\n' >> "$EDIT_FILE"; fi
    if [ -n "$RESUME_FILE" ]; then
      if [ "$RESUME_LINES" -gt 0 ]; then
				  sed -n "1,${RESUME_LINES}p" "$TESTDATA/$RESUME_FILE" | sed "s/$RESUME_SESSION_ID/$ABANDONED_SESSION_ID/g"
      else
				  sed "s/$RESUME_SESSION_ID/$ABANDONED_SESSION_ID/g" "$TESTDATA/$RESUME_FILE"
      fi
    fi
    if [ -n "$RESUME_ERROR" ]; then echo "$RESUME_ERROR" >&2; exit 1; fi
    if [ -n "$RESUME_FILE" ]; then exit 0; fi
  fi
done
if [ -n "$EDIT_FILE" ]; then printf 'edit\n' >> "$EDIT_FILE"; fi
if [ -n "$INIT_FILE" ]; then cat "$TESTDATA/$INIT_FILE"; fi
cat "$TESTDATA/$SUCCESS_FILE"
`)
			if tc.cli == "agy" {
				agyPath := filepath.Join(filepath.Dir(script), "agy")
				require.NoError(t, os.Rename(script, agyPath))
				script = agyPath
			}
			a := NewGeminiAgent(script).WithSessionID("old-session").WithAgentic(tc.agentic).(*GeminiAgent)
			capture := NewSessionCaptureWriter(io.Discard, nil, nil)
			result, err := a.Review(t.Context(), t.TempDir(), "sha", "prompt", capture)
			wantCalls := tc.wantCalls
			if wantCalls == 0 {
				wantCalls = 2
				if tc.wantError {
					wantCalls = 1
				}
			}
			if tc.wantError {
				require.Error(t, err)
				if tc.wantErrorText != "" {
					require.ErrorContains(t, err, tc.wantErrorText)
				}
			} else {
				require.NoError(t, err)
				assert.Equal(t, tc.wantResult, result)
				assert.Equal(t, tc.wantSessionID, capture.SessionID())
			}
			args, readErr := os.ReadFile(argsFile)
			require.NoError(t, readErr)
			assert.Equal(t, 1, strings.Count(string(args), tc.resumeFlag+"\n"))
			assert.Equal(t, wantCalls, strings.Count(string(args), "--output-format\nstream-json\n"))
			if tc.unsafe && tc.cli == "gemini" {
				assert.Equal(t, wantCalls, strings.Count(string(args), "--approval-mode\nyolo\n"))
			} else if tc.unsafe && tc.cli == "agy" {
				assert.Equal(t, wantCalls, strings.Count(string(args), "--dangerously-skip-permissions\n"))
			}
			if tc.editFile {
				edits, readErr := os.ReadFile(editFile)
				require.NoError(t, readErr)
				assert.Equal(t, "edit\n", string(edits))
			}
		})
	}
}

func TestGeminiAntigravityEmptyOutput(t *testing.T) {
	agenttest.SkipIfWindows(t)

	// agy >= 1.1.3 can exit 0 after soft-denying tools in headless print
	// mode; empty review output must error so the worker retries and fails
	// over. Agentic runs keep the non-fatal placeholder: fix jobs are
	// judged by their worktree patch, not text output.
	silentScript := `#!/bin/sh
if [ "$1" = "--version" ]; then echo "1.1.3"; exit 0; fi
exit 0
`
	denialScript := `#!/bin/sh
if [ "$1" = "--version" ]; then echo "1.1.3"; exit 0; fi
echo 'jetski: no output produced - a tool required the "read_file" permission that headless mode cannot prompt for, so it was auto-denied. Add an allow-rule under permissions.allow in settings.json (e.g. read_file(<target>)).' >&2
exit 0
`
	tests := []struct {
		name         string
		script       string
		agentic      bool
		unsafeGlobal bool
		wantResult   string
		wantInError  []string
	}{
		{
			name:        "SilentExitIsError",
			script:      silentScript,
			wantInError: []string{"produced no review output"},
		},
		{
			// allow_unsafe_agents changes tool permissions, not what a
			// review must produce: empty output stays an error.
			name:         "ReviewErrorsEvenWithUnsafeAgents",
			script:       silentScript,
			unsafeGlobal: true,
			wantInError:  []string{"produced no review output"},
		},
		{
			name:        "PermissionDenialHint",
			script:      denialScript,
			wantInError: []string{"produced no review output", "permissions.allow", "read_file(*)", "auto-denied"},
		},
		{
			name:       "AgenticStaysNonFatal",
			script:     silentScript,
			agentic:    true,
			wantResult: "No review output generated",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			scriptPath := agenttest.WriteTempCommand(t, tt.script)
			ga := NewGeminiAgent(scriptPath)
			ga.Command = filepath.Join(filepath.Dir(scriptPath), "agy")
			require.NoError(t, os.Rename(scriptPath, ga.Command))
			withUnsafeAgents(t, tt.unsafeGlobal)
			var a Agent = ga
			if tt.agentic {
				a = a.WithAgentic(true)
			}

			var output bytes.Buffer
			res, err := a.Review(t.Context(), t.TempDir(), "sha", "prompt", &output)

			if tt.wantInError == nil {
				require.NoError(t, err)
				assert.Equal(t, tt.wantResult, res)
				return
			}
			require.Error(t, err)
			assert.Empty(t, res)
			for _, want := range tt.wantInError {
				assert.ErrorContains(t, err, want)
			}
		})
	}
}

func TestUTF16CodeUnits(t *testing.T) {
	assert := assert.New(t)
	assert.Equal(0, utf16CodeUnits(""))
	assert.Equal(3, utf16CodeUnits("abc"))
	assert.Equal(1, utf16CodeUnits("é"))          // é, BMP, 2 UTF-8 bytes but 1 UTF-16 unit
	assert.Equal(2, utf16CodeUnits("\U0001D11E")) // musical symbol, surrogate pair
	assert.Equal(4, utf16CodeUnits("a\U0001D11Eb"))
}

func TestGeminiAntigravityPromptTooLargeForArgv(t *testing.T) {
	agenttest.SkipIfWindows(t)

	// Overflowing the platform argv cap must not error. New agy (>= 1.1.1)
	// still reads the prompt from non-TTY stdin when no --prompt/--print/-p
	// flag is passed (google-antigravity/antigravity-cli#582).
	scriptPath := agenttest.WriteTempCommand(t, `#!/bin/sh
if [ "$1" = "--version" ]; then echo "1.1.1"; exit 0; fi
cat > "$STDIN_FILE"
printf '%s\n' "$@" > "$ARGS_FILE"
echo "Large prompt review output"
echo "No issues found."
`)
	stdinFile := filepath.Join(t.TempDir(), "stdin")
	argsFile := filepath.Join(t.TempDir(), "args")
	t.Setenv("STDIN_FILE", stdinFile)
	t.Setenv("ARGS_FILE", argsFile)
	a := NewGeminiAgent(scriptPath)
	a.Command = filepath.Join(filepath.Dir(scriptPath), "agy")
	require.NoError(t, os.Rename(scriptPath, a.Command))

	big := strings.Repeat("x", antigravityMaxPromptArgLen()+1)
	res, err := a.Review(t.Context(), t.TempDir(), "sha", big, &bytes.Buffer{})

	require.NoError(t, err)
	assert.Equal(t, "Large prompt review output\nNo issues found.", res)

	stdinBytes, readErr := os.ReadFile(stdinFile)
	require.NoError(t, readErr)
	assert.Equal(t, big+"\n\n"+readOnlyReviewNotice+"\n", string(stdinBytes))

	argsBytes, readErr := os.ReadFile(argsFile)
	require.NoError(t, readErr)
	argsOut := string(argsBytes)
	assert.Contains(t, argsOut, "--print-timeout\n")
	assert.NotContains(t, argsOut, "--prompt\n")
	assert.NotContains(t, argsOut, "--print\n")
	assert.NotContains(t, argsOut, "-p\n")
}

func TestAntigravityVersionUsesPromptFlag(t *testing.T) {
	assert := assert.New(t)
	// New contract (>= 1.1.1).
	assert.True(antigravityVersionUsesPromptFlag("1.1.1"))
	assert.True(antigravityVersionUsesPromptFlag("1.1.2"))
	assert.True(antigravityVersionUsesPromptFlag("1.2.0"))
	assert.True(antigravityVersionUsesPromptFlag("2.0.0"))
	assert.True(antigravityVersionUsesPromptFlag("v1.1.1"))
	assert.False(antigravityVersionUsesPromptFlag("1.1.1-beta"))
	// Old stdin contract (<= 1.1.0).
	assert.False(antigravityVersionUsesPromptFlag("1.1.0"))
	assert.False(antigravityVersionUsesPromptFlag("1.0.16"))
	assert.False(antigravityVersionUsesPromptFlag("1.1")) // 1.1.0
	// Decorated / multi-token output resolves the first dotted version token.
	assert.True(antigravityVersionUsesPromptFlag("1.1.1 (abc123)"))
	assert.True(antigravityVersionUsesPromptFlag("agy 2.0.0\n"))
	assert.False(antigravityVersionUsesPromptFlag("agy version 1.1.0"))
}

// writeFakeAntigravity installs an agy that reports version, records its
// arguments one per line, and prints stream as its stdout.
func writeFakeAntigravity(t *testing.T, version, stream string) (string, string) {
	t.Helper()
	argsFile := filepath.Join(t.TempDir(), "args")
	streamFile := filepath.Join(t.TempDir(), "stream.jsonl")
	require.NoError(t, os.WriteFile(streamFile, []byte(stream), 0o600))
	t.Setenv("ARGS_FILE", argsFile)
	t.Setenv("STREAM_FILE", streamFile)
	scriptPath := agenttest.WriteTempCommand(t, `#!/bin/sh
case "$1" in *etxtbsy*) exit 0;; esac
`+mockCLIVersionBlock(version)+`printf '%s\n' "$@" > "$ARGS_FILE"
cat "$STREAM_FILE"
`)
	agyPath := filepath.Join(filepath.Dir(scriptPath), "agy")
	require.NoError(t, os.Rename(scriptPath, agyPath))
	return agyPath, argsFile
}

func readFakeAntigravityArgs(t *testing.T, argsFile string) []string {
	t.Helper()
	argsBytes, err := os.ReadFile(argsFile)
	require.NoError(t, err)
	return strings.Split(strings.TrimSpace(string(argsBytes)), "\n")
}

func TestGeminiAntigravityExplicitModelPassesModelFlag(t *testing.T) {
	agyPath, argsFile := writeFakeAntigravity(t, "1.5.13",
		`{"event":"result","result":{"status":"SUCCESS","response":"Model review\n","num_turns":1}}`+"\n")
	a := NewGeminiAgent(agyPath).WithModel("gemini-4-neon-high")

	result, err := a.Review(t.Context(), t.TempDir(), "sha", "prompt", &bytes.Buffer{})

	require.NoError(t, err)
	assert.Equal(t, "Model review", result)
	assertFlagValue(t, readFakeAntigravityArgs(t, argsFile), "--model", "gemini-4-neon-high")
}

func TestGeminiAntigravityDefaultModelOmitsModelFlag(t *testing.T) {
	agyPath, argsFile := writeFakeAntigravity(t, "1.5.13",
		`{"event":"result","result":{"status":"SUCCESS","response":"Default review\n","num_turns":1}}`+"\n")

	_, err := NewGeminiAgent(agyPath).Review(t.Context(), t.TempDir(), "sha", "prompt", &bytes.Buffer{})

	require.NoError(t, err)
	assert.NotContains(t, readFakeAntigravityArgs(t, argsFile), "--model")
}

func TestGeminiAntigravityExplicitModelNeedsModelFlagSupport(t *testing.T) {
	// agy 1.1.9 print mode silently ran its default model despite --model.
	agyPath, argsFile := writeFakeAntigravity(t, "1.1.9", "")
	a := NewGeminiAgent(agyPath).WithModel("gemini-4-neon-high")

	_, err := a.Review(t.Context(), t.TempDir(), "sha", "prompt", &bytes.Buffer{})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "ignores --model")
	assert.NoFileExists(t, argsFile, "agy must not run a review on the wrong model")
}

func TestGeminiAntigravityReportsFailedVersionProbe(t *testing.T) {
	tests := []struct {
		name      string
		probe     string
		wantError string
	}{
		{name: "probe exits with an error", probe: "echo 'settings file is invalid' >&2; exit 5", wantError: "exit status 5: settings file is invalid"},
		{name: "probe prints no version", probe: "echo 'starting up'; exit 0", wantError: `no version in output "starting up"`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			script := writeGeminiTempCommand(t, `#!/bin/sh
if [ "$1" = "--version" ]; then `+tc.probe+`; fi
echo 'Plain review'
`)
			agyPath := filepath.Join(filepath.Dir(script), "agy")
			require.NoError(t, os.Rename(script, agyPath))
			a := NewGeminiAgent(agyPath)

			_, modelErr := a.WithModel("gemini-4-neon-high").Review(t.Context(), t.TempDir(), "sha", "prompt", &bytes.Buffer{})
			_, schemaErr := a.ReviewWithSchema(t.Context(), t.TempDir(), "sha", "prompt", jsontext.Value(testReviewSchema), &bytes.Buffer{})

			for _, err := range []error{modelErr, schemaErr} {
				require.ErrorContains(t, err, "could not read the antigravity CLI version")
				require.ErrorContains(t, err, tc.wantError)
				assert.NotContains(t, err.Error(), "antigravity CLI before")
			}
		})
	}
}

const testReviewSchema = `{"type":"object","required":["verdict"],"properties":{"verdict":{"type":"string"}}}`

func TestGeminiAntigravityReviewWithSchemaReturnsStructuredOutput(t *testing.T) {
	agyPath, argsFile := writeFakeAntigravity(t, "1.5.13", strings.Join([]string{
		`{"event":"step_update","step_update":{"step_index":1,"state":"DONE","step_type":"agent_response","text_delta":"{\"verdict\": \"pass\"}\n"}}`,
		`{"event":"result","result":{"status":"SUCCESS","response":"{\"verdict\": \"pass\"}\n","num_turns":1,"structured_output":{"verdict":"pass"}}}`,
	}, "\n")+"\n")
	a := NewGeminiAgent(agyPath).WithModel("gemini-4-neon-high").(*GeminiAgent)

	raw, err := a.ReviewWithSchema(t.Context(), t.TempDir(), "sha", "prompt", jsontext.Value(testReviewSchema), &bytes.Buffer{})

	require.NoError(t, err)
	assert.JSONEq(t, `{"verdict":"pass"}`, string(raw))
	args := readFakeAntigravityArgs(t, argsFile)
	schemaAt := slices.Index(args, "--json-schema")
	require.GreaterOrEqual(t, schemaAt, 0, "args %v", args)
	assert.JSONEq(t, testReviewSchema, args[schemaAt+1])
	assertFlagValue(t, args, "--output-format", "stream-json")
	assertFlagValue(t, args, "--model", "gemini-4-neon-high")
}

func TestGeminiAntigravityReviewWithSchemaRejectsMissingStructuredOutput(t *testing.T) {
	agyPath, _ := writeFakeAntigravity(t, "1.5.13",
		`{"event":"result","result":{"status":"SUCCESS","response":"LGTM, no issues.\n","num_turns":1}}`+"\n")

	_, err := NewGeminiAgent(agyPath).ReviewWithSchema(t.Context(), t.TempDir(), "sha", "prompt", jsontext.Value(testReviewSchema), &bytes.Buffer{})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "no structured_output")
	assert.Contains(t, err.Error(), "LGTM, no issues.")
}

func TestGeminiAntigravityReviewWithSchemaNeedsStreamJSON(t *testing.T) {
	agyPath, argsFile := writeFakeAntigravity(t, "1.1.7", "")

	_, err := NewGeminiAgent(agyPath).ReviewWithSchema(t.Context(), t.TempDir(), "sha", "prompt", jsontext.Value(testReviewSchema), &bytes.Buffer{})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "has no --json-schema")
	assert.NoFileExists(t, argsFile)
}

func TestAntigravityJSONSchemaRewritesConstrainedNullableTypes(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "nullable integer with minimum",
			in:   `{"type":"object","properties":{"line":{"type":["integer","null"],"minimum":1}}}`,
			want: `{"type":"object","properties":{"line":{"anyOf":[{"type":"integer","minimum":1},{"type":"null"}]}}}`,
		},
		{
			name: "nullable enum drops null from the typed branch",
			in:   `{"type":["string","null"],"enum":["tests",null]}`,
			want: `{"anyOf":[{"type":"string","enum":["tests"]},{"type":"null"}]}`,
		},
		{
			name: "nested in array items",
			in:   `{"type":"array","items":{"type":"object","properties":{"end":{"type":["null","integer"],"minimum":1}}}}`,
			want: `{"type":"array","items":{"type":"object","properties":{"end":{"anyOf":[{"type":"integer","minimum":1},{"type":"null"}]}}}}`,
		},
		{
			name: "bare nullable type array stays",
			in:   `{"type":"object","properties":{"file":{"type":["string","null"]}}}`,
			want: `{"type":"object","properties":{"file":{"type":["string","null"]}}}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := antigravityJSONSchema(jsontext.Value(tt.in))
			require.NoError(t, err)
			assert.JSONEq(t, tt.want, string(got))
		})
	}
}

func TestGeminiStructuredReviewDependsOnCommand(t *testing.T) {
	assert := assert.New(t)
	agy := NewGeminiAgent("/opt/bin/agy")
	legacy := NewGeminiAgent("gemini")

	assert.True(IsStructuredReviewAgent(agy))
	assert.False(IsStructuredReviewAgent(legacy))
	require.NoError(t, ValidateStructuredReviewSelection("ux", agy))
	require.EqualError(t, ValidateStructuredReviewSelection("ux", legacy),
		`agent "gemini" does not support schema-constrained reviews`)
	require.NoError(t, ValidateStructuredReviewSelection("security", legacy))
}

func TestGemini_Review_Integration(t *testing.T) {
	agenttest.SkipIfWindows(t)

	tests := []struct {
		name       string
		script     string
		wantResult string
		checkErr   func(t *testing.T, err error)
	}{
		{
			name: "PlainTextErrorWithStderr",
			script: `#!/bin/sh
echo "Plain text review output"
echo "Some stderr message" >&2
`,
			checkErr: func(t *testing.T, err error) {
				require.Error(t, err)
				assert.Contains(t, err.Error(), "Some stderr message")
				assert.Contains(t, err.Error(), "stream-json")
			},
		},
		{
			name: "LargeStderrPreserved",
			script: `#!/bin/sh
echo "Plain text"
yes "This is a long stderr line that will contribute to the total size" | head -n 200 >&2
`,
			checkErr: func(t *testing.T, err error) {
				require.Error(t, err)
				assert.Contains(t, err.Error(), strings.Repeat("This is a long stderr line that will contribute to the total size\n", 200))
			},
		},
		{
			name: "StreamJSONNoResult",
			script: `#!/bin/sh
echo '{"type":"init","session_id":"d91bc4f1-01d9-4c9f-9b07-23ae0ecb39f2","model":"gemini-2.5-flash"}'
`,
			wantResult: "No review output generated",
		},
		{
			name: "IOError",
			script: `#!/bin/sh
echo "Error message" >&2
exit 1
`,
			checkErr: func(t *testing.T, err error) {
				require.Error(t, err)
				assert.Contains(t, err.Error(), "gemini failed")
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)

			scriptPath := writeGeminiTempCommand(t, tc.script)
			a := NewGeminiAgent(scriptPath)
			var output bytes.Buffer

			res, err := a.Review(t.Context(), t.TempDir(), "sha", "prompt", &output)

			if tc.checkErr != nil {
				tc.checkErr(t, err)
				return
			}
			require.NoError(err)
			assert.Equal(tc.wantResult, res)
		})
	}
}

func TestGeminiReview_ModelNotFoundFallback(t *testing.T) {
	agenttest.SkipIfWindows(t)
	fixture, err := filepath.Abs(filepath.Join("testdata", "gemini-stream.jsonl"))
	require.NoError(t, err)
	for _, tc := range []struct {
		name                string
		lateStderr          bool
		sessionID           string
		fallbackSessionID   string
		emitFailedSessionID bool
		startedTurn         bool
		wantErr             bool
	}{
		{name: "read-only fallback"},
		{name: "fallback captures late stderr", lateStderr: true},
		{name: "fallback resumes the same session", sessionID: "resumed-model-session"},
		{
			name:                "fallback replaces resumed capture",
			sessionID:           "resumed-model-session",
			fallbackSessionID:   "fallback-model-session",
			emitFailedSessionID: true,
		},
		{
			name:      "started resumed turn does not fall back",
			sessionID: "resumed-model-session", startedTurn: true, wantErr: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			callsFile := filepath.Join(t.TempDir(), "calls")
			argsFile := filepath.Join(t.TempDir(), "args")
			successFixture := fixture
			if tc.sessionID != "" {
				fallbackSessionID := tc.fallbackSessionID
				if fallbackSessionID == "" {
					fallbackSessionID = tc.sessionID
				}
				contents, readErr := os.ReadFile(fixture)
				require.NoError(t, readErr)
				contents = []byte(strings.Replace(string(contents), "d91bc4f1-01d9-4c9f-9b07-23ae0ecb39f2", fallbackSessionID, 1))
				if tc.startedTurn {
					resultStart := strings.Index(string(contents), `{"type":"result"`)
					require.NotEqual(t, -1, resultStart, "captured stream has a terminal result")
					contents = contents[:resultStart]
				}
				successFixture = filepath.Join(t.TempDir(), "resumed-success.jsonl")
				require.NoError(t, os.WriteFile(successFixture, contents, 0o600))
			}
			t.Setenv("CALLS_FILE", callsFile)
			t.Setenv("ARGS_FILE", argsFile)
			t.Setenv("LATE_STDERR", strconv.FormatBool(tc.lateStderr))
			t.Setenv("RESUMED_SESSION", strconv.FormatBool(tc.sessionID != ""))
			t.Setenv("EMIT_FAILED_SESSION_ID", strconv.FormatBool(tc.emitFailedSessionID))
			t.Setenv("FAILED_SESSION_ID", tc.sessionID)
			t.Setenv("STARTED_TURN", strconv.FormatBool(tc.startedTurn))
			scriptPath := writeGeminiTempCommand(t, `#!/bin/sh
if [ "$1" = "--version" ]; then echo "0.34.0"; exit 0; fi
echo call >> "$CALLS_FILE"
printf '%s\n' "$@" >> "$ARGS_FILE"
has_model=0
for arg in "$@"; do
  if [ "$arg" = "-m" ]; then has_model=1; fi
done
if [ "$has_model" = "1" ]; then
  if [ "$RESUMED_SESSION" = "true" ] && [ "$STARTED_TURN" = "true" ]; then
    cat "$SUCCESS_FILE"
  fi
  if [ "$EMIT_FAILED_SESSION_ID" = "true" ]; then
    echo "{\"type\":\"init\",\"session_id\":\"$FAILED_SESSION_ID\"}"
  fi
  if [ "$LATE_STDERR" = "true" ]; then
    echo '{"type":"init","session_id":"failed-model-session"}'
    exec 1>&-
    sleep 0.05
  fi
  echo "Error: model is not found for API version v1" >&2
  exit 1
fi
cat "$SUCCESS_FILE"
`)
			t.Setenv("SUCCESS_FILE", successFixture)

			a := NewGeminiAgent(scriptPath)
			var capturedSessionIDs []string
			resetCalls := 0
			capture := NewSessionCaptureWriter(io.Discard, func(sessionID string) {
				capturedSessionIDs = append(capturedSessionIDs, sessionID)
			}, func() error {
				resetCalls++
				return nil
			})
			if tc.sessionID != "" {
				a = a.WithSessionID(tc.sessionID).(*GeminiAgent)
			}
			result, err := a.Review(t.Context(), t.TempDir(), "sha", "prompt", capture)
			if tc.wantErr {
				require.ErrorContains(t, err, "model is not found")
			} else {
				require.NoError(t, err)
				assert.JSONEq(t, `{"passed":true,"findings":[]}`, result)
			}
			calls, readErr := os.ReadFile(callsFile)
			require.NoError(t, readErr)
			wantCalls := "call\ncall\n"
			if tc.wantErr {
				wantCalls = "call\n"
			}
			assert.Equal(t, wantCalls, string(calls))
			args, readErr := os.ReadFile(argsFile)
			require.NoError(t, readErr)
			if tc.sessionID != "" {
				wantResumeCalls := 2
				if tc.wantErr {
					wantResumeCalls = 1
				}
				assert.Equal(t, wantResumeCalls, strings.Count(string(args), "--resume\n"+tc.sessionID+"\n"))
				assert.Zero(t, resetCalls, "the fallback keeps the resumed conversation's source link")
				if tc.emitFailedSessionID {
					assert.Equal(t, []string{tc.sessionID, tc.fallbackSessionID}, capturedSessionIDs)
					assert.Equal(t, tc.fallbackSessionID, capture.SessionID())
				}
			} else {
				assert.Zero(t, strings.Count(string(args), "--resume\n"))
				assert.Equal(t, 1, resetCalls, "fresh fallback resets captured session state")
			}
			if tc.startedTurn {
				assert.Equal(t, tc.sessionID, capture.SessionID())
			}
		})
	}
}

func TestGeminiReview_ExplicitModelNoFallback(t *testing.T) {
	agenttest.SkipIfWindows(t)

	// Empty and explicit models must fail fast instead of retrying.
	for _, tc := range []struct {
		name  string
		model string
	}{
		{name: "empty model"},
		{name: "explicit model", model: "user-specified-model"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			counterFile := filepath.Join(t.TempDir(), "invocations")
			scriptPath := writeGeminiTempCommand(t, `#!/bin/sh
echo "invoked" >> "$COUNTER_FILE"
echo "Error: model is not found for API version v1" >&2
exit 1
`)

			t.Setenv("COUNTER_FILE", counterFile)
			a := NewGeminiAgent(scriptPath)
			if tc.model == "" {
				a.Model = ""
			} else {
				a = a.WithModel(tc.model).(*GeminiAgent)
			}
			var output bytes.Buffer
			_, err := a.Review(t.Context(), t.TempDir(), "sha", "prompt", &output)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "gemini failed")

			countBytes, readErr := os.ReadFile(counterFile)
			require.NoError(t, readErr)
			assert.Equal(t, 1, strings.Count(string(countBytes), "invoked"), "model should invoke exactly once, not retry")
		})
	}
}

func TestIsModelNotFoundError(t *testing.T) {
	tests := []struct {
		stderr string
		want   bool
	}{
		{"models/gemini-3.1-pro is not found", true},
		{"Error: model is not found for API version v1", true},
		{"Model not found: gemini-old", true},
		{"NOT_FOUND: model gemini-xyz not_found", true},
		{"quota exceeded for model gemini-2.5-pro", false},
		{"connection refused", false},
		{"", false},
	}
	for _, tc := range tests {
		got := isModelNotFoundError(tc.stderr)
		assert.Equal(t, tc.want, got, "isModelNotFoundError(%q)", tc.stderr)
	}
}

func TestGeminiAntigravityReviewPrompt(t *testing.T) {
	agenttest.SkipIfWindows(t)
	argsFile := filepath.Join(t.TempDir(), "args")
	t.Setenv("ARGS_FILE", argsFile)
	script := agenttest.WriteTempCommand(t, `#!/bin/sh
if [ "$1" = "--version" ]; then echo "1.1.1"; exit 0; fi
printf '%s\n' "$@" > "$ARGS_FILE"
if [ "${0##*/}" = gemini ]; then
  cat >> "$ARGS_FILE"
  echo '{"type":"result","result":"Review"}'
else
  echo "Review"
fi
`)
	agy := filepath.Join(filepath.Dir(script), "agy")
	require.NoError(t, os.Rename(script, agy))
	legacy := filepath.Join(t.TempDir(), "gemini")
	data, err := os.ReadFile(agy)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(legacy, data, 0o755))
	for _, tc := range []struct {
		name                              string
		command                           string
		agentic, planning, unsafe, notice bool
	}{
		{"readonly", agy, false, false, false, true},
		{"agentic", agy, true, false, false, false},
		{"legacy", legacy, false, false, false, false},
		{"planning agentic", agy, true, true, false, true},
		{"planning unsafe", agy, false, true, true, true},
		{"unsafe", agy, false, false, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prev := AllowUnsafeAgents()
			SetAllowUnsafeAgents(tc.unsafe)
			t.Cleanup(func() { SetAllowUnsafeAgents(prev) })
			a := NewGeminiAgent(tc.command)
			a.Agentic = tc.agentic
			ctx := context.WithValue(t.Context(), planningContextKey{}, tc.planning)
			_, err := a.Review(ctx, t.TempDir(), "sha", "original", &bytes.Buffer{})
			require.NoError(t, err)
			args, err := os.ReadFile(argsFile)
			require.NoError(t, err)
			assert.Contains(t, string(args), "original")
			assert.Equal(t, tc.notice, strings.Contains(string(args), readOnlyReviewNotice))
		})
	}
}
