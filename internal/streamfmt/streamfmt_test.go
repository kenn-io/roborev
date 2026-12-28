package streamfmt

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"testing"

	"charm.land/glamour/v2/styles"
	"github.com/muesli/termenv"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// streamFormatterFixture wraps the buffer and formatter setup
// common to most tests.
type streamFormatterFixture struct {
	buf bytes.Buffer
	f   *Formatter
}

func newFixture(tty bool, agent string) *streamFormatterFixture {
	fix := &streamFormatterFixture{}
	fix.f = New(&fix.buf, tty, DecoderForAgent(agent))
	return fix
}

func (fix *streamFormatterFixture) writeLine(s string) {
	_, _ = fix.f.Write([]byte(s + "\n"))
}

func (fix *streamFormatterFixture) output() string {
	return StripANSI(fix.buf.String())
}

func (fix *streamFormatterFixture) assertContains(t *testing.T, substr string) {
	t.Helper()
	assert.Contains(t, fix.output(), substr,
		"expected output to contain %q, got:\n%s", substr, fix.output())
}

func (fix *streamFormatterFixture) assertNotContains(t *testing.T, substr string) {
	t.Helper()
	assert.NotContains(t, fix.output(), substr,
		"expected output NOT to contain %q, got:\n%s", substr, fix.output())
}

func (fix *streamFormatterFixture) assertEmpty(t *testing.T) {
	t.Helper()
	assert.Empty(t, fix.output(), "expected empty output")
}

func (fix *streamFormatterFixture) assertCount(t *testing.T, substr string, want int) {
	t.Helper()
	got := strings.Count(fix.output(), substr)
	assert.Equal(t, want, got,
		"expected output to contain %q %d time(s), got %d:\n%s", substr, want, got, fix.output())
}

type streamTestCase struct {
	name        string
	events      []string
	contains    []string
	notContains []string
	counts      map[string]int
	empty       bool
	checkOutput func(*testing.T, *streamFormatterFixture)
}

func runStreamTestCase(t *testing.T, agent string, tc streamTestCase) {
	t.Run(tc.name, func(t *testing.T) {
		fix := newFixture(true, agent)
		for _, event := range tc.events {
			fix.writeLine(event)
		}

		if tc.empty {
			fix.assertEmpty(t)
		}
		for _, s := range tc.contains {
			fix.assertContains(t, s)
		}
		for _, s := range tc.notContains {
			fix.assertNotContains(t, s)
		}
		for s, count := range tc.counts {
			fix.assertCount(t, s, count)
		}
		if tc.checkOutput != nil {
			tc.checkOutput(t, fix)
		}
	})
}

func TestFormatterTTYRendersPlainText(t *testing.T) {
	fix := newFixture(true, "plain")

	fix.writeLine("No issues found.")
	fix.writeLine("Summary: Updates docs.")

	fix.assertContains(t, "No issues found.")
	fix.assertContains(t, "Summary: Updates docs.")
}

func TestFormatterFlushCleansTerminalOutput(t *testing.T) {
	fix := newFixture(true, "plain")
	_, err := io.WriteString(fix.f, "exe\u009b.\u202epng")
	require.NoError(t, err)
	fix.f.Flush()
	fix.assertContains(t, "exe.png")
}

func TestRenderLogWithPreservesUnknownEventJSONForOtherAgents(t *testing.T) {
	tests := []struct {
		name, agent, line string
	}{
		{name: "claude Antigravity event", agent: "claude", line: `{"event":"init","conversation_id":"session-123"}`},
		{name: "gemini unknown event", agent: "gemini", line: `{"event":"retrying","attempt":2}`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var output bytes.Buffer
			fmtr := New(&output, true, DecoderForAgent(tc.agent))
			require.NoError(t, RenderLogWith(strings.NewReader(tc.line+"\n"), fmtr))
			assert.Contains(t, output.String(), tc.line)
		})
	}
}

func TestRenderLogWithDropsAntigravityStepUpdate(t *testing.T) {
	// From the stream-json example at https://antigravity.google/docs/cli/headless/.
	const event = `{"event":"step_update","step_update":{"conversation_id":"9ec58bfd-4d67-4f5e-83a5-9d907e9c6b1f","step_index":2,"state":"ACTIVE","step_type":"agent_response","text_delta":"apple"}}`
	var output bytes.Buffer
	fmtr := New(&output, true, DecoderForAgent("gemini"))
	require.NoError(t, RenderLogWith(strings.NewReader(event+"\n"), fmtr))
	assert.Empty(t, output.String())
}

