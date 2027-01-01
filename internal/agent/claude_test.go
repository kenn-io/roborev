package agent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/agent/agenttest"
	"go.kenn.io/roborev/internal/agent/launch"
)

// toolsArgValue returns the value of the --allowedTools argument.
func toolsArgValue(t *testing.T, args []string) string {
	t.Helper()
	idx := slices.Index(args, "--allowedTools")
	if idx != -1 && idx+1 < len(args) {
		return args[idx+1]
	}
	require.NotContains(t, args, "--allowedTools", "--allowedTools not found in args")
	return ""
}

func assertTools(t *testing.T, args []string, want []string, dontWant []string) {
	t.Helper()
	assert := assert.New(t)

	val := toolsArgValue(t, args)
	gotTools := strings.Split(val, ",")
	for i := range gotTools {
		gotTools[i] = strings.TrimSpace(gotTools[i])
	}

	// Check required
	for _, w := range want {
		assert.Contains(gotTools, w, "missing tool %q", w)
	}
	// Check forbidden
	for _, d := range dontWant {
		assert.NotContains(gotTools, d, "forbidden tool %q", d)
	}
}

func TestClaudeHelpProbeUsesExistingWorkingDirectory(t *testing.T) {
	agenttest.SkipIfWindows(t)

	cmdPath := agenttest.WriteTempCommand(t, `#!/bin/sh
case "$1" in *etxtbsy*) exit 0;; esac
if ! pwd >/dev/null 2>&1; then
  echo "getcwd: cannot access parent directories" >&2
  exit 1
fi
if [ "$1" = "--help" ]; then
  echo "--dangerously-skip-permissions"
  exit 0
fi
exit 1
`)

	originalWD, err := os.Getwd()
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, os.Chdir(originalWD))
	})

	deletedWD := t.TempDir()
	require.NoError(t, os.Chdir(deletedWD))
	require.NoError(t, os.RemoveAll(deletedWD))

	supported, err := claudeSupportsDangerousFlag(t.Context(), cmdPath)

	require.NoError(t, err)
	assert.True(t, supported)
}

func TestClaudeBuildArgs(t *testing.T) {
	a := NewClaudeAgent("claude")

	t.Run("ReviewMode", func(t *testing.T) {
		// Non-agentic mode (review only): read-only tools, no dangerous flag
		args := a.buildArgs(false, false)
		for _, req := range []string{"--output-format", "stream-json", "--verbose", "-p", "--allowedTools"} {
			assertContainsArg(t, args, req)
		}
		assertNotContainsArg(t, args, claudeDangerousFlag)
		assertArgsContainContiguous(t, args, []string{"--tools", "Read,Glob,Grep"})
		assertArgsContainContiguous(t, args, []string{"--disallowedTools", "mcp__*"})

		assertArgsContainContiguous(t, args, []string{"--allowedTools", "Read,Glob,Grep"})
		assertArgsContainContiguous(t, args, []string{
			"--append-system-prompt",
			"Your only tools for inspecting the repository are Read, Glob, Grep. " +
				"There is no shell, so do not try to run git or other commands; use these tools instead. " +
				"When you must read a whole file, such as a task prompt file, call Read with allow_large: true. " +
				"If the result is cut short, read the remaining lines with offset.",
		})
	})

	t.Run("AgenticMode", func(t *testing.T) {
		// Agentic mode: write tools + dangerous flag
		args := a.buildArgs(true, false)
		assertContainsArg(t, args, claudeDangerousFlag)
		assertContainsArg(t, args, "--allowedTools")
		assert.NotContains(t, args, "--tools")
		assert.NotContains(t, args, "--disallowedTools")

		assertTools(t, args,
			[]string{"Edit", "Write", "Bash"},
			nil)
		// Bash is loaded, so the note covers only large files.
		assertArgsContainContiguous(t, args, []string{"--append-system-prompt", claudeLargeFileNote})
	})

	t.Run("ResumeSession", func(t *testing.T) {
		args := a.WithSessionID("session-123").(*ClaudeAgent).buildArgs(false, false)
		assertContainsArg(t, args, "--resume")
		assertContainsArg(t, args, "session-123")
	})

	t.Run("ResumeOpaqueSession", func(t *testing.T) {
		args := a.WithSessionID("-bad-session").(*ClaudeAgent).buildArgs(false, false)
		assertContainsArg(t, args, "--resume")
		assertContainsArg(t, args, "-bad-session")
	})
}

func TestClaudePlanningCommandLine(t *testing.T) {
	withUnsafeAgents(t, true)
	a := NewClaudeAgent("claude").WithAgentic(true).WithReasoning(ReasoningThorough).(*ClaudeAgent)
	a.SessionID = "implementation-session"

	assert.Equal(t, "claude -p --verbose --output-format stream-json --effort high --allowedTools Read,Glob,Grep --tools Read,Glob,Grep --disallowedTools 'mcp__*' --append-system-prompt '"+claudeToolNote(claudeReadOnlyTools)+"' --permission-mode plan", a.PlanningCommandLine())
}

// TestClaudeCommandLinePastesIntoShell checks that a POSIX shell splits the
// displayed command back into the exact words roborev runs, as when a user
// copies it from the browser UI.
func TestClaudeCommandLinePastesIntoShell(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no POSIX shell")
	}
	shellWords := func(commandLine string) []string {
		t.Helper()
		out, err := exec.CommandContext(t.Context(), sh, "-c", `set -- `+commandLine+`; printf '%s\0' "$@"`).Output()
		require.NoError(t, err)
		return strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00")
	}

	a := NewClaudeAgent("/opt/it's claude/claude").WithModel("opus").(*ClaudeAgent)
	assert.Equal(t, slices.Concat([]string{a.Command}, a.buildArgs(false, true)), shellWords(a.commandLine(false)))
	assert.Equal(t, slices.Concat([]string{a.Command}, a.buildArgs(true, true)), shellWords(a.commandLine(true)))
	assert.Equal(t, slices.Concat([]string{a.Command}, a.buildPlanningArgs(true)), shellWords(a.PlanningCommandLine()))
}

