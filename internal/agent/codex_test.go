package agent

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/agent/agenttest"
	"go.kenn.io/roborev/internal/agent/launch"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/sandbox"
)

func setupMockCodex(t *testing.T, unsafe bool, opts MockCLIOpts) (*CodexAgent, *MockCLIResult) {
	withUnsafeAgents(t, unsafe)
	// Keep reviews that ignore user config from reading the developer's
	// ~/.codex/config.toml. Tests that need one call setCodexUserConfig.
	t.Setenv("CODEX_HOME", t.TempDir())
	mock := mockAgentCLI(t, opts)
	return NewCodexAgent(mock.CmdPath), mock
}

func buildStream(events ...string) string {
	return strings.Join(events, "\n") + "\n"
}

func TestCodex_buildArgs(t *testing.T) {
	a := NewCodexAgent("codex")

	tests := []struct {
		name             string
		agentic          bool
		autoApprove      bool
		sandboxBroken    bool
		wantFlags        []string
		wantMissingFlags []string
	}{
		{
			name:             "NonAgenticAutoApprove",
			agentic:          false,
			autoApprove:      true,
			wantFlags:        []string{"--sandbox", "read-only", "--json", "--thread-source", "roborev", codexDisableHooksConfig},
			wantMissingFlags: []string{codexDangerousFlag, codexAutoApproveFlag},
		},
		{
			name:             "AgenticNoAutoApprove",
			agentic:          true,
			autoApprove:      false,
			wantFlags:        []string{codexDangerousFlag, "--json", "--thread-source", "roborev"},
			wantMissingFlags: []string{codexAutoApproveFlag, codexDisableHooksConfig},
		},
		{
			name:             "SandboxBrokenFallback",
			agentic:          false,
			autoApprove:      true,
			sandboxBroken:    true,
			wantFlags:        []string{codexDangerousFlag, "--json", "--thread-source", "roborev", codexDisableHooksConfig},
			wantMissingFlags: []string{"--sandbox", codexAutoApproveFlag},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			args := a.buildArgsWithSchema("/repo", tt.agentic, tt.autoApprove, tt.sandboxBroken, "")

			for _, flag := range tt.wantFlags {
				assert.Contains(t, args, flag, "buildArgs() missing expected flag %q, args: %v", flag, args)
			}

			for _, flag := range tt.wantMissingFlags {
				assert.NotContains(t, args, flag, "buildArgs() contains unexpected flag %q, args: %v", flag, args)
			}

			assert.Equal(t, "-", args[len(args)-1], "expected stdin marker '-' at end of args, got %v", args)
		})
	}
}

func TestCodexBuildArgsOptions(t *testing.T) {
	tests := []struct {
		name        string
		setup       func(*CodexAgent) *CodexAgent
		wantExact   []string
		wantPresent []string
		wantAbsent  []string
		checkOrder  [2]string
	}{
		{
			name: "session resume with model and reasoning",
			setup: func(a *CodexAgent) *CodexAgent {
				return a.WithSessionID("session-123").WithModel("o4-mini").WithReasoning(ReasoningThorough).(*CodexAgent)
			},
			wantExact: []string{
				"exec", "resume", "--json", "--thread-source", "roborev",
				"-c", codexReadOnlySandboxConfig, "-m", "o4-mini",
				"-c", codexDisableHooksConfig, "-c", `model_reasoning_effort="high"`,
				"session-123", "-",
			},
			wantAbsent: []string{"--sandbox", "-C", "--add-dir"},
		},
		{
			name:       "omits thread-source when unsupported",
			setup:      func(a *CodexAgent) *CodexAgent { a.omitThreadSource = true; return a },
			wantAbsent: []string{"--thread-source", "roborev"},
		},
		{
			name:        "disables skills when requested",
			setup:       func(a *CodexAgent) *CodexAgent { return WithCodexSkillsDisabled(a, true).(*CodexAgent) },
			wantPresent: []string{"-c", "skills.include_instructions=false"},
		},
		{
			name:       "leaves skills enabled by default",
			wantAbsent: []string{"skills.include_instructions=false"},
		},
		{
			name:        "ignores user config when requested",
			setup:       func(a *CodexAgent) *CodexAgent { return WithCodexUserConfigIgnored(a, true).(*CodexAgent) },
			wantPresent: []string{codexIgnoreUserConfigFlag},
		},
		{
			name:       "loads user config by default",
			wantAbsent: []string{codexIgnoreUserConfigFlag},
		},
		{
			name: "includes config overrides",
			setup: func(a *CodexAgent) *CodexAgent {
				a.ConfigOverrides = []string{`model_provider="my-custom"`, `model_providers.my-custom.base_url="https://api.example.com/v1"`}
				return a
			},
			wantPresent: []string{`model_provider="my-custom"`, `model_providers.my-custom.base_url="https://api.example.com/v1"`},
		},
		{
			name: "config overrides precede safety flags",
			setup: func(a *CodexAgent) *CodexAgent {
				a = WithCodexSkillsDisabled(a, true).(*CodexAgent)
				a.ConfigOverrides = []string{`skills.include_instructions=true`}
				return a
			},
			checkOrder: [2]string{`skills.include_instructions=true`, codexDisableSkillsConfig},
		},
		{
			name:        "opaque session resume keeps exec resume prefix",
			setup:       func(a *CodexAgent) *CodexAgent { return a.WithSessionID("-bad-session").(*CodexAgent) },
			wantPresent: []string{"exec", "resume", "-bad-session"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := NewCodexAgent("codex")
			if tt.setup != nil {
				a = tt.setup(a)
			}
			args := a.buildArgsWithSchema("/repo", false, true, false, "")
			if tt.wantExact != nil {
				assert.Equal(t, tt.wantExact, args)
			}
			for _, w := range tt.wantPresent {
				assertContainsArg(t, args, w)
			}
			for _, ab := range tt.wantAbsent {
				assert.NotContains(t, args, ab)
			}
			if tt.checkOrder[0] != "" {
				first := slices.Index(args, tt.checkOrder[0])
				second := slices.Index(args, tt.checkOrder[1])
				require.GreaterOrEqual(t, first, 0)
				require.GreaterOrEqual(t, second, 0)
				assert.Less(t, first, second)
			}
		})
	}
}

func TestCodexSupportsThreadSource(t *testing.T) {
	tests := []struct {
		name   string
		script string
		want   bool
	}{
		{
			name: "detects support",
			script: `#!/bin/sh
case "$*" in
  "exec --thread-source roborev --help") echo "usage --thread-source"; exit 0;;
esac
echo "unexpected args: $*" >&2
exit 1
`,
			want: true,
		},
		{
			name:   "treats probe errors as unsupported",
			script: "#!/bin/sh\necho \"unknown flag --thread-source\" >&2\nexit 2\n",
			want:   false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			supported, err := codexSupportsThreadSource(t.Context(), agenttest.WriteTempCommand(t, tt.script), false)
			require.NoError(t, err)
			assert.Equal(t, tt.want, supported)
		})
	}
}

func TestCodexCommandArgsWindowsSandbox(t *testing.T) {
	tests := []struct {
		name          string
		goos          string
		ignoreConfig  bool
		agentic       bool
		sandboxBroken bool
		wantDefault   bool
	}{
		{"windows ignored config", "windows", true, false, false, true},
		{"windows user config", "windows", false, false, false, false},
		{"linux ignored config", "linux", true, false, false, false},
		{"macos ignored config", "darwin", true, false, false, false},
		{"agentic", "windows", true, true, false, false},
		{"sandbox disabled", "windows", true, false, true, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := WithCodexUserConfigIgnored(NewCodexAgent("codex"), tt.ignoreConfig).(*CodexAgent)
			args := a.commandArgs(codexArgOptions{
				agenticMode:   tt.agentic,
				autoApprove:   !tt.agentic,
				sandboxBroken: tt.sandboxBroken,
			}, tt.goos)

			if tt.wantDefault {
				assert.Contains(t, args, `windows.sandbox="elevated"`)
				assert.Contains(t, args, "read-only")
				assert.NotContains(t, args, codexDangerousFlag)
			} else {
				assert.NotContains(t, args, `windows.sandbox="elevated"`)
			}
		})
	}
}

