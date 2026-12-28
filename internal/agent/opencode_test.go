//go:build integration

package agent

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/agent/agenttest"
)

func openCodeTextEvent(text string) string {
	b, err := json.Marshal(text)
	if err != nil {
		panic(err)
	}
	return `{"type":"text","part":{"type":"text","text":` + string(b) + `}}`
}

func TestOpenCodeReview(t *testing.T) {
	t.Parallel()
	agenttest.SkipIfWindows(t)

	tests := []struct {
		name            string
		model           string
		sessionID       string
		prompt          string
		mock            MockCLIOpts
		captureOutput   bool
		wantArgPairs    [][]string
		notWantArg      string
		checkStdin      bool
		wantResult      string
		notWantResult   []string
		wantStreamed    []string
		notWantStreamed []string
		wantErr         string
	}{
		{
			name:         "no model omits --model",
			prompt:       "review this",
			mock:         MockCLIOpts{CaptureArgs: true, StdoutLines: []string{openCodeTextEvent("ok")}},
			wantArgPairs: [][]string{{"--format", "json"}},
			notWantArg:   "--model",
			wantResult:   "ok",
		},
		{
			name:         "explicit model passes --model",
			model:        "openai/gpt-4o",
			prompt:       "review this",
			mock:         MockCLIOpts{CaptureArgs: true, StdoutLines: []string{openCodeTextEvent("ok")}},
			wantArgPairs: [][]string{{"--format", "json"}, {"--model", "openai/gpt-4o"}},
			wantResult:   "ok",
		},
		{
			name:         "session flag",
			sessionID:    "ses_123",
			mock:         MockCLIOpts{CaptureArgs: true, StdoutLines: []string{openCodeTextEvent("ok")}},
			wantArgPairs: [][]string{{"--session", "ses_123"}},
			wantResult:   "ok",
		},
		{
			name:       "pipes prompt via stdin",
			prompt:     "Review this commit carefully",
			mock:       MockCLIOpts{CaptureArgs: true, CaptureStdin: true, StdoutLines: []string{openCodeTextEvent("ok")}},
			checkStdin: true,
			wantResult: "ok",
		},
		{
			name: "parses JSON stream and drops tool metadata",
			mock: MockCLIOpts{StdoutLines: []string{
				`{"type":"step_start","part":{"type":"step-start"}}`,
				openCodeTextEvent("**Review:** Fix the typo."),
				`{"type":"tool","part":{"type":"tool","tool":"Read","state":{"status":"running","input":{"file_path":"/foo/bar.go"}}}}`,
				openCodeTextEvent(" Done."),
				`{"type":"step_finish","part":{"type":"step-finish","reason":"stop"}}`,
			}},
			wantResult:    " Done.",
			notWantResult: []string{"Read", "file_path"},
		},
		{
			name: "prefers final post-tool segment",
			mock: MockCLIOpts{StdoutLines: []string{
				openCodeTextEvent("## Review Findings\n- **Severity**: Low; **Problem**: Earlier provisional finding."),
				`{"type":"tool","part":{"type":"tool","tool":"Read"}}`,
				openCodeTextEvent("## Review Findings\n- **Severity**: Medium; **Problem**: Final persisted finding."),
			}},
			wantResult: "## Review Findings\n- **Severity**: Medium; **Problem**: Final persisted finding.",
		},
		{
			name:          "streams JSONL to output writer",
			mock:          MockCLIOpts{StdoutLines: []string{openCodeTextEvent("Hello world")}},
			captureOutput: true,
			wantResult:    "Hello world",
			wantStreamed:  []string{`"type":"text"`},
		},
		{
			name:    "surfaces partial text on error",
			mock:    MockCLIOpts{StdoutLines: []string{openCodeTextEvent("Partial review text")}, ExitCode: 1},
			wantErr: "Partial review text",
		},
		{
			name: "no text events returns default message",
			mock: MockCLIOpts{StdoutLines: []string{
				`{"type":"step_start","part":{"type":"step-start"}}`,
				`{"type":"step_finish","part":{"type":"step-finish","reason":"stop"}}`,
			}},
			wantResult: "No review output generated",
		},
		{
			name: "stderr not streamed to live output",
			mock: MockCLIOpts{
				StdoutLines: []string{openCodeTextEvent("Review done")},
				StderrLines: []string{
					"Performing one time database migration, may take a few minutes...",
					"sqlite-migration:0",
					"sqlite-migration:done",
					"Database migration complete.",
					"warning: something",
				},
			},
			captureOutput: true,
			wantResult:    "Review done",
			wantStreamed:  []string{`"type":"text"`},
			notWantStreamed: []string{
				"sqlite-migration",
				"Performing one time database migration",
				"Database migration complete",
				"warning: something",
			},
		},
		{
			name: "stderr preserved in error on non-zero exit",
			mock: MockCLIOpts{
				StdoutLines: []string{openCodeTextEvent("Partial review")},
				StderrLines: []string{
					"Performing one time database migration, may take a few minutes...",
					"sqlite-migration:done",
					"Error: authentication token expired",
				},
				ExitCode: 1,
			},
			wantErr: "Error: authentication token expired",
		},
		{
			name:       "nil output writer succeeds",
			mock:       MockCLIOpts{StdoutLines: []string{openCodeTextEvent("Review content")}},
			wantResult: "Review content",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			mock := mockAgentCLI(t, tt.mock)
			var a Agent = NewOpenCodeAgent(mock.CmdPath)
			if tt.model != "" {
				a = a.WithModel(tt.model)
			}
			if tt.sessionID != "" {
				a = a.(*sessionCLIAgent).WithSessionID(tt.sessionID)
			}
			prompt := tt.prompt
			if prompt == "" {
				prompt = "prompt"
			}
			var outputBuf bytes.Buffer
			var result string
			var err error
			if tt.captureOutput {
				result, err = a.Review(t.Context(), t.TempDir(), "HEAD", prompt, &outputBuf)
			} else {
				result, err = a.Review(t.Context(), t.TempDir(), "HEAD", prompt, nil)
			}
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantResult, result)
			for _, s := range tt.notWantResult {
				assert.NotContains(t, result, s)
			}
			for _, s := range tt.wantStreamed {
				assert.Contains(t, outputBuf.String(), s)
			}
			for _, s := range tt.notWantStreamed {
				assert.NotContains(t, outputBuf.String(), s)
			}
			if tt.mock.CaptureArgs {
				args := readMockArgs(t, mock.ArgsFile)
				for _, pair := range tt.wantArgPairs {
					assertArgsContainContiguous(t, args, pair)
				}
				if tt.notWantArg != "" {
					assert.NotContains(t, args, tt.notWantArg)
				}
				if tt.checkStdin {
					assert.NotContains(t, strings.Join(args, "\x00"), prompt)
				}
			}
			if tt.checkStdin {
				stdinBytes, err := os.ReadFile(mock.StdinFile)
				require.NoError(t, err)
				assert.Equal(t, prompt, strings.TrimSpace(string(stdinBytes)))
			}
		})
	}
}