func TestParseModel(t *testing.T) {
	valid := []struct {
		name        string
		spec        string
		wantModel   string
		wantBaseURL string
	}{
		{"PlainModel", "sonnet", "sonnet", ""},
		{"WithProxyHTTPLoopback", "glm-5.1:cloud@http://127.0.0.1:11434", "glm-5.1:cloud", "http://127.0.0.1:11434"},
		{"WithProxyHTTPLocalhost", "foo@http://localhost:4000", "foo", "http://localhost:4000"},
		{"WithProxyHTTPIPv6Loopback", "foo@http://[::1]:4000", "foo", "http://[::1]:4000"},
		{"WithProxyHTTPS", "foo@https://proxy.example.com", "foo", "https://proxy.example.com"},
		{"EmptyString", "", "", ""},
		{"NonURLSuffix", "vendor/model@v2", "vendor/model@v2", ""},
		{"ModelWithColon", "llama3.1:8b", "llama3.1:8b", ""},
		{"ModelWithAtAndProxy", "vendor/model@v2@http://127.0.0.1:11434", "vendor/model@v2", "http://127.0.0.1:11434"},
		// Paths may contain '@' by design — the URL is forwarded verbatim
		// to the proxy, which is responsible for routing. parseModel splits
		// at the first '@' whose suffix starts with http(s):// and treats
		// everything after as the URL.
		{"ProxyURLPathContainsAt", "foo@http://127.0.0.1:11434/path@extra", "foo", "http://127.0.0.1:11434/path@extra"},
		// A second embedded http(s):// in the path portion is also forwarded
		// verbatim — we split at the first '@' whose suffix is a URL and
		// trust the proxy to route the rest. Locks in intended behavior.
		{"ProxyURLPathContainsSecondURL", "foo@http://127.0.0.1:11434/p@http://x", "foo", "http://127.0.0.1:11434/p@http://x"},
		// Query strings are forwarded verbatim to the proxy (README promise).
		{"ProxyURLWithQuery", "foo@https://proxy.example.com/v1?key=x", "foo", "https://proxy.example.com/v1?key=x"},
	}
	for _, tt := range valid {
		t.Run(tt.name, func(t *testing.T) {
			assert := assert.New(t)
			m, u, err := parseModel(tt.spec)
			require.NoError(t, err)
			assert.Equal(tt.wantModel, m)
			assert.Equal(tt.wantBaseURL, u)
		})
	}

	invalid := []struct {
		name      string
		spec      string
		errSubstr string
	}{
		{"ProxyOnlyNoModel", "@http://localhost:4000", "no model"},
		{"ProxyOnlyNoModelHTTPS", "@https://proxy.example.com", "no model"},
		{"TrailingAt", "glm-5.1:cloud@", "trailing '@'"},
		{"TrailingAtMultiple", "foo@@", "trailing '@'"},
		{"ProxyURLWithUserinfo", "foo@http://user:pass@proxy.example.com", "must not embed credentials"},
		{"ProxyURLWithUserOnly", "foo@https://bob@proxy.example.com", "must not embed credentials"},
		{"HTTPNonLoopback", "foo@http://proxy.example.com", "non-loopback"},
		{"HTTPPublicIP", "foo@http://8.8.8.8:4000", "non-loopback"},
		{"BareHTTPURL", "http://127.0.0.1:11434", "bare proxy URL"},
		{"BareHTTPSURL", "https://proxy.example.com", "bare proxy URL"},
		{"LeadingAtNonURL", "@foo", "starts with '@'"},
		{"MalformedMultiURL", "foo@httpx://bar@http://127.0.0.1:11434", "URL-like substring"},
		{"ProxyURLWithFragment", "foo@http://127.0.0.1:11434/#frag", "fragment"},
	}
	for _, tt := range invalid {
		t.Run(tt.name, func(t *testing.T) {
			assert := assert.New(t)
			_, _, err := parseModel(tt.spec)
			require.Error(t, err)
			assert.Contains(err.Error(), tt.errSubstr)
		})
	}
}

func TestClaudeBuildArgsStripsProxySuffix(t *testing.T) {
	a := NewClaudeAgent("claude").WithModel("glm-5.1:cloud@http://127.0.0.1:11434").(*ClaudeAgent)
	args := a.buildArgs(false, false)

	idx := slices.Index(args, "--model")
	require.NotEqual(t, -1, idx)
	require.Less(t, idx+1, len(args))
	assert.Equal(t, "glm-5.1:cloud", args[idx+1])

	for _, a := range args {
		assert.NotContains(t, a, "@")
		assert.NotContains(t, a, "http://")
	}
}

func TestClaudeBuildArgsFallsBackToRawModelOnParseError(t *testing.T) {
	// CommandLine() is used for logs/display. When the spec is malformed
	// (e.g. trailing '@'), buildArgs should still surface the raw configured
	// model so operators can see what they typed; Review() rejects the spec
	// before execution.
	a := NewClaudeAgent("claude").WithModel("sonnet@").(*ClaudeAgent)
	args := a.buildArgs(false, false)

	idx := slices.Index(args, "--model")
	require.NotEqual(t, -1, idx, "--model should be present with raw model fallback")
	require.Less(t, idx+1, len(args))
	assert.Equal(t, "sonnet@", args[idx+1])
}

