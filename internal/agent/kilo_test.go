//go:build integration

package agent

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/agent/agenttest"
)

func kiloTextEvent(text string) string {
	b, err := json.Marshal(text)
	if err != nil {
		panic(err)
	}
	return `{"type":"text","part":{"type":"text","text":` + string(b) + `}}`
}

func TestKiloReview(t *testing.T) {
	t.Parallel()
	agenttest.SkipIfWindows(t)

	tests := []struct {
		name        string
		model       string
		sessionID   string
		prompt      string
		mock        MockCLIOpts
		wantArgPair []string
		notWantArg  string
		checkStdin  bool
		wantOut     []string
		notWantOut  []string
		wantExact   string
		wantErr     string
		notWantErr  string
	}{
		{
			name:       "no model omits --model",
			prompt:     "review this",
			mock:       MockCLIOpts{CaptureArgs: true, StdoutLines: []string{kiloTextEvent("ok")}},
			notWantArg: "--model",
		},
		{
			name:        "explicit model passes --model",
			model:       "openai/gpt-4o",
			prompt:      "review this",
			mock:        MockCLIOpts{CaptureArgs: true, StdoutLines: []string{kiloTextEvent("ok")}},
			wantArgPair: []string{"--model", "openai/gpt-4o"},
		},
		{
			name:       "pipes prompt via stdin",
			prompt:     "Review this commit carefully",
			mock:       MockCLIOpts{CaptureArgs: true, CaptureStdin: true, StdoutLines: []string{kiloTextEvent("ok")}},
			checkStdin: true,
		},
		{
			name:        "session flag",
			sessionID:   "ses_123",
			mock:        MockCLIOpts{CaptureArgs: true, StdoutLines: []string{kiloTextEvent("ok")}},
			wantArgPair: []string{"--session", "ses_123"},
		},
		{
			name:    "extracts text from JSONL",
			mock:    MockCLIOpts{StdoutLines: []string{kiloTextEvent("**Review:** Fix the typo."), kiloTextEvent("Done.")}},
			wantOut: []string{"**Review:** Fix the typo.", "Done."},
		},
		{
			name:       "strips ANSI from JSONL",
			mock:       MockCLIOpts{StdoutLines: []string{kiloTextEvent("\x1b[31mred\x1b[0m text")}},
			wantOut:    []string{"red text"},
			notWantOut: []string{"\x1b["},
		},
		{
			name:    "stderr on exit zero",
			mock:    MockCLIOpts{StderrLines: []string{"Error: Model not found: z-ai/glm-5:free"}, ExitCode: 0},
			wantErr: "Model not found",
		},
		{
			name:    "non-zero exit surfaces stderr",
			mock:    MockCLIOpts{StderrLines: []string{"Error: Model not found: z-ai/glm-5:free"}, ExitCode: 1},
			wantErr: "Model not found",
		},
		{
			name:       "stderr strips ANSI",
			mock:       MockCLIOpts{StderrLines: []string{"\x1b[0m\x1b[91m\x1b[0m\x1b[1mError: \x1b[0m\x1b[0mModel not found"}, ExitCode: 1},
			wantErr:    "Error: Model not found",
			notWantErr: "\x1b[",
		},
		{
			name:    "non-zero exit falls back to stdout",
			mock:    MockCLIOpts{StdoutLines: []string{"fatal: something went wrong"}, ExitCode: 1},
			wantErr: "something went wrong",
		},
		{
			name:    "exit zero non-JSON stdout",
			mock:    MockCLIOpts{StdoutLines: []string{"Error: invalid configuration"}, ExitCode: 0},
			wantErr: "invalid configuration",
		},
		{
			name:      "exit zero JSON only no text",
			mock:      MockCLIOpts{StdoutLines: []string{`{"type":"step","part":{"type":"tool","name":"read"}}`}, ExitCode: 0},
			wantExact: "No review output generated",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			mock := mockAgentCLI(t, tt.mock)
			var a Agent = NewKiloAgent(mock.CmdPath)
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

			result, err := a.Review(t.Context(), t.TempDir(), "HEAD", prompt, nil)
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				if tt.notWantErr != "" {
					assert.NotContains(t, err.Error(), tt.notWantErr)
				}
				return
			}
			require.NoError(t, err)
			if tt.wantExact != "" {
				assert.Equal(t, tt.wantExact, result)
			}
			for _, s := range tt.wantOut {
				assert.Contains(t, result, s)
			}
			for _, s := range tt.notWantOut {
				assert.NotContains(t, result, s)
			}
			if tt.mock.CaptureArgs {
				args := readMockArgs(t, mock.ArgsFile)
				if len(tt.wantArgPair) > 0 {
					assertArgsContainContiguous(t, args, tt.wantArgPair)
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