func TestCodexCommandArgsWindowsSandboxOverride(t *testing.T) {
	for _, sessionID := range []string{"", "session-123"} {
		t.Run("session="+sessionID, func(t *testing.T) {
			a := WithCodexUserConfigIgnored(NewCodexAgent("codex"), true).(*CodexAgent)
			a.SessionID = sessionID
			a.ConfigOverrides = []string{`windows.sandbox="unelevated"`}
			args := a.commandArgs(codexArgOptions{autoApprove: true, preview: true}, "windows")

			var configs []string
			for i, arg := range args {
				if arg == "-c" {
					configs = append(configs, args[i+1])
				}
			}
			want := []string{`windows.sandbox="elevated"`, `windows.sandbox="unelevated"`}
			if sessionID != "" {
				want = append(want, `sandbox_mode="read-only"`)
			}
			want = append(want, codexDisableHooksConfig)
			assert.Equal(t, want, configs, "explicit sandbox implementation must follow the default")
		})
	}
}

func codexConfigArgs(args []string) []string {
	var configs []string
	for i, arg := range args {
		if arg == "-c" && i+1 < len(args) {
			configs = append(configs, args[i+1])
		}
	}
	return configs
}

func TestCodexCommandArgsUserAuthOverrides(t *testing.T) {
	auth := []string{`cli_auth_credentials_store="keyring"`, `forced_login_method="chatgpt"`}

	t.Run("precede explicit overrides", func(t *testing.T) {
		a := WithCodexUserConfigIgnored(NewCodexAgent("codex"), true).(*CodexAgent)
		a.userAuthOverrides = auth
		a.ConfigOverrides = []string{`cli_auth_credentials_store="file"`}
		args := a.commandArgs(codexArgOptions{autoApprove: true, preview: true}, "linux")

		assert.Equal(t, []string{
			`cli_auth_credentials_store="keyring"`,
			`forced_login_method="chatgpt"`,
			`cli_auth_credentials_store="file"`,
			codexDisableHooksConfig,
		}, codexConfigArgs(args), "an explicit [agent.codex.config] value must come last so it wins")
	})

	t.Run("follow the Windows sandbox default", func(t *testing.T) {
		a := WithCodexUserConfigIgnored(NewCodexAgent("codex"), true).(*CodexAgent)
		a.userAuthOverrides = auth[:1]
		args := a.commandArgs(codexArgOptions{autoApprove: true, preview: true}, "windows")

		assert.Equal(t, []string{
			`windows.sandbox="elevated"`,
			`cli_auth_credentials_store="keyring"`,
			codexDisableHooksConfig,
		}, codexConfigArgs(args))
	})
}

func TestCodexCommandLineOmitsRuntimeOnlyArgs(t *testing.T) {
	a := NewCodexAgent("codex").WithSessionID("session-123").WithModel("o4-mini").(*CodexAgent)

	cmdLine := a.CommandLine()

	assert.Contains(t, cmdLine, "exec resume --json")
	assert.Contains(t, cmdLine, "session-123")
	assert.NotContains(t, cmdLine, "--sandbox read-only")
	assert.Contains(t, cmdLine, codexReadOnlySandboxConfig)
	assert.NotContains(t, cmdLine, " -C ")
	assert.False(t, strings.HasSuffix(cmdLine, " -"), "command line should omit stdin marker: %q", cmdLine)
}

func TestCodexSandboxCommandLine(t *testing.T) {
	withUnsafeAgents(t, false)
	a := NewCodexAgent("codex").WithSandbox(&CodexSandbox{})
	a.IgnoreUserConfig = true

	assert.Equal(t, `codex exec --json -c web_search="disabled" -c model_provider="roborev-route" --dangerously-bypass-approvals-and-sandbox -c features.hooks=false`, a.CommandLine())
}

func TestCodexSupportsDangerousFlagAllowsNonZeroHelp(t *testing.T) {
	cmdPath := agenttest.WriteTempCommand(t, "#!/bin/sh\necho \"usage "+codexDangerousFlag+"\"; exit 1\n")

	supported, err := codexSupportsDangerousFlag(t.Context(), cmdPath, false)
	require.NoError(t, err)
	assert.True(t, supported, "expected dangerous flag support")
}

func TestCodexSupportsIgnoreUserConfigDetectsSupport(t *testing.T) {
	cmdPath := agenttest.WriteTempCommand(t, `#!/bin/sh
case "$*" in
  "exec --ignore-user-config --help") echo "usage --ignore-user-config"; exit 0;;
esac
echo "unexpected args: $*" >&2
exit 1
`)

	supported, err := codexSupportsIgnoreUserConfig(t.Context(), cmdPath)
	require.NoError(t, err)
	assert.True(t, supported, "expected ignore-user-config support")
}

func TestCodexSupportsIgnoreUserConfigTreatsDirectProbeErrorsAsUnsupported(t *testing.T) {
	cases := []struct {
		name     string
		errorMsg string
	}{
		{"unknown flag", "error: unknown flag: --ignore-user-config"},
		{"no such option", "error: no such option: --ignore-user-config"},
		{"invalid option", "error: invalid option '--ignore-user-config'"},
		{"clap wasn't expected", "error: the argument '--ignore-user-config' wasn't expected"},
		{"bare bad option", "error: bad option --ignore-user-config"},
		{"echoes flag in plain help", "usage --ignore-user-config"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			script := fmt.Sprintf(`#!/bin/sh
case "$*" in
  "exec --ignore-user-config --help") echo %q >&2; exit 2;;
esac
echo "unexpected args: $*" >&2
exit 1
`, tc.errorMsg)
			cmdPath := agenttest.WriteTempCommand(t, script)

			supported, err := codexSupportsIgnoreUserConfig(t.Context(), cmdPath)
			require.NoError(t, err)
			assert.False(t, supported, "expected %q to be treated as unsupported", tc.errorMsg)
		})
	}
}

func TestCodexReviewUnsafeMissingFlagErrors(t *testing.T) {
	a, _ := setupMockCodex(t, true, MockCLIOpts{
		HelpOutput: "usage",
	})
	_, err := a.Review(t.Context(), t.TempDir(), "deadbeef", "prompt", nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "does not support")
}

func TestCodexReviewMarksPropagatedCapabilityProbeErrorUnavailable(t *testing.T) {
	a, _ := setupMockCodex(t, false, MockCLIOpts{
		ExitCode:    1,
		StderrLines: []string{"native package missing"},
	})

	_, err := a.Review(t.Context(), t.TempDir(), "deadbeef", "prompt", nil)
	require.Error(t, err)
	assert.True(t, IsUnavailable(err))
	assert.Contains(t, err.Error(), "native package missing")
}

func TestCodexReviewArgs(t *testing.T) {
	ignoreUserConfig := func(a *CodexAgent) *CodexAgent { return WithCodexUserConfigIgnored(a, true).(*CodexAgent) }
	for _, tt := range []struct {
		name      string
		help      string
		configure func(*CodexAgent) *CodexAgent
		prefix    []string   // leading arguments
		contains  [][]string // argument runs that must appear in order
		absent    []string
	}{
		{name: "read-only sandbox without auto-approve", help: "usage --sandbox", contains: [][]string{{"--sandbox", "read-only"}}, absent: []string{codexAutoApproveFlag}},
		{name: "ignores user config when supported", help: "usage --sandbox " + codexIgnoreUserConfigFlag, configure: ignoreUserConfig, contains: [][]string{{codexIgnoreUserConfigFlag}}},
		{name: "omits ignore user config when unsupported", help: "usage --sandbox", configure: ignoreUserConfig, absent: []string{codexIgnoreUserConfigFlag}},
		{name: "passes thread source when supported", help: "usage --sandbox --thread-source", contains: [][]string{{"--thread-source", "roborev"}}},
		{
			name: "session resume", help: "usage --sandbox",
			configure: func(a *CodexAgent) *CodexAgent { return a.WithSessionID("session-123").(*CodexAgent) },
			prefix:    []string{"exec", "resume"},
			contains:  [][]string{{codexReadOnlySandboxConfig}, {"session-123"}}, absent: []string{"--sandbox", "-C"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			a, mock := setupMockCodex(t, false, MockCLIOpts{
				HelpOutput:  tt.help,
				CaptureArgs: true,
				StdoutLines: []string{`{"type":"item.completed","item":{"type":"agent_message","text":"ok"}}`},
			})
			if tt.configure != nil {
				a = tt.configure(a)
			}

			_, err := a.Review(t.Context(), t.TempDir(), "deadbeef", "prompt", nil)
			require.NoError(t, err)

			args := readMockArgs(t, mock.ArgsFile)
			if tt.prefix != nil {
				require.GreaterOrEqual(t, len(args), len(tt.prefix))
				assert.Equal(t, tt.prefix, args[:len(tt.prefix)])
			}
			for _, run := range tt.contains {
				assertArgsContainContiguous(t, args, run)
			}
			for _, arg := range tt.absent {
				assertNotContainsArg(t, args, arg)
			}
		})
	}
}