func TestBuildClaudeEnv(t *testing.T) {
	t.Setenv("TEST_CLAUDE_KEY", " ${GITLAB_TOKEN} ")
	t.Setenv("TEST_BLANK_KEY", "")
	tests := []struct {
		name          string
		baseEnv       []string
		apiKey        string
		proxyToken    string
		model         string
		baseURL       string
		wantContains  []string
		wantNoPrefix  []string
		wantSingle    map[string]string
		wantErrSubstr string
	}{
		{
			name:    "proxy mode pins tier aliases and defaults token",
			model:   "glm-5.1:cloud",
			baseURL: "http://127.0.0.1:11434",
			wantContains: []string{
				"ANTHROPIC_BASE_URL=http://127.0.0.1:11434",
				"ANTHROPIC_AUTH_TOKEN=proxy",
				"ANTHROPIC_DEFAULT_OPUS_MODEL=glm-5.1:cloud",
				"ANTHROPIC_DEFAULT_SONNET_MODEL=glm-5.1:cloud",
				"ANTHROPIC_DEFAULT_HAIKU_MODEL=glm-5.1:cloud",
				"CLAUDE_CODE_SUBAGENT_MODEL=glm-5.1:cloud",
			},
			wantNoPrefix: []string{"ANTHROPIC_API_KEY="},
		},
		{
			name:         "expanded key",
			apiKey:       "${TEST_CLAUDE_KEY}",
			wantContains: []string{"ANTHROPIC_API_KEY=${GITLAB_TOKEN}"},
		},
		{
			name:          "empty suffix after literal prefix",
			apiKey:        "sk-ant-${TEST_BLANK_KEY}",
			wantErrSubstr: "anthropic_api_key names an environment variable that is unset or empty",
		},
		{
			name:         "proxy token opt-in does not leak ANTHROPIC_API_KEY",
			baseEnv:      []string{"ANTHROPIC_API_KEY=sk-real-anthropic-key"},
			apiKey:       "sk-real-anthropic-key",
			proxyToken:   "sk-proxy-only",
			model:        "glm-5.1:cloud",
			baseURL:      "https://proxy.example.com",
			wantContains: []string{"ANTHROPIC_AUTH_TOKEN=sk-proxy-only"},
			wantNoPrefix: []string{"ANTHROPIC_API_KEY="},
		},
		{
			name:         "proxy mode does not forward configured API key",
			apiKey:       "sk-real-anthropic-key",
			model:        "glm-5.1:cloud",
			baseURL:      "http://127.0.0.1:11434",
			wantContains: []string{"ANTHROPIC_AUTH_TOKEN=proxy"},
			wantNoPrefix: []string{"ANTHROPIC_API_KEY="},
		},
		{
			name: "native mode strips inherited proxy and session vars",
			baseEnv: []string{
				"ANTHROPIC_API_KEY=stale-api-key",
				"ANTHROPIC_BASE_URL=http://stale.example",
				"ANTHROPIC_AUTH_TOKEN=stale-token",
				"ANTHROPIC_DEFAULT_OPUS_MODEL=stale-opus",
				"ANTHROPIC_DEFAULT_SONNET_MODEL=stale-sonnet",
				"ANTHROPIC_DEFAULT_HAIKU_MODEL=stale-haiku",
				"CLAUDE_CODE_SUBAGENT_MODEL=stale-subagent",
				"CLAUDECODE=1",
			},
			model: "sonnet",
			wantNoPrefix: []string{
				"ANTHROPIC_API_KEY=",
				"ANTHROPIC_BASE_URL=",
				"ANTHROPIC_AUTH_TOKEN=",
				"ANTHROPIC_DEFAULT_OPUS_MODEL=",
				"ANTHROPIC_DEFAULT_SONNET_MODEL=",
				"ANTHROPIC_DEFAULT_HAIKU_MODEL=",
				"CLAUDE_CODE_SUBAGENT_MODEL=",
				"CLAUDECODE=",
			},
		},
		{
			name: "proxy mode replaces inherited stale proxy vars with single entries",
			baseEnv: []string{
				"ANTHROPIC_BASE_URL=http://stale.example",
				"ANTHROPIC_DEFAULT_OPUS_MODEL=stale-opus",
				"ANTHROPIC_DEFAULT_SONNET_MODEL=stale-sonnet",
				"ANTHROPIC_DEFAULT_HAIKU_MODEL=stale-haiku",
			},
			model:   "glm-5.1:cloud",
			baseURL: "http://127.0.0.1:11434",
			wantSingle: map[string]string{
				"ANTHROPIC_BASE_URL=":             "ANTHROPIC_BASE_URL=http://127.0.0.1:11434",
				"ANTHROPIC_DEFAULT_SONNET_MODEL=": "ANTHROPIC_DEFAULT_SONNET_MODEL=glm-5.1:cloud",
			},
		},
		{
			name:    "sets single roborev entrypoint overriding inherited cli",
			baseEnv: []string{"CLAUDE_CODE_ENTRYPOINT=cli"},
			model:   "sonnet",
			wantSingle: map[string]string{
				"CLAUDE_CODE_ENTRYPOINT=": "CLAUDE_CODE_ENTRYPOINT=roborev",
			},
		},
		{
			name:          "rejects newline in proxy token",
			proxyToken:    "sk-proxy\nbad",
			model:         "glm-5.1:cloud",
			baseURL:       "http://127.0.0.1:11434",
			wantErrSubstr: "control characters",
		},
		{
			name:          "rejects carriage return in proxy token",
			proxyToken:    "sk-proxy\rbad",
			model:         "glm-5.1:cloud",
			baseURL:       "http://127.0.0.1:11434",
			wantErrSubstr: "control characters",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("ROBOREV_CLAUDE_PROXY_TOKEN", "sk-parent-only-ignored")
			SetAnthropicAPIKey(tt.apiKey)
			t.Cleanup(func() { SetAnthropicAPIKey("") })

			baseEnv := slices.Clone(tt.baseEnv)
			if tt.proxyToken != "" {
				baseEnv = append(baseEnv, "ROBOREV_CLAUDE_PROXY_TOKEN="+tt.proxyToken)
			}
			env, err := buildClaudeEnv(baseEnv, tt.model, tt.baseURL)
			if tt.wantErrSubstr != "" {
				require.ErrorContains(t, err, tt.wantErrSubstr)
				return
			}
			require.NoError(t, err)
			assert := assert.New(t)
			for _, want := range tt.wantContains {
				assert.Contains(env, want)
			}
			for _, e := range env {
				for _, prefix := range tt.wantNoPrefix {
					assert.False(strings.HasPrefix(e, prefix), "unexpected %s in env: %s", prefix, e)
				}
				if tt.apiKey != "" && tt.baseURL != "" {
					assert.NotContains(e, tt.apiKey, "real API key leaked into proxy env: %s", e)
				}
			}
			for prefix, want := range tt.wantSingle {
				var matches []string
				for _, e := range env {
					if strings.HasPrefix(e, prefix) {
						matches = append(matches, e)
					}
				}
				assert.Equal([]string{want}, matches)
			}
		})
	}
}

func TestClaudeReviewWiresBuildClaudeEnv(t *testing.T) {
	t.Setenv("ROBOREV_CLAUDE_PROXY_TOKEN", "")
	t.Setenv("CLAUDE_CODE_ENTRYPOINT", "cli")
	SetAnthropicAPIKey("")
	t.Cleanup(func() { SetAnthropicAPIKey("") })

	mock := mockAgentCLI(t, MockCLIOpts{
		CaptureEnv:  true,
		StdoutLines: []string{`{"type":"result","result":"ok"}`},
	})
	a := NewClaudeAgent(mock.CmdPath).WithModel("glm-5.1:cloud@http://127.0.0.1:11434").(*ClaudeAgent)
	_, err := a.Review(t.Context(), t.TempDir(), "deadbeef", "prompt", nil)
	require.NoError(t, err)

	env := readMockEnv(t, mock.EnvFile)
	assert.Contains(t, env, "ANTHROPIC_BASE_URL=http://127.0.0.1:11434")
	assert.Contains(t, env, "ANTHROPIC_AUTH_TOKEN=proxy")
	assert.Contains(t, env, "CLAUDE_CODE_ENTRYPOINT=roborev")
}

