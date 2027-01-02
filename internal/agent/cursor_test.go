package agent

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/agent/agenttest"
)

func TestCursorBuildArgs_Table(t *testing.T) {
	tests := []struct {
		name        string
		agentic     bool
		trust       bool
		model       string
		wantArgs    []string
		excludeArgs []string
	}{
		{
			name:    "Review Mode (Default)",
			agentic: false,
			wantArgs: []string{
				"-p",
				"--output-format", "stream-json",
				"--model", "auto",
				"--mode", "plan",
			},
			excludeArgs: []string{"--force", "--trust"},
		},
		{
			name:    "Review Mode With Trust",
			agentic: false,
			trust:   true,
			wantArgs: []string{
				"-p",
				"--output-format", "stream-json",
				"--model", "auto",
				"--mode", "plan",
				"--trust",
			},
			excludeArgs: []string{"--force"},
		},
		{
			name:    "Agentic Mode",
			agentic: true,
			trust:   true,
			wantArgs: []string{
				"--force",
			},
			excludeArgs: []string{"--mode", "plan", "--trust"},
		},
		{
			name:     "Custom Model",
			agentic:  false,
			model:    "gpt-5.2-codex-high",
			wantArgs: []string{"--model", "gpt-5.2-codex-high"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := NewCursorAgent("agent")
			if tt.trust {
				a = a.WithTrust(true)
			}
			if tt.model != "" {
				var ok bool
				a, ok = a.WithModel(tt.model).(*CursorAgent)
				require.True(t, ok, "expected *CursorAgent")

			}

			args := a.buildArgs(tt.agentic)

			for _, want := range tt.wantArgs {
				assertContainsArg(t, args, want)
			}
			for _, exclude := range tt.excludeArgs {
				assertNotContainsArg(t, args, exclude)
			}
		})
	}
}

func TestCursorParseStreamJSON(t *testing.T) {
	tests := []struct {
		name           string
		input          string
		expectedResult string
	}{
		{
			name: "ResultEvent",
			input: `{"type":"system","subtype":"init"}
{"type":"assistant","message":{"content":"Reviewing..."}}
{"type":"result","result":"LGTM"}
`,
			expectedResult: "LGTM",
		},
		{
			name: "AssistantFallback",
			input: `{"type":"system","subtype":"init"}
{"type":"assistant","message":{"content":"First"}}
{"type":"assistant","message":{"content":"Second"}}
`,
			expectedResult: "First\nSecond",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res, err := parseStreamJSON(strings.NewReader(tt.input), nil)
			require.NoError(t, err)
			assert.Equal(t, tt.expectedResult, res)
		})
	}
}

func TestCursorReview(t *testing.T) {
	agenttest.SkipIfWindows(t)

	tests := []struct {
		name         string
		model        string
		trust        bool
		prompt       string
		mock         MockCLIOpts
		wantArgPair  []string
		wantArgs     []string
		excludeArgs  []string
		checkStdin   bool
		wantResult   string
		wantStreamed []string
		wantErrSubs  []string
	}{
		{
			name:        "passes model flag",
			model:       "test-model",
			mock:        MockCLIOpts{CaptureArgs: true, StdoutLines: []string{`{"type":"result","result":"ok"}`}},
			wantArgPair: []string{"--model", "test-model"},
			excludeArgs: []string{"--trust"},
			wantResult:  "ok",
		},
		{
			name:       "passes trust flag when enabled",
			trust:      true,
			mock:       MockCLIOpts{CaptureArgs: true, StdoutLines: []string{`{"type":"result","result":"ok"}`}},
			wantArgs:   []string{"--mode", "plan", "--trust"},
			wantResult: "ok",
		},
		{
			name:       "pipes prompt via stdin",
			prompt:     "Review this commit carefully",
			mock:       MockCLIOpts{CaptureArgs: true, CaptureStdin: true, StdoutLines: []string{`{"type":"result","result":"ok"}`}},
			checkStdin: true,
			wantResult: "ok",
		},
		{
			name:       "empty output",
			mock:       MockCLIOpts{StdoutLines: []string{`{"type":"system","subtype":"init"}`}},
			wantResult: "No review output generated",
		},
		{
			name: "streams progress to output",
			mock: MockCLIOpts{StdoutLines: []string{
				`{"type":"assistant","message":{"content":[{"type":"text","text":"Reviewing..."}]}}`,
				`{"type":"result","result":"ok"}`,
			}},
			wantResult:   "ok",
			wantStreamed: []string{`"type":"assistant"`, `"Reviewing..."`},
		},
		{
			name: "error result",
			mock: MockCLIOpts{StdoutLines: []string{
				`{"type":"system","subtype":"init"}`,
				`{"type":"result","is_error":true,"result":"","error":{"message":"Invalid API key"}}`,
			}},
			wantErrSubs: []string{"Invalid API key"},
		},
		{
			name: "error result non-zero exit",
			mock: MockCLIOpts{
				StdoutLines: []string{
					`{"type":"system","subtype":"init"}`,
					`{"type":"result","is_error":true,"result":"","error":{"message":"quota exceeded"}}`,
				},
				ExitCode: 1,
			},
			wantErrSubs: []string{"quota exceeded", "failed"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mock := mockAgentCLI(t, tt.mock)
			cursor := NewCursorAgent(mock.CmdPath)
			if tt.trust {
				cursor = cursor.WithTrust(true)
			}
			var a Agent = cursor
			if tt.model != "" {
				a = a.WithModel(tt.model)
			}
			prompt := tt.prompt
			if prompt == "" {
				prompt = "review this"
			}
			var streamed strings.Builder
			var out *strings.Builder
			if len(tt.wantStreamed) > 0 {
				out = &streamed
			}
			var result string
			var err error
			if out != nil {
				result, err = a.Review(t.Context(), t.TempDir(), "abc123", prompt, out)
			} else {
				result, err = a.Review(t.Context(), t.TempDir(), "abc123", prompt, nil)
			}
			if len(tt.wantErrSubs) > 0 {
				require.Error(t, err)
				for _, sub := range tt.wantErrSubs {
					assert.Contains(t, err.Error(), sub)
				}
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantResult, result)
			for _, sub := range tt.wantStreamed {
				assert.Contains(t, streamed.String(), sub)
			}
			if len(tt.wantArgPair) > 0 {
				assertArgsContainContiguous(t, readMockArgs(t, mock.ArgsFile), tt.wantArgPair)
			}
			if len(tt.wantArgs) > 0 || len(tt.excludeArgs) > 0 {
				gotArgs := readMockArgs(t, mock.ArgsFile)
				for _, want := range tt.wantArgs {
					assertContainsArg(t, gotArgs, want)
				}
				for _, exclude := range tt.excludeArgs {
					assertNotContainsArg(t, gotArgs, exclude)
				}
			}
			if tt.checkStdin {
				assertFileContent(t, mock.StdinFile, prompt)
				assertFileNotContains(t, mock.ArgsFile, prompt)
			}
		})
	}
}