func TestFormatter_NonTTY(t *testing.T) {
	fix := newFixture(false, "claude-code")
	raw := `{"type":"assistant","message":{"content":[{"type":"text","text":"hello"}]}}`
	fix.writeLine(raw)
	require.Equal(t, raw+"\n", fix.output(), "non-TTY should pass through raw")
}

type errWriter struct{}

func (errWriter) Write([]byte) (int, error) {
	return 0, io.ErrClosedPipe
}

func TestFormatter_WriteError(t *testing.T) {
	f := New(errWriter{}, true, DecoderForAgent("claude-code"))

	line := `{"type":"assistant","message":{"content":[{"type":"text","text":"hello"}]}}` + "\n"
	_, err := f.Write([]byte(line))
	require.ErrorIs(t, err, io.ErrClosedPipe, "expected ErrClosedPipe")
}

func TestFormatter_PartialWrites(t *testing.T) {
	fix := newFixture(true, "claude-code")

	full := `{"type":"assistant","message":{"content":[{"type":"text","text":"hello"}]}}` + "\n"
	_, _ = fix.f.Write([]byte(full[:20]))
	require.Equal(t, 0, fix.buf.Len(), "partial write should buffer")
	_, _ = fix.f.Write([]byte(full[20:]))
	fix.assertContains(t, "hello")
}

func TestFormatter_Anthropic(t *testing.T) {
	tests := []streamTestCase{
		{
			name: "ToolUse",
			events: []string{
				`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Read","input":{"file_path":"internal/gmail/ratelimit.go"}}]}}`,
				`{"type":"user","tool_use_result":{"filePath":"internal/gmail/ratelimit.go"}}`,
				`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Edit","input":{"file_path":"internal/gmail/ratelimit.go","old_string":"foo","new_string":"bar"}}]}}`,
				`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Bash","input":{"command":"go test ./internal/gmail/ -run TestRateLimiter"}}]}}`,
			},
			contains: []string{
				"Read   internal/gmail/ratelimit.go",
				"Edit   internal/gmail/ratelimit.go",
				"Bash   go test ./internal/gmail/ -run TestRateLimiter",
			},
			notContains: []string{"tool_use_result", "filePath"},
		},
		{
			name:     "TextOutput",
			events:   []string{`{"type":"assistant","message":{"content":[{"type":"text","text":"I'll fix this now."}]}}`},
			contains: []string{"I'll fix this now."},
		},
		{
			name:   "ResultSuppressed",
			events: []string{`{"type":"result","result":"final summary text"}`},
			empty:  true,
		},
		{
			name: "BashTruncation",
			events: []string{
				fmt.Sprintf(`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Bash","input":{"command":%q}}]}}`, strings.Repeat("x", 100)),
			},
			checkOutput: func(t *testing.T, fix *streamFormatterFixture) {
				got := fix.output()
				if len(got) > 100 {
					assert.Contains(t, got, "...", "long bash command should be truncated")
				}
			},
		},
		{
			name:     "GrepWithPath",
			events:   []string{`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Grep","input":{"pattern":"TODO","path":"internal/"}}]}}`},
			contains: []string{"Grep   TODO  internal/"},
		},
		{
			name:     "LegacyStringContent",
			events:   []string{`{"type":"assistant","message":{"content":"legacy string content"}}`},
			contains: []string{"legacy string content"},
		},
		{
			name: "MultipleContentBlocks",
			events: []string{
				`{"type":"assistant","message":{"content":[{"type":"text","text":"thinking..."},{"type":"tool_use","name":"Read","input":{"file_path":"main.go"}}]}}`,
			},
			contains: []string{"thinking...", "Read   main.go"},
		},
		{
			name: "TextToToolTransition",
			events: []string{
				`{"type":"assistant","message":{"content":[{"type":"text","text":"Reviewing code."}]}}`,
				`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Read","input":{"file_path":"main.go"}}]}}`,
				`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Edit","input":{"file_path":"main.go","old_string":"old","new_string":"new"}}]}}`,
				`{"type":"assistant","message":{"content":[{"type":"text","text":"Done fixing."}]}}`,
			},
			contains: []string{"Read   main.go", "Edit   main.go", "Done fixing."},
			checkOutput: func(t *testing.T, fix *streamFormatterFixture) {
				out := fix.output()
				lines := strings.Split(out, "\n")
				var emptyCount int
				for _, l := range lines {
					if strings.TrimSpace(l) == "" {
						emptyCount++
					}
				}
				require.GreaterOrEqual(t, emptyCount, 2,
					"expected at least 2 blank lines for transitions, got %d in:\n%s", emptyCount, out)
				for _, l := range lines {
					if strings.Contains(l, "Read") && strings.Contains(l, "main.go") {
						assert.True(t, strings.Contains(l, "|") || strings.Contains(l, "│"),
							"tool line should have gutter prefix, got: %q", l)
					}
				}
			},
		},
		{
			name:        "SanitizesAssistantText",
			events:      []string{`{"type":"assistant","message":{"content":[{"type":"text","text":"\u001b[31mred\u001b[0m normal \u001b]0;evil\u0007"}]}}`},
			contains:    []string{"red", "normal"},
			notContains: []string{"evil"},
			checkOutput: func(t *testing.T, fix *streamFormatterFixture) {
				raw := fix.buf.String()
				assert.NotContains(t, raw, "\x1b]0;", "OSC title escape leaked")
				assert.NotContains(t, raw, "\x07", "BEL char leaked")
				assert.NotContains(t, raw, "\x1b[31m", "injected SGR escape leaked")
			},
		},
		{
			name:     "SanitizesToolArgs",
			events:   []string{`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Read","input":{"file_path":"/tmp/\u001b]0;evil\u0007\u001b[31mred\u001b[0m.go"}}]}}`},
			contains: []string{"Read", ".go"},
			checkOutput: func(t *testing.T, fix *streamFormatterFixture) {
				raw := fix.buf.String()
				assert.NotContains(t, raw, "\x1b]0;", "OSC escape leaked in tool arg")
				assert.NotContains(t, raw, "\x07", "BEL char leaked in tool arg")
				assert.NotContains(t, raw, "\x1b[31m", "injected SGR escape leaked in tool arg")
			},
		},
		{
			name:     "SanitizesToolName",
			events:   []string{`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Read\u001b[31m","input":{"file_path":"clean.go"}}]}}`},
			contains: []string{"clean.go"},
			checkOutput: func(t *testing.T, fix *streamFormatterFixture) {
				assert.NotContains(t, fix.buf.String(), "\x1b[31m", "injected SGR in tool name leaked")
			},
		},
	}

	for _, tc := range tests {
		runStreamTestCase(t, "claude-code", tc)
	}
}