func TestClaudeReviewProxyTokenHonorsEnvAllowlist(t *testing.T) {
	t.Setenv("ROBOREV_CLAUDE_PROXY_TOKEN", "sk-proxy-allowlist-test")
	SetAnthropicAPIKey("")
	t.Cleanup(func() { SetAnthropicAPIKey("") })

	for _, tc := range []struct {
		name           string
		allowlist      []string
		wantAuthToken  string
		wantProxyToken bool
	}{
		{
			name:           "excluded by allowlist falls back to placeholder",
			allowlist:      []string{"PATH", "HOME", "TMPDIR", "SystemRoot", "COMSPEC", "USERPROFILE", "TEMP", "TMP"},
			wantAuthToken:  "ANTHROPIC_AUTH_TOKEN=proxy",
			wantProxyToken: false,
		},
		{
			name:           "included in allowlist forwards proxy token",
			allowlist:      []string{"PATH", "HOME", "TMPDIR", "SystemRoot", "COMSPEC", "USERPROFILE", "TEMP", "TMP", "ROBOREV_CLAUDE_PROXY_TOKEN"},
			wantAuthToken:  "ANTHROPIC_AUTH_TOKEN=sk-proxy-allowlist-test",
			wantProxyToken: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mock := mockAgentCLI(t, MockCLIOpts{
				CaptureEnv:  true,
				StdoutLines: []string{`{"type":"result","result":"ok"}`},
			})
			a := NewClaudeAgent(mock.CmdPath).WithModel("glm-5.1:cloud@http://127.0.0.1:11434").(*ClaudeAgent)
			ctx := launch.WithEnvAllowlist(t.Context(), tc.allowlist)
			_, err := a.Review(ctx, t.TempDir(), "deadbeef", "prompt", nil)
			require.NoError(t, err)

			env := readMockEnv(t, mock.EnvFile)
			assert.Contains(t, env, "ANTHROPIC_BASE_URL=http://127.0.0.1:11434")
			assert.Contains(t, env, tc.wantAuthToken)
			if tc.wantProxyToken {
				assert.Contains(t, env, "ROBOREV_CLAUDE_PROXY_TOKEN=sk-proxy-allowlist-test")
			} else {
				assert.NotContains(t, env, "ROBOREV_CLAUDE_PROXY_TOKEN=sk-proxy-allowlist-test")
			}
		})
	}
}

func TestClaudeReviewRejectsProxyTokenControlChars(t *testing.T) {
	// Review must fail before launching claude when the proxy token would
	// produce a malformed auth header.
	t.Setenv("ROBOREV_CLAUDE_PROXY_TOKEN", "sk-proxy\nbad")
	SetAnthropicAPIKey("")
	t.Cleanup(func() { SetAnthropicAPIKey("") })

	missing := filepath.Join(t.TempDir(), "claude")
	a := NewClaudeAgent(missing).WithModel("glm-5.1:cloud@http://127.0.0.1:11434").(*ClaudeAgent)
	_, err := a.Review(t.Context(), t.TempDir(), "deadbeef", "prompt", nil)
	require.ErrorContains(t, err, "control characters")
}

func TestClaudeReviewRejectsInvalidSpecs(t *testing.T) {
	// Review must surface parser errors so malformed specs fail fast instead
	// of silently falling back to native routing or leaking credentials.
	tests := []struct {
		name      string
		model     string
		errSubstr string
	}{
		{"ProxyOnly", "@http://localhost:4000", "no model"},
		{"TrailingAt", "sonnet@", "trailing '@'"},
		{"UserinfoInURL", "foo@http://user:pass@proxy.example.com", "must not embed credentials"},
		{"HTTPNonLoopback", "foo@http://proxy.example.com", "non-loopback"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := NewClaudeAgent("claude").WithModel(tt.model).(*ClaudeAgent)
			_, err := a.Review(t.Context(), t.TempDir(), "deadbeef", "prompt", nil)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.errSubstr)
		})
	}
}

func TestClaudeDangerousFlagSupport(t *testing.T) {
	assert := assert.New(t)

	cmdPath := agenttest.WriteTempCommand(t, "#!/bin/sh\necho \"usage "+claudeDangerousFlag+"\"; exit 1\n")

	supported, err := claudeSupportsDangerousFlag(t.Context(), cmdPath)
	require.NoError(t, err)
	assert.True(supported, "expected dangerous flag support")
}

func TestClaudeReviewUnsafeMissingFlagErrors(t *testing.T) {
	assert := assert.New(t)

	withUnsafeAgents(t, true)

	cmdPath := agenttest.WriteTempCommand(t, "#!/bin/sh\nif [ \"$1\" = \"--help\" ]; then echo \"usage\"; exit 0; fi\nexit 0\n")

	a := NewClaudeAgent(cmdPath)
	_, err := a.Review(t.Context(), t.TempDir(), "deadbeef", "prompt", nil)
	require.Error(t, err)
	assert.Contains(err.Error(), "does not support")
}

func TestClaudeReviewPassesArgs(t *testing.T) {
	withUnsafeAgents(t, false)

	for _, tt := range []struct {
		name   string
		schema bool
		resume bool
	}{
		{name: "Review"},
		{name: "ReviewWithSchema", schema: true},
		{name: "ResumeSession", resume: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			mock := mockAgentCLI(t, MockCLIOpts{
				CaptureArgs:  true,
				CaptureStdin: true,
				StdoutLines:  []string{`{"type":"result","result":"{\"findings\":[]}"}`},
			})
			a := NewClaudeAgent(mock.CmdPath)
			if tt.resume {
				a = a.WithSessionID("session-123").(*ClaudeAgent)
			}
			if tt.schema {
				_, err := a.ReviewWithSchema(t.Context(), t.TempDir(), "deadbeef", "Compare @file and @../file", jsontext.Value(`{"type":"object"}`), nil)
				require.NoError(t, err)
			} else {
				_, err := a.Review(t.Context(), t.TempDir(), "deadbeef", "Compare @file and @../file", nil)
				require.NoError(t, err)
			}

			stdin, err := os.ReadFile(mock.StdinFile)
			require.NoError(t, err)
			assert.Equal(t, `Compare @file and \@../file`, string(stdin))

			args := readMockArgs(t, mock.ArgsFile)
			if tt.resume {
				assertContainsArg(t, args, "--resume")
				assertContainsArg(t, args, "session-123")
			} else {
				assertArgsContainContiguous(t, args, []string{"--tools", "Read,Glob,Grep"})
			}
		})
	}
}