func TestCodexReviewUsesIgnoreUserConfigForPreflightChecks(t *testing.T) {
	cmdPath := agenttest.WriteTempCommand(t, `#!/bin/sh
case "$*" in
  *--help*)
    case "$*" in
      *--ignore-user-config*) echo "usage --sandbox --ignore-user-config"; exit 0;;
    esac
    echo "broken config" >&2
    exit 1
    ;;
esac
echo '{"type":"item.completed","item":{"type":"agent_message","text":"ok"}}'
`)
	a := WithCodexUserConfigIgnored(NewCodexAgent(cmdPath), true).(*CodexAgent)

	_, err := a.Review(t.Context(), t.TempDir(), "deadbeef", "prompt", nil)
	require.NoError(t, err)
}

// TestCodexUntrustedCheckoutIgnoresUserConfig checks that an untrusted
// checkout always runs Codex with --ignore-user-config, whose trust list would
// otherwise let the checkout's .codex/config.toml start MCP servers.
func TestCodexUntrustedCheckoutIgnoresUserConfig(t *testing.T) {
	output := []string{`{"type":"item.completed","item":{"type":"agent_message","text":"ok"}}`}
	tests := []struct {
		name       string
		untrusted  bool
		configured bool
		help       string
		wantFlag   bool
		wantErr    string
	}{
		{name: "local keeps opt-out", help: "usage --sandbox " + codexIgnoreUserConfigFlag},
		{name: "untrusted overrides opt-out", untrusted: true, help: "usage --sandbox " + codexIgnoreUserConfigFlag, wantFlag: true},
		{name: "untrusted with opt-in", untrusted: true, configured: true, help: "usage --sandbox " + codexIgnoreUserConfigFlag, wantFlag: true},
		{name: "untrusted fails without flag support", untrusted: true, help: "usage --sandbox", wantErr: "untrusted checkout require"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a, mock := setupMockCodex(t, false, MockCLIOpts{
				HelpOutput:  tt.help,
				CaptureArgs: true,
				StdoutLines: output,
			})
			setCodexUserConfig(t, "cli_auth_credentials_store = \"keyring\"\n")
			a = WithCodexUserConfigIgnored(a, tt.configured).(*CodexAgent)
			ctx := t.Context()
			if tt.untrusted {
				ctx = launch.WithUntrustedCheckout(ctx)
			}

			_, err := a.Review(ctx, t.TempDir(), "deadbeef", "prompt", nil)

			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			args := readMockArgs(t, mock.ArgsFile)
			if tt.wantFlag {
				assertContainsArg(t, args, codexIgnoreUserConfigFlag)
				// Sign-in settings still reach Codex without the user config.
				assertArgsContainContiguous(t, args, []string{"-c", `cli_auth_credentials_store="keyring"`})
			} else {
				assertNotContainsArg(t, args, codexIgnoreUserConfigFlag)
			}
		})
	}
}

func setCodexUserConfig(t *testing.T, content string) {
	t.Helper()
	codexHome := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(codexHome, "config.toml"), []byte(content), 0o600))
	t.Setenv("CODEX_HOME", codexHome)
}

func TestCodexReviewForwardsUserAuthSettingsWhenIgnoringUserConfig(t *testing.T) {
	const userConfig = `
model = "user-model"
cli_auth_credentials_store = "keyring"
forced_login_method = "chatgpt"

[mcp_servers.docs]
command = "docs-mcp"
`

	tests := []struct {
		name         string
		ignoreConfig bool
		helpOutput   string
		overrides    []string
		wantConfigs  []string
	}{
		{
			name:         "ignored user config",
			ignoreConfig: true,
			helpOutput:   "usage --sandbox " + codexIgnoreUserConfigFlag,
			wantConfigs:  []string{`cli_auth_credentials_store="keyring"`, `forced_login_method="chatgpt"`, codexDisableHooksConfig},
		},
		{
			name:         "explicit override wins",
			ignoreConfig: true,
			helpOutput:   "usage --sandbox " + codexIgnoreUserConfigFlag,
			overrides:    []string{`cli_auth_credentials_store="file"`},
			wantConfigs: []string{
				`cli_auth_credentials_store="keyring"`,
				`forced_login_method="chatgpt"`,
				`cli_auth_credentials_store="file"`,
				codexDisableHooksConfig,
			},
		},
		{
			name:         "user config loaded",
			ignoreConfig: false,
			helpOutput:   "usage --sandbox " + codexIgnoreUserConfigFlag,
			wantConfigs:  []string{codexDisableHooksConfig},
		},
		{
			name:         "ignore flag unsupported",
			ignoreConfig: true,
			helpOutput:   "usage --sandbox",
			wantConfigs:  []string{codexDisableHooksConfig},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a, mock := setupMockCodex(t, false, MockCLIOpts{
				HelpOutput:  tt.helpOutput,
				CaptureArgs: true,
				StdoutLines: []string{
					`{"type":"item.completed","item":{"type":"agent_message","text":"ok"}}`,
				},
			})
			setCodexUserConfig(t, userConfig)
			a = WithCodexUserConfigIgnored(a, tt.ignoreConfig).(*CodexAgent)
			a.ConfigOverrides = tt.overrides

			_, err := a.Review(t.Context(), t.TempDir(), "deadbeef", "prompt", nil)
			require.NoError(t, err)

			args := readMockArgs(t, mock.ArgsFile)
			assert.Equal(t, tt.wantConfigs, codexConfigArgs(args))
			assertNotContainsArg(t, args, `model="user-model"`)
			assert.Empty(t, a.userAuthOverrides, "Review must not mutate the configured agent")
		})
	}
}

func TestCodexReviewRunsWhenUserConfigIsInvalid(t *testing.T) {
	a, mock := setupMockCodex(t, false, MockCLIOpts{
		HelpOutput:  "usage --sandbox " + codexIgnoreUserConfigFlag,
		CaptureArgs: true,
		StdoutLines: []string{
			`{"type":"item.completed","item":{"type":"agent_message","text":"ok"}}`,
		},
	})
	setCodexUserConfig(t, "cli_auth_credentials_store = \n")
	a = WithCodexUserConfigIgnored(a, true).(*CodexAgent)
	var logs bytes.Buffer
	prevOutput := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(prevOutput) })

	for range 2 {
		result, err := a.Review(t.Context(), t.TempDir(), "deadbeef", "prompt", nil)
		require.NoError(t, err)
		assert.Equal(t, "ok", result)

		args := readMockArgs(t, mock.ArgsFile)
		assertContainsArg(t, args, codexIgnoreUserConfigFlag)
		assert.Equal(t, []string{codexDisableHooksConfig}, codexConfigArgs(args))
	}
	assert.Equal(t, 1, strings.Count(logs.String(), "cannot read sign-in settings"), "a broken config warns once, not on every review")
}

func TestCodexReviewMissingAuthIsPermanent(t *testing.T) {
	const unauthorized = `Reconnecting... 2/5 (unexpected status 401 Unauthorized: Missing bearer or basic authentication in header, url: wss://api.openai.com/v1/responses)`
	a, _ := setupMockCodex(t, false, MockCLIOpts{
		HelpOutput: "usage --sandbox",
		StdoutLines: []string{
			`{"type":"turn.started"}`,
			`{"type":"error","message":"` + unauthorized + `"}`,
		},
	})

	_, err := a.Review(t.Context(), t.TempDir(), "deadbeef", "prompt", nil)
	require.ErrorIs(t, err, errCodexStreamFailed)
	assert.Contains(t, err.Error(), unauthorized)
	assert.Contains(t, err.Error(), "cli_auth_credentials_store")
	assert.Contains(t, err.Error(), "[agent.codex.config]")
	assert.Equal(t, LimitKindPermanent, ClassifyLimit("codex", "agent: codex failed: "+err.Error()).Kind)
}

