package agent

import (
	"bytes"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStripKiroOutput(t *testing.T) {
	// Build the "footer in content" input: footer-like line followed by 10+ content lines.
	footerInContentLines := []string{"> ## Review", "some content", "▸ Time: 10s"}
	for range 10 {
		footerInContentLines = append(footerInContentLines, "more content")
	}
	footerInContentInput := strings.Join(footerInContentLines, "\n")

	// Build the "blockquote not stripped" input: 31 chrome lines then a blockquote.
	blockquoteLines := make([]string, 31)
	for i := range blockquoteLines {
		blockquoteLines[i] = "chrome line"
	}
	blockquoteLines = append(blockquoteLines, "> this is a blockquote in review content", "more content")
	blockquoteInput := strings.Join(blockquoteLines, "\n")

	type stripKiroTest struct {
		name          string
		input         string
		wantContains  []string
		wantMissing   []string
		exactMatch    string
		wantNotPrefix string // if non-empty, output must not start with this
	}

	tests := []stripKiroTest{
		{
			name: "full ANSI and chrome",
			input: "\x1b[38;5;141m⠀⠀logo⠀⠀\x1b[0m\n" +
				"\x1b[38;5;244m╭─── Did you know? ───╮\x1b[0m\n" +
				"\x1b[38;5;244m│ tip text            │\x1b[0m\n" +
				"\x1b[38;5;244m╰─────────────────────╯\x1b[0m\n" +
				"\x1b[38;5;244mModel: auto\x1b[0m\n" +
				"\n" +
				"\x1b[38;5;141m> \x1b[0m\x1b[1m## Summary\x1b[0m\n" +
				"This commit does something.\n" +
				"\n" +
				"## Issues Found\n" +
				"\n" +
				" \u25b8 Time: 21s\n",
			wantContains:  []string{"## Summary", "## Issues Found"},
			wantMissing:   []string{"\x1b[", "Did you know", "Model:", "Time:"},
			wantNotPrefix: "> ",
		},
		{
			name:       "no marker",
			input:      "\x1b[1msome output without marker\x1b[0m\n",
			exactMatch: "some output without marker",
		},
		{
			name:          "bare marker",
			input:         "chrome\n>\nreview content here\n",
			wantContains:  []string{"review content here"},
			wantMissing:   []string{"chrome"},
			wantNotPrefix: ">",
		},
		{
			name:         "footer in content body",
			input:        footerInContentInput,
			wantContains: []string{"▸ Time: 10s"},
		},
		{
			name:         "footer with trailing blanks",
			input:        "> ## Review\ncontent\n ▸ Time: 12s\n\n\n\n\n\n\n\n",
			wantContains: []string{"content"},
			wantMissing:  []string{"Time:"},
		},
		{
			name:         "blockquote not stripped",
			input:        blockquoteInput,
			wantContains: []string{"> this is a blockquote"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, _ := stripKiroReview(tt.input)
			if tt.exactMatch != "" {
				assert.Equal(t, tt.exactMatch, got)
				return
			}
			for _, want := range tt.wantContains {
				assert.Contains(t, got, want)
			}
			for _, miss := range tt.wantMissing {
				assert.NotContains(t, got, miss)
			}
			if tt.wantNotPrefix != "" {
				assert.False(t, strings.HasPrefix(got, tt.wantNotPrefix),
					"output should not start with %q, got: %q", tt.wantNotPrefix, got)
			}
		})
	}
}

func TestKiroBuildArgs(t *testing.T) {
	a := NewKiroAgent("kiro-cli")
	args := kiroBuildArgs(a, false)
	assertContainsArg(t, args, "chat")
	assertContainsArg(t, args, "--no-interactive")
	assertNotContainsArg(t, args, "--trust-all-tools")

	args = kiroBuildArgs(a, true)
	assertContainsArg(t, args, "chat")
	assertContainsArg(t, args, "--no-interactive")
	assertContainsArg(t, args, "--trust-all-tools")
}

func TestKiroCommandLine(t *testing.T) {
	cl := NewKiroAgent("kiro-cli").CommandLine()
	assert.Contains(t, cl, "-- <prompt>")
	assert.Contains(t, cl, "--no-interactive")
}

func TestKiroWithModel(t *testing.T) {
	a := NewKiroAgent("kiro-cli")
	assert.NotContains(t, a.CommandLine(), "--model")
	assert.Contains(t, a.WithModel("some-model").CommandLine(), "--model some-model -- <prompt>")
}

func TestKiroReview(t *testing.T) {
	skipIfWindows(t)

	tests := []struct {
		name          string
		agentic       bool
		globalUnsafe  bool
		prompt        string
		captureOutput bool
		mock          *MockCLIOpts
		rawScript     []string
		wantExact     string
		wantOut       []string
		notWantOut    []string
		wantErr       string
		wantArgs      []string
		wantArgPair   []string
	}{
		{
			name:      "success",
			rawScript: []string{`echo "LGTM: looks good to me"`},
			wantOut:   []string{"LGTM: looks good to me"},
		},
		{
			name:          "writes output writer",
			captureOutput: true,
			rawScript:     []string{`echo "review findings here"`},
			wantOut:       []string{"review findings here"},
		},
		{
			name:      "failure",
			rawScript: []string{`echo "error: auth failed" >&2`, "exit 1"},
			wantErr:   "kiro failed",
		},
		{
			name:      "empty output",
			rawScript: []string{"exit 0"},
			wantExact: "No review output generated",
		},
		{
			name:        "passes prompt as arg",
			prompt:      "Review this commit for issues",
			mock:        &MockCLIOpts{CaptureArgs: true, StdoutLines: []string{"review complete"}},
			wantArgs:    []string{"--no-interactive"},
			wantArgPair: []string{"--", "Review this commit for issues"},
		},
		{
			name:     "agentic mode",
			agentic:  true,
			mock:     &MockCLIOpts{CaptureArgs: true, StdoutLines: []string{"review complete"}},
			wantArgs: []string{"--trust-all-tools"},
		},
		{
			name:         "agentic mode from global",
			globalUnsafe: true,
			mock:         &MockCLIOpts{CaptureArgs: true, StdoutLines: []string{"review complete"}},
			wantArgs:     []string{"--trust-all-tools"},
		},
		{
			name:       "stderr fallback strips chrome",
			rawScript:  []string{`echo "Model: auto" >&2`, `echo "> review on stderr" >&2`, `echo " ▸ Time: 5s" >&2`},
			wantOut:    []string{"review on stderr"},
			notWantOut: []string{"Model:", "Time:"},
		},
		{
			name:      "stderr fallback when stdout marker-only",
			rawScript: []string{`echo ">"`, `echo "> review from stderr" >&2`},
			wantOut:   []string{"review from stderr"},
		},
		{
			name:       "stderr preferred over stdout noise",
			rawScript:  []string{`echo "Model: auto"`, `echo "Loading..."`, `echo "> actual review content" >&2`},
			wantOut:    []string{"actual review content"},
			notWantOut: []string{"Loading"},
		},
		{
			name:      "stderr fallback without marker",
			rawScript: []string{`echo "review text without marker" >&2`},
			wantOut:   []string{"review text without marker"},
		},
		{
			name:       "stdout preserved over stderr noise",
			rawScript:  []string{`echo "plain review on stdout"`, `echo "warning: something" >&2`},
			wantOut:    []string{"plain review on stdout"},
			notWantOut: []string{"warning"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.globalUnsafe {
				withUnsafeAgents(t, true)
			}
			var cmdPath string
			var mockRes *MockCLIResult
			if tt.mock != nil {
				mockRes = mockAgentCLI(t, *tt.mock)
				cmdPath = mockRes.CmdPath
			} else {
				sb := NewScriptBuilder()
				for _, line := range tt.rawScript {
					sb.AddRaw(line)
				}
				cmdPath = writeTempCommand(t, sb.Build())
			}

			var a Agent = NewKiroAgent(cmdPath)
			if tt.agentic {
				a = a.WithAgentic(true)
			}
			prompt := tt.prompt
			if prompt == "" {
				prompt = "review this commit"
			}
			var outBuf bytes.Buffer
			var writer *bytes.Buffer
			if tt.captureOutput {
				writer = &outBuf
			}

			var result string
			var err error
			if writer != nil {
				result, err = a.Review(t.Context(), t.TempDir(), "deadbeef", prompt, writer)
			} else {
				result, err = a.Review(t.Context(), t.TempDir(), "deadbeef", prompt, nil)
			}
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			if tt.wantExact != "" {
				assert.Equal(t, tt.wantExact, result)
			}
			for _, s := range tt.wantOut {
				assert.Contains(t, result, s)
				if tt.captureOutput {
					assert.Contains(t, outBuf.String(), s)
				}
			}
			for _, s := range tt.notWantOut {
				assert.NotContains(t, result, s)
			}
			if mockRes != nil && tt.mock.CaptureArgs {
				args := readMockArgs(t, mockRes.ArgsFile)
				for _, arg := range tt.wantArgs {
					assert.Contains(t, args, arg)
				}
				if len(tt.wantArgPair) > 0 {
					assertArgsContainContiguous(t, args, tt.wantArgPair)
				}
			}
		})
	}
}

func TestKiroReviewPromptTooLarge(t *testing.T) {
	a := NewKiroAgent("kiro-cli")
	_, err := a.Review(t.Context(), t.TempDir(), "HEAD", strings.Repeat("x", maxPromptArgLen+1), nil)
	require.ErrorContains(t, err, "too large")
}
