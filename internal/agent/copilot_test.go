package agent

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/agent/agenttest"
)

func TestCopilotHelpFlags(t *testing.T) {
	agenttest.SkipIfWindows(t)

	for _, tt := range []struct {
		name, helpOutput string
		probe            func(context.Context, string) (bool, error)
		want             bool
	}{
		{"allow-all-tools supported", "Usage: copilot [flags]\n\n  --allow-all-tools  Auto-approve all tool calls", copilotSupportsAllowAllTools, true},
		{"allow-all-tools not supported", "Usage: copilot [flags]\n\n  --model  Model to use", copilotSupportsAllowAllTools, false},
		{"stream supported", "Usage: copilot [flags]\n\n  --stream string  Control streaming output", copilotSupportsStreamOff, true},
		{"stream not supported", "Usage: copilot [flags]\n\n  --model  Model to use", copilotSupportsStreamOff, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			mock := mockAgentCLI(t, MockCLIOpts{HelpOutput: tt.helpOutput})
			supported, err := tt.probe(t.Context(), mock.CmdPath)
			require.NoError(t, err)
			assert.Equal(t, tt.want, supported)
		})
	}
}

func TestCopilotReadOnlyReviewRestrictsTools(t *testing.T) {
	agenttest.SkipIfWindows(t)
	withUnsafeAgents(t, true)
	assert := assert.New(t)

	repoPath := newPlanTestRepo(t)
	tmpDir := t.TempDir()
	argsPath := filepath.Join(tmpDir, "args.txt")
	writeAttemptPath := filepath.Join(tmpDir, "write-attempt")
	script := fmt.Sprintf(`#!/bin/sh
case "$*" in
*--help*) printf '%%s\n' '--allow-all-tools --available-tools --stream --output-format --disable-builtin-mcps'; exit 0;;
esac
printf '%%s\n' "$@" > %q
tools="bash,write,apply_patch,edit,create,custom-mcp"
for arg do
  case "$arg" in --available-tools=*) tools="${arg#--available-tools=}";; esac
done
case ",$tools," in
  *,bash,*|*,write,*|*,apply_patch,*|*,edit,*|*,create,*|*,custom-mcp,*)
    touch %q
    ;;
esac
printf 'Read-only plan\n'
`, argsPath, writeAttemptPath)
	command := agenttest.WriteTempCommand(t, script)
	a := NewCopilotAgent(command).WithAgentic(true)

	result, err := a.Review(WithReadOnlyReview(t.Context()), repoPath, "HEAD", "plan", io.Discard)

	require.NoError(t, err)
	assert.Equal("Read-only plan\n", result)
	_, statErr := os.Stat(writeAttemptPath)
	require.ErrorIs(t, statErr, os.ErrNotExist)
	args := readFileContent(t, argsPath)
	assert.Contains(args, "--allow-all-tools\n")
	assert.Contains(args, "--available-tools=view,glob,grep,skill")
}

func TestCopilotPlanningFailsClosedWithoutAvailableTools(t *testing.T) {
	agenttest.SkipIfWindows(t)
	withUnsafeAgents(t, true)

	mock := mockAgentCLI(t, MockCLIOpts{
		HelpOutput:  "--allow-all-tools\n--stream\n--output-format\n--disable-builtin-mcps",
		CaptureArgs: true,
	})
	ctx := context.WithValue(t.Context(), planningContextKey{}, true)
	_, err := NewCopilotAgent(mock.CmdPath).Review(ctx, t.TempDir(), "HEAD", "plan", nil)

	require.ErrorContains(t, err, "--available-tools")
	_, statErr := os.Stat(mock.ArgsFile)
	require.ErrorIs(t, statErr, os.ErrNotExist)
}

