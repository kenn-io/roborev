package agent

import (
	"bytes"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
)

func TestDroidBuildArgs(t *testing.T) {
	tests := []struct {
		name     string
		agentic  bool
		setup    func(*cliAgent) *cliAgent
		wantArgs []string
		dontWant []string
	}{
		{
			name:     "Non-agentic default",
			agentic:  false,
			wantArgs: []string{"exec", "--tag", "roborev", "--auto", "low"},
			dontWant: []string{"medium"},
		},
		{
			name:     "Agentic mode",
			agentic:  true,
			wantArgs: []string{"--auto", "medium"},
		},
		{
			name:     "Reasoning Thorough",
			setup:    func(a *cliAgent) *cliAgent { return a.WithReasoning(ReasoningThorough).(*cliAgent) },
			wantArgs: []string{"--reasoning-effort", "high"},
		},
		{
			name:     "Reasoning Fast",
			setup:    func(a *cliAgent) *cliAgent { return a.WithReasoning(ReasoningFast).(*cliAgent) },
			wantArgs: []string{"--reasoning-effort", "low"},
		},
		{
			name:     "Reasoning Standard",
			setup:    func(a *cliAgent) *cliAgent { return a.WithReasoning(ReasoningStandard).(*cliAgent) },
			dontWant: []string{"--reasoning-effort"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := NewDroidAgent("droid")
			if tt.setup != nil {
				a = tt.setup(a)
			}

			args := droidBuildArgs(a, tt.agentic, false)

			for _, want := range tt.wantArgs {
				assertContainsArg(t, args, want)
			}
			for _, dont := range tt.dontWant {
				assertNotContainsArg(t, args, dont)
			}
		})
	}
}

func TestDroidPlanningCommandLine(t *testing.T) {
	withUnsafeAgents(t, true)
	a := NewDroidAgent("droid").WithAgentic(true).WithReasoning(ReasoningThorough).(*cliAgent)

	assert.Equal(t, "droid exec --tag roborev --reasoning-effort high", a.PlanningCommandLine())
}

func TestDroidReview(t *testing.T) {
	tests := []struct {
		name          string
		unixOnly      bool
		globalUnsafe  bool
		model         string
		prompt        string
		mockOpts      MockCLIOpts
		wantErr       string
		wantResult    string
		wantProgress  string
		wantArgPair   []string
		notWantArg    string
		wantCmdSubstr string
		checkStdin    bool
	}{
		{
			name:       "Success",
			mockOpts:   MockCLIOpts{StdoutLines: []string{"Review feedback from Droid"}},
			wantResult: "Review feedback from Droid\n",
		},
		{
			name:     "Failure",
			mockOpts: MockCLIOpts{StderrLines: []string{"error: something went wrong"}, ExitCode: 1},
			wantErr:  "droid failed",
		},
		{
			name:         "Streams stdout on failure",
			mockOpts:     MockCLIOpts{StdoutLines: []string{"login required"}, ExitCode: 1},
			wantErr:      "droid failed",
			wantProgress: "login required",
		},
		{
			name:       "Empty Output",
			mockOpts:   MockCLIOpts{},
			wantResult: "No review output generated",
		},
		{
			name:         "Streams stderr progress",
			unixOnly:     true,
			mockOpts:     MockCLIOpts{StderrLines: []string{"Processing..."}, StdoutLines: []string{"Done"}},
			wantResult:   "Done\n",
			wantProgress: "Processing",
		},
		{
			name:       "Pipes prompt via stdin",
			unixOnly:   true,
			prompt:     "Review this commit carefully",
			mockOpts:   MockCLIOpts{CaptureArgs: true, CaptureStdin: true, StdoutLines: []string{"ok"}},
			wantResult: "ok\n",
			checkStdin: true,
		},
		{
			name:         "Agentic mode from global",
			globalUnsafe: true,
			mockOpts:     MockCLIOpts{CaptureArgs: true, StdoutLines: []string{"result"}},
			wantResult:   "result\n",
			wantArgPair:  []string{"--auto", "medium"},
		},
		{
			name:          "Configured model",
			unixOnly:      true,
			model:         "custom:My-Model-0",
			mockOpts:      MockCLIOpts{CaptureArgs: true, StdoutLines: []string{"ok"}},
			wantResult:    "ok\n",
			wantArgPair:   []string{"-m", "custom:My-Model-0"},
			wantCmdSubstr: "-m custom:My-Model-0",
		},
		{
			name:       "No model omits -m",
			unixOnly:   true,
			mockOpts:   MockCLIOpts{CaptureArgs: true, StdoutLines: []string{"ok"}},
			wantResult: "ok\n",
			notWantArg: "-m",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.unixOnly {
				skipIfWindows(t)
			}
			if tt.globalUnsafe {
				withUnsafeAgents(t, true)
			}
			mock := mockAgentCLI(t, tt.mockOpts)
			var a Agent = NewDroidAgent(mock.CmdPath)
			if tt.model != "" {
				a = a.WithModel(tt.model)
			}
			prompt := tt.prompt
			if prompt == "" {
				prompt = "review this commit"
			}
			var progress bytes.Buffer
			var result string
			var err error
			if tt.wantProgress != "" {
				result, err = a.Review(t.Context(), t.TempDir(), "HEAD", prompt, &progress)
			} else {
				result, err = a.Review(t.Context(), t.TempDir(), "HEAD", prompt, nil)
			}
			if tt.wantProgress != "" {
				assert.Contains(t, progress.String(), tt.wantProgress)
			}
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantResult, result)
			if tt.wantCmdSubstr != "" {
				assert.Contains(t, a.CommandLine(), tt.wantCmdSubstr)
			}
			if tt.mockOpts.CaptureArgs {
				args := readMockArgs(t, mock.ArgsFile)
				if len(tt.wantArgPair) > 0 {
					assertArgsContainContiguous(t, args, tt.wantArgPair)
				}
				if tt.notWantArg != "" {
					assertNotContainsArg(t, args, tt.notWantArg)
				}
			}
			if tt.checkStdin {
				assertFileContent(t, mock.StdinFile, prompt)
				assertFileNotContains(t, mock.ArgsFile, prompt)
			}
		})
	}
}

