package main

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"testing/quick"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon"
	"go.kenn.io/roborev/internal/testenv"
	"go.kenn.io/roborev/internal/testutil"
)

func TestUsageErrorPreservesCause(t *testing.T) {
	assert := assert.New(t)
	property := func(message string) bool {
		cause := errors.New(message)
		cmd := &cobra.Command{Use: "list"}
		err := usageErr(cmd, cause)
		var exit *exitError
		require.ErrorAs(t, err, &exit, "message=%q", message)
		return assert.Equal(2, exit.code) &&
			assert.ErrorIs(err, cause) &&
			assert.Equal(message, err.Error()) &&
			assert.True(cmd.SilenceUsage)
	}
	require.NoError(t, quick.Check(property, &quick.Config{MaxCount: 1000}))
}

// Empty messages are valid causes too.
func TestUsageErrorEmptyMessage(t *testing.T) {
	cause := errors.New("")
	err := usageErr(&cobra.Command{Use: "list"}, cause)
	var exit *exitError
	require.ErrorAs(t, err, &exit)
	assert.Equal(t, 2, exit.code)
	assert.Empty(t, err.Error())
	assert.ErrorIs(t, err, cause)
}

func TestCLIUsageRecovery(t *testing.T) {
	isolateCLIErrorGlobals(t)
	testenv.SetDataDir(t)
	repo := newTestGitRepo(t)
	repo.CommitFile("example.txt", "fixture", "fixture")
	t.Chdir(repo.Dir)
	for _, tc := range []struct {
		args []string
		code int
		help string
	}{
		{[]string{"bogus"}, 2, "roborev --help"},
		{[]string{"daemon", "bogus"}, 2, "roborev daemon --help"},
		{[]string{"help", "bogus"}, 2, "roborev --help"},
		{[]string{"help", "config", "bogus"}, 2, "roborev config --help"},
		{[]string{"fix", "--list", "--plan"}, 2, "roborev fix --help"},
		{[]string{"list", "--bogus"}, 2, "roborev list --help"},
		{[]string{"completion", "bash", "extra"}, 2, "roborev completion bash --help"},
		{[]string{"list", "--limit", "many"}, 2, "roborev list --help"},
		{[]string{"init", "other-repo"}, 2, "roborev init --help"},
		{[]string{"hook", "install", "other-repo"}, 2, "roborev hook install --help"},
		{[]string{"hook", "install", "repair", "other-repo"}, 2, "roborev hook install repair --help"},
		{[]string{"hook", "uninstall", "other-repo"}, 2, "roborev hook uninstall --help"},
		{[]string{"job", "compact", "1"}, 2, "roborev job compact --help"},
		{[]string{"job", "list", "queued"}, 2, "roborev job list --help"},
		{[]string{"job", "list", "--status", "queued", "--status", "running"}, 2, "roborev job list --help"},
		{[]string{"config", "set", "foo"}, 2, "roborev config set --help"},
		{[]string{"signing-init"}, 2, "roborev signing-init --help"},
		{[]string{"snooze", "off", "--duration", "1h"}, 2, "roborev snooze --help"},
		{[]string{"review", "--wait", "--reasoning", "bogus"}, 4, "--reasoning"},
		{[]string{"review", "--wait", "--min-severity", "bogus"}, 4, "--min-severity"},
		{[]string{"review", "--local", "--reasoning", "bogus"}, 4, "--reasoning"},
		{[]string{"review", "--local", "--min-severity", "bogus"}, 4, "--min-severity"},
		{[]string{"review", "--type", "goal", "--min-severity", "bogus"}, 2, "goal review does not support --min-severity"},
		{[]string{"review", "--branch", "--dirty"}, 2, "roborev review --help"},
		{[]string{"fix", "--list", "--batch"}, 2, "roborev fix --help"},
		{[]string{"wait", "--sha", "HEAD", "42"}, 2, "roborev wait --help"},
		{[]string{"search"}, 2, "roborev search --help"},
		{[]string{"pause", "../other-repo"}, 2, "roborev pause --help"},
		{[]string{"daemon", "resume", "../other-repo"}, 2, "roborev daemon resume --help"},
		{[]string{"review", "HEAD", "HEAD", "HEAD"}, 2, "roborev review --help"},
		{[]string{"review", "--dirty", "HEAD"}, 2, "roborev review --help"},
		{[]string{"analyze", "--list", "extra"}, 2, "roborev analyze --help"},
		{[]string{"analyze", "--show-prompt", "security", "extra"}, 2, "roborev analyze --help"},
		{[]string{"agent", "hook", "reset", "example-session", "--all"}, 2, "roborev agent hook reset --help"},
		{[]string{"agent", "hook", "reset", "--all", ""}, 2, "roborev agent hook reset --help"},
		{[]string{"comment", "42", "-m", "looks", "good"}, 2, "roborev comment --help"},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			var out, stderr strings.Builder
			root := newRootCmd()
			root.SetOut(&out)
			root.SetErr(&stderr)
			code := executeCLI(root, tc.args)
			assert.Equal(t, tc.code, code)
			assert.Empty(t, out.String())
			assert.Contains(t, stderr.String(), "hint:")
			assert.Contains(t, stderr.String(), tc.help)
			assert.NotContains(t, stderr.String(), "Usage:")
		})
	}
}

