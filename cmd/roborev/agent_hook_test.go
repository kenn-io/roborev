package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	kitagenthook "go.kenn.io/kit/agenthook"

	roborevagent "go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/agenthook"
	"go.kenn.io/roborev/internal/daemon"
	"go.kenn.io/roborev/internal/skills"
)

func TestAgentHookInstallSupportsExplicitQwenProfile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	cmd := agentHookCmd()
	cmd.SetOut(io.Discard)
	cmd.SetArgs([]string{
		"install", "--agent", "qwen", "--config", path,
		"--command", "roborev agent-hook run --agent qwen",
	})

	require.NoError(t, cmd.Execute())
	body, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Contains(t, string(body), "agent-hook run --agent qwen")
	assert.Contains(t, string(body), "--source=roborev-agent-hook")
}

func TestAgentHookInstallForeignOwnership(t *testing.T) {
	assert := assert.New(t)
	dir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", dir)
	fakeAgent(t, "claude")
	path := filepath.Join(dir, "settings.json")
	content := `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"custom --source=roborev-agent-hook","_managedBy":"skillshare:private-id"},{"type":"command","command":"keep-me"}]}]}}`
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	install := func(flags ...string) error {
		cmd := agentHookCmd()
		cmd.SetOut(io.Discard)
		cmd.SetErr(io.Discard)
		cmd.SetArgs(append([]string{"install", "--agent", "claude", "--config", path, "--command", "roborev agent-hook run --agent claude"}, flags...))
		return cmd.Execute()
	}
	for _, flags := range [][]string{nil, {"--dry-run"}} {
		err := install(flags...)
		require.ErrorIs(t, err, kitagenthook.ErrForeignHook)
		require.ErrorContains(t, err, "skillshare")
		require.ErrorContains(t, err, "Stop")
		require.ErrorContains(t, err, "--replace")
		assert.NotContains(err.Error(), "private-id")
	}
	row, _ := agentReadiness(t.Context(), "claude", true)
	assert.Equal("foreign", string(row.State))
	assert.Contains(row.Reason, "skillshare")
	require.NoError(t, install("--replace", "--dry-run"))
	assert.Equal(content, readFile(t, path))
	assert.NoDirExists(filepath.Join(dir, "skills"))

	require.NoError(t, install("--replace"))
	assert.Contains(readFile(t, path), "keep-me")
	assert.NotContains(readFile(t, path), "skillshare")
	owned, err := agenthook.Installed(kitagenthook.AgentClaude, path)
	require.NoError(t, err)
	assert.True(owned)
	require.NoError(t, install())
}

func TestAgentHookInstallReplaceRequiresExplicitKitProfile(t *testing.T) {
	for _, profile := range []string{"", "all", "grok", "zcode", "pi"} {
		err := agenthook.RunInstall(agenthook.InstallOptions{Agent: profile, ReplaceForeign: true}, io.Discard)
		require.ErrorContains(t, err, "--replace requires one explicit Kit agent profile")
	}
}

func TestAgentHookInstallBareBinary(t *testing.T) {
	for _, tc := range []struct {
		name    string
		binary  string
		missing bool
		mcp     bool
	}{
		{name: "preserves bare roborev", binary: "roborev", mcp: true},
		{name: "rejects missing roborev", binary: "roborev", missing: true},
		{name: "resolves other bare binary", binary: "roborev-dev"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if !tc.missing {
				dir = writeFakeAgentBinary(t, tc.binary)
			}
			t.Setenv("PATH", dir)
			var binaryPath string
			if tc.binary != "roborev" {
				var err error
				binaryPath, err = exec.LookPath(tc.binary)
				require.NoError(t, err)
			}
			path := filepath.Join(t.TempDir(), "settings.json")
			cmd := agentHookCmd()
			cmd.SetOut(io.Discard)
			cmd.SetErr(io.Discard)
			args := []string{
				"install", "--agent", "qwen", "--config", path,
				"--binary", tc.binary,
			}
			if tc.mcp {
				args = append(args, "--mcp")
			}
			cmd.SetArgs(args)

			if tc.missing {
				require.ErrorContains(t, cmd.Execute(), "find roborev on PATH")
				return
			}
			require.NoError(t, cmd.Execute())
			body, err := os.ReadFile(path)
			require.NoError(t, err)
			if tc.binary != "roborev" {
				expectedPath, err := json.Marshal(binaryPath)
				require.NoError(t, err)
				assert.Contains(t, string(body), string(expectedPath[1:len(expectedPath)-1]))
				return
			}
			var config struct {
				MCPServers map[string]struct {
					Command string `json:"command"`
				} `json:"mcpServers"`
			}
			require.NoError(t, json.Unmarshal(body, &config))
			assert := assert.New(t)
			assert.Contains(string(body), `"roborev agent-hook run --agent qwen`)
			assert.Equal("roborev", config.MCPServers["roborev"].Command)
			assert.NotContains(string(body), dir)
		})
	}
}