func TestFormatter_Gemini(t *testing.T) {
	tests := []streamTestCase{
		{
			name: "ToolUse",
			events: []string{
				`{"type":"init","session_id":"abc"}`,
				`{"type":"message","role":"user","content":"fix this"}`,
				`{"type":"message","role":"assistant","content":"I'll fix this.","delta":true}`,
				`{"type":"tool_use","tool_name":"read_file","tool_id":"t1","parameters":{"file_path":"main.go"}}`,
				`{"type":"tool_result","tool_id":"t1","status":"success"}`,
				`{"type":"tool_use","tool_name":"replace","tool_id":"t2","parameters":{"file_path":"main.go","old_string":"foo","new_string":"bar"}}`,
				`{"type":"tool_use","tool_name":"run_shell_command","tool_id":"t3","parameters":{"command":"go test ./..."}}`,
				`{"type":"result","status":"success"}`,
			},
			contains:    []string{"I'll fix this.", "Read   main.go", "Edit   main.go", "Bash   go test ./..."},
			notContains: []string{"session_id", "tool_id", "status"},
		},
		{
			// Exercises alias-table entries not covered by "ToolUse":
			// write_file, grep, glob, list_dir. list_dir specifically
			// takes a directory `path`, not a `pattern`, so it must
			// render through the List display path.
			name: "AliasCoverage",
			events: []string{
				`{"type":"tool_use","tool_name":"write_file","tool_id":"t1","parameters":{"file_path":"out.txt"}}`,
				`{"type":"tool_use","tool_name":"grep","tool_id":"t2","parameters":{"pattern":"TODO","path":"internal/"}}`,
				`{"type":"tool_use","tool_name":"glob","tool_id":"t3","parameters":{"pattern":"**/*.go"}}`,
				`{"type":"tool_use","tool_name":"list_dir","tool_id":"t4","parameters":{"path":"internal/streamfmt"}}`,
			},
			contains: []string{"Write  out.txt", "Grep   TODO  internal/", "Glob   **/*.go", "List   internal/streamfmt"},
		},
		{
			name:   "ToolResultSuppressed",
			events: []string{`{"type":"tool_result","tool_id":"t1","status":"success","output":"file contents here"}`},
			empty:  true,
		},
		{
			name:   "LegacyStringResult",
			events: []string{`{"type":"result","result":"done","status":"success"}`},
			empty:  true,
		},
		{
			name:        "SanitizesGeminiText",
			events:      []string{`{"type":"message","role":"assistant","content":"\u001b[1mbold\u001b[0m safe \u001b]0;title\u0007"}`},
			contains:    []string{"bold", "safe"},
			notContains: []string{"title"},
			checkOutput: func(t *testing.T, fix *streamFormatterFixture) {
				raw := fix.buf.String()
				assert.NotContains(t, raw, "\x1b]0;", "OSC escape leaked in Gemini text")
				assert.NotContains(t, raw, "\x1b[1m", "injected bold escape leaked")
			},
		},
	}

	for _, tc := range tests {
		runStreamTestCase(t, "gemini", tc)
	}
}