func TestDroidCommandOverrideRunsConfiguredExecutable(t *testing.T) {
	skipIfWindows(t)

	mock := mockAgentCLI(t, MockCLIOpts{CaptureArgs: true, StdoutLines: []string{"ok"}})
	cfg := &config.Config{DroidCmd: mock.CmdPath}

	a, err := GetAvailableWithConfig(t.TempDir(), "droid", cfg)
	require.NoError(t, err)
	require.Equal(t, "droid", a.Name())
	assert.True(t, strings.HasPrefix(a.CommandLine(), mock.CmdPath+" exec "),
		"command line %q should start with the droid_cmd executable", a.CommandLine())

	_, err = a.Review(t.Context(), t.TempDir(), "HEAD", "review this commit", nil)
	require.NoError(t, err)
	assert.Equal(t, "exec", readMockArgs(t, mock.ArgsFile)[0])
}

func TestDroidReviewFailureClassification(t *testing.T) {
	tests := []struct {
		name   string
		stderr string
		want   LimitKind
	}{
		{
			// Provider wording from a real droid failure on an exhausted route.
			name: "subscription allowance used up",
			stderr: "Error during droid execution: 403 Your subscription allowance for this period " +
				"is used up, and your plan does not allow spending wallet balance on top of it. " +
				"It renews with your next billing period.",
			want: LimitKindQuota,
		},
		{
			// Droid reports this when the run ends with an error but no message.
			name:   "opaque exec failure",
			stderr: "Error during droid execution: Exec failed",
			want:   LimitKindNone,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mock := mockAgentCLI(t, MockCLIOpts{StderrLines: []string{tt.stderr}, ExitCode: 1})
			a := NewDroidAgent(mock.CmdPath)

			_, err := a.Review(t.Context(), t.TempDir(), "HEAD", "review this commit", nil)
			require.Error(t, err)

			// The worker classifies the stored "agent: <err>" text.
			cls := ClassifyLimit("droid", "agent: "+err.Error())
			assert.Equal(t, tt.want, cls.Kind)
			assert.Contains(t, cls.Message, tt.stderr)
		})
	}
}

func TestDroidAllowanceRuleIsDroidScoped(t *testing.T) {
	msg := "403 Your subscription allowance for this period is used up"
	assert.Equal(t, LimitKindQuota, ClassifyLimit("droid", msg).Kind)
	assert.Equal(t, LimitKindNone, ClassifyLimit("codex", msg).Kind)
}