func TestPostAgentHookPreservesRegularDaemonEndpointInOwnerCloseout(t *testing.T) {
	fixSessionID := uuid.MustParse("00000000-0000-4000-8000-000000000001")
	var gotPath string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		_ = json.NewEncoder(w).Encode(agenthook.Response{
			SessionID:    "session-1",
			Triggered:    true,
			TriggeredBy:  "fix_session",
			FixSessionID: new(fixSessionID),
			Reason:       "Finish the fix.",
		})
	}))
	t.Cleanup(server.Close)
	serverAddr := strings.TrimPrefix(server.URL, "http://")

	response, err := postAgentHook(
		t.Context(), serverAddr,
		agenthook.Request{Event: agenthook.Input{SessionID: "session-1"}},
	)

	require.NoError(t, err)
	assert.Equal(t, "/api/agent-hook/event", gotPath)
	assert.Equal(t, "session-1", response.SessionID)
	assert.True(t, response.Triggered)
	executable, err := os.Executable()
	require.NoError(t, err)
	commands, err := kitagenthook.BuildCommand(
		executable, "agent-hook", "fix-done", "--roborev-server", serverAddr, fixSessionID.String(),
	)
	require.NoError(t, err)
	assert.Equal(t,
		"Finish the fix.\n\nAfter completing this Agent Hook fix, run `"+commands.Native+"`.",
		response.Reason,
	)
}

func TestRunAgentHookFixDoneRejectsMalformedUUIDBeforeDaemonStart(t *testing.T) {
	originalEnsure := agentHookEnsureDaemon
	ensureCalled := false
	agentHookEnsureDaemon = func() error {
		ensureCalled = true
		return nil
	}
	t.Cleanup(func() { agentHookEnsureDaemon = originalEnsure })

	err := runAgentHookFixDone(t.Context(), "not-a-uuid", "", io.Discard)

	require.ErrorContains(t, err, "parse fix session ID")
	assert.False(t, ensureCalled)
}

func TestRunAgentHookUsesConfiguredRegularDaemonEndpoint(t *testing.T) {
	resetCLIUse(t)
	fixSessionID := uuid.MustParse("00000000-0000-4000-8000-000000000001")
	md, rec := newCLIUseDaemon(t, MockRefineHooks{OnUnhandled: func(w http.ResponseWriter, r *http.Request, _ *mockRefineState) bool {
		if r.URL.Path != "/api/agent-hook/event" {
			return false
		}
		_ = json.NewEncoder(w).Encode(agenthook.Response{
			SessionID: "session-1", Triggered: true, FixSessionID: new(fixSessionID),
			Reason: "Resolve reviews.",
		})
		return true
	}}, nil)
	address := strings.TrimPrefix(md.Server.URL, "http://")
	var stdout bytes.Buffer
	root := newRootCmd()
	root.SetArgs([]string{"agent-hook", "run", "--agent", "claude", "--source=roborev-agent-hook", "--roborev-server", address})
	root.SetIn(strings.NewReader(`{"session_id":"session-1","hook_event_name":"Stop"}`))
	root.SetOut(&stdout)
	root.SetErr(io.Discard)
	err := root.Execute()

	require.NoError(t, err)
	// Activity reporting crosses the mock daemon socket.
	require.Eventually(t, func() bool { return len(rec.telemetryPosts()) == 1 }, 5*time.Second, 10*time.Millisecond)
	assert.Equal(t, []string{"POST /api/agent-hook/event"}, rec.businessPaths())
	executable, err := os.Executable()
	require.NoError(t, err)
	commands, err := kitagenthook.BuildCommand(
		executable, "agent-hook", "fix-done", "--roborev-server", address,
		fixSessionID.String(),
	)
	require.NoError(t, err)
	var output struct {
		Reason string `json:"reason"`
	}
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &output))
	assert.Contains(t, output.Reason, commands.Native)
}

func TestAgentHookFixDoneUsesConfiguredRegularDaemonEndpoint(t *testing.T) {
	fixSessionID := uuid.MustParse("00000000-0000-4000-8000-000000000001")
	var gotPath string
	var gotRequest daemon.AgentHookFixDoneRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&gotRequest))
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
	}))
	t.Cleanup(server.Close)
	serverAddr := strings.TrimPrefix(server.URL, "http://")
	originalEnsure := agentHookEnsureDaemon
	ensureCalled := false
	agentHookEnsureDaemon = func() error {
		ensureCalled = true
		return nil
	}
	t.Cleanup(func() { agentHookEnsureDaemon = originalEnsure })
	cmd := agentHookCmd()
	var stdout bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetArgs([]string{
		"fix-done", "--roborev-server", serverAddr, fixSessionID.String(),
	})

	err := cmd.Execute()

	require.NoError(t, err)
	assert.Equal(t, "/api/agent-hook/fix-done", gotPath)
	assert.Equal(t, fixSessionID, gotRequest.FixSessionID)
	assert.False(t, ensureCalled)
	assert.Equal(t, "Completed Agent Hook fix session "+fixSessionID.String()+".\n", stdout.String())
}

