package streamfmt

import (
	"bytes"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFormatter_GrokRendering(t *testing.T) {
	// Not parallel: New() → GlamourStyle() mutates package-level termstyle state.
	tests := []streamTestCase{
		{
			name:     "text data",
			events:   []string{`{"type":"text","data":"Hello review"}`, `{"type":"end","stopReason":"EndTurn"}`},
			contains: []string{"Hello review"},
		},
		{
			name:     "thought as reasoning",
			events:   []string{`{"type":"thought","data":"considering the diff"}`, `{"type":"end"}`},
			contains: []string{"considering the diff"},
		},
		// Official streaming-json fixtures (rawInput / title / kind).
		{
			name:        "read_file tool_call rawInput path",
			events:      []string{`{"type":"tool_call","toolCallId":"call_1","title":"Read","kind":"read","status":"in_progress","toolName":"read_file","rawInput":{"path":"internal/foo.go"},"content":[],"locations":[]}`},
			contains:    []string{"Read", "internal/foo.go"},
			notContains: []string{`"type":"tool_call"`, "rawInput"},
		},
		{
			name:     "grep tool_call rawInput",
			events:   []string{`{"type":"tool_call","toolCallId":"2","title":"Grep","kind":"search","toolName":"grep","rawInput":{"pattern":"TODO","path":"."}}`},
			contains: []string{"Grep", "TODO"},
		},
		{
			name:     "list_dir tool_call rawInput",
			events:   []string{`{"type":"tool_call","toolCallId":"3","title":"List","kind":"search","toolName":"list_dir","rawInput":{"path":"cmd"}}`},
			contains: []string{"List", "cmd"},
		},
		{
			name:     "shell agentic tool_call rawInput",
			events:   []string{`{"type":"tool_call","toolCallId":"4","title":"Bash","kind":"execute","toolName":"run_terminal_cmd","rawInput":{"command":"go test ./..."}}`},
			contains: []string{"Bash", "go test"},
		},
		{
			name:     "edit agentic tool_call rawInput",
			events:   []string{`{"type":"tool_call","toolCallId":"5","title":"Edit","kind":"edit","toolName":"search_replace","rawInput":{"file_path":"a.go","old_string":"x","new_string":"y"}}`},
			contains: []string{"Edit", "a.go"},
		},
		{
			name: "tool_call once; update without toolName does not duplicate",
			events: []string{
				`{"type":"tool_call","toolCallId":"dup","title":"Read","kind":"read","toolName":"read_file","rawInput":{"path":"once.go"},"content":[],"locations":[]}`,
				`{"type":"tool_call_update","toolCallId":"dup","status":"completed","content":[],"rawOutput":{"lines":42},"locations":[]}`,
			},
			counts:      map[string]int{"once.go": 1},
			notContains: []string{"rawOutput", `"type":"tool_call_update"`},
		},
		{
			name: "failed tool update from rawOutput without toolName",
			events: []string{
				`{"type":"tool_call","toolCallId":"f1","title":"Grep","kind":"search","toolName":"grep","rawInput":{"pattern":"x"}}`,
				`{"type":"tool_call_update","toolCallId":"f1","status":"failed","content":[],"rawOutput":{"error":"permission denied"}}`,
			},
			contains:    []string{"Grep", "failed", "permission denied"},
			notContains: []string{`"type":"tool_call_update"`, "rawOutput"},
		},
		{
			name: "failed update content array detail",
			events: []string{
				`{"type":"tool_call","toolCallId":"f2","toolName":"read_file","rawInput":{"path":"secret.go"}}`,
				`{"type":"tool_call_update","toolCallId":"f2","status":"failed","content":[{"type":"text","text":"access denied"}]}`,
			},
			contains: []string{"failed", "access denied"},
		},
		{
			name:     "title used when toolName absent",
			events:   []string{`{"type":"tool_call","toolCallId":"t1","title":"Read","kind":"read","rawInput":{"path":"only-title.go"}}`},
			contains: []string{"Read", "only-title.go"},
		},
		{
			name:   "plan suppressed",
			events: []string{`{"type":"plan","data":"1. read files 2. summarize"}`},
			empty:  true,
		},
		{
			name:        "error event formats string message",
			events:      []string{`{"type":"error","message":"auth failed"}`},
			contains:    []string{"error: auth failed"},
			notContains: []string{`"type":"error"`, `{"type"`},
		},
		{
			name:   "end and session suppressed",
			events: []string{`{"type":"end","stopReason":"end_turn","sessionId":"abc"}`, `{"type":"session","sessionId":"abc"}`},
			empty:  true,
		},
	}
	for _, tc := range tests {
		runStreamTestCase(t, "grok", tc)
	}
}

// If incremental rendering finalizes Grok state between polls, adjacent text
// frames no longer form one Markdown document and wrap independently.
func TestGrokDecoderKeepsAdjacentTextAcrossIncrementalChunks(t *testing.T) {
	var out bytes.Buffer
	fmtr := NewWithWidth(
		&out, 24, GlamourStyle(), DecoderForAgent("grok"),
	)

	require.NoError(t, RenderLogChunkWith(
		strings.NewReader(`{"type":"text","data":"**adjacent"}`+"\n"),
		fmtr,
	))
	assert.Empty(t, out.String())
	require.NoError(t, RenderLogChunkWith(
		strings.NewReader(`{"type":"text","data":" text**"}`+"\n"),
		fmtr,
	))
	assert.Empty(t, out.String())
	require.NoError(t, RenderLogWith(
		strings.NewReader(`{"type":"end"}`+"\n"), fmtr,
	))

	plain := StripANSI(out.String())
	assert.Contains(t, plain, "adjacent text")
	assert.NotContains(t, plain, "**")
}

// If Grok thought frames are rendered independently, token-sized provider
// chunks consume one terminal row each instead of wrapping as prose.
func TestGrokThoughtChunksRenderAsWrappedProse(t *testing.T) {
	tests := []struct {
		name  string
		width int
		want  []string
	}{
		{
			name:  "wide",
			width: 80,
			want:  []string{"This synthetic reasoning flows as normal prose."},
		},
		{
			name:  "narrow",
			width: 24,
			want: []string{
				"This synthetic",
				"reasoning flows as",
				"normal prose.",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var out bytes.Buffer
			fmtr := NewWithWidth(
				&out, tt.width, GlamourStyle(), DecoderForAgent("grok"),
			)

			require.NoError(t, RenderLogChunkWith(
				strings.NewReader(strings.Join([]string{
					`{"type":"thought","data":"This synthetic"}`,
					`{"type":"thought","data":" reasoning flows"}`,
				}, "\n")+"\n"),
				fmtr,
			))
			assert.Empty(t, out.String())
			require.NoError(t, RenderLogWith(
				strings.NewReader(strings.Join([]string{
					`{"type":"thought","data":" as normal prose."}`,
					`{"type":"end"}`,
				}, "\n")+"\n"),
				fmtr,
			))

			plain := strings.TrimSuffix(StripANSI(out.String()), "\n")
			assert.Equal(t, tt.want, strings.Split(plain, "\n"))
		})
	}
}

// If Grok thought assembly normalizes whitespace, intentional paragraphs and
// structured blocks collapse into one line.
func TestGrokThoughtChunksPreserveStructuredLineBreaks(t *testing.T) {
	var out bytes.Buffer
	fmtr := NewWithWidth(
		&out, 80, GlamourStyle(), DecoderForAgent("grok"),
	)
	input := strings.Join([]string{
		`{"type":"thought","data":"Inspection notes:\n\n"}`,
		`{"type":"thought","data":"- branch A\n- branch B\n\n"}`,
		"{\"type\":\"thought\",\"data\":\"```text\\nstatus: ok\\n```\"}",
		`{"type":"end"}`,
	}, "\n") + "\n"

	require.NoError(t, RenderLogWith(strings.NewReader(input), fmtr))

	assert.Equal(t, strings.Join([]string{
		"Inspection notes:",
		"",
		"- branch A",
		"- branch B",
		"",
		"```text",
		"status: ok",
		"```",
		"",
	}, "\n"), StripANSI(out.String()))
}

func TestDecodeClaudeMessage_RejectsString(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	_, _, ok := decodeClaudeMessage(nil)
	assert.False(ok)

	_, _, ok = decodeClaudeMessage(jsonRaw(`"auth failed"`))
	assert.False(ok)

	role, content, ok := decodeClaudeMessage(jsonRaw(`{"role":"assistant","content":[{"type":"text","text":"hi"}]}`))
	require.True(ok)
	assert.Equal("assistant", role)
	assert.NotEmpty(content)

	assert.Equal("auth failed", jsonStringField(jsonRaw(`"auth failed"`)))
	assert.Empty(jsonStringField(jsonRaw(`{"role":"assistant"}`)))
}

func jsonRaw(s string) []byte {
	return []byte(s)
}