// Commands reject extra words unless they declare that they take them.
func TestCLIWordsReachCommandsThatTakeThem(t *testing.T) {
	for _, line := range []string{"run explain this code", "prompt explain this code", "review HEAD~1 HEAD"} {
		t.Run(line, func(t *testing.T) {
			cmd, words, err := newRootCmd().Find(strings.Fields(line))
			require.NoError(t, err)
			require.NoError(t, cmd.ValidateArgs(words))
		})
	}
}

func TestCLIErrorModeSelectors(t *testing.T) {
	for _, tc := range []struct {
		args []string
		json bool
	}{
		{[]string{"--bogus", "--json"}, true},
		{[]string{"--json", "--bogus"}, true},
		{[]string{"--json", "--json=false"}, false},
		{[]string{"--json=false", "--json"}, true},
		{[]string{"--json=true"}, true},
		{[]string{"--json=invalid"}, false},
		{[]string{"--", "--json"}, false},
		{[]string{"--prompt", "--json"}, false},
		{[]string{"-p", "--json"}, false},
		{[]string{"-vp--json"}, false},
		{[]string{"--prompt=--json"}, false},
		{[]string{"--prompt", "data", "--json"}, true},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			cmd := &cobra.Command{Use: "example"}
			cmd.Flags().Bool("json", false, "")
			cmd.Flags().BoolP("verbose", "v", false, "")
			cmd.Flags().StringP("prompt", "p", "", "")
			assert.Equal(t, tc.json, cliBoolFlag(cmd, tc.args, "json"))
		})
	}
}

func TestCLIErrorSilenceAndFormats(t *testing.T) {
	for _, tc := range []struct {
		name   string
		args   []string
		err    error
		code   int
		want   string
		absent string
	}{
		{"runtime", nil, errors.New("failed"), 1, "hint: run 'example --help'", "Usage:"},
		{"agent", []string{"--agent"}, errors.New("failed"), 1, "Hint:", "hint:"},
		{"quiet", []string{"--quiet"}, invalidValue(errors.New("invalid")), 4, "Error: invalid", "hint:"},
		{"verdict", nil, &exitError{code: 1}, 1, "", "Error:"},
		{"diagnostics already printed", []string{"--json"}, &exitError{code: 1, silent: true}, 1, "", "error"},
		{"export reset", nil, &exitError{code: 3, cause: errors.New("reset cursor")}, 3, "Error: reset cursor", "Usage:"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := &cobra.Command{Use: "example"}
			cmd.Flags().Bool("json", false, "")
			cmd.Flags().Bool("agent", false, "")
			cmd.Flags().Bool("quiet", false, "")
			var stderr strings.Builder
			cmd.SetErr(&stderr)
			assert.Equal(t, tc.code, renderCLIError(cmd, tc.args, tc.err))
			assert.Contains(t, stderr.String(), tc.want)
			assert.NotContains(t, stderr.String(), tc.absent)
		})
	}
	t.Run("provider agent is not output mode", func(t *testing.T) {
		cmd := &cobra.Command{Use: "review"}
		cmd.Flags().String("agent", "", "")
		var stderr strings.Builder
		cmd.SetErr(&stderr)
		assert.Equal(t, 1, renderCLIError(cmd, []string{"--agent", "test"}, errors.New("failed")))
		assert.Contains(t, stderr.String(), "hint:")
		assert.NotContains(t, stderr.String(), "Hint:")
	})
}