func TestManualAgentHookCommandsEnsureDaemon(t *testing.T) {
	origEnsureDaemon := agentHookEnsureDaemon
	ensureErr := errors.New("start daemon")
	agentHookEnsureDaemon = func() error { return ensureErr }
	t.Cleanup(func() { agentHookEnsureDaemon = origEnsureDaemon })

	tests := []struct {
		name string
		run  func() error
	}{
		{name: "status", run: func() error { return runAgentHookStatus(io.Discard) }},
		{name: "reset", run: func() error {
			return runAgentHookReset(agenthook.ResetOptions{All: true}, "", io.Discard)
		}},
		{name: "fix done", run: func() error {
			return runAgentHookFixDone(
				t.Context(), "00000000-0000-4000-8000-000000000001", "", io.Discard,
			)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.ErrorIs(t, tt.run(), ensureErr)
		})
	}
}

func TestAgentHookInstallRejectsMultiProfileConfigOverride(t *testing.T) {
	cmd := agentHookCmd()
	cmd.SetArgs([]string{"install", "--agent", "all", "--config", "hooks.json"})

	err := cmd.Execute()

	require.Error(t, err)
	assert.ErrorContains(t, err, "--config requires one explicit agent")
}

func TestAgentHookInstallRejectsBinaryWithCommand(t *testing.T) {
	cmd := agentHookCmd()
	cmd.SetArgs([]string{
		"install", "--agent", "qwen", "--binary", "/opt/roborev",
		"--command", "roborev agent-hook run --agent qwen",
	})

	err := cmd.Execute()

	require.Error(t, err)
	assert.ErrorContains(t, err, "--binary and --command cannot be used together")
}

func TestAgentHookRunRequiresProfile(t *testing.T) {
	cmd := agentHookCmd()
	cmd.SetArgs([]string{"run", "--source=roborev-agent-hook"})

	err := cmd.Execute()

	require.Error(t, err)
	assert.ErrorContains(t, err, "--agent is required")
}

func TestAgentHookRunRejectsOutdatedRegistration(t *testing.T) {
	cmd := agentHookCmd()
	cmd.SetArgs([]string{"run", "--agent", "grok"})

	err := cmd.Execute()

	require.EqualError(
		t,
		err,
		"agent hook registration is outdated; remove this hook from your agent config, then run 'roborev agent-hook install'",
	)
}

func TestGrokAgentHookAppendsFixGuidelines(t *testing.T) {
	oldPost := postAgentHook
	postAgentHook = func(context.Context, string, agenthook.Request) (agenthook.Response, error) {
		return agenthook.Response{Triggered: true, Reason: "resolve reviews"}, nil
	}
	t.Cleanup(func() { postAgentHook = oldPost })

	var stdout bytes.Buffer
	opts := agenthook.DefaultOptions()
	opts.FixGuidelines = "Verify before editing."
	err := runLocalAgentHook(
		agenthook.AgentGrok,
		opts,
		strings.NewReader(`{"session_id":"s1","hook_event_name":"Stop"}`),
		&stdout,
		io.Discard,
	)
	require.NoError(t, err)

	var output map[string]any
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &output))
	reason, ok := output["reason"].(string)
	require.True(t, ok)
	assert.Contains(t, reason, "Verify before editing.")
}

func TestOwnerStopOutputSkipsGuidelinesAndSkillWarnings(t *testing.T) {
	t.Setenv("CODEX_HOME", t.TempDir())
	fixSessionID := uuid.MustParse("00000000-0000-4000-8000-000000000001")
	command := "roborev agent-hook fix-done " + fixSessionID.String()
	originalPost := postAgentHook
	postAgentHook = func(context.Context, string, agenthook.Request) (agenthook.Response, error) {
		return agenthook.Response{
			Triggered: true, TriggeredBy: "fix_session",
			Reason:       "Finish the current Agent Hook fix, then run `" + command + "`.",
			FixSessionID: new(fixSessionID),
		}, nil
	}
	t.Cleanup(func() { postAgentHook = originalPost })
	opts := agenthook.DefaultOptions()
	opts.FixGuidelines = "Verify before editing."

	var stdout bytes.Buffer
	err := runAgentHook(
		kitagenthook.AgentCodex, opts,
		strings.NewReader(`{"session_id":"s1","hook_event_name":"Stop"}`),
		&stdout, io.Discard,
	)

	require.NoError(t, err)
	assert.Equal(t, 1, strings.Count(stdout.String(), command))
	assert.NotContains(t, stdout.String(), "Verify before editing.")
	assert.NotContains(t, stdout.String(), "Warning:")
}

func TestRunAgentHookFailsOpenWhenDaemonUnavailable(t *testing.T) {
	oldPost := postAgentHook
	postAgentHook = func(context.Context, string, agenthook.Request) (agenthook.Response, error) {
		return agenthook.Response{}, errors.New("daemon unavailable")
	}
	t.Cleanup(func() { postAgentHook = oldPost })

	var stdout, stderr bytes.Buffer
	err := runAgentHook(
		kitagenthook.AgentClaude,
		agenthook.DefaultOptions(),
		strings.NewReader(`{"session_id":"session-1","hook_event_name":"Stop"}`),
		&stdout,
		&stderr,
	)

	require.NoError(t, err)
	assert.JSONEq(t, `{}`, stdout.String())
	assert.Contains(t, stderr.String(), "daemon unavailable")
}