func TestCodexReviewTimeoutClosesStdoutPipe(t *testing.T) {
	agenttest.SkipIfWindows(t)

	dir := t.TempDir()
	pidFile := filepath.Join(dir, "descendant.pid")
	finishedFile := filepath.Join(dir, "descendant.done")
	t.Cleanup(func() {
		data, err := os.ReadFile(pidFile)
		if err != nil {
			return
		}
		if pid, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil {
			if proc, err := os.FindProcess(pid); err == nil {
				_ = proc.Kill()
			}
		}
	})

	cmdPath := agenttest.WriteTempCommand(t, fmt.Sprintf(`#!/bin/sh
case "$1" in *etxtbsy*) exit 0;; esac
case "$*" in *--help*) echo "usage --sandbox"; exit 0;; esac
(
	sleep 30 &
	child=$!
	printf '%%s\n' "$child" > %q
	if wait "$child"; then
		: > %q
	fi
) &
while [ ! -s %q ]; do sleep 0.01; done
printf '%%s\n' '{"type":"item.completed","item":{"type":"agent_message","text":"partial"}}'
sleep 30
exit 0
`, pidFile, finishedFile, pidFile))

	a := NewCodexAgent(cmdPath)
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond) //nolint:kennlint // deadlinetest: the deadline is the expected result; the fake codex sleeps 30s, past it
	defer cancel()

	_, err := a.Review(ctx, t.TempDir(), "deadbeef", "prompt", nil)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.NoFileExists(t, finishedFile, "Review hung waiting for descendant-held stdout after timeout")
}

func TestCodexParseStreamJSON(t *testing.T) {
	a := NewCodexAgent("codex")

	const (
		jsonThreadStarted = `{"type":"thread.started","thread_id":"abc123"}`
		jsonTurnStarted   = `{"type":"turn.started"}`
		jsonTurnCompleted = `{"type":"turn.completed","usage":{"input_tokens":100,"output_tokens":50}}`
	)

	tests := []struct {
		name              string
		input             string
		want              string
		wantErr           error
		wantErrMessage    string
		notWantErr        error
		wantWriterContent string
		finalMessageOnly  bool
	}{
		{
			name: "AggregatesAgentMessages",
			input: buildStream(
				jsonThreadStarted,
				jsonTurnStarted,
				`{"type":"item.completed","item":{"id":"item_1","type":"agent_message","text":"First message"}}`,
				`{"type":"item.completed","item":{"id":"item_2","type":"agent_message","text":"Final review result"}}`,
				jsonTurnCompleted,
			),
			want: "First message\nFinal review result",
		},
		{
			name: "AggregatesByItemID",
			input: buildStream(
				`{"type":"item.updated","item":{"id":"item_1","type":"agent_message","text":"Draft"}}`,
				`{"type":"item.completed","item":{"id":"item_2","type":"agent_message","text":"Second message"}}`,
				`{"type":"item.completed","item":{"id":"item_1","type":"agent_message","text":"Final first message"}}`,
			),
			want: "Final first message\nSecond message",
		},
		{
			name:  "EmptyStreamReturnsEmpty",
			input: buildStream(jsonThreadStarted, jsonTurnStarted, `{"type":"turn.completed","usage":{}}`),
			want:  "",
		},
		{
			name:       "ErrorEventReturnsError",
			input:      buildStream(`{"type":"error","message":"stream error"}`),
			wantErr:    errCodexStreamFailed,
			notWantErr: errNoCodexJSON,
		},
		{
			name: "RecoveredReconnectReturnsReview",
			input: buildStream(
				jsonThreadStarted,
				jsonTurnStarted,
				`{"type":"error","message":"Reconnecting... 1/5 (stream disconnected before completion: Incomplete response returned, reason: unknown)"}`,
				`{"type":"error","message":"Reconnecting... 2/5 (stream disconnected before completion: Incomplete response returned, reason: unknown)"}`,
				`{"type":"item.completed","item":{"id":"item_1","type":"agent_message","text":"{\"schema_version\":2,\"summary\":\"s\",\"verdict\":\"pass\",\"findings\":[]}"}}`,
				jsonTurnCompleted,
			),
			want:             `{"schema_version":2,"summary":"s","verdict":"pass","findings":[]}`,
			finalMessageOnly: true,
		},
		{
			name: "ReconnectWithoutCompletionReturnsError",
			input: buildStream(
				jsonThreadStarted,
				jsonTurnStarted,
				`{"type":"error","message":"Reconnecting... 1/5 (stream disconnected before completion: Incomplete response returned, reason: unknown)"}`,
				`{"type":"item.completed","item":{"id":"item_1","type":"agent_message","text":"partial"}}`,
			),
			wantErr: errCodexStreamFailed,
		},
		{
			name: "ReconnectThenTurnFailedReturnsError",
			input: buildStream(
				jsonTurnStarted,
				`{"type":"error","message":"Reconnecting... 1/5 (stream disconnected before completion: The server had an error while processing your request.)"}`,
				`{"type":"turn.failed","error":{"message":"stream disconnected before completion: Access denied."}}`,
				jsonTurnCompleted,
			),
			wantErr:        errCodexStreamFailed,
			wantErrMessage: "codex stream reported failure: stream disconnected before completion: Access denied.",
		},
		{
			name: "ReconnectThenTurnFailedTopLevelMessage",
			input: buildStream(
				`{"type":"error","message":"Reconnecting... 1/5"}`,
				`{"type":"turn.failed","message":"Access denied."}`,
			),
			wantErr:        errCodexStreamFailed,
			wantErrMessage: "codex stream reported failure: Access denied.",
		},
		{
			name: "MessageLessTurnFailedPreservesEarlierError",
			input: buildStream(
				`{"type":"error","message":"Connection closed."}`,
				`{"type":"turn.failed"}`,
				jsonTurnCompleted,
			),
			wantErr:        errCodexStreamFailed,
			wantErrMessage: "codex stream reported failure: Connection closed.",
		},
		{
			name: "MissingAuthAddsHint",
			input: buildStream(
				`{"type":"error","message":"Reconnecting... 1/5 (unexpected status 401 Unauthorized: Missing bearer or basic authentication in header)"}`,
			),
			wantErr: errCodexStreamFailed,
			wantErrMessage: "codex stream reported failure: Reconnecting... 1/5 (unexpected status 401 Unauthorized: Missing bearer or basic authentication in header)" +
				codexMissingAuthHint("missing bearer or basic authentication"),
		},
		{
			name:           "MessageLessTurnFailedReturnsFallback",
			input:          buildStream(`{"type":"turn.failed"}`),
			wantErr:        errCodexStreamFailed,
			wantErrMessage: "codex stream reported failure: turn failed",
		},
		{
			name: "ErrorAfterCompletedTurnReturnsError",
			input: buildStream(
				jsonTurnStarted,
				`{"type":"item.completed","item":{"id":"item_1","type":"agent_message","text":"review"}}`,
				jsonTurnCompleted,
				`{"type":"error","message":"stream error"}`,
			),
			wantErr: errCodexStreamFailed,
		},
		{
			name: "IgnoresNonMessageItems",
			input: buildStream(
				`{"type":"item.started","item":{"id":"cmd1","type":"command_execution","command":"bash -lc ls"}}`,
				`{"type":"item.completed","item":{"id":"cmd1","type":"command_execution","command":"bash -lc ls","exit_code":0}}`,
				`{"type":"item.completed","item":{"id":"msg1","type":"agent_message","text":"Done reviewing."}}`,
			),
			want: "Done reviewing.",
		},
		{
			name: "DropsNarrationBeforeToolCalls",
			input: buildStream(
				jsonThreadStarted,
				jsonTurnStarted,
				`{"type":"item.completed","item":{"id":"msg1","type":"agent_message","text":"Checking the relevant files before I write the review."}}`,
				`{"type":"item.started","item":{"id":"cmd1","type":"command_execution","command":"sh -lc sed ..."}}`,
				`{"type":"item.completed","item":{"id":"cmd1","type":"command_execution","command":"sh -lc sed ...","exit_code":0}}`,
				`{"type":"item.completed","item":{"id":"msg2","type":"agent_message","text":"## Review Findings\n- **Severity**: Low; **Problem**: Final finding."}}`,
				jsonTurnCompleted,
			),
			want: "## Review Findings\n- **Severity**: Low; **Problem**: Final finding.",
		},
		{
			name: "PrefersFinalPostToolSegment",
			input: buildStream(
				jsonThreadStarted,
				jsonTurnStarted,
				`{"type":"item.completed","item":{"id":"msg1","type":"agent_message","text":"## Review Findings\n- **Severity**: Low; **Problem**: Earlier provisional finding."}}`,
				`{"type":"item.started","item":{"id":"cmd1","type":"command_execution","command":"sh -lc rg ..."}}`,
				`{"type":"item.completed","item":{"id":"cmd1","type":"command_execution","command":"sh -lc rg ...","exit_code":0}}`,
				`{"type":"item.completed","item":{"id":"msg2","type":"agent_message","text":"## Review Findings\n- **Severity**: Medium; **Problem**: Final persisted finding."}}`,
				jsonTurnCompleted,
			),
			want: "## Review Findings\n- **Severity**: Medium; **Problem**: Final persisted finding.",
		},
		{
			name:              "StreamsToWriter",
			input:             buildStream(`{"type":"item.completed","item":{"type":"agent_message","text":"hello"}}`),
			want:              "hello",
			wantWriterContent: "agent_message",
		},
		{
			name:    "NoValidJSONReturnsError",
			input:   buildStream("plain text output", "another plain text line"),
			wantErr: errNoCodexJSON,
		},
		{
			name: "JSONWithoutCodexEventTypeReturnsError",
			input: buildStream(
				`{"foo":"bar"}`,
				`{"type":""}`,
				`{"type":"foo.bar"}`,
			),
			wantErr: errNoCodexJSON,
		},
		{
			name: "FinalMessageOnlyDropsPreambleWithoutToolEvent",
			input: buildStream(
				`{"type":"thread.started","thread_id":"t"}`,
				`{"type":"turn.started"}`,
				`{"type":"item.completed","item":{"id":"item_0","type":"agent_message","text":"I'll check the changed documentation against the repository and inspect the docs packaging script without executing code.\n"}}`,
				`{"type":"item.completed","item":{"id":"item_1","type":"agent_message","text":"{\"schema_version\":2,\"summary\":\"s\",\"verdict\":\"pass\",\"findings\":[]}"}}`,
				`{"type":"turn.completed","usage":{}}`,
			),
			want:             `{"schema_version":2,"summary":"s","verdict":"pass","findings":[]}`,
			finalMessageOnly: true,
		},
		{
			name: "FinalMessageOnlyDropsSeveralMessages",
			input: buildStream(
				jsonThreadStarted,
				jsonTurnStarted,
				`{"type":"item.completed","item":{"id":"item_0","type":"agent_message","text":"I'll check the changed files first."}}`,
				`{"type":"item.completed","item":{"id":"item_1","type":"agent_message","text":"Repository read commands are blocked by policy, so I can only assess the supplied diff."}}`,
				`{"type":"item.completed","item":{"id":"item_2","type":"agent_message","text":"{\"schema_version\":2,\"summary\":\"t\",\"verdict\":\"pass\",\"findings\":[]}"}}`,
				jsonTurnCompleted,
			),
			want:             `{"schema_version":2,"summary":"t","verdict":"pass","findings":[]}`,
			finalMessageOnly: true,
		},
		{
			name: "FinalMessageOnlyKeepsToolReset",
			input: buildStream(
				`{"type":"item.completed","item":{"id":"item_0","type":"agent_message","text":"{\"schema_version\":2,\"summary\":\"draft\",\"verdict\":\"pass\",\"findings\":[]}"}}`,
				`{"type":"item.started","item":{"id":"cmd1","type":"command_execution","command":"bash -lc ls"}}`,
				`{"type":"item.completed","item":{"id":"cmd1","type":"command_execution","command":"bash -lc ls","exit_code":0}}`,
				jsonTurnCompleted,
			),
			want:             "",
			finalMessageOnly: true,
		},
		{
			name: "FinalMessageOnlyReportsTurnFailure",
			input: buildStream(
				`{"type":"item.completed","item":{"id":"item_0","type":"agent_message","text":"I'll check the changed files first."}}`,
				`{"type":"turn.failed","error":{"message":"something broke"}}`,
			),
			wantErr:          errCodexStreamFailed,
			finalMessageOnly: true,
		},
		{
			name: "FinalMessageOnlyIgnoresLateUpdateToEarlierMessage",
			input: buildStream(
				`{"type":"item.completed","item":{"id":"item_0","type":"agent_message","text":"I'll check the changed files first."}}`,
				`{"type":"item.completed","item":{"id":"item_1","type":"agent_message","text":"{\"schema_version\":2,\"summary\":\"s\",\"verdict\":\"pass\",\"findings\":[]}"}}`,
				`{"type":"item.updated","item":{"id":"item_0","type":"agent_message","text":"I'll check the changed files first, then the tests."}}`,
				`{"type":"turn.completed","usage":{}}`,
			),
			want:             `{"schema_version":2,"summary":"s","verdict":"pass","findings":[]}`,
			finalMessageOnly: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var buf strings.Builder
			w := launch.NewSyncWriter(&buf) // Always initialize

			result, err := a.parseStreamJSON(strings.NewReader(tt.input), w, tt.finalMessageOnly)
			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
				if tt.wantErrMessage != "" {
					require.EqualError(t, err, tt.wantErrMessage)
				}
				assert.Empty(t, result, "parseStreamJSON() result = %q, want empty string on error", result)
			} else {
				require.NoError(t, err)
			}

			if tt.notWantErr != nil {
				require.NotErrorIs(t, err, tt.notWantErr)
			}

			if err == nil {
				assert.Equal(t, tt.want, result, "parseStreamJSON()")
			}

			if tt.wantWriterContent != "" {
				assert.Contains(t, buf.String(), tt.wantWriterContent, "writer output = %q, expected to contain %q", buf.String(), tt.wantWriterContent)
			}
		})
	}
}