func TestFormatter_GeminiAntigravityCapturedEvents(t *testing.T) {
	for _, tc := range []struct {
		name        string
		fixture     string
		contains    string
		notContains []string
	}{
		{
			name:        "captured init",
			fixture:     "../agent/testdata/antigravity-init-capture.jsonl",
			contains:    "Antigravity session started",
			notContains: []string{"conversation_id", "always-proceed"},
		},
		{
			name:        "successful result",
			fixture:     "../agent/testdata/antigravity-success-result-capture.jsonl",
			contains:    "RESUME_OK",
			notContains: []string{`"event":"result"`},
		},
		{
			name:        "historical error after completed response",
			fixture:     "../agent/testdata/antigravity-quota-result-capture.jsonl",
			contains:    "RESUME_OK",
			notContains: []string{"Individual quota reached", `"event":"result"`},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			captured, err := os.ReadFile(tc.fixture)
			require.NoError(t, err)
			var output bytes.Buffer
			fmtr := New(&output, true, DecoderForAgent("gemini"))
			require.NoError(t, RenderLogWith(bytes.NewReader(captured), fmtr))

			plain := StripANSI(output.String())
			assert.Contains(t, plain, tc.contains)
			for _, text := range tc.notContains {
				assert.NotContains(t, plain, text)
			}
		})
	}
}