func TestLocalAgentHookReportsDaemonFailure(t *testing.T) {
	oldPost := postAgentHook
	postAgentHook = func(context.Context, string, agenthook.Request) (agenthook.Response, error) {
		return agenthook.Response{}, errors.New("daemon unavailable")
	}
	t.Cleanup(func() { postAgentHook = oldPost })

	var stdout, stderr bytes.Buffer
	err := runLocalAgentHook(
		kitagenthook.AgentPi,
		agenthook.DefaultOptions(),
		strings.NewReader(`{"session_id":"session-1","hook_event_name":"Stop"}`),
		&stdout,
		&stderr,
	)

	require.NoError(t, err)
	assert.JSONEq(t, `{}`, stdout.String())
	assert.Contains(t, stderr.String(), "roborev Pi hook error:")
	assert.Contains(t, stderr.String(), "daemon unavailable")
}

func TestRunAgentHookStaysQuietInsideRoborevAgents(t *testing.T) {
	t.Setenv(roborevagent.HookSuppressEnv, "1")
	oldPost := postAgentHook
	posted := false
	postAgentHook = func(context.Context, string, agenthook.Request) (agenthook.Response, error) {
		posted = true
		return agenthook.Response{Triggered: true, Reason: "resolve reviews"}, nil
	}
	t.Cleanup(func() { postAgentHook = oldPost })

	tests := []struct {
		name string
		run  func(stdin io.Reader, stdout io.Writer) error
	}{
		{"kit profile", func(stdin io.Reader, stdout io.Writer) error {
			return runAgentHook(kitagenthook.AgentClaude, agenthook.DefaultOptions(), stdin, stdout, io.Discard)
		}},
		{"local profile", func(stdin io.Reader, stdout io.Writer) error {
			return runLocalAgentHook(agenthook.AgentGrok, agenthook.DefaultOptions(), stdin, stdout, io.Discard)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var stdout bytes.Buffer
			err := tt.run(strings.NewReader(`{"session_id":"s1","hook_event_name":"Stop"}`), &stdout)

			require.NoError(t, err)
			assert.JSONEq(t, `{}`, stdout.String())
			assert.False(t, posted, "a roborev-launched agent's session must not reach the daemon")
		})
	}
}

func TestRunAgentHookEncodesKitStopResponse(t *testing.T) {
	t.Setenv("QWEN_HOME", t.TempDir())
	oldPost := postAgentHook
	postAgentHook = func(context.Context, string, agenthook.Request) (agenthook.Response, error) {
		return agenthook.Response{Triggered: true, Reason: "resolve reviews"}, nil
	}
	t.Cleanup(func() { postAgentHook = oldPost })

	var stdout bytes.Buffer
	err := runAgentHook(
		kitagenthook.AgentQwen,
		agenthook.DefaultOptions(),
		strings.NewReader(`{"session_id":"s1","hook_event_name":"Stop"}`),
		&stdout,
		io.Discard,
	)

	require.NoError(t, err)
	var output map[string]any
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &output))
	assert.Equal(t, "block", output["decision"])
	assert.Contains(t, output["reason"], "resolve reviews")
	assert.Contains(t, output["reason"], "roborev-fix skill is missing")
}

func TestRunAgentHookReportsCodexFixSkillStateInTriggeredReminder(t *testing.T) {
	for _, tc := range []struct {
		name        string
		install     func(*testing.T, string)
		wantWarning string
	}{
		{name: "missing", wantWarning: "roborev-fix skill is missing"},
		{
			name: "outdated",
			install: func(t *testing.T, skillsDir string) {
				skillDir := filepath.Join(skillsDir, "roborev-fix")
				require.NoError(t, os.MkdirAll(skillDir, 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("stale skill"), 0o644))
			},
			wantWarning: "installed roborev-fix skill is outdated",
		},
		{
			name: "current",
			install: func(t *testing.T, skillsDir string) {
				_, err := skills.InstallToPath(skills.AgentCodex, skillsDir, nil)
				require.NoError(t, err)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			codexHome := t.TempDir()
			t.Setenv("CODEX_HOME", codexHome)
			skillsDir := filepath.Join(codexHome, "skills")
			if tc.install != nil {
				tc.install(t, skillsDir)
			}

			oldPost := postAgentHook
			postAgentHook = func(context.Context, string, agenthook.Request) (agenthook.Response, error) {
				return agenthook.Response{
					Triggered: true,
					Reason:    "Invoke $roborev-fix for review jobs 17 and 23.",
				}, nil
			}
			t.Cleanup(func() { postAgentHook = oldPost })

			var stdout bytes.Buffer
			err := runAgentHook(
				kitagenthook.AgentCodex,
				agenthook.DefaultOptions(),
				strings.NewReader(`{"session_id":"s1","hook_event_name":"Stop"}`),
				&stdout,
				io.Discard,
			)
			require.NoError(t, err)

			var output map[string]any
			require.NoError(t, json.Unmarshal(stdout.Bytes(), &output))
			reason, ok := output["reason"].(string)
			require.True(t, ok)
			assert.Contains(t, reason, "Invoke $roborev-fix for review jobs 17 and 23.")
			if tc.wantWarning == "" {
				assert.NotContains(t, reason, agentHookSkillInstallCommand)
				return
			}
			assert.Contains(t, reason, tc.wantWarning)
			assert.Contains(t, reason, agentHookSkillInstallCommand)
			if tc.name == "outdated" {
				assert.NotContains(t, reason, "roborev skills install --replace")
				assert.Contains(t, reason, "review the kept skills")
			}
		})
	}
}