func TestCLIJSONBuffersDiagnostics(t *testing.T) {
	isolateCLIErrorGlobals(t)
	testenv.SetDataDir(t)
	for _, fail := range []bool{true, false} {
		t.Run(fmt.Sprint(fail), func(t *testing.T) {
			root := newRootCmd()
			cmd, _, err := root.Find([]string{"version"})
			require.NoError(t, err)
			cmd.RunE = func(*cobra.Command, []string) error {
				fmt.Fprintln(lifecycleOut, "startup progress")
				fmt.Fprintln(cliWarningOut, "configuration warning")
				if fail {
					return errors.New("failed")
				}
				return nil
			}
			var out, stderr strings.Builder
			root.SetOut(&out)
			root.SetErr(&stderr)
			code := executeCLI(root, []string{"version", "--json"})
			assert.Empty(t, out.String())
			if fail {
				assert.Equal(t, 1, code)
				assert.JSONEq(t, `{"error":{"code":"runtime","message":"failed","hint":"run 'roborev version --help' for usage and examples","exit_code":1}}`, stderr.String())
			} else {
				assert.Zero(t, code)
				assert.Equal(t, "startup progress\nconfiguration warning\n", stderr.String())
			}
		})
	}
}

func TestQuietReviewOutsideRepo(t *testing.T) {
	isolateCLIErrorGlobals(t)
	testenv.SetDataDir(t)
	dir := t.TempDir()
	testutil.NonGitDir(t, dir)
	t.Chdir(dir)
	for _, flag := range []string{"--reasoning", "--min-severity"} {
		t.Run(flag, func(t *testing.T) {
			root := newRootCmd()
			var output strings.Builder
			root.SetOut(&output)
			root.SetErr(&output)
			assert.Equal(t, 0, executeCLI(root, []string{"review", "--quiet", flag, "bogus"}))
			assert.Empty(t, output.String())
		})
	}
}