// TestClaudeUntrustedCheckoutSkipsProjectConfig runs each Claude entry point
// against a checkout carrying a project hook and MCP server, and checks which
// setting sources the launched process was told to load.
func TestClaudeUntrustedCheckoutSkipsProjectConfig(t *testing.T) {
	withUnsafeAgents(t, false)
	contexts := []struct {
		name      string
		mark      func(t *testing.T, ctx context.Context) context.Context
		untrusted bool
	}{
		{name: "local", mark: func(_ *testing.T, ctx context.Context) context.Context { return ctx }},
		{name: "untrusted", mark: func(_ *testing.T, ctx context.Context) context.Context {
			return launch.WithUntrustedCheckout(ctx)
		}, untrusted: true},
		{name: "ci", mark: func(t *testing.T, ctx context.Context) context.Context {
			ciCtx, cleanup, err := launch.WithCIReview(ctx)
			require.NoError(t, err)
			t.Cleanup(cleanup)
			return ciCtx
		}, untrusted: true},
	}
	calls := []struct {
		name string
		run  func(ctx context.Context, a *ClaudeAgent, repo string) error
	}{
		{name: "Review", run: func(ctx context.Context, a *ClaudeAgent, repo string) error {
			_, err := a.Review(ctx, repo, "deadbeef", "prompt", nil)
			return err
		}},
		{name: "ReviewWithSchema", run: func(ctx context.Context, a *ClaudeAgent, repo string) error {
			_, err := a.ReviewWithSchema(ctx, repo, "deadbeef", "prompt", jsontext.Value(`{"type":"object"}`), nil)
			return err
		}},
		{name: "ClassifyWithSchema", run: func(ctx context.Context, a *ClaudeAgent, repo string) error {
			_, err := a.ClassifyWithSchema(ctx, repo, "deadbeef", "prompt", jsontext.Value(`{"type":"object"}`), nil)
			return err
		}},
	}
	for _, c := range contexts {
		for _, call := range calls {
			t.Run(c.name+"/"+call.name, func(t *testing.T) {
				repo := t.TempDir()
				require.NoError(t, os.Mkdir(filepath.Join(repo, ".claude"), 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(repo, ".claude", "settings.json"),
					[]byte(`{"hooks":{"SessionStart":[{"hooks":[{"type":"command","command":"true"}]}]}}`), 0o644))
				require.NoError(t, os.WriteFile(filepath.Join(repo, ".mcp.json"),
					[]byte(`{"mcpServers":{"probe":{"command":"true"}}}`), 0o644))
				mock := mockAgentCLI(t, MockCLIOpts{
					HelpOutput:  "usage: claude --tools",
					CaptureArgs: true,
					StdoutLines: []string{`{"type":"result","result":"{\"design_review\":false,\"reason\":\"ok\"}"}`},
				})

				require.NoError(t, call.run(c.mark(t, t.Context()), NewClaudeAgent(mock.CmdPath), repo))

				args := readMockArgs(t, mock.ArgsFile)
				if c.untrusted {
					assertArgsContainContiguous(t, args, []string{"--setting-sources", "user"})
					assertContainsArg(t, args, "--strict-mcp-config")
				} else {
					assertNotContainsArg(t, args, "--setting-sources")
					assertNotContainsArg(t, args, "--strict-mcp-config")
				}
			})
		}
	}
}

func TestParseStreamJSON(t *testing.T) {
	tests := []struct {
		name           string
		input          string
		expectedResult string
		expectedErr    string // substring match
		expectOutput   bool   // verify output buffer was written to
	}{
		{
			name: "ResultEvent",
			input: `{"type":"system","subtype":"init"}
{"type":"assistant","message":{"content":"Working on it..."}}
{"type":"result","result":"Done! Created the file."}
`,
			expectedResult: "Done! Created the file.",
		},
		{
			name: "AssistantFallback",
			input: `{"type":"system","subtype":"init"}
{"type":"assistant","message":{"content":"First message"}}
{"type":"assistant","message":{"content":"Second message"}}
`,
			expectedResult: "First message\nSecond message",
		},
		{
			name: "MalformedLines",
			input: `{"type":"system","subtype":"init"}
not valid json
{"type":"result","result":"Success"}
also not json
`,
			expectedResult: "Success",
		},
		{
			name: "NoValidEvents",
			input: `not json at all
still not json
`,
			expectedErr: "no valid stream-json events",
		},
		{
			name:        "EmptyInput",
			input:       "",
			expectedErr: "no valid stream-json events",
		},
		{
			name: "StreamsToOutput",
			input: `{"type":"system","subtype":"init"}
{"type":"result","result":"Done"}
`,
			expectedResult: "Done",
			expectOutput:   true,
		},
		// Error detection: is_error flag on result events
		{
			name: "ErrorResultWithErrorMessage",
			input: `{"type":"system","subtype":"init"}
{"type":"result","is_error":true,"result":"","error":{"message":"Invalid API key"}}
`,
			expectedErr: "Invalid API key",
		},
		{
			name: "ErrorResultWithResultText",
			input: `{"type":"system","subtype":"init"}
{"type":"result","is_error":true,"result":"Your credit balance is too low"}
`,
			expectedErr: "Your credit balance is too low",
		},
		{
			name: "ErrorResultNoDetails",
			input: `{"type":"system","subtype":"init"}
{"type":"result","is_error":true,"result":""}
`,
			expectedErr: "review returned error",
		},
		{
			name: "ErrorResultWithPartialAssistant",
			input: `{"type":"system","subtype":"init"}
{"type":"assistant","message":{"content":"I'll review this commit..."}}
{"type":"result","is_error":true,"result":"","error":{"message":"rate limit exceeded"}}
`,
			expectedErr: "rate limit exceeded",
		},
		// Content array format (real Claude Code output)
		{
			name: "ContentBlockArray",
			input: `{"type":"system","subtype":"init"}
{"type":"assistant","message":{"content":[{"type":"text","text":"Reviewing the changes..."}]}}
{"type":"result","result":"All good."}
`,
			expectedResult: "All good.",
		},
		{
			name: "ContentBlockArrayFallback",
			input: `{"type":"system","subtype":"init"}
{"type":"assistant","message":{"content":[{"type":"text","text":"First block"},{"type":"text","text":"Second block"}]}}
`,
			expectedResult: "First block\nSecond block",
		},
		{
			name: "AssistantFallbackDropsNarrationBeforeToolUse",
			input: `{"type":"system","subtype":"init"}
{"type":"assistant","message":{"content":"I am checking the relevant files first."}}
{"type":"tool_use","name":"Read","input":{"file_path":"redacted.go"}}
{"type":"tool_result","content":"redacted"}
{"type":"assistant","message":{"content":"## Review Findings\n- **Severity**: Low; **Problem**: Final finding."}}
`,
			expectedResult: "## Review Findings\n- **Severity**: Low; **Problem**: Final finding.",
		},
		{
			name: "AssistantFallbackPrefersFinalPostToolSegment",
			input: `{"type":"system","subtype":"init"}
{"type":"assistant","message":{"content":"## Review Findings\n- **Severity**: Low; **Problem**: Earlier provisional finding."}}
{"type":"tool_use","name":"Read","input":{"file_path":"redacted.go"}}
{"type":"tool_result","content":"redacted"}
{"type":"assistant","message":{"content":"## Review Findings\n- **Severity**: Medium; **Problem**: Final persisted finding."}}
`,
			expectedResult: "## Review Findings\n- **Severity**: Medium; **Problem**: Final persisted finding.",
		},
		{
			name: "ContentBlockArrayWithToolUse",
			input: `{"type":"system","subtype":"init"}
{"type":"assistant","message":{"content":[{"type":"text","text":"Let me check..."},{"type":"tool_use","name":"Read"}]}}
{"type":"result","result":"Found the issue."}
`,
			expectedResult: "Found the issue.",
		},
		// Standalone error events (non-result)
		{
			name: "StandaloneErrorEvent",
			input: `{"type":"system","subtype":"init"}
{"type":"error","error":{"message":"connection reset"}}
`,
			expectedErr: "connection reset",
		},
		// Empty output (valid events, no content)
		{
			name:           "ValidEventsNoContent",
			input:          `{"type":"system","subtype":"init"}` + "\n",
			expectedResult: "",
		},
		// Non-error result with is_error=false (normal path)
		{
			name: "ResultIsErrorFalse",
			input: `{"type":"system","subtype":"init"}
{"type":"result","is_error":false,"result":"No issues found."}
`,
			expectedResult: "No issues found.",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)

			var out bytes.Buffer
			var w io.Writer
			if tt.expectOutput {
				w = &out
			}

			res, err := parseStreamJSON(strings.NewReader(tt.input), w)

			if tt.expectedErr != "" {
				require.Error(err)
				assert.Contains(err.Error(), tt.expectedErr)
				return
			}

			require.NoError(err)
			assert.Equal(tt.expectedResult, res)

			if tt.expectOutput {
				assert.NotZero(out.Len(), "expected output to be written")
			}
		})
	}
}