func TestRunAgentHookReportsOmpFixSkillStateInTriggeredReminder(t *testing.T) {
	for _, tc := range []struct {
		name        string
		install     func(*testing.T, string)
		wantWarning string
	}{
		{name: "missing", wantWarning: "roborev-fix skill is missing"},
		{
			name: "outdated",
			install: func(t *testing.T, skillsDir string) {
				skillDir := filepath.Join(skillsDir, "roborev-fix")
				require.NoError(t, os.MkdirAll(skillDir, 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("stale skill"), 0o644))
			},
			wantWarning: "installed roborev-fix skill is outdated",
		},
		{
			name: "current",
			install: func(t *testing.T, skillsDir string) {
				_, err := skills.InstallToPath(skills.AgentOmp, skillsDir, nil)
				require.NoError(t, err)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ompDir := t.TempDir()
			t.Setenv("PI_CODING_AGENT_DIR", ompDir)
			// A directory set only by PI_CODING_AGENT_DIR is detected only
			// with omp on PATH.
			stubBin := t.TempDir()
			stubName := "omp"
			if runtime.GOOS == "windows" {
				stubName += ".bat"
			}
			require.NoError(t, os.WriteFile(filepath.Join(stubBin, stubName), []byte("exit 0\n"), 0o755))
			t.Setenv("PATH", stubBin+string(os.PathListSeparator)+os.Getenv("PATH"))
			skillsDir := filepath.Join(ompDir, "skills")
			if tc.install != nil {
				tc.install(t, skillsDir)
			}

			oldPost := postAgentHook
			postAgentHook = func(context.Context, string, agenthook.Request) (agenthook.Response, error) {
				return agenthook.Response{
					Triggered: true,
					Reason:    "Invoke /skill:roborev-fix for review jobs 17 and 23.",
				}, nil
			}
			t.Cleanup(func() { postAgentHook = oldPost })

			var stdout bytes.Buffer
			err := runAgentHook(
				kitagenthook.AgentOmp,
				agenthook.DefaultOptions(),
				strings.NewReader(`{"session_id":"s1","hook_event_name":"Stop"}`),
				&stdout,
				io.Discard,
			)
			require.NoError(t, err)

			var output map[string]any
			require.NoError(t, json.Unmarshal(stdout.Bytes(), &output))
			reason, ok := output["reason"].(string)
			require.True(t, ok)
			assert.Contains(t, reason, "Invoke /skill:roborev-fix for review jobs 17 and 23.")
			if tc.wantWarning == "" {
				assert.NotContains(t, reason, agentHookSkillInstallCommand)
				return
			}
			assert.Contains(t, reason, tc.wantWarning)
			assert.Contains(t, reason, agentHookSkillInstallCommand)
		})
	}
}

func TestRunAgentHookSkipsSkillWarningWhenAgentDirectoryUnresolved(t *testing.T) {
	t.Setenv("OMP_PROFILE", "Work")
	assert.Equal(t, "instruction", prependAgentHookFixSkillWarning(kitagenthook.AgentOmp, false, "instruction"))
}

// If kit-backed profiles omit policy composition, most supported hooks keep
// applying review findings without the user's evaluation policy.
func TestRunAgentHookAppendsFixGuidelinesToKitOutput(t *testing.T) {
	oldPost := postAgentHook
	postAgentHook = func(context.Context, string, agenthook.Request) (agenthook.Response, error) {
		return agenthook.Response{Triggered: true, Reason: "resolve reviews"}, nil
	}
	t.Cleanup(func() { postAgentHook = oldPost })

	for _, profile := range []kitagenthook.Agent{kitagenthook.AgentQwen, kitagenthook.AgentDroid} {
		t.Run(string(profile), func(t *testing.T) {
			var stdout bytes.Buffer
			opts := agenthook.DefaultOptions()
			opts.FixGuidelines = "Verify before editing."
			err := runAgentHook(
				profile,
				opts,
				strings.NewReader(`{"session_id":"s1","hook_event_name":"Stop"}`),
				&stdout,
				io.Discard,
			)
			require.NoError(t, err)

			var output map[string]any
			require.NoError(t, json.Unmarshal(stdout.Bytes(), &output))
			reason, ok := output["reason"].(string)
			require.True(t, ok)
			assert.True(t, strings.HasSuffix(strings.TrimSpace(reason), "Verify before editing."))
		})
	}
}