func TestFormatter_OpenCode(t *testing.T) {
	tests := []streamTestCase{
		{
			name:     "Text",
			events:   []string{`{"type":"text","part":{"type":"text","text":"I found a bug in the code."}}`},
			contains: []string{"I found a bug in the code."},
		},
		{
			name: "Tool",
			events: []string{
				`{"type":"tool","part":{"type":"tool","tool":"Read","id":"tc_1","state":{"status":"running","input":{"file_path":"internal/server.go"}}}}`,
				`{"type":"tool","part":{"type":"tool","tool":"Bash","id":"tc_2","state":{"status":"running","input":{"command":"go test ./..."}}}}`,
				`{"type":"tool","part":{"type":"tool","tool":"Grep","id":"tc_3","state":{"status":"running","input":{"pattern":"TODO","path":"internal/"}}}}`,
			},
			contains: []string{"Read   internal/server.go", "Bash   go test ./...", "Grep   TODO  internal/"},
		},
		{
			name: "ToolDedup",
			events: []string{
				`{"type":"tool","part":{"type":"tool","tool":"Read","id":"tc_1","state":{"status":"pending"}}}`,
				`{"type":"tool","part":{"type":"tool","tool":"Read","id":"tc_1","state":{"status":"running","input":{"file_path":"main.go"}}}}`,
				`{"type":"tool","part":{"type":"tool","tool":"Read","id":"tc_1","state":{"status":"completed","input":{"file_path":"main.go"}}}}`,
			},
			counts: map[string]int{"Read   main.go": 1},
		},
		{
			name:     "Reasoning",
			events:   []string{`{"type":"reasoning","part":{"type":"reasoning","text":"Reviewing error handling changes"}}`},
			contains: []string{"Reviewing error handling changes"},
		},
		{
			name: "SuppressesLifecycle",
			events: []string{
				`{"type":"step_start","part":{"type":"step-start"}}`,
				`{"type":"step_finish","part":{"type":"step-finish","reason":"stop","cost":0.01}}`,
			},
			empty: true,
		},
		{
			name:   "PendingToolSuppressed",
			events: []string{`{"type":"tool","part":{"type":"tool","tool":"Read","id":"tc_1","state":{"status":"pending"}}}`},
			empty:  true,
		},
		{
			// opencode 1.4+ emits outer type "tool_use" while the nested part.type stays "tool".
			name:     "ToolUseOuterType",
			events:   []string{`{"type":"tool_use","part":{"type":"tool","tool":"Read","id":"tc_newshape","state":{"status":"completed","input":{"file_path":"internal/agent/opencode.go"}}}}`},
			contains: []string{"Read   internal/agent/opencode.go"},
		},
		{
			// opencode 1.4 emits lowercase tool names and camelCase input fields.
			name: "LowercaseNamesCamelCaseFields",
			events: []string{
				`{"type":"tool_use","part":{"type":"tool","tool":"read","id":"tc_read","state":{"status":"completed","input":{"filePath":"main.go","offset":1,"limit":2000}}}}`,
				`{"type":"tool_use","part":{"type":"tool","tool":"grep","id":"tc_grep","state":{"status":"completed","input":{"pattern":"TODO","path":"internal/"}}}}`,
				`{"type":"tool_use","part":{"type":"tool","tool":"glob","id":"tc_glob","state":{"status":"completed","input":{"pattern":"**/*.go"}}}}`,
				`{"type":"tool_use","part":{"type":"tool","tool":"bash","id":"tc_bash","state":{"status":"completed","input":{"command":"go test ./..."}}}}`,
				`{"type":"tool_use","part":{"type":"tool","tool":"edit","id":"tc_edit","state":{"status":"completed","input":{"filePath":"a.go","oldString":"x","newString":"y"}}}}`,
				`{"type":"tool_use","part":{"type":"tool","tool":"write","id":"tc_write","state":{"status":"completed","input":{"filePath":"new.txt","content":"hi"}}}}`,
				`{"type":"tool_use","part":{"type":"tool","tool":"webfetch","id":"tc_wf","state":{"status":"completed","input":{"url":"https://example.com"}}}}`,
				`{"type":"tool_use","part":{"type":"tool","tool":"list","id":"tc_list","state":{"status":"completed","input":{"path":"internal/streamfmt"}}}}`,
			},
			contains: []string{
				"Read   main.go",
				"Grep   TODO  internal/",
				"Glob   **/*.go",
				"Bash   go test ./...",
				"Edit   a.go",
				"Write  new.txt",
				"WebFetch https://example.com",
				"List   internal/streamfmt",
			},
		},
	}

	for _, tc := range tests {
		runStreamTestCase(t, "opencode", tc)
	}
}