func TestCodexReviewPipesPromptViaStdin(t *testing.T) {
	a, mock := setupMockCodex(t, false, MockCLIOpts{
		HelpOutput:   "usage --sandbox",
		CaptureStdin: true,
		StdoutLines: []string{
			`{"type":"item.completed","item":{"type":"agent_message","text":"ok"}}`,
		},
	})

	testPrompt := "This is a test prompt with special chars: <>&\nand newlines"
	_, err := a.Review(t.Context(), t.TempDir(), "deadbeef", testPrompt, nil)
	require.NoError(t, err)

	received, err := os.ReadFile(mock.StdinFile)
	require.NoError(t, err)
	assert.Equal(t, testPrompt, string(received), "prompt not piped correctly via stdin")
}

func TestCodexReviewWithSchemaUsesFinalAgentMessage(t *testing.T) {
	a, _ := setupMockCodex(t, false, MockCLIOpts{
		HelpOutput: "usage --sandbox",
		StdoutLines: []string{
			`{"type":"thread.started","thread_id":"t"}`,
			`{"type":"turn.started"}`,
			`{"type":"item.completed","item":{"id":"item_0","type":"agent_message","text":"I'll check the changed documentation against the repository and inspect the docs packaging script without executing code.\n"}}`,
			`{"type":"item.completed","item":{"id":"item_1","type":"agent_message","text":"{\"schema_version\":2,\"summary\":\"s\",\"verdict\":\"pass\",\"findings\":[]}"}}`,
			`{"type":"turn.completed","usage":{}}`,
		},
	})

	got, err := a.ReviewWithSchema(t.Context(), t.TempDir(), "deadbeef", "prompt", jsontext.Value(`{"type":"object"}`), nil)
	require.NoError(t, err)
	assert.JSONEq(t, `{"schema_version":2,"summary":"s","verdict":"pass","findings":[]}`, string(got))
}