func TestCLIInvalidValuesAndRecovery(t *testing.T) {
	isolateCLIErrorGlobals(t)
	testenv.SetDataDir(t)
	dir := t.TempDir()
	testutil.NonGitDir(t, dir)
	t.Chdir(dir)
	require.NoError(t, os.WriteFile(config.GlobalConfigPath(), []byte("[remote_client]\nexternal_url='https://reviews.example.com'\n"), 0o600))
	for _, tc := range []struct {
		args []string
		code int
		hint string
	}{
		{[]string{"list", "--server", "invalid"}, 4, "roborev list --help"},
		{[]string{"job", "list", "--status", "cancelled"}, 4, "roborev job list --help"},
		{[]string{"job", "list", "--status", "queued,running"}, 4, "roborev job list --help"},
		{[]string{"job", "list", "--status="}, 4, "roborev job list --help"},
		{[]string{"job", "list", "--status", ""}, 4, "roborev job list --help"},
		{[]string{"cancel", "abc"}, 4, "roborev list"},
		{[]string{"fix", "abc"}, 4, "roborev fix --help"},
		{[]string{"fix", "42abc"}, 4, "roborev fix --help"},
		{[]string{"fix", "--", "-1"}, 4, "roborev fix --help"},
		{[]string{"cancel", "0"}, 4, "roborev list"},
		{[]string{"close", "abc"}, 4, "roborev list"},
		{[]string{"wait", "--job", "abc"}, 4, "roborev wait --help"},
		{[]string{"--server", "https://reviews.example.com", "wait", "--job", "abc"}, 4, "roborev wait --help"},
		{[]string{"comment", "--job", "abc", "message"}, 4, "roborev comment --help"},
		{[]string{"comment", "--job", "0", "message"}, 4, "roborev comment --help"},
		{[]string{"show", "--job", "abc"}, 4, "roborev show --help"},
		{[]string{"show"}, 4, "roborev show --job"},
		{[]string{"wait", "--sha", "HEAD"}, 4, "roborev wait --job 42"},
		{[]string{"config", "get", "not_a_key"}, 4, "roborev config list"},
		{[]string{"analyze", "--show-prompt", "invalid"}, 4, "roborev analyze --help"},
		{[]string{"snooze", "invalid"}, 4, "roborev snooze --help"},
		{[]string{"log", "abc"}, 4, "roborev log --help"},
		{[]string{"ui", "abc"}, 4, "roborev ui --help"},
		{[]string{"search", "query", "--verdict", "other"}, 4, "roborev search --help"},
		{[]string{"search", "query", "--since", "7d"}, 4, "roborev search --help"},
		{[]string{"search", "query", "--limit", "0"}, 4, "roborev search --help"},
		{[]string{"search", "query", "--open", "--closed"}, 2, "roborev search --help"},
		{[]string{"export", "reviews", "--profile", "invalid"}, 4, "roborev export reviews --help"},
		{[]string{"export", "reviews", "--cursor", "opaque", "--since", "2026-01-01"}, 2, "roborev export reviews --help"},
		{[]string{"init", "--no-daemon"}, 4, "git init"},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			root := newRootCmd()
			var out, stderr strings.Builder
			root.SetOut(&out)
			root.SetErr(&stderr)
			stdout := captureStdout(t, func() { assert.Equal(t, tc.code, executeCLI(root, tc.args)) })
			assert.Empty(t, stdout)
			assert.Empty(t, out.String())
			assert.Contains(t, stderr.String(), tc.hint)
			assert.Contains(t, stderr.String(), "hint:")
		})
	}
}

func TestCLIExperimentReportErrors(t *testing.T) {
	isolateCLIErrorGlobals(t)
	testenv.SetDataDir(t)
	server := daemon.NewServer(testutil.OpenTestDB(t), config.DefaultConfig(), "")
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	srv := httptest.NewServer(server.Handler())
	t.Cleanup(srv.Close)
	for _, tc := range []struct {
		args    []string
		message string
	}{
		{[]string{"--since", "2026-01-01"}, "since must be an RFC3339 timestamp"},
		{[]string{"--until="}, "until must be an RFC3339 timestamp"},
		{[]string{"--since", "2026-01-02T00:00:00Z", "--until", "2026-01-01T00:00:00Z"}, "since must not be after until"},
		{[]string{"--min-subjects", "0"}, "min_subjects must be a positive integer"},
		{[]string{"--json", "--since", "2026-01-01"}, `"validation"`},
		{[]string{"--json", "--min-subjects", "0"}, `"validation"`},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			root := newRootCmd()
			var out, stderr strings.Builder
			root.SetOut(&out)
			root.SetErr(&stderr)
			args := append([]string{"--server", srv.URL, "report", "experiment", "x-v1"}, tc.args...)
			assert.Equal(t, 4, executeCLI(root, args))
			assert.Empty(t, out.String())
			assert.Contains(t, stderr.String(), tc.message)
		})
	}
}