func TestCopilotReviewJSONOutput(t *testing.T) {
	agenttest.SkipIfWindows(t)

	tests := []struct {
		name               string
		helpOutput         string
		stdoutLines        []string
		noTrailingNewline  bool
		wantResult         string
		wantSessionID      string
		wantOutputContains string
		wantDisableMCPs    bool
		checkStdin         bool
	}{
		{
			name:       "parses JSON output and disables builtin MCPs",
			helpOutput: "--allow-all-tools\n--stream\n--output-format\n--disable-builtin-mcps",
			stdoutLines: []string{
				`{"type":"session.mcp_servers_loaded","data":{"servers":[{"name":"github-mcp-server","status":"disabled"}]}}`,
				`{"type":"assistant.message","data":{"messageId":"msg-1","content":"Full review output","toolRequests":[]}}`,
				`{"type":"result","exitCode":0,"sessionId":"session-1"}`,
			},
			wantResult:         "Full review output",
			wantOutputContains: "Full review output",
			wantDisableMCPs:    true,
			checkStdin:         true,
		},
		{
			name:       "captures session ID without trailing newline",
			helpOutput: "--allow-all-tools --stream --output-format",
			stdoutLines: []string{
				`{"type":"assistant.message","data":{"messageId":"msg-1","content":"No issues found.","toolRequests":[]}}`,
				`{"type":"result","exitCode":0,"sessionId":"session-no-newline"}`,
			},
			noTrailingNewline:  true,
			wantResult:         "No issues found.",
			wantSessionID:      "session-no-newline",
			wantOutputContains: "No issues found.",
		},
		{
			name:       "uses latest message content by ID",
			helpOutput: "--allow-all-tools\n--stream\n--output-format",
			stdoutLines: []string{
				`{"type":"assistant.message","data":{"messageId":"msg-1","content":"Adds","toolRequests":[]}}`,
				`{"type":"assistant.message","data":{"messageId":"msg-1","content":"Adds a README update.\nNo issues found.","toolRequests":[]}}`,
				`{"type":"result","exitCode":0}`,
			},
			wantResult: "Adds a README update.\nNo issues found.",
		},
		{
			name:       "drops tool request preamble",
			helpOutput: "--allow-all-tools\n--stream\n--output-format",
			stdoutLines: []string{
				`{"type":"assistant.message","data":{"messageId":"msg-1","content":"I'll inspect the files first.","toolRequests":[{"name":"read_file"}]}}`,
				`{"type":"assistant.message","data":{"messageId":"msg-2","content":"No issues found.\nSummary: Updates docs.","toolRequests":[]}}`,
				`{"type":"result","exitCode":0}`,
			},
			wantResult: "No issues found.\nSummary: Updates docs.",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var cmdPath, argsFile, stdinFile string
			if tt.noTrailingNewline {
				cmdPath = agenttest.WriteTempCommand(t, fmt.Sprintf("#!/bin/sh\ncase \"$*\" in *--help*) echo %q; exit 0;; esac\nprintf '%%s\\n%%s' '%s' '%s'\n",
					tt.helpOutput, tt.stdoutLines[0], tt.stdoutLines[1]))
			} else {
				mock := mockAgentCLI(t, MockCLIOpts{
					HelpOutput:   tt.helpOutput,
					CaptureArgs:  tt.wantDisableMCPs,
					CaptureStdin: tt.checkStdin,
					StdoutLines:  tt.stdoutLines,
				})
				cmdPath, argsFile, stdinFile = mock.CmdPath, mock.ArgsFile, mock.StdinFile
			}

			var output bytes.Buffer
			var w io.Writer
			var sessionWriter *SessionCaptureWriter
			if tt.wantSessionID != "" {
				sessionWriter = NewSessionCaptureWriter(&output, nil, nil)
				w = sessionWriter
			} else if tt.wantOutputContains != "" {
				w = &output
			}

			res, err := NewCopilotAgent(cmdPath).Review(t.Context(), t.TempDir(), "HEAD", "prompt", w)
			if sessionWriter != nil {
				sessionWriter.Flush()
			}

			require.NoError(t, err)
			assert.Equal(t, tt.wantResult, res)
			if tt.wantSessionID != "" {
				assert.Equal(t, tt.wantSessionID, sessionWriter.SessionID())
			}
			if tt.wantOutputContains != "" {
				assert.Contains(t, output.String(), tt.wantOutputContains)
				assert.NotContains(t, output.String(), "assistant.message")
			}
			if tt.checkStdin {
				assertFileContent(t, stdinFile, "prompt")
			}
			if tt.wantDisableMCPs {
				args := readMockArgs(t, argsFile)
				assertArgsContainContiguous(t, args, []string{"--output-format", "json"})
				assert.Contains(t, args, "--disable-builtin-mcps")
			}
		})
	}
}