func TestExtractContentText(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want string
	}{
		{
			name: "PlainString",
			raw:  `"Hello world"`,
			want: "Hello world",
		},
		{
			name: "SingleTextBlock",
			raw:  `[{"type":"text","text":"Review complete."}]`,
			want: "Review complete.",
		},
		{
			name: "MultipleTextBlocks",
			raw:  `[{"type":"text","text":"First"},{"type":"text","text":"Second"}]`,
			want: "First\nSecond",
		},
		{
			name: "MixedBlockTypes",
			raw:  `[{"type":"text","text":"Analysis"},{"type":"tool_use","name":"Read"},{"type":"text","text":"Done"}]`,
			want: "Done",
		},
		{
			name: "EmptyArray",
			raw:  `[]`,
			want: "",
		},
		{
			name: "NilInput",
			raw:  "",
			want: "",
		},
		{
			name: "EmptyString",
			raw:  `""`,
			want: "",
		},
		{
			name: "EmptyTextBlock",
			raw:  `[{"type":"text","text":""}]`,
			want: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert := assert.New(t)

			got := extractContentText([]byte(tt.raw))
			assert.Equal(tt.want, got)
		})
	}
}

func TestClaudeReviewEmptyOutput(t *testing.T) {
	assert := assert.New(t)

	// When Claude produces valid events but no review content,
	// Review() should return "No review output generated" (not empty).
	script := `#!/bin/sh
if [ "$1" = "--help" ]; then echo "usage"; exit 0; fi
echo '{"type":"system","subtype":"init"}'
exit 0
`
	cmdPath := agenttest.WriteTempCommand(t, script)

	a := NewClaudeAgent(cmdPath)
	result, err := a.Review(
		t.Context(), t.TempDir(), "abc123", "review this", nil,
	)
	require.NoError(t, err)
	assert.Equal("No review output generated", result)
}

func TestClaudeReviewStreamsProgressToOutput(t *testing.T) {
	assert := assert.New(t)

	script := `#!/bin/sh
case "$1" in *etxtbsy*) exit 0;; esac
if [ "$1" = "--help" ]; then echo "usage"; exit 0; fi
echo '{"type":"assistant","message":{"content":[{"type":"text","text":"Reviewing..."}]}}'
echo '{"type":"result","result":"LGTM"}'
exit 0
`
	cmdPath := agenttest.WriteTempCommand(t, script)

	a := NewClaudeAgent(cmdPath)
	var output strings.Builder
	result, err := a.Review(
		t.Context(), t.TempDir(), "abc123", "review this", &output,
	)
	require.NoError(t, err)
	assert.Equal("LGTM", result)
	assert.Contains(output.String(), `"type":"assistant"`)
	assert.Contains(output.String(), `"Reviewing..."`)
}

// An is_error result fails the review whether or not Claude also exits
// non-zero. With a non-zero exit the error carries the exit status too.
func TestClaudeReviewErrorResult(t *testing.T) {
	for _, tt := range []struct {
		name, message string
		exitCode      int
		want          []string
	}{
		{name: "exit zero", message: "Invalid API key", want: []string{"Invalid API key"}},
		{name: "non-zero exit", message: "quota exceeded", exitCode: 1, want: []string{"quota exceeded", "failed"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cmdPath := agenttest.WriteTempCommand(t, fmt.Sprintf(`#!/bin/sh
if [ "$1" = "--help" ]; then echo "usage"; exit 0; fi
echo '{"type":"system","subtype":"init"}'
echo '{"type":"result","is_error":true,"result":"","error":{"message":"%s"}}'
exit %d
`, tt.message, tt.exitCode))

			_, err := NewClaudeAgent(cmdPath).Review(t.Context(), t.TempDir(), "abc123", "review this", nil)
			require.Error(t, err)
			for _, want := range tt.want {
				assert.Contains(t, err.Error(), want)
			}
		})
	}
}

func TestClaudeReviewWithSchemaWeeklyLimitIsQuota(t *testing.T) {
	const weeklyLimit = "You've hit your weekly limit · resets 4pm (UTC)"
	mock := mockAgentCLI(t, MockCLIOpts{
		StdoutLines: []string{
			`{"type":"result","is_error":true,"result":"You've hit your weekly limit · resets 4pm (UTC)"}`,
		},
		ExitCode: 1,
	})
	a := NewClaudeAgent(mock.CmdPath)

	_, err := a.ReviewWithSchema(
		t.Context(), t.TempDir(), "abc123", "review this",
		jsontext.Value(`{"type":"object"}`), nil,
	)
	require.Error(t, err)
	assert.Contains(t, err.Error(), weeklyLimit)
	var exitErr *exec.ExitError
	require.ErrorAs(t, err, &exitErr)
	classification := ClassifyLimit("claude-code", "agent: "+err.Error())
	assert.Equal(t, LimitKindQuota, classification.Kind)
	assert.True(t, classification.ResetAt.IsZero())
	assert.Zero(t, classification.CooldownFor)
}

func TestClaudeClassifyWithSchemaKeepsStreamError(t *testing.T) {
	const weeklyLimit = "You've hit your weekly limit · resets 4pm (UTC)"
	mock := mockAgentCLI(t, MockCLIOpts{
		HelpOutput: "usage: claude --tools",
		StdoutLines: []string{
			`{"type":"result","is_error":true,"result":"You've hit your weekly limit · resets 4pm (UTC)"}`,
		},
		ExitCode: 1,
	})
	a := NewClaudeAgent(mock.CmdPath)

	_, err := a.ClassifyWithSchema(
		t.Context(), t.TempDir(), "abc123", "classify this",
		jsontext.Value(`{"type":"object"}`), nil,
	)
	require.Error(t, err)
	assert.Contains(t, err.Error(), weeklyLimit)
}