// If the PostToolUse path is missed, commit-triggered reminders use a different
// policy contract from Stop-triggered reminders.
func TestRunAgentHookAppendsFixGuidelinesToPostToolUse(t *testing.T) {
	for event, payload := range map[string]string{
		"success": `{"session_id":"s1","hook_event_name":"PostToolUse","tool_name":"Bash","tool_input":{},"tool_response":{}}`,
		"failure": `{"session_id":"s1","hook_event_name":"PostToolUseFailure","tool_name":"Bash","tool_input":{},"error":"push failed"}`,
	} {
		t.Run(event, func(t *testing.T) {
			oldPost := postAgentHook
			postAgentHook = func(context.Context, string, agenthook.Request) (agenthook.Response, error) {
				return agenthook.Response{Triggered: true, Reason: "resolve reviews"}, nil
			}
			t.Cleanup(func() { postAgentHook = oldPost })

			var stdout bytes.Buffer
			opts := agenthook.DefaultOptions()
			opts.FixGuidelines = "Verify before editing."
			err := runAgentHook(
				kitagenthook.AgentClaude,
				opts,
				strings.NewReader(payload),
				&stdout,
				io.Discard,
			)
			require.NoError(t, err)

			var output struct {
				HookSpecificOutput struct {
					AdditionalContext string `json:"additionalContext"`
				} `json:"hookSpecificOutput"`
			}
			require.NoError(t, json.Unmarshal(stdout.Bytes(), &output))
			assert.True(t, strings.HasSuffix(strings.TrimSpace(output.HookSpecificOutput.AdditionalContext), "Verify before editing."))
		})
	}
}

func TestRunAgentHookCursorSuppressesUnsupportedControlOutput(t *testing.T) {
	oldPost := postAgentHook
	var got agenthook.Request
	postAgentHook = func(_ context.Context, _ string, req agenthook.Request) (agenthook.Response, error) {
		got = req
		return agenthook.Response{Triggered: true, Reason: "must not be encoded"}, nil
	}
	t.Cleanup(func() { postAgentHook = oldPost })

	var stdout bytes.Buffer
	err := runAgentHook(
		kitagenthook.AgentCursor,
		agenthook.DefaultOptions(),
		strings.NewReader(`{"session_id":"s1","hook_event_name":"stop"}`),
		&stdout,
		io.Discard,
	)

	require.NoError(t, err)
	assert.JSONEq(t, `{}`, stdout.String())
	assert.Equal(t, agenthook.DefaultTurnThreshold, got.Threshold)
	assert.Equal(t, agenthook.DefaultCommitThreshold, got.CommitThreshold)
	assert.Equal(t, agenthook.DefaultFailedReviewThreshold, got.FailedReviewThreshold)
	assert.Equal(t, kitagenthook.AgentCursor, got.Agent)
}

func TestRunAgentHookHermesDefersPostToolReminder(t *testing.T) {
	oldPost := postAgentHook
	var got agenthook.Request
	postAgentHook = func(_ context.Context, _ string, req agenthook.Request) (agenthook.Response, error) {
		got = req
		return agenthook.Response{Triggered: true, Reason: "defer this"}, nil
	}
	t.Cleanup(func() { postAgentHook = oldPost })

	var stdout bytes.Buffer
	err := runAgentHook(
		kitagenthook.AgentHermes,
		agenthook.DefaultOptions(),
		strings.NewReader(`{
  "session_id":"h1",
  "hook_event_name":"post_tool_call",
  "tool_name":"terminal",
  "tool_input":{"command":"git status"},
  "extra":{"result":"ok","tool_call_id":"call-1","turn_id":"turn-1"}
}`),
		&stdout,
		io.Discard,
	)

	require.NoError(t, err)
	assert.True(t, got.DeferPostToolReminder)
	assert.Equal(t, kitagenthook.AgentHermes, got.Agent)
	assert.JSONEq(t, `{}`, stdout.String())
}

func TestRunAgentHookPreservesNormalizedEventFields(t *testing.T) {
	tests := []struct {
		name    string
		payload string
		check   func(*testing.T, agenthook.Input)
	}{
		{
			name: "pre tool use",
			payload: `{"session_id":"s1","cwd":"/repo","hook_event_name":"PreToolUse",` +
				`"tool_name":"Bash","tool_input":{"command":"git status"},"tool_use_id":"tool-1"}`,
			check: func(t *testing.T, input agenthook.Input) {
				assert.Equal(t, "tool-1", input.ToolUseID)
				assert.Equal(t, "git status", input.Command())
			},
		},
		{
			name: "post tool use",
			payload: `{"session_id":"s1","cwd":"/repo","hook_event_name":"PostToolUse",` +
				`"tool_name":"Bash","tool_input":{"command":"go test ./..."},` +
				`"tool_response":{"output":"ok"},"tool_use_id":"tool-2"}`,
			check: func(t *testing.T, input agenthook.Input) {
				assert.Equal(t, "tool-2", input.ToolUseID)
				assert.JSONEq(t, `{"output":"ok"}`, string(input.ToolResponse))
			},
		},
		{
			name: "stop",
			payload: `{"session_id":"s1","cwd":"/repo","hook_event_name":"Stop",` +
				`"stop_hook_active":true,"last_assistant_message":"done"}`,
			check: func(t *testing.T, input agenthook.Input) {
				assert.True(t, input.StopHookActive)
				assert.Equal(t, "done", input.LastAssistant)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			oldPost := postAgentHook
			var got agenthook.Request
			postAgentHook = func(_ context.Context, _ string, req agenthook.Request) (agenthook.Response, error) {
				got = req
				return agenthook.Response{}, nil
			}
			t.Cleanup(func() { postAgentHook = oldPost })

			err := runAgentHook(
				kitagenthook.AgentClaude,
				agenthook.DefaultOptions(),
				strings.NewReader(tt.payload),
				io.Discard,
				io.Discard,
			)

			require.NoError(t, err)
			assert.Equal(t, "/repo", got.Event.CWD)
			assert.Equal(t, kitagenthook.AgentClaude, got.Agent)
			tt.check(t, got.Event)
		})
	}
}