func TestCopilotBuildArgs(t *testing.T) {
	t.Run("review mode includes deny list", func(t *testing.T) {
		assert := assert.New(t)
		args := copilotCommandArgs(NewCopilotAgent("copilot"), false, true, true, true, true)
		assert.Contains(args, "-s")
		assert.Contains(args, "--allow-all-tools")
		assertArgPair(t, args, "--stream", "off")
		for _, tool := range copilotReviewDenyTools {
			assertArgPair(t, args, "--deny-tool", tool)
		}
	})

	t.Run("agentic mode has no deny list", func(t *testing.T) {
		assert := assert.New(t)
		args := copilotCommandArgs(NewCopilotAgent("copilot"), true, true, true, true, true)
		assert.Contains(args, "-s")
		assert.Contains(args, "--allow-all-tools")
		assertArgPair(t, args, "--stream", "off")
		assert.NotContains(args, "--deny-tool")
	})

	t.Run("model flag included when set", func(t *testing.T) {
		withModel := NewCopilotAgent("copilot").WithModel("gpt-4o").(*cliAgent)
		args := copilotCommandArgs(withModel, false, true, true, true, true)
		assertArgPair(t, args, "--model", "gpt-4o")
	})
}

func TestCopilotCommandLineUsesPreviewArgs(t *testing.T) {
	a := NewCopilotAgent("copilot").WithModel("gpt-4o").(*cliAgent)

	cmdLine := a.CommandLine()

	assert.Contains(t, cmdLine, "--model gpt-4o")
	assert.NotContains(t, cmdLine, "--allow-all-tools")
	assert.NotContains(t, cmdLine, "--deny-tool")
}

func TestCopilotReview(t *testing.T) {
	agenttest.SkipIfWindows(t)

	tests := []struct {
		name       string
		prompt     string
		mockOpts   MockCLIOpts
		wantErr    bool
		wantErrStr string
		wantResult string
	}{
		{
			name:   "Pipes prompt via stdin",
			prompt: "Review this commit carefully",
			mockOpts: MockCLIOpts{
				CaptureArgs:  true,
				CaptureStdin: true,
				StdoutLines:  []string{"ok"},
			},
			wantErr:    false,
			wantResult: "ok\n",
		},
		{
			name:   "CLI failure (exit non-zero)",
			prompt: "Review this commit",
			mockOpts: MockCLIOpts{
				ExitCode:    1,
				StderrLines: []string{"error: failed to generate review"},
			},
			wantErr:    true,
			wantErrStr: "copilot failed",
		},
		{
			name:   "Empty output from CLI",
			prompt: "Review this commit",
			mockOpts: MockCLIOpts{
				CaptureArgs:  true,
				CaptureStdin: true,
				StdoutLines:  []string{},
			},
			wantErr:    false,
			wantResult: "No review output generated",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mock := mockAgentCLI(t, tt.mockOpts)
			a := NewCopilotAgent(mock.CmdPath)

			res, err := a.Review(
				t.Context(), t.TempDir(), "HEAD", tt.prompt, nil,
			)

			if tt.wantErr {
				require.Error(t, err)
				if tt.wantErrStr != "" {
					require.Contains(t, err.Error(), tt.wantErrStr, "Review() error = %v, want to contain %v", err, tt.wantErrStr)
				}
			} else {
				require.NoError(t, err, "Review failed")
				assert.Equal(t, tt.wantResult, res, "Review() result = %q, want %q", res, tt.wantResult)

				assertFileContent(t, mock.StdinFile, tt.prompt)

				assertFileNotContains(t, mock.ArgsFile, tt.prompt)
			}
		})
	}
}