func TestCLIRefusedServerKey(t *testing.T) {
	isolateCLIErrorGlobals(t)
	testenv.SetDataDir(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer server.Close()
	root := newRootCmd()
	var stderr strings.Builder
	root.SetErr(&stderr)
	require.Equal(t, 1, executeCLI(root, []string{"job", "list", "--server", server.URL}))
	assert.NotContains(t, stderr.String(), "check the --server address")
	assert.Contains(t, stderr.String(), "auth_key")
	assert.NotContains(t, stderr.String(), "--help")
}

func TestCLIDaemonRecoveryHints(t *testing.T) {
	isolateCLIErrorGlobals(t)
	testenv.SetDataDir(t)
	oldGet, oldStart, oldCleanup := getAnyRunningDaemon, startDaemonForEnsure, cleanupZombieDaemons
	t.Cleanup(func() { getAnyRunningDaemon, startDaemonForEnsure, cleanupZombieDaemons = oldGet, oldStart, oldCleanup })
	localFailure := errors.New("synthetic startup failure")
	starts := 0
	getAnyRunningDaemon = func() (*daemon.RuntimeInfo, error) { return nil, os.ErrNotExist }
	startDaemonForEnsure = func() error { starts++; return localFailure }
	cleanupZombieDaemons = func(daemon.DaemonEndpoint) int { return 0 }
	for _, explicit := range []bool{false, true} {
		t.Run(fmt.Sprint(explicit), func(t *testing.T) {
			args := []string{"list", "--json"}
			if explicit {
				server := httptest.NewServer(http.NotFoundHandler())
				server.Close()
				args = append(args, "--server", server.URL)
			}
			before := starts
			root := newRootCmd()
			var out, stderr strings.Builder
			root.SetOut(&out)
			root.SetErr(&stderr)
			assert.Equal(t, 1, executeCLI(root, args))
			assert.Empty(t, out.String())
			var envelope struct {
				Error struct {
					Code    string `json:"code"`
					Message string `json:"message"`
					Hint    string `json:"hint"`
				} `json:"error"`
			}
			require.NoError(t, json.Unmarshal([]byte(stderr.String()), &envelope))
			assert.Equal(t, "daemon_unreachable", envelope.Error.Code)
			if explicit {
				assert.Equal(t, before, starts)
				assert.Contains(t, envelope.Error.Hint, "--server")
				assert.NotContains(t, envelope.Error.Message, "not running")
			} else {
				assert.Equal(t, before+1, starts)
				assert.Contains(t, envelope.Error.Hint, "roborev daemon start")
				assert.Contains(t, envelope.Error.Hint, "roborev doctor")
				assert.Contains(t, envelope.Error.Message, localFailure.Error())
			}
		})
	}
}

func TestCLIJSONErrorsAcrossCommands(t *testing.T) {
	isolateCLIErrorGlobals(t)
	testenv.SetDataDir(t)
	for _, args := range [][]string{
		{"show", "--job", "42"},
		{"list"},
		{"status"},
		{"summary"},
		{"cost"},
		{"doctor"},
		{"version"},
		{"search", "query"},
		{"quickstart"},
		{"run", "task"},
		{"analyze", "complexity", "example.go"},
		{"insights"},
		{"mcp", "status"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			root := newRootCmd()
			cmd, _, err := root.Find(args)
			require.NoError(t, err)
			require.NotNil(t, cmd.Flags().Lookup("json"))
			cmd.RunE = func(*cobra.Command, []string) error { return errors.New("synthetic failure") }
			var out, stderr strings.Builder
			root.SetOut(&out)
			root.SetErr(&stderr)
			assert.Equal(t, 1, executeCLI(root, append(args, "--json")))
			assert.Empty(t, out.String())
			var envelope map[string]any
			require.NoError(t, json.Unmarshal([]byte(stderr.String()), &envelope))
			require.Contains(t, envelope, "error")
			details, ok := envelope["error"].(map[string]any)
			require.True(t, ok)
			assert.Contains(t, details, "hint")
		})
	}
}