func TestRunAgentHookMCPCompletesWithExactSession(t *testing.T) {
	id := uuid.MustParse("00000000-0000-4000-8000-000000000001")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(agenthook.Response{Triggered: true, TriggeredBy: "fix_session", FixSessionID: new(id), Reason: "Finish the fix."})
	}))
	t.Cleanup(server.Close)
	opts := agenthook.DefaultOptions()
	opts.MCP = true
	opts.RoborevServerAddr = server.URL
	var out bytes.Buffer
	require.NoError(t, runAgentHook(kitagenthook.AgentCodex, opts,
		strings.NewReader(`{"session_id":"session","hook_event_name":"Stop"}`), &out, io.Discard))
	var response struct {
		Reason string `json:"reason"`
	}
	require.NoError(t, json.Unmarshal(out.Bytes(), &response))
	assert.Contains(t, response.Reason, "roborev_complete_fix")
	assert.Contains(t, response.Reason, id.String())
	assert.Contains(t, response.Reason, server.URL)
	assert.NotContains(t, response.Reason, "agent-hook fix-done")
}

func TestZcodeUserPromptSubmitHookInjectsAdditionalContext(t *testing.T) {
	oldPost := postAgentHook
	postAgentHook = func(context.Context, string, agenthook.Request) (agenthook.Response, error) {
		return agenthook.Response{Triggered: true, TriggeredBy: "failed_reviews", Reason: "[roborev] demo has 1 unaddressed review finding.\n- job 3 (abc123, verdict F)"}, nil
	}
	t.Cleanup(func() { postAgentHook = oldPost })

	var stdout bytes.Buffer
	err := runLocalAgentHook(
		agenthook.AgentZcode,
		agenthook.DefaultOptions(),
		strings.NewReader(`{"session_id":"s1","hook_event_name":"UserPromptSubmit","cwd":"/repo"}`),
		&stdout,
		io.Discard,
	)
	require.NoError(t, err)

	var output map[string]any
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &output))
	_, blocked := output["decision"]
	assert.False(t, blocked)
	specific, ok := output["hookSpecificOutput"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "UserPromptSubmit", specific["hookEventName"])
	assert.Contains(t, specific["additionalContext"], "[roborev] demo has 1 unaddressed review finding.")
}

func TestPiUserPromptSubmitHookInjectsAdditionalContext(t *testing.T) {
	oldPost := postAgentHook
	postAgentHook = func(context.Context, string, agenthook.Request) (agenthook.Response, error) {
		return agenthook.Response{Triggered: true, TriggeredBy: "failed_reviews", Reason: "[roborev] demo has 1 unaddressed review finding."}, nil
	}
	t.Cleanup(func() { postAgentHook = oldPost })

	var stdout bytes.Buffer
	err := runLocalAgentHook(
		kitagenthook.AgentPi,
		agenthook.DefaultOptions(),
		strings.NewReader(`{"session_id":"s1","hook_event_name":"UserPromptSubmit","cwd":"/repo"}`),
		&stdout,
		io.Discard,
	)
	require.NoError(t, err)

	var output map[string]any
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &output))
	specific, ok := output["hookSpecificOutput"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "UserPromptSubmit", specific["hookEventName"])
	assert.Contains(t, specific["additionalContext"], "[roborev] demo has 1 unaddressed review finding.")
}

func TestLocalAgentHookSurfacesDiagnosisOnStderr(t *testing.T) {
	oldPost := postAgentHook
	postAgentHook = func(context.Context, string, agenthook.Request) (agenthook.Response, error) {
		return agenthook.Response{
			SessionID: "s1", Skipped: true,
			Diagnosis: `repo "C:/code/demo" branch "main": 0 open failed review job(s), 0 unacknowledged, threshold 1`,
		}, nil
	}
	t.Cleanup(func() { postAgentHook = oldPost })

	var stdout, stderr bytes.Buffer
	err := runLocalAgentHook(
		agenthook.AgentZcode,
		agenthook.DefaultOptions(),
		strings.NewReader(`{"session_id":"s1","hook_event_name":"UserPromptSubmit","cwd":"C:/code/demo"}`),
		&stdout,
		&stderr,
	)
	require.NoError(t, err)
	assert.Contains(t, stderr.String(), "0 open failed review job(s)")
	assert.Equal(t, "{}", stdout.String())
}