func TestCopilotReviewPermissionFlags(t *testing.T) {
	agenttest.SkipIfWindows(t)

	tests := []struct {
		name           string
		helpOutput     string
		agentic        bool
		unsafe         bool
		stdout         string
		wantArgs       []string
		wantContiguous []string
		wantAbsent     []string
		checkStdin     bool
	}{
		{
			name:           "review mode passes permission and stream flags",
			helpOutput:     "--allow-all-tools\n--stream",
			stdout:         "review output",
			wantArgs:       []string{"--allow-all-tools", "-s", "--deny-tool"},
			wantContiguous: []string{"--stream", "off"},
			checkStdin:     true,
		},
		{
			name:       "agentic mode omits deny list",
			helpOutput: "--allow-all-tools",
			agentic:    true,
			stdout:     "fix output",
			wantArgs:   []string{"--allow-all-tools"},
			wantAbsent: []string{"--deny-tool"},
			checkStdin: true,
		},
		{
			name:       "AllowUnsafeAgents overrides to agentic",
			helpOutput: "--allow-all-tools",
			unsafe:     true,
			stdout:     "output",
			wantArgs:   []string{"--allow-all-tools"},
			wantAbsent: []string{"--deny-tool"},
		},
		{
			name:       "falls back to no flags when unsupported",
			helpOutput: "Usage: copilot [flags]",
			stdout:     "output",
			wantAbsent: []string{"--allow-all-tools", "--stream", "--deny-tool", "-s"},
			checkStdin: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.unsafe {
				withUnsafeAgents(t, true)
			}
			mock := mockAgentCLI(t, MockCLIOpts{
				HelpOutput:   tt.helpOutput,
				CaptureArgs:  true,
				CaptureStdin: tt.checkStdin,
				StdoutLines:  []string{tt.stdout},
			})
			var a Agent = NewCopilotAgent(mock.CmdPath)
			if tt.agentic {
				a = a.WithAgentic(true)
			}
			res, err := a.Review(t.Context(), t.TempDir(), "HEAD", "prompt", nil)
			require.NoError(t, err)
			assert.Equal(t, tt.stdout+"\n", res)

			args := readMockArgs(t, mock.ArgsFile)
			for _, flag := range tt.wantArgs {
				assert.Contains(t, args, flag)
			}
			if len(tt.wantContiguous) > 0 {
				assertArgsContainContiguous(t, args, tt.wantContiguous)
			}
			for _, flag := range tt.wantAbsent {
				assert.NotContains(t, args, flag)
			}
			if tt.checkStdin {
				assertFileContent(t, mock.StdinFile, "prompt")
			}
		})
	}
}

func assertArgPair(t *testing.T, args []string, flag, value string) {
	t.Helper()

	pairs := make([]string, 0)
	for i := 0; i+1 < len(args); i++ {
		if args[i] == flag {
			pairs = append(pairs, args[i]+" "+args[i+1])
		}
	}
	assert.Contains(t, pairs, flag+" "+value)
}

// readFileContent reads a file and returns its trimmed content.
func readFileContent(t *testing.T, path string) string {
	t.Helper()
	content, err := os.ReadFile(path)
	require.NoError(t, err, "failed to read %s", path)
	return strings.TrimSpace(string(content))
}

func TestCopilotCanceledJSONOutputKeepsPartialResponse(t *testing.T) {
	agenttest.SkipIfWindows(t)
	cmdPath := agenttest.WriteTempCommand(t, `#!/bin/sh
case "$*" in *--help*) echo "--output-format"; exit 0;; esac
printf '%s\n%s' \
'{"type":"assistant.message","data":{"messageId":"msg-1","content":"Partial review","toolRequests":[]}}' \
'{"type":"result","exitCode":1,"sessionId":"interrupted-session"}'
printf 'ready\n' >&2
exec sleep 60
`)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r, w := io.Pipe()
	defer r.Close()
	defer w.Close()
	capture := NewSessionCaptureWriter(w, nil, nil)
	type outcome struct {
		output string
		err    error
	}
	done := make(chan outcome, 1)
	dir := t.TempDir()
	go func() {
		output, err := NewCopilotAgent(cmdPath).Review(ctx, dir, "HEAD", "prompt", capture)
		capture.Flush()
		_ = w.Close()
		done <- outcome{output, err}
	}()
	reader := bufio.NewReader(r)
	ready, err := reader.ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, "ready\n", ready)
	cancel()
	stream, err := io.ReadAll(reader)
	require.NoError(t, err)
	result := <-done
	require.ErrorIs(t, result.err, context.Canceled)
	assert.Contains(t, result.output, "Partial review")
	assert.Contains(t, string(stream), "Partial review")
	assert.Equal(t, "interrupted-session", capture.SessionID())
}