func TestCLIInputErrorsJSON(t *testing.T) {
	isolateCLIErrorGlobals(t)
	testenv.SetDataDir(t)
	for _, tc := range []struct {
		args []string
		code int
		kind string
	}{
		{[]string{"job", "list", "--json", "--status", "cancelled"}, 4, "validation"},
		{[]string{"report", "summary", "--json", "--findings", "--since", "106752d"}, 4, "validation"},
		{[]string{"report", "cost", "--json", "--since", "999999d"}, 4, "validation"},
		{[]string{"report", "cost", "--json", "--since="}, 4, "validation"},
		{[]string{"report", "summary", "--json", "--since="}, 4, "validation"},
		{[]string{"job", "list", "--json", "--status="}, 4, "validation"},
		{[]string{"job", "list", "--json", "--status", "queued", "--status", "running"}, 2, "usage"},
		{[]string{"job", "list", "--json", "queued"}, 2, "usage"},
		{[]string{"report", "summary", "--json", "--by", "member"}, 2, "usage"},
		{[]string{"report", "summary", "--json", "--findings", "--by", "bogus"}, 4, "validation"},
		{[]string{"report", "summary", "--json", "--findings", "--min-samples", "0"}, 4, "validation"},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			root := newRootCmd()
			var out, stderr strings.Builder
			root.SetOut(&out)
			root.SetErr(&stderr)
			stdout := captureStdout(t, func() { assert.Equal(t, tc.code, executeCLI(root, tc.args)) })
			assert.Empty(t, stdout)
			assert.Empty(t, out.String())
			var envelope struct {
				Error struct {
					Code     string `json:"code"`
					ExitCode int    `json:"exit_code"`
				} `json:"error"`
			}
			require.NoError(t, json.Unmarshal([]byte(stderr.String()), &envelope), stderr.String())
			assert.Equal(t, tc.kind, envelope.Error.Code)
			assert.Equal(t, tc.code, envelope.Error.ExitCode)
		})
	}
}

func TestCLIJSONArbitraryBytes(t *testing.T) {
	assert := assert.New(t)
	property := func(messageBytes, hintBytes []byte) bool {
		if len(hintBytes) == 0 {
			hintBytes = []byte{0}
		}
		message, hint := string(messageBytes), string(hintBytes)
		cmd := &cobra.Command{Use: "example"}
		cmd.Flags().Bool("json", false, "")
		var out strings.Builder
		cmd.SetErr(&out)
		if !assert.Equal(1, renderCLIError(cmd, []string{"--json"}, withHint(errors.New(message), hint))) {
			return false
		}
		var envelope struct {
			Error struct {
				Message string `json:"message"`
				Hint    string `json:"hint"`
			} `json:"error"`
		}
		require.NoError(t, json.Unmarshal([]byte(out.String()), &envelope), "message=%q hint=%q", message, hint)
		return assert.Equal(strings.ToValidUTF8(message, "\uFFFD"), envelope.Error.Message) &&
			assert.Equal(strings.ToValidUTF8(hint, "\uFFFD"), envelope.Error.Hint)
	}
	require.NoError(t, quick.Check(property, &quick.Config{MaxCount: 1000}))
}

func TestCLIJSONInvalidUTF8Hint(t *testing.T) {
	cmd := &cobra.Command{Use: "example"}
	cmd.Flags().Bool("json", false, "")
	var out strings.Builder
	cmd.SetErr(&out)
	assert.Equal(t, 1, renderCLIError(cmd, []string{"--json"}, withHint(errors.New(""), "\x80")))
	assert.JSONEq(t, `{"error":{"code":"runtime","message":"","hint":"�","exit_code":1}}`, out.String())
}

func TestCLIErrorWrapperComposition(t *testing.T) {
	assert := assert.New(t)
	property := func(message, hint string, rawCode uint8) bool {
		if hint == "" {
			hint = "\x00"
		}
		code := int(rawCode%4) + 1
		cause := errors.New(message)
		original := &exitError{code: code, cause: cause, hint: hint, kind: "specific"}
		wrapped := withHint(fmt.Errorf("context: %w", original), "generic")
		wrapped = usageErr(&cobra.Command{Use: "example"}, wrapped)
		var exit *exitError
		require.ErrorAs(t, wrapped, &exit, "message=%q hint=%q code=%d", message, hint, code)
		return assert.Equal(code, exit.code) &&
			assert.Equal(hint, exit.hint) &&
			assert.ErrorIs(wrapped, cause) &&
			assert.Equal("context: "+message, wrapped.Error())
	}
	require.NoError(t, quick.Check(property, &quick.Config{MaxCount: 1000}))
}

