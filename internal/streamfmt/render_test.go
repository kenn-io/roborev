package streamfmt

import (
	"bytes"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func executeRenderJobLog(
	t *testing.T, input string, isTTY bool, agent string,
) string {
	t.Helper()
	var buf bytes.Buffer
	fmtr := New(&buf, isTTY, DecoderForAgent(agent))
	require.NoError(t, RenderLogWith(
		strings.NewReader(input), fmtr,
	), "RenderLogWith")
	return buf.String()
}

func TestRenderJobLog_JSONL(t *testing.T) {
	input := strings.Join([]string{
		`{"type":"system","subtype":"init","session_id":"abc123"}`,
		`{"type":"assistant","message":{"content":[{"type":"text","text":"Reviewing the code."}]}}`,
		`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Read","input":{"file_path":"main.go"}}]}}`,
		`{"type":"tool_result","content":"file contents"}`,
		`{"type":"assistant","message":{"content":[{"type":"text","text":"Looks good overall."}]}}`,
	}, "\n")

	out := StripANSI(executeRenderJobLog(t, input, true, "claude-code"))

	assert.Contains(t, out, "Reviewing the code.")
	assert.Contains(t, out, "Read")
	assert.Contains(t, out, "main.go")
	assert.NotContains(t, out, `"type"`)
}

func TestRenderJobLog_Behaviors(t *testing.T) {
	tests := []struct {
		name        string
		input       string
		isJSON      bool
		agent       string
		wantContain []string
		wantExclude []string
		wantEmpty   bool
	}{
		{
			name:        "PlainText",
			input:       "line 1\nline 2\nline 3\n",
			isJSON:      true,
			agent:       "plain",
			wantContain: []string{"line 1", "line 3"},
		},
		{
			name:      "Empty",
			input:     "",
			isJSON:    true,
			agent:     "plain",
			wantEmpty: true,
		},
		{
			name:        "OversizedLine",
			input:       fmt.Sprintf(`{"type":"tool_result","content":"%s"}`, strings.Repeat("x", 2*1024*1024)),
			isJSON:      true,
			agent:       "claude-code",
			wantContain: []string{},
		},
		{
			name:        "PlainTextPreservesBlankLines",
			input:       "line 1\n\nline 3\n",
			isJSON:      true,
			agent:       "plain",
			wantContain: []string{"line 1\n\nline 3"},
		},
		{
			name:        "SanitizesControlChars",
			input:       "\x1b[31mred text\x1b[0m\n\x1b]0;evil title\x07\nclean line",
			isJSON:      true,
			agent:       "plain",
			wantContain: []string{"red text", "clean line"},
			wantExclude: []string{"\x1b[", "\x1b]", "\x07"},
		},
		{
			name: "SanitizeMixedJSONAndControl",
			input: strings.Join([]string{
				`{"type":"assistant","message":{"content":[{"type":"text","text":"ok"}]}}`,
				"\x1b[1mbold agent stderr\x1b[0m",
			}, "\n"),
			isJSON:      true,
			agent:       "claude-code",
			wantContain: []string{"ok", "bold agent stderr"},
			wantExclude: []string{"\x1b[1m"},
		},
		{
			name: "PreservesBlankLinesInMixedLog",
			input: strings.Join([]string{
				`{"type":"assistant","message":{"content":[{"type":"text","text":"hello"}]}}`,
				"stderr line 1",
				"",
				"stderr line 2",
			}, "\n"),
			isJSON:      true,
			agent:       "claude-code",
			wantContain: []string{"stderr line 1\n\n", "stderr line 2"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out := executeRenderJobLog(t, tt.input, tt.isJSON, tt.agent)
			if tt.wantEmpty {
				assert.Empty(t, out)
			}
			for _, want := range tt.wantContain {
				assert.Contains(t, out, want)
			}
			for _, exclude := range tt.wantExclude {
				assert.NotContains(t, out, exclude)
			}
		})
	}
}

func TestRenderJobLog_MixedJSONAndPlainText(t *testing.T) {
	input := strings.Join([]string{
		`{"type":"assistant","message":{"content":[{"type":"text","text":"Hello"}]}}`,
		`stderr: warning something`,
		`{"type":"assistant","message":{"content":[{"type":"text","text":"Done"}]}}`,
		`exit status 0`,
	}, "\n")

	out := executeRenderJobLog(t, input, false, "claude-code")

	assert.Contains(t, out, "Hello")
	assert.Contains(t, out, "stderr: warning something")
	assert.Contains(t, out, "Done")
	assert.Contains(t, out, "exit status 0")

	helloIdx := strings.Index(out, "Hello")
	stderrIdx := strings.Index(out, "stderr: warning")
	doneIdx := strings.Index(out, "Done")
	exitIdx := strings.Index(out, "exit status 0")
	assert.True(t,
		helloIdx < stderrIdx &&
			stderrIdx < doneIdx &&
			doneIdx < exitIdx,
		"output order wrong: Hello@%d stderr@%d Done@%d exit@%d",
		helloIdx, stderrIdx, doneIdx, exitIdx,
	)
}

// If non-TTY stderr is wrapped, downstream consumers receive extra record
// boundaries instead of the original piped line.
func TestRenderLogNonTTYPreservesLongStderr(t *testing.T) {
	line := strings.Repeat("x", 120)
	var out bytes.Buffer

	require.NoError(t, RenderLogWith(
		strings.NewReader(line+"\n"), New(&out, false, DecoderForAgent("")),
	))
	assert.Equal(t, line+"\n", out.String())
}

func TestRenderJobLog_OpenCodeEvents(t *testing.T) {
	input := strings.Join([]string{
		`{"type":"step_start","part":{"type":"step-start"}}`,
		`{"type":"text","part":{"type":"text","text":"Reviewing the code."}}`,
		`{"type":"tool","part":{"type":"tool","tool":"Read","id":"tc_1","state":{"status":"running","input":{"file_path":"main.go"}}}}`,
		`{"type":"text","part":{"type":"text","text":"Looks good overall."}}`,
		`{"type":"step_finish","part":{"type":"step-finish","reason":"stop"}}`,
	}, "\n")

	out := StripANSI(executeRenderJobLog(t, input, true, "opencode"))

	assert := assert.New(t)
	assert.Contains(out, "Reviewing the code.")
	assert.Contains(out, "Read")
	assert.Contains(out, "main.go")
	assert.Contains(out, "Looks good overall.")
	assert.NotContains(out, "step_start")
	assert.NotContains(out, "step_finish")
	assert.NotContains(out, `"type"`)
}

func TestStripTrailingPadding(t *testing.T) {
	bold := "\x1b[1m"
	underline := "\x1b[4m"
	reset := "\x1b[0m"
	red := "\x1b[31m"

	tests := []struct {
		name    string
		line    string
		noColor bool
		want    string
	}{
		{
			name:    "color mode appends reset",
			line:    red + "hello" + reset,
			noColor: false,
			want:    red + "hello" + reset,
		},
		{
			name:    "color mode strips trailing padding",
			line:    red + "hello" + reset + "   " + reset,
			noColor: false,
			want:    red + "hello" + reset,
		},
		{
			name:    "noColor strips mid-line bold",
			line:    bold + "hello" + reset,
			noColor: true,
			want:    "hello",
		},
		{
			name:    "noColor strips mid-line underline",
			line:    underline + "text" + reset,
			noColor: true,
			want:    "text",
		},
		{
			name:    "noColor strips mixed SGR sequences",
			line:    bold + underline + "mixed" + reset + " plain",
			noColor: true,
			want:    "mixed plain",
		},
		{
			name:    "noColor preserves plain text",
			line:    "no formatting here",
			noColor: true,
			want:    "no formatting here",
		},
		{
			name:    "noColor strips trailing padding and all SGR",
			line:    bold + "word" + reset + "   ",
			noColor: true,
			want:    "word",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := StripTrailingPadding(tt.line, tt.noColor)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestTruncateLongLinesOnlyTruncatesCodeBlocks(t *testing.T) {
	t.Parallel()
	longLine := "a very long line that exceeds the width by a lot and should be truncated down to size"
	input := "short\n```\n" + longLine + "\n```\n" + longLine
	out := TruncateLongLines(input, 20, 2)
	lines := strings.Split(out, "\n")

	assert.Len(t, lines, 5)
	assert.Equal(t, "short", lines[0])
	assert.LessOrEqual(t, len(lines[2]), 20)
	// Prose line outside code block should be preserved intact
	assert.Equal(t, lines[4], longLine)
}

func TestTruncateLongLinesFenceEdgeCases(t *testing.T) {
	t.Parallel()
	longLine := strings.Repeat("x", 50)
	tests := []struct {
		name      string
		input     string
		wantTrunc bool // whether longLine inside the fence should be truncated
	}{
		{
			name:      "tilde fence",
			input:     "~~~\n" + longLine + "\n~~~",
			wantTrunc: true,
		},
		{
			name:      "indented fence (2 spaces)",
			input:     "  ```\n" + longLine + "\n  ```",
			wantTrunc: true,
		},
		{
			name:      "4-backtick fence",
			input:     "````\n" + longLine + "\n````",
			wantTrunc: true,
		},
		{
			name:      "4-backtick fence not closed by 3",
			input:     "````\n" + longLine + "\n```",
			wantTrunc: true, // still inside — 3 backticks can't close a 4-backtick fence
		},
		{
			name:      "backtick fence with info string",
			input:     "```diff\n" + longLine + "\n```",
			wantTrunc: true,
		},
		{
			name:      "prose with triple backtick in text not a fence",
			input:     longLine, // no fence at all
			wantTrunc: false,
		},
		{
			name:      "closing backtick fence with info string does not close",
			input:     "```\n```lang\n" + longLine,
			wantTrunc: true, // long line after invalid closer is still inside fence
		},
		{
			name:      "closing tilde fence with text does not close",
			input:     "~~~\n~~~text\n" + longLine,
			wantTrunc: true, // long line after invalid closer is still inside fence
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out := TruncateLongLines(tt.input, 20, 2)
			lines := strings.SplitSeq(out, "\n")
			// Find the longLine (or its truncation) in the output
			found := false
			for line := range lines {
				if strings.Contains(line, "xxxxxxxxxx") { // 10 x's is enough to identify the line
					truncated := len(line) <= 20
					require.Equal(t, tt.wantTrunc, truncated)
					found = true
					break
				}
			}
			require.True(t, found, "Could not find long line in output")
		})
	}
}

func TestTruncateLongLinesPreservesNewlines(t *testing.T) {
	t.Parallel()
	// Ensure blank lines and structure are preserved
	input := "line1\n\n\nline4"
	out := TruncateLongLines(input, 80, 2)
	assert.Equal(t, out, input)
}

func TestSanitizeUnicodeCSI(t *testing.T) {
	const input = "\u009b31mBlocked\u009b0m"
	assert.Equal(t, "31mBlocked0m", SanitizeBlock(input))
	assert.Equal(t, "31mBlocked0m", SanitizeEscapes(input))
}