func TestCodexReviewWithSchemaRejectsNonJSONFinalMessage(t *testing.T) {
	a, _ := setupMockCodex(t, false, MockCLIOpts{
		HelpOutput: "usage --sandbox",
		StdoutLines: []string{
			`{"type":"item.completed","item":{"id":"item_0","type":"agent_message","text":"{\"schema_version\":2,\"summary\":\"s\",\"verdict\":\"pass\",\"findings\":[]}"}}`,
			`{"type":"item.completed","item":{"id":"item_1","type":"agent_message","text":"Review complete; the JSON above has the findings."}}`,
			`{"type":"turn.completed","usage":{}}`,
		},
	})

	_, err := a.ReviewWithSchema(t.Context(), t.TempDir(), "deadbeef", "prompt", jsontext.Value(`{"type":"object"}`), nil)
	require.EqualError(t, err, "codex structured review output is not a JSON object")
}

func TestCodexReviewJoinsMessagesWithoutSchema(t *testing.T) {
	a, _ := setupMockCodex(t, false, MockCLIOpts{
		HelpOutput: "usage --sandbox",
		StdoutLines: []string{
			`{"type":"item.completed","item":{"id":"item_0","type":"agent_message","text":"alpha note"}}`,
			`{"type":"item.completed","item":{"id":"item_1","type":"agent_message","text":"beta note"}}`,
			`{"type":"turn.completed","usage":{}}`,
		},
	})

	got, err := a.Review(t.Context(), t.TempDir(), "deadbeef", "prompt", nil)
	require.NoError(t, err)
	assert.Equal(t, "alpha note\nbeta note", got)
}

func TestCodexReviewNoJSONAndUnavailable(t *testing.T) {
	longDiagnostic := "503 Service Unavailable " + strings.Repeat("x", 600) + "END-OF-DIAGNOSTIC"
	tests := []struct {
		name            string
		opts            MockCLIOpts
		wantErrContains string
		wantNoJSON      bool
		wantUnavailable bool
		wantKind        LimitKind
		checkErrLimit   bool
	}{
		{
			name:            "plain text stdout",
			opts:            MockCLIOpts{HelpOutput: "usage --sandbox", StdoutLines: []string{"plain text output"}},
			wantErrContains: "did not emit valid --json events",
			wantNoJSON:      true,
			wantUnavailable: true,
		},
		{
			name:            "nonzero stderr no JSON",
			opts:            MockCLIOpts{HelpOutput: "usage --sandbox", ExitCode: 1, StderrLines: []string{"503 Service Unavailable"}},
			wantErrContains: "503 Service Unavailable",
			wantNoJSON:      true,
			wantUnavailable: true,
		},
		{
			name:            "stdout transient classification",
			opts:            MockCLIOpts{HelpOutput: "usage --sandbox", ExitCode: 1, StdoutLines: []string{"503 Service Unavailable"}},
			wantErrContains: "503 Service Unavailable",
			wantUnavailable: true,
			wantKind:        LimitKindTransient,
		},
		{
			name:            "stdout quota classification",
			opts:            MockCLIOpts{HelpOutput: "usage --sandbox", ExitCode: 1, StdoutLines: []string{"You've hit your usage limit"}},
			wantErrContains: "You've hit your usage limit",
			wantUnavailable: true,
			wantKind:        LimitKindQuota,
		},
		{
			name:            "preserves long stdout diagnostic",
			opts:            MockCLIOpts{HelpOutput: "usage --sandbox", ExitCode: 1, StdoutLines: []string{longDiagnostic}},
			wantErrContains: longDiagnostic,
			wantUnavailable: true,
			wantKind:        LimitKindTransient,
		},
		{
			name:            "tail signal in stdout",
			opts:            MockCLIOpts{HelpOutput: "usage --sandbox", ExitCode: 1, StdoutLines: []string{strings.Repeat("launcher warning ", 80) + "503 Service Unavailable"}},
			wantUnavailable: true,
			wantKind:        LimitKindTransient,
			checkErrLimit:   true,
		},
		{
			name:            "tail signal in stderr",
			opts:            MockCLIOpts{HelpOutput: "usage --sandbox", ExitCode: 1, StderrLines: []string{strings.Repeat("launcher warning ", 80) + "You've hit your usage limit"}},
			wantUnavailable: true,
			wantKind:        LimitKindQuota,
			checkErrLimit:   true,
		},
		{
			name: "nonzero after valid JSON is not unavailable",
			opts: MockCLIOpts{
				HelpOutput:  "usage --sandbox",
				ExitCode:    1,
				StdoutLines: []string{`{"type":"item.completed","item":{"type":"agent_message","text":"partial"}}`},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a, _ := setupMockCodex(t, false, tt.opts)
			_, err := a.Review(t.Context(), t.TempDir(), "deadbeef", "prompt", nil)
			require.Error(t, err)
			assert.Equal(t, tt.wantUnavailable, IsUnavailable(err))
			if tt.wantNoJSON {
				require.ErrorIs(t, err, errNoCodexJSON)
			}
			if tt.wantErrContains != "" {
				assert.Contains(t, err.Error(), tt.wantErrContains)
			}
			if tt.wantKind != LimitKindNone {
				assert.Equal(t, tt.wantKind, ClassifyLimit("codex", err.Error()).Kind)
			}
			if tt.checkErrLimit {
				classification, ok := LimitClassificationFromError(err)
				require.True(t, ok)
				assert.Equal(t, tt.wantKind, classification.Kind)
			}
		})
	}
}

func TestCodexDiagnosticCapturePreservesOutputAndClassifiesTail(t *testing.T) {
	var longOutput []string
	for range 100 {
		longOutput = append(longOutput, strings.Repeat("x", 100))
	}
	longOutput = append(longOutput, "503 Service Unavailable")
	for _, tt := range []struct {
		name     string
		chunks   []string
		wantKind LimitKind
		later    string
	}{
		{"long output", longOutput, LimitKindTransient, ""},
		{"split denial", []string{
			"503 Service Unavailable\nstream disconnected before completion: Access ",
			"denied: web search is not authorized for this identity.\n",
		}, LimitKindPermanent, "503 Service Unavailable"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			capture := newCodexDiagnosticCapture()
			for _, chunk := range tt.chunks {
				_, err := capture.Write([]byte(chunk))
				require.NoError(t, err)
			}
			assert.Equal(t, strings.Join(tt.chunks, ""), capture.String())
			assert.Equal(t, tt.wantKind, capture.Classification().Kind)
			if tt.later != "" {
				_, err := capture.Write([]byte(tt.later))
				require.NoError(t, err)
				assert.Equal(t, tt.wantKind, capture.Classification().Kind)
			}
		})
	}
}

func TestCodexReviewMarksCommandStartupErrorUnavailable(t *testing.T) {
	cmdPath := agenttest.WriteTempCommand(t, `#!/bin/sh
case "$*" in
  *--help*) mv "$0" "$0.gone"; echo "usage --sandbox"; exit 0;;
esac
exit 0
`)
	a := NewCodexAgent(cmdPath)

	_, err := a.Review(t.Context(), t.TempDir(), "deadbeef", "prompt", nil)
	require.Error(t, err)
	assert.True(t, IsUnavailable(err))
}

func TestCodexSandboxRefusesInvalidPreconditions(t *testing.T) {
	for _, tc := range []struct {
		name, session, command, want string
		planning                     bool
	}{
		{"resume", "test-session", "", "sandboxed Codex cannot resume a session with a fresh CODEX_HOME", false},
		{"planning", "", "", "agentic sandbox is configured", true},
		{"reject-relative-command", "", "./codex", "must be absolute", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := NewCodexAgent(filepath.Join(t.TempDir(), "missing-codex")).WithSandbox(&CodexSandbox{Job: sandbox.Job{WorkDir: t.TempDir()}})
			if tc.command != "" {
				a.Command = tc.command
			}
			a.SessionID = tc.session
			ctx := context.WithValue(t.Context(), planningContextKey{}, tc.planning)
			_, err := a.Review(ctx, t.TempDir(), "HEAD", "review", nil)
			require.ErrorContains(t, err, tc.want)
		})
	}
}

// setCodexLogin points CODEX_HOME at a new directory that holds the login.
func setCodexLogin(t *testing.T, login string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	require.NoError(t, os.WriteFile(filepath.Join(home, "auth.json"), []byte(login), 0o600))
}