func TestCLIExecutableParentValidatesServer(t *testing.T) {
	isolateCLIErrorGlobals(t)
	testenv.SetDataDir(t)
	for _, name := range []string{"init", "install-hook"} {
		for _, tc := range []struct {
			server string
			code   int
		}{
			{"https://example.invalid", 2}, {"invalid", 4},
		} {
			t.Run(name+"/"+tc.server, func(t *testing.T) {
				if strings.HasPrefix(tc.server, "https://") {
					require.NoError(t, os.WriteFile(config.GlobalConfigPath(), fmt.Appendf(nil, "[remote_client]\nexternal_url='%s'\n", tc.server), 0o600))
				}
				root := newRootCmd()
				cmd, _, err := root.Find([]string{name})
				require.NoError(t, err)
				ran := false
				cmd.RunE = func(*cobra.Command, []string) error { ran = true; return nil }
				var out, stderr strings.Builder
				root.SetOut(&out)
				root.SetErr(&stderr)
				assert.Equal(t, tc.code, executeCLI(root, []string{name, "--server", tc.server}))
				assert.False(t, ran, "validation must run before an executable parent can write local state")
				assert.Empty(t, out.String())
				assert.Contains(t, stderr.String(), name+" --help")
			})
		}
	}
}

func TestCLIHookFailuresKeepBriefDiagnostics(t *testing.T) {
	isolateCLIErrorGlobals(t)
	testenv.SetDataDir(t)
	for _, tc := range []struct {
		args    []string
		message string
	}{
		{[]string{"agent-hook", "run", "--source", "stale", "--agent", "codex"}, "agent hook registration is outdated"},
		{[]string{"agent-hook", "fix-done", "invalid"}, "parse fix session ID"},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			root := newRootCmd()
			var out, stderr strings.Builder
			root.SetOut(&out)
			root.SetErr(&stderr)
			assert.Equal(t, 1, executeCLI(root, tc.args))
			assert.Empty(t, out.String())
			assert.Contains(t, stderr.String(), "Error: "+tc.message)
			assert.NotContains(t, stderr.String(), "hint:")
			assert.NotContains(t, stderr.String(), "Hint:")
			assert.NotContains(t, stderr.String(), "Usage:")
		})
	}
	root := newRootCmd()
	var out, stderr strings.Builder
	root.SetOut(&out)
	root.SetErr(&stderr)
	assert.Equal(t, 1, executeCLI(root, []string{"post-commit", "--bogus"}))
	assert.Empty(t, out.String())
	assert.Empty(t, stderr.String())
}

func TestCLIRemoteShowDoesNotRequireLocalCheckout(t *testing.T) {
	isolateCLIErrorGlobals(t)
	testenv.SetDataDir(t)
	t.Chdir(t.TempDir())
	require.NoError(t, os.WriteFile(config.GlobalConfigPath(), []byte("[remote_client]\nexternal_url='https://reviews.example.com'\n"), 0o600))
	root := newRootCmd()
	var out, stderr strings.Builder
	root.SetOut(&out)
	root.SetErr(&stderr)
	assert.Equal(t, 2, executeCLI(root, []string{"--server", "https://reviews.example.com", "show"}))
	assert.Empty(t, out.String())
	assert.Contains(t, stderr.String(), "remote show requires --job")
	assert.NotContains(t, stderr.String(), "git repository")
}

func TestCLIOutputSelectorsAgreeWithFlagParser(t *testing.T) {
	assert := assert.New(t)
	property := func(value string, first, last, short, separator bool) bool {
		cmd := &cobra.Command{Use: "example"}
		cmd.Flags().Bool("json", false, "")
		cmd.Flags().String("agent", "", "")
		cmd.Flags().StringP("prompt", "p", "", "")
		args := []string{"--json=" + fmt.Sprint(first), "--agent", value}
		if short {
			args = append(args, "-p", value)
		} else {
			args = append(args, "--prompt="+value)
		}
		args = append(args, "--json="+fmt.Sprint(last))
		if separator {
			args = append(args, "--", "--json="+fmt.Sprint(!last))
		}
		require.NoError(t, cmd.ParseFlags(args), "args=%q", args)
		want, err := cmd.Flags().GetBool("json")
		require.NoError(t, err, "args=%q", args)
		return assert.Equal(want, cliBoolFlag(cmd, args, "json")) &&
			assert.False(cliBoolFlag(cmd, args, "agent"))
	}
	require.NoError(t, quick.Check(property, &quick.Config{MaxCount: 1000}))
}