func TestFormatter_CodexRendering(t *testing.T) {
	longCmd := "bash -lc " + strings.Repeat("x", 100)
	tests := []streamTestCase{
		{
			name: "Codex Events Lifecycle",
			events: []string{
				`{"type":"thread.started","thread_id":"abc123"}`,
				`{"type":"turn.started"}`,
				`{"type":"item.started","item":{"type":"command_execution","command":"bash -lc ls"}}`,
				`{"type":"item.updated","item":{"type":"command_execution","command":"bash -lc ls"}}`,
				`{"type":"item.completed","item":{"type":"command_execution","command":"bash -lc ls","exit_code":0}}`,
				`{"type":"item.updated","item":{"type":"file_change","changes":[{"path":"main.go","kind":"update"}]}}`,
				`{"type":"item.completed","item":{"type":"file_change","changes":[{"path":"main.go","kind":"update"}]}}`,
				`{"type":"item.updated","item":{"type":"agent_message","text":"draft"}}`,
				`{"type":"item.completed","item":{"type":"agent_message","text":"I fixed the issue."}}`,
				`{"type":"turn.completed","usage":{"input_tokens":100,"output_tokens":50}}`,
			},
			contains:    []string{"Bash   bash -lc ls", "Edit", "I fixed the issue."},
			counts:      map[string]int{"Bash   bash -lc ls": 1, "Edit": 1},
			notContains: []string{"thread_id", "turn.started", "input_tokens", "draft"},
		},
		{
			name: "Codex Updated Suppressed",
			events: []string{
				`{"type":"item.updated","item":{"type":"command_execution","command":"bash -lc ls"}}`,
				`{"type":"item.updated","item":{"type":"file_change","changes":[{"path":"main.go","kind":"update"}]}}`,
				`{"type":"item.updated","item":{"type":"agent_message","text":"still drafting"}}`,
			},
			empty: true,
		},
		{
			name: "Codex Sanitizes Control Chars",
			events: []string{
				`{"type":"item.completed","item":{"type":"agent_message","text":"\u001b[31mred\u001b[0m and \u0007bell"}}`,
				`{"type":"item.started","item":{"type":"command_execution","command":"bash -lc \u001b[32mls\u001b[0m"}}`,
			},
			contains:    []string{"red and bell", "Bash   bash -lc ls"},
			notContains: []string{"\x1b", "\x07"},
		},
		{
			name: "Codex Lifecycle Suppressed",
			events: []string{
				`{"type":"thread.started","thread_id":"abc"}`,
				`{"type":"turn.started"}`,
				`{"type":"turn.completed","usage":{"input_tokens":100}}`,
			},
			empty: true,
		},
		{
			name:   "Codex Command Truncation",
			events: []string{fmt.Sprintf(`{"type":"item.started","item":{"type":"command_execution","command":%q}}`, longCmd)},
			checkOutput: func(t *testing.T, fix *streamFormatterFixture) {
				assert.Contains(t, fix.output(), "...", "long codex command should be truncated")
			},
		},
		{
			// The 80-byte limit falls inside a two-byte letter.
			name:     "Codex Command Truncation Keeps Whole Letters",
			events:   []string{fmt.Sprintf(`{"type":"item.started","item":{"type":"command_execution","command":"bash -lc echo %s"}}`, strings.Repeat("ж", 50))},
			contains: []string{"bash -lc echo " + strings.Repeat("ж", 31) + "..."},
		},
		{
			name:     "Codex Reasoning Displayed",
			events:   []string{`{"type":"item.completed","item":{"type":"reasoning","text":"**Reviewing error handling changes**"}}`},
			contains: []string{"Reviewing error handling changes"},
		},
		{
			name: "Codex Reasoning Suppressed On Non-Completed",
			events: []string{
				`{"type":"item.started","item":{"type":"reasoning","text":"draft thinking"}}`,
				`{"type":"item.updated","item":{"type":"reasoning","text":"still thinking"}}`,
			},
			empty: true,
		},
	}

	for _, tc := range tests {
		runStreamTestCase(t, "codex", tc)
	}
}

func TestFormatter_PiRendering(t *testing.T) {
	tests := []streamTestCase{
		{
			name: "ToolCallsAndFinalText",
			events: []string{
				`{"type":"session","id":"pi-session-123"}`,
				`{"type":"agent_start"}`,
				`{"type":"turn_start"}`,
				`{"type":"message_update","assistantMessageEvent":{"type":"thinking_delta","delta":"checking repo"}}`,
				`{"type":"tool_execution_start","toolCallId":"tool-1","toolName":"bash","args":{"command":"go test ./..."}}`,
				`{"type":"tool_execution_update","toolCallId":"tool-1","toolName":"bash","args":{"command":"go test ./..."}}`,
				`{"type":"tool_execution_end","toolCallId":"tool-1","toolName":"bash","args":{"command":"go test ./..."}}`,
				`{"type":"tool_execution_start","toolCallId":"tool-2","toolName":"read","args":{"path":"internal/streamfmt/streamfmt.go"}}`,
				`{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"draft"}}`,
				`{"type":"message_update","assistantMessageEvent":{"type":"text_end","content":"Final review.\n\nNo issues found."}}`,
				`{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"Final review.\n\nNo issues found."}]}}`,
				`{"type":"turn_end"}`,
				`{"type":"agent_end"}`,
			},
			contains:    []string{"Bash   go test ./...", "Read   internal/streamfmt/streamfmt.go", "Final review.", "No issues found."},
			counts:      map[string]int{"Bash   go test ./...": 1, "Final review.": 1, "No issues found.": 1},
			notContains: []string{"checking repo", "draft", "tool_execution_update", "tool_execution_end", "pi-session-123"},
		},
		{
			name: "LifecycleSuppressed",
			events: []string{
				`{"type":"session","id":"pi-session-123"}`,
				`{"type":"agent_start"}`,
				`{"type":"turn_start"}`,
				`{"type":"turn_end"}`,
				`{"type":"agent_end"}`,
			},
			empty: true,
		},
		{
			name: "AssistantMessageEndText",
			events: []string{
				`{"type":"message_end","message":{"role":"user","content":[{"type":"text","text":"prompt echo"}]}}`,
				`{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"Final review from message_end."}]}}`,
			},
			contains:    []string{"Final review from message_end."},
			notContains: []string{"prompt echo"},
		},
	}

	// omp writes the same event stream as Pi.
	for _, agent := range []string{"pi", "omp"} {
		for _, tc := range tests {
			runStreamTestCase(t, agent, tc)
		}
	}
}