// Each kind of login goes only to the API that accepts it.
func TestCodexSandboxLoginRoute(t *testing.T) {
	agenttest.SkipIfWindows(t)
	const chatGPT, api = "https://chatgpt.com/backend-api/codex", "https://api.openai.com/v1"
	for _, tc := range []struct{ name, login, upstream, credential string }{
		{"subscription", `{"auth_mode":"chatgpt","OPENAI_API_KEY":null,"tokens":{"access_token":"token"}}`, chatGPT, "token"},
		{"subscription without mode", `{"tokens":{"access_token":"token"}}`, chatGPT, "token"},
		{"subscription with leftover key", `{"auth_mode":"chatgpt","OPENAI_API_KEY":"key","tokens":{"access_token":"token"}}`, chatGPT, "token"},
		{"API key", `{"auth_mode":"apikey","OPENAI_API_KEY":"key"}`, api, "key"},
		{"API key without mode", `{"OPENAI_API_KEY":"key"}`, api, "key"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setCodexLogin(t, tc.login)
			work := t.TempDir()
			job, cleanup, err := (&CodexSandbox{Job: sandbox.Job{WorkDir: work}}).prepare(work)
			require.NoError(t, err)
			t.Cleanup(cleanup)
			assert.Equal(t, tc.upstream, job.Route.Upstream)
			python, err := exec.LookPath("python3")
			if err != nil {
				t.Skip("requires python3")
			}
			out, err := exec.CommandContext(t.Context(), python, job.Route.Capture[1:]...).Output()
			require.NoError(t, err)
			assert.Equal(t, tc.credential, strings.TrimSpace(string(out)))
		})
	}
	setCodexLogin(t, "not json")
	work := t.TempDir()
	_, _, err := (&CodexSandbox{Job: sandbox.Job{WorkDir: work}}).prepare(work)
	require.ErrorContains(t, err, "read Codex login")
}

func TestCodexSandboxRepoContainment(t *testing.T) {
	agenttest.SkipIfWindows(t)
	work := t.TempDir()
	setCodexLogin(t, `{"tokens":{"access_token":"token"}}`)
	repo := filepath.Join(work, "repo")
	require.NoError(t, os.Mkdir(repo, 0o700))
	s := CodexSandbox{Job: sandbox.Job{WorkDir: work}}
	_, _, err := s.prepare(t.TempDir())
	require.ErrorContains(t, err, "sandbox repo must be inside job work dir")
	for _, accepted := range []string{repo, work} {
		_, cleanup, err := s.prepare(accepted)
		require.NoError(t, err)
		cleanup()
	}
	tmp := t.TempDir()
	alias := filepath.Join(t.TempDir(), "tmp")
	require.NoError(t, os.Symlink(tmp, alias))
	t.Setenv("TMPDIR", alias)
	read := filepath.Join(alias, "read")
	require.NoError(t, os.Mkdir(read, 0o700))
	readRepo := filepath.Join(read, "repo")
	require.NoError(t, os.Mkdir(readRepo, 0o700))
	for _, tc := range []struct {
		name     string
		readPath string
	}{
		{name: "read-only repo", readPath: readRepo},
		{name: "repo under read path", readPath: read},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := CodexSandbox{Job: sandbox.Job{WorkDir: work, ReadPaths: []string{tc.readPath}}}
			_, cleanup, err := s.prepare(readRepo)
			require.NoError(t, err)
			t.Cleanup(cleanup)
		})
	}
}

func TestCodexSandboxSymlinkLogin(t *testing.T) {
	agenttest.SkipIfWindows(t)
	if _, err := exec.LookPath("/usr/bin/python3"); err != nil {
		t.Skip("requires /usr/bin/python3 for credential capture")
	}
	work := t.TempDir()
	hostHome := t.TempDir()
	child := filepath.Join(hostHome, "child")
	require.NoError(t, os.Mkdir(child, 0o700))
	link := filepath.Join(t.TempDir(), "login-link")
	require.NoError(t, os.Symlink(child, link))
	t.Setenv("CODEX_HOME", link+"/..")
	require.NoError(t, os.WriteFile(filepath.Join(hostHome, "auth.json"), []byte(`{"tokens":{"access_token":"requested-login"}}`), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(filepath.Dir(link), "auth.json"), []byte(`{"tokens":{"access_token":"other-login"}}`), 0o600))
	s := CodexSandbox{Job: sandbox.Job{WorkDir: work}}
	job, cleanup, err := s.prepare(work)
	require.NoError(t, err)
	defer cleanup()
	out, err := exec.CommandContext(t.Context(), job.Route.Capture[0], job.Route.Capture[1:]...).Output()
	require.NoError(t, err)
	assert.Equal(t, "requested-login\n", string(out))
}

func TestCodexSandboxCleansHomeWhenJobCommandFails(t *testing.T) {
	dir := t.TempDir()
	repo := filepath.Join(dir, "repo")
	require.NoError(t, os.Mkdir(repo, 0o700))
	marker := filepath.Join(dir, "executed")
	command := agenttest.WriteTempCommand(t, "#!/bin/sh\ncase \"$1\" in *etxtbsy*) exit 0;; esac\n: >'"+marker+"'\n")
	t.Setenv("PATH", dir)
	setCodexLogin(t, `{"tokens":{"access_token":"token"}}`)
	a := NewCodexAgent(command).WithSandbox(&CodexSandbox{Job: sandbox.Job{WorkDir: dir, MemoryMax: 1 << 30}})
	_, err := a.Review(t.Context(), repo, "HEAD", "review", nil)
	require.ErrorContains(t, err, "find sandbox nono")
	assert.NoFileExists(t, marker)
	homes, err := filepath.Glob(filepath.Join(dir, ".codex-home-*"))
	require.NoError(t, err)
	assert.Empty(t, homes)
}

func sandboxCodexHome(t *testing.T, job sandbox.Job) string {
	t.Helper()
	i := slices.IndexFunc(job.Env, func(env string) bool { return strings.HasPrefix(env, "CODEX_HOME=") })
	require.NotEqual(t, -1, i, "sandbox job has no CODEX_HOME")
	return strings.TrimPrefix(job.Env[i], "CODEX_HOME=")
}

func TestCodexSandboxLogDir(t *testing.T) {
	work, logs := t.TempDir(), t.TempDir()
	setCodexLogin(t, `{"tokens":{"access_token":"token"}}`)
	for _, tc := range []struct{ name, dir, label string }{
		{"leading whitespace label", logs, " job"},
		{"trailing whitespace label", logs, "job "},
		{"cleaned whitespace label", logs, "./  /."},
		{"absolute label", logs, work},
		{"parent label", logs, "../outside"},
		{"relative directory", "logs", "job"},
		{"relative directory without label", "logs", ""},
		{"reserved label", logs, ".codex-run-v1-abc"},
		{"reserved nested label", logs, "experiment/.codex-run-v1-abc/case"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := (&CodexSandbox{Job: sandbox.Job{WorkDir: work}, LogDir: tc.dir, Label: tc.label}).prepare(work)
			require.Error(t, err)
		})
	}
	var homes []string
	for i := range 2 {
		job, cleanup, err := (&CodexSandbox{Job: sandbox.Job{WorkDir: work}, LogDir: logs, Label: "nested/job"}).prepare(work)
		require.NoError(t, err)
		require.Len(t, job.WritePaths, 1)
		kept := job.WritePaths[0]
		assert.Equal(t, filepath.Join(logs, "nested", "job"), filepath.Dir(kept))
		assert.True(t, strings.HasPrefix(filepath.Base(kept), ".codex-run-v1-"))
		home := sandboxCodexHome(t, job)
		metadata, err := os.ReadFile(filepath.Join(kept, "roborev.json"))
		require.NoError(t, err)
		assert.JSONEq(t, `{"label":"nested/job"}`, string(metadata))
		// Codex creates these in every home, even in a run that writes no session.
		require.NoError(t, os.MkdirAll(filepath.Join(home, "skills", ".system"), 0o700))
		if i == 0 {
			require.NoError(t, os.WriteFile(filepath.Join(home, "sessions", "rollout.jsonl"), []byte("session"), 0o600))
		}
		cleanup()
		assert.NoDirExists(t, home)
		if i == 0 {
			assert.FileExists(t, filepath.Join(kept, "sessions", "rollout.jsonl"))
			assert.FileExists(t, filepath.Join(kept, "roborev.json"))
			assert.NoDirExists(t, filepath.Join(kept, "skills"))
		} else {
			assert.NoDirExists(t, kept)
		}
		homes = append(homes, kept)
	}
	assert.NotEqual(t, homes[0], homes[1])
	job, cleanup, err := (&CodexSandbox{Job: sandbox.Job{WorkDir: work}}).prepare(work)
	require.NoError(t, err)
	assert.Empty(t, job.WritePaths)
	home := sandboxCodexHome(t, job)
	assert.NoFileExists(t, filepath.Join(home, "roborev.json"))
	cleanup()
}