func TestHookRunnersClearBuiltinInstructionsForOlderDaemons(t *testing.T) {
	t.Setenv(roborevagent.HookSuppressEnv, "")
	var captured *agenthook.Request
	oldPost := postAgentHook
	postAgentHook = func(_ context.Context, _ string, req agenthook.Request) (agenthook.Response, error) {
		captured = &req
		return agenthook.Response{}, nil
	}
	t.Cleanup(func() { postAgentHook = oldPost })
	opts := agenthook.DefaultOptions()
	instructions := []struct {
		name  string
		value string
		want  string
	}{
		{name: "current built-in", value: agenthook.DefaultInstruction},
		{name: "saved legacy", value: "Invoke the $roborev-fix skill now."},
		{name: "custom", value: "  Custom reminder instruction.  ", want: "Custom reminder instruction."},
	}
	for _, event := range []string{"UserPromptSubmit", "SessionStart", "Stop"} {
		for _, tc := range instructions {
			t.Run("local/"+event+"/"+tc.name, func(t *testing.T) {
				captured = nil
				opts.Instruction = tc.value
				err := runLocalAgentHook(agenthook.AgentZcode, opts,
					strings.NewReader(fmt.Sprintf(`{"session_id":"s1","hook_event_name":%q,"cwd":"/repo"}`, event)),
					&bytes.Buffer{}, io.Discard)
				require.NoError(t, err)
				require.NotNil(t, captured)
				assert.Equal(t, tc.want, captured.Instruction)
			})
		}
	}
	for _, tc := range instructions {
		t.Run("kit/Stop/"+tc.name, func(t *testing.T) {
			captured = nil
			opts.Instruction = tc.value
			h := newRoborevAgentHookHandler(kitagenthook.AgentClaude, opts, io.Discard)
			_, err := h.Stop(t.Context(), kitagenthook.StopInput{
				SessionID:     "s1",
				CWD:           "/repo",
				HookEventName: kitagenthook.EventStop,
			})
			require.NoError(t, err)
			require.NotNil(t, captured)
			assert.Equal(t, tc.want, captured.Instruction)
		})
		t.Run("kit/PostToolUse/"+tc.name, func(t *testing.T) {
			captured = nil
			opts.Instruction = tc.value
			h := newRoborevAgentHookHandler(kitagenthook.AgentClaude, opts, io.Discard)
			_, err := h.PostToolUse(t.Context(), kitagenthook.PostToolUseInput{
				SessionID:     "s1",
				CWD:           "/repo",
				HookEventName: kitagenthook.EventPostToolUse,
				ToolName:      "Bash",
			})
			require.NoError(t, err)
			require.NotNil(t, captured)
			assert.Equal(t, tc.want, captured.Instruction)
		})
	}
}

func TestAgentHookRunHelpDescribesBuiltinInstruction(t *testing.T) {
	cmd := agentHookRunCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"--help"})

	require.NoError(t, cmd.Execute())
	assert.Contains(t, out.String(), `default "built-in triage flow"`)
	assert.NotContains(t, out.String(), "digraph roborev_triage")
}

func TestAgentHookRequestTimeout(t *testing.T) {
	asking := newTestGitRepo(t)
	writeRoborevConfig(t, asking, "[agent_hook]\nact_on_first_failed_review = true\n")
	plain := newTestGitRepo(t)
	broken := newTestGitRepo(t)
	writeRoborevConfig(t, broken, "[agent_hook\n")
	sub := filepath.Join(asking.Dir, "pkg")
	require.NoError(t, os.MkdirAll(sub, 0o755))

	request := func(cwd, event string, threshold int) time.Duration {
		return agentHookRequestTimeout(t.Context(), agenthook.Request{
			Event:                 agenthook.Input{CWD: cwd, HookEventName: event},
			FailedReviewThreshold: threshold,
		})
	}
	assert.Greater(t, request(asking.Dir, "Stop", 4), agenthook.ReviewWaitLimit)
	assert.Greater(t, request(sub, "Stop", 4), agenthook.ReviewWaitLimit, "a subdirectory reads the worktree root's setting")
	assert.Equal(t, agentHookDefaultTimeout, request(plain.Dir, "Stop", 4))
	assert.Equal(t, agentHookDefaultTimeout, request(broken.Dir, "Stop", 4), "a settings load error keeps the default")
	assert.Equal(t, agentHookDefaultTimeout, request(asking.Dir, "Stop", 0), "a user threshold of 0 never waits")
	assert.Equal(t, agentHookDefaultTimeout, request(asking.Dir, "PostToolUse", 4))
}

func TestRunAgentHookSkipsSkillWarningWhenOmpIsNotDetected(t *testing.T) {
	agentDir := t.TempDir()
	t.Setenv("PI_CODING_AGENT_DIR", agentDir)
	t.Setenv("PATH", t.TempDir())
	oldPost := postAgentHook
	postAgentHook = func(context.Context, string, agenthook.Request) (agenthook.Response, error) {
		return agenthook.Response{Triggered: true, Reason: "Invoke /skill:roborev-fix for review job 17."}, nil
	}
	t.Cleanup(func() { postAgentHook = oldPost })

	var stdout bytes.Buffer
	require.NoError(t, runAgentHook(
		kitagenthook.AgentOmp, agenthook.DefaultOptions(),
		strings.NewReader(`{"session_id":"s1","hook_event_name":"Stop"}`),
		&stdout, io.Discard,
	))

	var output map[string]any
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &output))
	reason, ok := output["reason"].(string)
	require.True(t, ok)
	assert.Contains(t, reason, "Invoke /skill:roborev-fix for review job 17.")
	assert.NotContains(t, reason, agentHookSkillInstallCommand)
}