func TestSanitizeControl(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{"plain", "hello world", "hello world"},
		{"newlines collapsed", "line1\nline2\r\nline3", "line1 line2 line3"},
		{"ansi stripped", "\x1b[31mred\x1b[0m text", "red text"},
		{"control chars removed", "bell\x07here", "bellhere"},
		{"tabs kept", "col1\tcol2", "col1\tcol2"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, sanitizeControl(tt.input))
		})
	}
}

func TestSanitizeControlKeepNewlines(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{"C1 and bidi controls", "exe\u009b.\u202epng", "exe.png"},
		{"plain", "hello", "hello"},
		{"newlines preserved", "line1\nline2", "line1\nline2"},
		{"crlf normalized", "line1\r\nline2\rline3", "line1\nline2\nline3"},
		{"ansi stripped", "\x1b[32mgreen\x1b[0m", "green"},
		{"control chars removed", "bell\x07here", "bellhere"},
		{"tabs kept", "col1\tcol2", "col1\tcol2"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, SanitizeControlKeepNewlines(tt.input))
		})
	}
}

func TestRenderLogWithWrapsStderr(t *testing.T) {
	// Non-JSON lines (stderr from agent process) should be word-wrapped
	// to the formatter's width, not passed through verbatim.
	width := 40
	longStderr := strings.Repeat("x", 80)

	var buf bytes.Buffer
	fmtr := NewWithWidth(&buf, width, GlamourStyle(), DecoderForAgent("plain"))
	require.NoError(t, RenderLogWith(strings.NewReader(longStderr+"\n"), fmtr))

	for line := range strings.SplitSeq(strings.TrimRight(buf.String(), "\n"), "\n") {
		stripped := StripANSI(line)
		assert.LessOrEqual(t, len(stripped), width,
			"stderr line exceeds width %d: len=%d %q", width, len(stripped), stripped)
	}
}

func TestFormatterWidth(t *testing.T) {
	fmtr := NewWithWidth(io.Discard, 42, GlamourStyle(), DecoderForAgent("plain"))
	require.Equal(t, 42, fmtr.Width())
}

func TestResolveColorProfile(t *testing.T) {
	for _, tc := range []struct {
		name, noColor, colorMode string
		want                     func() termenv.Profile
	}{
		{"NO_COLOR returns Ascii", "1", "", func() termenv.Profile { return termenv.Ascii }},
		{"ROBOREV_COLOR_MODE=none returns Ascii", "", "none", func() termenv.Profile { return termenv.Ascii }},
		{"NO_COLOR takes precedence over ROBOREV_COLOR_MODE=dark", "1", "dark", func() termenv.Profile { return termenv.Ascii }},
		// Read the environment's profile after the subtest has set it.
		{"default returns env color profile", "", "", termenv.EnvColorProfile},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("NO_COLOR", tc.noColor)
			t.Setenv("ROBOREV_COLOR_MODE", tc.colorMode)
			assert.Equal(t, tc.want(), ResolveColorProfile())
		})
	}
}

func TestRenderMarkdownLineEndings(t *testing.T) {
	render := func(text string) []string {
		return RenderMarkdownLines(text, 80, 80, GlamourStyle(), 2, termenv.Ascii)
	}
	assert.Equal(t, render("first\n\nsecond"), render("first\r\n\rsecond"))
}