func TestCodexSandboxFilesSessionsByDate(t *testing.T) {
	assert := assert.New(t)
	work, logs, outside := t.TempDir(), filepath.Join(t.TempDir(), "sessions"), t.TempDir()
	setCodexLogin(t, `{"tokens":{"access_token":"token"}}`)
	const day = "2027/01/02"
	taken := filepath.Join(logs, day, "rollout-taken.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(taken), 0o700))
	require.NoError(t, os.WriteFile(taken, []byte("another review"), 0o600))
	secret := filepath.Join(outside, "secret")
	require.NoError(t, os.WriteFile(secret, []byte("secret"), 0o600))

	job, cleanup, err := (&CodexSandbox{Job: sandbox.Job{WorkDir: work}, LogDir: logs}).prepare(work)
	require.NoError(t, err)
	assert.Empty(job.WritePaths, "a review must not reach other reviews' sessions")
	home := sandboxCodexHome(t, job)
	sessions := filepath.Join(home, "sessions")
	require.NoError(t, os.MkdirAll(filepath.Join(sessions, day), 0o700))
	require.NoError(t, os.MkdirAll(filepath.Join(home, "skills", ".system"), 0o700))
	for name, content := range map[string]string{
		day + "/rollout-own.jsonl":   "own review",
		day + "/rollout-taken.jsonl": "forged",
		day + "/notes.txt":           "stray",
		"rollout-misplaced.jsonl":    "stray",
	} {
		require.NoError(t, os.WriteFile(filepath.Join(sessions, name), []byte(content), 0o600))
	}
	require.NoError(t, os.Symlink(secret, filepath.Join(sessions, day, "rollout-link.jsonl")))
	require.NoError(t, os.Symlink(outside, filepath.Join(sessions, "2026")))

	cleanup()

	assert.NoDirExists(home)
	kept := map[string]string{}
	require.NoError(t, filepath.WalkDir(logs, func(path string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		data, err := os.ReadFile(path)
		kept[filepath.Base(path)] = string(data)
		return err
	}))
	assert.Equal(map[string]string{"rollout-own.jsonl": "own review", "rollout-taken.jsonl": "another review"}, kept)
	assert.FileExists(filepath.Join(logs, day, "rollout-own.jsonl"))
}

func TestProbeCodexLogin(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture")
	}
	t.Setenv("CODEX_API_KEY", "")
	command := filepath.Join(t.TempDir(), "codex")
	script := `#!/bin/sh
if [ "$1" = exec ]; then echo --ignore-user-config; exit 0; fi
while IFS= read -r line; do
 case "$line" in
 *'"id":2'*) if [ "$3" = 'model_provider="openai"' ]; then printf '%s\n' "$RESET_ACCOUNT"; else printf '%s\n' "$ACCOUNT"; fi ;;
 *'"id":3'*) if [ "$3" = 'model_provider="openai"' ]; then printf '%s\n' "$RESET_CONFIG"; else printf '%s\n' "$CONFIG"; fi ;;
 esac
done
`
	require.NoError(t, os.WriteFile(command, []byte(script), 0o755))
	cfg := config.DefaultConfig()
	cfg.CodexCmd = command
	t.Cleanup(func() { SetProbedSignOut("codex", "", false); ClearSignInNeeded("codex") })
	const missing = `{"id":2,"result":{"requiresOpenaiAuth":true,"account":null}}`
	const loggedIn = `{"id":2,"result":{"requiresOpenaiAuth":true,"account":{"type":"chatgpt"}}}`
	const plain = `{"id":3,"result":{"config":{"openai_base_url":null},"origins":{}}}`
	t.Setenv("ACCOUNT", missing)
	t.Setenv("CONFIG", plain)
	t.Setenv("RESET_CONFIG", plain)
	t.Setenv("RESET_ACCOUNT", missing)
	ProbeCodexLogin(t.Context(), cfg)
	assert.True(t, SignInNeeded("codex"))
	assert.Equal(t, "codex isn't signed in. Run `codex login`.", SignInMessage("codex"))
	t.Setenv("ACCOUNT", loggedIn)
	ProbeCodexLogin(t.Context(), cfg)
	assert.False(t, SignInNeeded("codex"))
	MarkSignInNeeded("codex", "codex")
	ProbeCodexLogin(t.Context(), cfg)
	assert.False(t, SignInNeeded("codex"))
	ClearSignInNeeded("codex")
	t.Setenv("ACCOUNT", missing)
	t.Setenv("CODEX_API_KEY", "key")
	ProbeCodexLogin(t.Context(), cfg)
	assert.False(t, SignInNeeded("codex"))
	t.Setenv("CODEX_API_KEY", "")
	t.Setenv("CONFIG", `{"id":3,"result":{"config":{"openai_base_url":"http://proxy"},"origins":{"openai_base_url":{"name":{"type":"system"}}}}}`)
	ProbeCodexLogin(t.Context(), cfg)
	assert.False(t, SignInNeeded("codex"))
	t.Setenv("CONFIG", `{"id":3,"result":{"config":{"openai_base_url":"http://proxy"},"origins":{"openai_base_url":{"name":{"type":"user"}}}}}`)
	ProbeCodexLogin(t.Context(), cfg)
	assert.True(t, SignInNeeded("codex"))
	cfg.Agent.Codex.IgnoreReviewUserConfig = false
	ProbeCodexLogin(t.Context(), cfg)
	assert.False(t, SignInNeeded("codex"))
	cfg.Agent.Codex.IgnoreReviewUserConfig = true
	t.Setenv("CONFIG", `{"id":3,"result":{"config":{"openai_base_url":null},"origins":{"model_provider":{"name":{"type":"user"}}}}}`)
	t.Setenv("ACCOUNT", `{"id":2,"result":{"requiresOpenaiAuth":false,"account":null}}`)
	// Resetting the user provider makes OpenAI authentication necessary.
	ProbeCodexLogin(t.Context(), cfg)
	assert.True(t, SignInNeeded("codex"))
	t.Setenv("ACCOUNT", `{"id":2,"error":{"code":-1,"message":"failed"}}`)
	ProbeCodexLogin(t.Context(), cfg)
	assert.True(t, SignInNeeded("codex"))
	cfg.Agent.Codex.IgnoreReviewUserConfig = false
	ProbeCodexLogin(t.Context(), cfg)
	assert.False(t, SignInNeeded("codex"))
}

func TestCodexLoginProbeDeadlineWithInheritedStdout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture")
	}
	dir := t.TempDir()
	command := filepath.Join(dir, "codex")
	fifo := filepath.Join(dir, "hold")
	ready := filepath.Join(dir, "ready")
	require.NoError(t, exec.CommandContext(t.Context(), "mkfifo", fifo, ready).Run())
	hold, err := os.OpenFile(fifo, os.O_RDWR, 0)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, hold.Close()) })
	t.Setenv("HOLD_FIFO", fifo)
	t.Setenv("READY_FIFO", ready)
	script := `#!/bin/sh
exec 3< "$HOLD_FIFO"
(echo ready > "$READY_FIFO"; cat <&3) &
wait
`
	require.NoError(t, os.WriteFile(command, []byte(script), 0o755))
	started := make(chan error, 1)
	go func() {
		_, err := os.ReadFile(ready)
		started <- err
	}()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	result := make(chan bool, 1)
	go func() {
		_, ok := codexLoginProbe(ctx, NewCodexAgent(command), false)
		result <- ok
	}()
	select {
	case err := <-started:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("child did not start")
	}
	cancel()
	select {
	case ok := <-result:
		assert.False(t, ok)
	case <-time.After(10 * time.Second):
		t.Fatal("probe did not return after cancellation")
	}
}