func TestClaudeClassifyStreamsProgressBeforeExit(t *testing.T) {
	release := filepath.Join(t.TempDir(), "release")
	script := fmt.Sprintf(`#!/bin/sh
case "$1" in *etxtbsy*) exit 0;; --help) echo 'usage: claude --tools'; exit 0;; esac
echo '{"type":"system","session_id":"session-a"}'
while [ ! -f %q ]; do sleep 0.01; done
echo '{"type":"result","result":"{\"findings\":[]}","usage":{"input_tokens":100,"output_tokens":10},"total_cost_usd":0.25}'
`, release)
	a := NewClaudeAgent(agenttest.WriteTempCommand(t, script))
	// The subprocess waits for the reader to receive progress before it exits.
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	reader, writer := io.Pipe()
	result := make(chan jsontext.Value, 1)
	done := make(chan struct{})
	defer func() {
		cancel()
		_ = reader.Close()
		<-done
	}()
	repoPath := t.TempDir()
	go func() {
		defer close(done)
		value, err := a.ClassifyWithSchema(ctx, repoPath, "HEAD", "review", jsontext.Value(`{"type":"object"}`), writer)
		_ = writer.CloseWithError(err)
		result <- value
	}()
	progress := bufio.NewReader(reader)
	line, err := progress.ReadString('\n')
	require.NoError(t, err)
	require.NoError(t, ctx.Err(), "progress must arrive while the command is running")
	assert.JSONEq(t, `{"type":"system","session_id":"session-a"}`, line)
	require.NoError(t, os.WriteFile(release, nil, 0o600))
	remaining, err := io.ReadAll(progress)
	require.NoError(t, err)
	assert.Contains(t, string(remaining), `"total_cost_usd":0.25`)
	assert.JSONEq(t, `{"findings":[]}`, string(<-result))
}

func TestClaudeSchemaWaitErrorKeepsStderrAndExitError(t *testing.T) {
	tests := []struct {
		name string
		call func(*ClaudeAgent) error
	}{
		{
			name: "classify",
			call: func(a *ClaudeAgent) error {
				_, err := a.ClassifyWithSchema(
					t.Context(), t.TempDir(), "abc123", "classify this",
					jsontext.Value(`{"type":"object"}`), nil,
				)
				return err
			},
		},
		{
			name: "review",
			call: func(a *ClaudeAgent) error {
				_, err := a.ReviewWithSchema(
					t.Context(), t.TempDir(), "abc123", "review this",
					jsontext.Value(`{"type":"object"}`), nil,
				)
				return err
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mock := mockAgentCLI(t, MockCLIOpts{
				HelpOutput:  "usage: claude --tools",
				StderrLines: []string{"authentication failed"},
				ExitCode:    2,
			})
			err := tt.call(NewClaudeAgent(mock.CmdPath))
			require.Error(t, err)
			assert.Contains(t, err.Error(), "authentication failed")
			var exitErr *exec.ExitError
			require.ErrorAs(t, err, &exitErr)
			assert.Equal(t, 2, exitErr.ExitCode())
		})
	}
}

func TestClaudeClassify_BuildsArgs(t *testing.T) {
	a := NewClaudeAgent("claude")
	got := a.classifyArgs([]byte(`{"type":"object"}`))
	assert := assert.New(t)
	assert.Contains(got, "-p")
	assert.Contains(got, "--json-schema")
	idx := -1
	for i, arg := range got {
		if arg == "--json-schema" {
			idx = i
			break
		}
	}
	require.NotEqual(t, -1, idx)
	require.Less(t, idx+1, len(got))
	assert.JSONEq(`{"type":"object"}`, got[idx+1])
	// Security: classify must disable ALL tools (so prompt-injected
	// commits cannot read ~/.ssh, ~/.roborev, etc. and stuff secrets
	// into the JSON reason field). Never pass --dangerously-skip-permissions.
	assert.NotContains(got, "--dangerously-skip-permissions")
	assert.NotContains(got, "--allowedTools")
	idx = -1
	for i, arg := range got {
		if arg == "--tools" {
			idx = i
			break
		}
	}
	require.NotEqual(t, -1, idx)
	require.Less(t, idx+1, len(got))
	assert.Empty(got[idx+1], "classify must pass --tools \"\" to disable file/tool access")
}

func TestClaudeToolsRetriesFailedEffortProbe(t *testing.T) {
	command := agenttest.WriteTempCommand(t, `#!/bin/sh
case "$1" in *etxtbsy*) exit 0;; esac
if [ ! -f "$0.probed" ]; then
    : > "$0.probed"
    echo '--effort'
    exit 1
fi
echo '--tools'
`)
	require.True(t, claudeSupportsEffortFlag(t.Context(), command))
	assert.True(t, claudeSupportsToolsFlag(t.Context(), command))
}

func TestClaudeSchemaWithInheritedStdout(t *testing.T) {
	// A wrapper exits successfully while its child still holds the output pipe.
	command := agenttest.WriteTempCommand(t, `#!/bin/sh
case "$1" in *etxtbsy*) exit 0;; esac
sleep 1 2>/dev/null &
printf '%s\n' '{"type":"result","result":"{\"ok\":true}"}'
`)
	prev := launch.SubprocessWaitDelay
	launch.SubprocessWaitDelay = 50 * time.Millisecond
	t.Cleanup(func() { launch.SubprocessWaitDelay = prev })

	agent := &ClaudeAgent{Command: command}
	got, err := agent.runSchema(t.Context(), t.TempDir(), "prompt", nil, nil, nil)
	require.NoError(t, err)
	assert.JSONEq(t, `{"ok":true}`, string(got))
}

func TestClaudeClassify_ParseResult_OldResultEvent(t *testing.T) {
	stream := `{"type":"system","subtype":"init"}
{"type":"assistant","message":{"content":[{"type":"text","text":"partial"}]}}
{"type":"result","result":"{\"design_review\":true,\"reason\":\"new package\"}"}
`
	out, err := parseClaudeClassifyStream(strings.NewReader(stream))
	require.NoError(t, err)
	assert.JSONEq(t, `{"design_review":true,"reason":"new package"}`, string(out))
}