func TestRenderMarkdownLinesNoColor(t *testing.T) {
	// When colorProfile is Ascii, StripTrailingPadding removes all SGR
	// sequences (colors, bold, underline, reset) so no formatting can
	// bleed across lines.
	lines := RenderMarkdownLines("# Heading\n\nSome **bold** text.", 80, 80, GlamourStyle(), 2, termenv.Ascii)

	allSGR := regexp.MustCompile(`\x1b\[[0-9;]*m`)
	matches := allSGR.FindAllString(strings.Join(lines, "\n"), -1)
	assert.Empty(t, matches, "expected no SGR sequences with Ascii profile, got: %v", matches)
}

func TestGlamourStyleRespectsColorMode(t *testing.T) {
	// Use the upstream style configs as reference values so tests don't
	// break if glamour changes its default color palette.
	darkDocColor := *styles.DarkStyleConfig.Document.Color
	lightDocColor := *styles.LightStyleConfig.Document.Color
	require.NotEqual(t, darkDocColor, lightDocColor, "dark and light Document.Color must differ for this test to be meaningful")

	for _, tc := range []struct {
		name, noColor, colorMode, wantColor string
		wantAscii                           bool
	}{
		{"dark mode selects dark style", "", "dark", darkDocColor, false},
		{"light mode selects light style", "", "light", lightDocColor, false},
		{"light mode wins over ambient NO_COLOR for style base", "1", "light", lightDocColor, false},
		{"none mode selects dark style as base", "", "none", darkDocColor, false},
		{"NO_COLOR selects dark style as base", "1", "", darkDocColor, false},
		{"NO_COLOR takes precedence over dark mode", "1", "dark", darkDocColor, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("NO_COLOR", tc.noColor)
			t.Setenv("ROBOREV_COLOR_MODE", tc.colorMode)
			if tc.wantAscii {
				assert.Equal(t, termenv.Ascii, ResolveColorProfile())
			}
			style := GlamourStyle()
			require.NotNil(t, style.Document.Color)
			assert.Equal(t, tc.wantColor, *style.Document.Color)
		})
	}
}

func TestLooksLikeJSON(t *testing.T) {
	for _, tt := range []struct {
		input string
		want  bool
	}{
		{`{"type":"assistant"}`, true},
		{`  {"type":"tool"}`, true},
		{`not json`, false},
		{``, false},
		{`[1,2,3]`, false},
		{`{invalid}`, false},
		// Valid JSON but no "type" field — should NOT match
		{`{"foo":"bar"}`, false},
		// Empty type — should NOT match
		{`{"type":""}`, false},
	} {
		assert.Equal(t, tt.want, LooksLikeJSON(tt.input), "LooksLikeJSON(%q)", tt.input)
	}
}

func TestRenderMarkdownLinesTags(t *testing.T) {
	const input = "Expected Array<User> here; remove the <div> wrapper."
	lines := RenderMarkdownLines(input, 100, 100, GlamourStyle(), 2, termenv.Ascii)
	assert.Contains(t, strings.Join(lines, "\n"), input)
}

func TestRenderMarkdownLinesInlineEntities(t *testing.T) {
	const input = "Replace `&` with `&amp;` and `<` with `&lt;`."
	lines := RenderMarkdownLines(input, 100, 100, GlamourStyle(), 2, termenv.Ascii)
	got := strings.Join(lines, "\n")
	assert.Contains(t, got, "&amp;")
	assert.Contains(t, got, "&lt;")
}

func TestRenderMarkdownLinesTableLinkCode(t *testing.T) {
	const input = "| Command |\n| --- |\n| [Use `&amp;`](https://example.com) |"
	lines := RenderMarkdownLines(input, 100, 100, GlamourStyle(), 2, termenv.Ascii)
	assert.Contains(t, strings.Join(lines, "\n"), "Use &amp;")
}

func TestRenderMarkdownLinesImageCode(t *testing.T) {
	const input = "![Run `a && b`](test.png)"
	lines := RenderMarkdownLines(input, 100, 100, GlamourStyle(), 2, termenv.Ascii)
	assert.Contains(t, strings.Join(lines, "\n"), "Run a && b")
}