// Production executes one command per process; root integration tests must
// restore the globals also used by standalone command fixtures.
func isolateCLIErrorGlobals(t *testing.T) {
	t.Helper()
	oldAddr, oldEndpoint := serverAddr, parsedServerEndpoint
	oldVerbose, oldFromSkill := verbose, fromSkill
	serverAddr, parsedServerEndpoint = "", nil
	verbose, fromSkill = false, false
	t.Cleanup(func() {
		serverAddr, parsedServerEndpoint = oldAddr, oldEndpoint
		verbose, fromSkill = oldVerbose, oldFromSkill
	})
}

func TestCLIReportRejectsPositionalArgs(t *testing.T) {
	isolateCLIErrorGlobals(t)
	for _, name := range []string{"summary", "insights"} {
		t.Run(name, func(t *testing.T) {
			root := newRootCmd()
			cmd, _, err := root.Find([]string{"report", name})
			require.NoError(t, err)
			cmd.RunE = func(*cobra.Command, []string) error {
				t.Fatal("report ran with a positional argument")
				return nil
			}
			var stderr strings.Builder
			root.SetErr(&stderr)
			require.Equal(t, 2, executeCLI(root, []string{"report", name, "project", "--json"}))
			var envelope struct {
				Error struct {
					Code     string `json:"code"`
					ExitCode int    `json:"exit_code"`
					Hint     string `json:"hint"`
				} `json:"error"`
			}
			require.NoError(t, json.Unmarshal([]byte(stderr.String()), &envelope))
			assert.Equal(t, "usage", envelope.Error.Code)
			assert.Equal(t, 2, envelope.Error.ExitCode)
			assert.Contains(t, envelope.Error.Hint, "--repo")
		})
	}
}

func TestJSONLaunchFlags(t *testing.T) {
	isolateCLIErrorGlobals(t)
	repo := createTestRepo(t, map[string]string{"example.go": "package example\n"})
	t.Chdir(repo.Dir)
	handler, state := testutil.NewMockDaemonHandler(MockServerOpts{})
	daemonFromHandler(t, handler)

	for _, args := range [][]string{
		{"analyze", "refactor", "example.go", "--json", "--wait"},
		{"analyze", "refactor", "example.go", "--json", "--fix"},
		{"analyze", "refactor", "example.go", "--json", "--per-file", "--wait"},
		{"analyze", "refactor", "example.go", "--json", "--per-file", "--fix"},
		{"insights", "--json", "--wait"},
		{"report", "insights", "--json", "--wait"},
		{"insights", "--json"},
		{"report", "insights", "--wait=false", "--json"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			var out, stderr strings.Builder
			root := newRootCmd()
			root.SetOut(&out)
			root.SetErr(&stderr)
			before := state.Enqueues()
			code := executeCLI(root, args)
			flag := args[len(args)-1]
			if flag == "--json" {
				require.Equal(t, 0, code, stderr.String())
				assert.Equal(t, before+1, state.Enqueues())
				assert.Contains(t, out.String(), fmt.Sprintf(`"job_id":%d`, before+1))
				return
			}
			assert.Equal(t, before, state.Enqueues())
			assert.Equal(t, 2, code)
			assert.Empty(t, out.String())
			var envelope struct {
				Error struct {
					Code    string `json:"code"`
					Message string `json:"message"`
				} `json:"error"`
			}
			require.NoError(t, json.Unmarshal([]byte(stderr.String()), &envelope))
			assert.Equal(t, "usage", envelope.Error.Code)
			assert.Equal(t, "--json cannot be combined with "+flag, envelope.Error.Message)
		})
	}
}