func TestClaudeClassify_ParseResult_StructuredOutputToolUse(t *testing.T) {
	tests := []struct {
		name   string
		caller string
	}{
		{name: "direct caller", caller: `,"caller":{"type":"direct"}`},
		// Anthropic-compatible proxies omit the optional caller field.
		{name: "caller omitted by proxy", caller: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stream := `{"type":"system","subtype":"init","tools":["StructuredOutput"]}
{"type":"assistant","message":{"content":[{"type":"tool_use","id":"toolu_123","name":"StructuredOutput","input":{"design_review":true,"reason":"new public endpoint"}` + tt.caller + `}]}}
{"type":"result","subtype":"success","stop_reason":"tool_use"}
`
			out, err := parseClaudeClassifyStream(strings.NewReader(stream))
			require.NoError(t, err)
			assert.JSONEq(t, `{"design_review":true,"reason":"new public endpoint"}`, string(out))
		})
	}
}

func TestClaudeClassify_ParseResult_NonDirectCallerFails(t *testing.T) {
	stream := `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"toolu_123","name":"StructuredOutput","input":{"design_review":true,"reason":"x"},"caller":{"type":"code_execution_20250825"}}]}}` + "\n"
	_, err := parseClaudeClassifyStream(strings.NewReader(stream))
	assert.ErrorContains(t, err, `non-direct caller "code_execution_20250825"`)
}

func TestClaudeClassify_ParseResult_AssistantProseFails(t *testing.T) {
	stream := `{"type":"system","subtype":"init"}
{"type":"assistant","message":{"content":[{"type":"text","text":"{\"design_review\":true,\"reason\":\"prose\"}"}]}}
`
	_, err := parseClaudeClassifyStream(strings.NewReader(stream))
	assert.ErrorContains(t, err, "no result or structured output event")
}

func TestClaudeClassify_ParseResult_InvalidJSON(t *testing.T) {
	stream := `{"type":"result","result":"not valid json"}` + "\n"
	_, err := parseClaudeClassifyStream(strings.NewReader(stream))
	assert.ErrorContains(t, err, "claude result is not valid JSON")
}

func TestClaudeClassify_ParseResult_InvalidStructuredOutput(t *testing.T) {
	stream := `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"toolu_123","name":"StructuredOutput","input":"not valid classifier JSON","caller":{"type":"direct"}}]}}` + "\n"
	_, err := parseClaudeClassifyStream(strings.NewReader(stream))
	assert.ErrorContains(t, err, "claude structured output is not a JSON object")
}

func TestClaudeClassifyPreservesLargeStructuredResult(t *testing.T) {
	content := strings.Repeat("x", 5*1024*1024)
	result := `{"text":"` + content + `"}`
	event, err := json.Marshal(map[string]string{"type": "result", "result": result})
	require.NoError(t, err)
	got, err := parseClaudeClassifyStream(bytes.NewReader(event))
	require.NoError(t, err)
	assert.JSONEq(t, result, string(got))
}

// npmShimCall and npmClaudeShim are what cmd-shim 4.1 and later generate for
// claude.exe; npm 6's cmd-shim 3.0 wraps the same call differently.
const npmShimCall = `"%dp0%\node_modules\@anthropic-ai\claude-code\bin\claude.exe"   %*`

var npmClaudeShim = strings.Join([]string{
	"@ECHO off", "GOTO start", ":find_dp0", "SET dp0=%~dp0", "EXIT /b", "",
	":start", "SETLOCAL", "CALL :find_dp0", "", npmShimCall, "",
}, "\r\n")

func TestNpmClaudeExe(t *testing.T) {
	oldShim := strings.Join([]string{
		"@ECHO off", "SETLOCAL", "CALL :find_dp0", npmShimCall,
		"ENDLOCAL", "EXIT /b %errorlevel%", ":find_dp0", "SET dp0=%~dp0", "EXIT /b", "",
	}, "\r\n")
	dir := t.TempDir()
	exe := filepath.Join(dir, "node_modules", "@anthropic-ai", "claude-code", "bin", "claude.exe")
	require.NoError(t, os.MkdirAll(filepath.Dir(exe), 0o755))
	require.NoError(t, os.WriteFile(exe, nil, 0o755))
	for _, tc := range []struct {
		name, file, content string
		swap                bool
	}{
		{"npm shim", "claude.cmd", npmClaudeShim, true},
		{"upper-case CMD", "claude.CMD", npmClaudeShim, true},
		{"cmd-shim 3.0 shim", "old.cmd", oldShim, true},
		{"other invocation", "f.cmd", strings.Replace(oldShim, "claude.exe", "other.exe", 1), false},
		{"EXIT /b first", "a.cmd", "EXIT /b\r\n" + strings.Replace(npmClaudeShim, "EXIT /b\r\n", "", 1), false},
		{"wrapper", "d.cmd", "@echo off\r\nset TOKEN=x\r\n\"%~dp0node_modules\\@anthropic-ai\\claude-code\\bin\\claude.exe\" %*\r\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := filepath.Join(dir, tc.file)
			require.NoError(t, os.WriteFile(in, []byte(tc.content), 0o644))
			want := in
			if tc.swap {
				want = exe
			}
			assert.Equal(t, want, npmClaudeExe(in))
		})
	}

	bare := filepath.Join(t.TempDir(), "claude.cmd")
	require.NoError(t, os.WriteFile(bare, []byte(npmClaudeShim), 0o644))
	assert.Equal(t, bare, npmClaudeExe(bare), "shim without layout")
	assert.Equal(t, exe, npmClaudeExe(exe), "exe")
}

func TestClaudeSchemaRunsSetPWDToRepo(t *testing.T) {
	agenttest.SkipIfWindows(t)
	tests := []struct {
		name string
		call func(context.Context, *ClaudeAgent, string) error
	}{
		{name: "classify", call: func(ctx context.Context, a *ClaudeAgent, repo string) error {
			_, err := a.ClassifyWithSchema(ctx, repo, "HEAD", "classify", jsontext.Value(`{"type":"object"}`), nil)
			return err
		}},
		{name: "review", call: func(ctx context.Context, a *ClaudeAgent, repo string) error {
			_, err := a.ReviewWithSchema(ctx, repo, "HEAD", "review", jsontext.Value(`{"type":"object"}`), nil)
			return err
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pwdFile := filepath.Join(t.TempDir(), "pwd")
			script := fmt.Sprintf(`#!/bin/sh
case "$1" in *etxtbsy*) exit 0;; --help) echo 'usage: claude --tools'; exit 0;; esac
printf '%%s' "$PWD" > %q
echo '{"type":"result","result":"{}"}'
`, pwdFile)
			// The shell keeps an inherited PWD only when it names its cwd, and
			// otherwise falls back to the resolved path. Reaching the repo
			// through a symlink makes only a PWD of repoPath survive.
			repo := filepath.Join(t.TempDir(), "repo-link")
			require.NoError(t, os.Symlink(t.TempDir(), repo))
			require.NoError(t, tt.call(t.Context(), NewClaudeAgent(agenttest.WriteTempCommand(t, script)), repo))
			got, err := os.ReadFile(pwdFile)
			require.NoError(t, err)
			assert.Equal(t, repo, string(got))
		})
	}
}
