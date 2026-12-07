package tokens

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFormatSummary(t *testing.T) {
	tests := []struct {
		name  string
		usage Usage
		want  string
	}{
		{"zero", Usage{}, ""},
		{
			"small counts",
			Usage{PeakContextTokens: 500, OutputTokens: 120},
			"500 ctx · 120 out",
		},
		{
			"thousands",
			Usage{PeakContextTokens: 45200, OutputTokens: 3900},
			"45.2k ctx · 3.9k out",
		},
		{
			"millions",
			Usage{PeakContextTokens: 2_500_000, OutputTokens: 15_000},
			"2.5M ctx · 15.0k out",
		},
		{
			"output only",
			Usage{OutputTokens: 800},
			"0 ctx · 800 out",
		},
		{
			"tokens and cost",
			Usage{
				PeakContextTokens: 118000, OutputTokens: 28800,
				CostUSD: 0.42, HasCost: true,
			},
			"118.0k ctx · 28.8k out · ~$0.42",
		},
		{
			"tokens unpriced",
			Usage{PeakContextTokens: 1000, OutputTokens: 200},
			"1.0k ctx · 200 out",
		},
		{
			"codex input counts",
			Usage{
				InputTokens: 79150, CachedInputTokens: 2560,
				OutputTokens: 3389,
			},
			"79.2k in (2.6k cached) · 3.4k out",
		},
		{
			"cost only",
			Usage{CostUSD: 0.05, HasCost: true},
			"~$0.05",
		},
		{
			"cache writes are reported alongside reads",
			Usage{
				InputTokens: 24594, CachedInputTokens: 1408,
				CacheCreationTokens: 8192, OutputTokens: 290,
			},
			"24.6k in (1.4k cached, 8.2k written) · 290 out",
		},
		{
			// Cache writes alone are real consumption, so the summary must
			// not collapse to an empty string.
			"cache writes alone still summarize",
			Usage{CacheCreationTokens: 512},
			"0 ctx (512 written) · 0 out",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.usage.FormatSummary()
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestFormatCost(t *testing.T) {
	assert.Equal(t, "~$0.42",
		Usage{CostUSD: 0.42, HasCost: true}.FormatCost())
	assert.Empty(t, Usage{}.FormatCost())
	assert.Empty(t, Usage{CostUSD: 0.42, HasCost: false}.FormatCost(),
		"cost suppressed when has_cost is false")
	assert.Equal(t, "~$0.00",
		Usage{CostUSD: 0, HasCost: true}.FormatCost(),
		"a genuine zero cost still renders")
}

func TestParseJSON(t *testing.T) {
	t.Run("empty string", func(t *testing.T) {
		assert.Nil(t, ParseJSON(""))
	})

	t.Run("valid json", func(t *testing.T) {
		u := ParseJSON(
			`{"peak_context_tokens":1000,"total_output_tokens":200}`,
		)
		require.NotNil(t, u)
		assert.Equal(t, int64(1000), u.PeakContextTokens)
		assert.Equal(t, int64(200), u.OutputTokens)
	})

	t.Run("with cost", func(t *testing.T) {
		u := ParseJSON(
			`{"peak_context_tokens":1000,"total_output_tokens":200,` +
				`"cost_usd":0.42,"has_cost":true}`,
		)
		require.NotNil(t, u)
		assert.True(t, u.HasCost)
		assert.InDelta(t, 0.42, u.CostUSD, 1e-9)
	})

	t.Run("cost only no tokens", func(t *testing.T) {
		u := ParseJSON(`{"cost_usd":0.05,"has_cost":true}`)
		require.NotNil(t, u)
		assert.True(t, u.HasCost)
		assert.InDelta(t, 0.05, u.CostUSD, 1e-9)
	})

	t.Run("cost flag without amount is unpriced", func(t *testing.T) {
		u := ParseJSON(`{"total_output_tokens":200,"has_cost":true}`)
		require.NotNil(t, u)
		assert.False(t, u.HasCost)
	})

	t.Run("null cost amount is unpriced", func(t *testing.T) {
		u := ParseJSON(
			`{"total_output_tokens":200,"cost_usd":null,"has_cost":true}`,
		)
		require.NotNil(t, u)
		assert.False(t, u.HasCost)
	})

	t.Run("explicit zero cost remains priced", func(t *testing.T) {
		u := ParseJSON(`{"cost_usd":0,"has_cost":true}`)
		require.NotNil(t, u)
		assert.True(t, u.HasCost)
		assert.Zero(t, u.CostUSD)
	})

	t.Run("codex input buckets", func(t *testing.T) {
		u := ParseJSON(
			`{"input_tokens":79150,"cached_input_tokens":2560,` +
				`"total_output_tokens":3389}`,
		)
		require.NotNil(t, u)
		assert.Equal(t, int64(79150), u.InputTokens)
		assert.Equal(t, int64(2560), u.CachedInputTokens)
		assert.Equal(t, int64(3389), u.OutputTokens)
	})

	t.Run("all zeros", func(t *testing.T) {
		assert.Nil(t, ParseJSON(
			`{"peak_context_tokens":0,"total_output_tokens":0}`,
		))
	})

	t.Run("invalid json", func(t *testing.T) {
		assert.Nil(t, ParseJSON(`{invalid`))
	})
}

func TestParseCodexUsageJSONL(t *testing.T) {
	log := strings.Join([]string{
		`{"type":"thread.started","thread_id":"thread-123"}`,
		`{"type":"turn.started"}`,
		`{"type":"item.completed","item":{"type":"agent_message","text":"ok"}}`,
		`{"type":"turn.completed","usage":{"input_tokens":79150,"cached_input_tokens":2560,"output_tokens":3389}}`,
	}, "\n") + "\n"

	usage, err := ParseCodexUsageJSONL(strings.NewReader(log))
	require.NoError(t, err)
	require.NotNil(t, usage)
	assert.Equal(t, int64(79150), usage.InputTokens)
	assert.Equal(t, int64(2560), usage.CachedInputTokens)
	assert.Equal(t, int64(3389), usage.OutputTokens)
	assert.Equal(t, "job_log_turn_completed", usage.UsageSource)
	assert.Equal(t, "thread-123", usage.ThreadID)
	assert.Positive(t, usage.EventOffset)
}

func TestParseCodexUsageJSONLAggregatesDistinctSessions(t *testing.T) {
	log := strings.Join([]string{
		`{"type":"thread.started","thread_id":"planner-session"}`,
		`{"type":"turn.completed","usage":{"input_tokens":100,"output_tokens":15}}`,
		`{"type":"thread.started","thread_id":"implementation-session"}`,
		`{"type":"turn.completed","usage":{"input_tokens":200,"output_tokens":25}}`,
	}, "\n")

	usage, err := ParseCodexUsageJSONL(strings.NewReader(log))
	require.NoError(t, err)
	require.NotNil(t, usage)
	assert.Equal(t, int64(300), usage.InputTokens)
	assert.Equal(t, int64(40), usage.OutputTokens)
	assert.Equal(t, "implementation-session", usage.ThreadID)
	assert.ElementsMatch(t, []string{"planner-session", "implementation-session"}, usage.ProviderSessionIDs)
	assert.Equal(t, 2, usage.ExpectedProviderSessions)
}

func TestCodexUsageCaptureWriterMatchesJSONLParser(t *testing.T) {
	log := strings.Join([]string{
		`not json`,
		`{"type":"thread.started","thread_id":"thread-123"}`,
		`{"type":"turn.started"}`,
		`{"type":"turn.completed","usage":{"input_tokens":12,"output_tokens":3}}`,
		`{"type":"turn.completed","usage":{"input_tokens":34,"output_tokens":5}}`,
	}, "\n")
	want, err := ParseCodexUsageJSONL(strings.NewReader(log))
	require.NoError(t, err)

	capture := NewCodexUsageCaptureWriter()
	for offset := 0; offset < len(log); offset += 7 {
		end := min(offset+7, len(log))
		written, err := capture.Write([]byte(log[offset:end]))
		require.NoError(t, err)
		assert.Equal(t, end-offset, written)
	}
	capture.Flush()

	assert.Equal(t, want, capture.Usage())
}

func TestParseJSONPreservesProviderSessionsBeforeUsageIsIndexed(t *testing.T) {
	usage := ParseJSON(`{"provider_session_ids":["planner-session"],"expected_provider_sessions":2}`)
	require.NotNil(t, usage)
	assert.False(t, usage.HasUsageData())
	assert.Equal(t, []string{"planner-session"}, usage.ProviderSessionIDs)
	assert.Equal(t, 2, usage.ExpectedProviderSessions)
}

// Codex reports cache-creation tokens separately from cache reads. The field
// exists as of codex-cli 0.146.0 and must not be folded into
// cached_input_tokens, which counts cache *reads*.
func TestParseCodexUsageJSONLCapturesCacheWriteTokens(t *testing.T) {
	log := `{"type":"turn.completed","usage":{"input_tokens":24594,` +
		`"cached_input_tokens":1408,"cache_write_input_tokens":8192,` +
		`"output_tokens":290,"reasoning_output_tokens":158}}` + "\n"

	usage, err := ParseCodexUsageJSONL(strings.NewReader(log))
	require.NoError(t, err)
	require.NotNil(t, usage)
	assert.Equal(t, int64(24594), usage.InputTokens)
	assert.Equal(t, int64(1408), usage.CachedInputTokens)
	assert.Equal(t, int64(8192), usage.CacheCreationTokens)
	assert.Equal(t, int64(290), usage.OutputTokens)
}

// A turn that only wrote cache still consumed tokens, so it is usage data.
func TestParseCodexUsageJSONLCacheWriteAloneIsUsage(t *testing.T) {
	usage, err := ParseCodexUsageJSONL(strings.NewReader(
		`{"type":"turn.completed","usage":{"cache_write_input_tokens":512}}` + "\n",
	))
	require.NoError(t, err)
	require.NotNil(t, usage)
	assert.Equal(t, int64(512), usage.CacheCreationTokens)
}

func TestParseCodexUsageJSONLIgnoresMissingUsage(t *testing.T) {
	usage, err := ParseCodexUsageJSONL(strings.NewReader(
		"plain text\n" +
			`{"type":"turn.completed","usage":{}}` + "\n",
	))

	require.NoError(t, err)
	assert.Nil(t, usage)
}

// installFakeAgentsview writes an executable "agentsview" shell script
// into a fresh temp dir and prepends it to PATH. Lets FetchForSession
// run without a real agentsview install. Skips on Windows (scripts are
// POSIX shell).
func installFakeAgentsview(t *testing.T, script string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("test uses shell scripts")
	}

	dir := t.TempDir()
	bin := filepath.Join(dir, "agentsview")
	require.NoError(t, os.WriteFile(bin, []byte(script), 0o755))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	_, err := exec.LookPath("agentsview")
	require.NoError(t, err)
}

func TestFetchForSessionUsesSessionUsage(t *testing.T) {
	// The script errors on any other subcommand, so reaching the JSON
	// proves command selection.
	installFakeAgentsview(t, `#!/bin/sh
if [ "$*" = "session usage s --format json --no-sync" ]; then
  echo '{"session_id":"s","agent":"codex","total_output_tokens":28800,"peak_context_tokens":118000,"cost_usd":0.42,"has_cost":true}'
  exit 0
fi
echo "unexpected args: $@" >&2
exit 99
`)

	usage, err := FetchForSession(t.Context(), "s")
	require.NoError(t, err)
	require.NotNil(t, usage)
	assert.Equal(t, int64(28800), usage.OutputTokens)
	assert.Equal(t, int64(118000), usage.PeakContextTokens)
	assert.True(t, usage.HasCost)
	assert.InDelta(t, 0.42, usage.CostUSD, 1e-9)
}

func TestFetchForSessionWithConfigUsesHTTPEndpoint(t *testing.T) {
	var gotPath string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.EscapedPath()
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "application/json", r.Header.Get("Accept"))
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"session_id":"codex:s/1","agent":"codex",`+
			`"project":"roborev","total_output_tokens":28800,`+
			`"peak_context_tokens":118000,"has_token_data":true,`+
			`"cost_usd":0.42,"has_cost":true}`)
	}))
	t.Cleanup(server.Close)

	usage, err := FetchForSessionWithConfig(
		t.Context(), "codex:s/1",
		FetchConfig{
			Endpoint: server.URL + "/api/v1/sessions/{session_id}/usage",
			Timeout:  time.Second,
		},
	)

	require.NoError(t, err)
	require.NotNil(t, usage)
	assert.Equal(t, "/api/v1/sessions/codex:s%2F1/usage", gotPath)
	assert.Equal(t, int64(28800), usage.OutputTokens)
	assert.Equal(t, int64(118000), usage.PeakContextTokens)
	assert.True(t, usage.HasCost)
	assert.InDelta(t, 0.42, usage.CostUSD, 1e-9)
}

func TestFetchForSessionWithConfigHonorsUsageFlags(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"session_id":"s","agent":"codex",`+
			`"total_output_tokens":999,"peak_context_tokens":888,`+
			`"has_token_data":false,"cost_usd":0.0,"has_cost":true}`)
	}))
	t.Cleanup(server.Close)

	usage, err := FetchForSessionWithConfig(
		t.Context(), "s",
		FetchConfig{
			Endpoint: server.URL + "/usage/{session_id}",
			Timeout:  time.Second,
		},
	)

	require.NoError(t, err)
	require.NotNil(t, usage)
	assert.Zero(t, usage.OutputTokens)
	assert.Zero(t, usage.PeakContextTokens)
	assert.True(t, usage.HasCost)
	assert.InDelta(t, 0.0, usage.CostUSD, 1e-9)
}

func TestFetchForSessionWithConfigHTTPNotFoundMeansNoUsage(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(server.Close)

	usage, err := FetchForSessionWithConfig(
		t.Context(), "missing",
		FetchConfig{
			Endpoint: server.URL + "/usage/{session_id}",
			Timeout:  time.Second,
		},
	)

	require.NoError(t, err)
	assert.Nil(t, usage)
}

func TestFetchForSessionWithConfigHTTPStatusErrorReportsExactStatus(t *testing.T) {
	tests := []struct {
		name   string
		status int
		body   string
	}{
		{
			name:   "unauthorized",
			status: http.StatusUnauthorized,
			body:   `{"error":{"code":"unauthorized"}}`,
		},
		{
			name:   "unprocessable entity",
			status: http.StatusUnprocessableEntity,
			body:   `{"error":{"code":"invalid_session_id"}}`,
		},
		{
			name:   "internal server error",
			status: http.StatusInternalServerError,
			body:   `{"error":{"code":"usage_query_failed"}}`,
		},
		{
			name:   "service unavailable without body",
			status: http.StatusServiceUnavailable,
			body:   "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tt.body == "" {
					w.WriteHeader(tt.status)
					return
				}
				http.Error(w, tt.body, tt.status)
			}))
			t.Cleanup(server.Close)

			usage, err := FetchForSessionWithConfig(
				t.Context(), "s",
				FetchConfig{
					Endpoint: server.URL + "/usage/{session_id}",
					Timeout:  time.Second,
				},
			)

			require.Error(t, err)
			assert.Nil(t, usage)
			assert.Contains(t, err.Error(), fmt.Sprintf("HTTP %d %s", tt.status, http.StatusText(tt.status)))
			if tt.body != "" {
				assert.Contains(t, err.Error(), tt.body)
			}
		})
	}
}

func TestFetchForSessionWithConfigRejectsBadSchema(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"session_id":"s","has_token_data":true,"has_cost":false}`)
	}))
	t.Cleanup(server.Close)

	usage, err := FetchForSessionWithConfig(
		t.Context(), "s",
		FetchConfig{
			Endpoint: server.URL + "/usage/{session_id}",
			Timeout:  time.Second,
		},
	)

	require.Error(t, err)
	assert.Nil(t, usage)
	assert.Contains(t, err.Error(), "missing token counts")
}

func TestFetchForSessionFallsBackWithoutNoSync(t *testing.T) {
	calls := filepath.Join(t.TempDir(), "calls")
	t.Setenv("AGENTSVIEW_TEST_CALLS", calls)
	installFakeAgentsview(t, `#!/bin/sh
printf '%s\n' "$*" >> "$AGENTSVIEW_TEST_CALLS"
case "$*" in
  "session usage s --format json --no-sync")
    echo "unknown flag: --no-sync" >&2
    exit 1
    ;;
  "session usage s --format json")
    echo '{"session_id":"s","total_output_tokens":1000,"peak_context_tokens":2000,"cost_usd":0.42,"has_cost":true}'
    exit 0
    ;;
esac
echo "unexpected args: $@" >&2
exit 99
`)

	usage, err := FetchForSession(t.Context(), "s")
	require.NoError(t, err)
	assert.Equal(t, &Usage{
		OutputTokens: 1000, PeakContextTokens: 2000,
		CostUSD: 0.42, HasCost: true,
	}, usage)
	got, err := os.ReadFile(calls)
	require.NoError(t, err)
	assert.Equal(t, "session usage s --format json --no-sync\nsession usage s --format json\n", string(got))
}

func TestFetchForSessionFallsBackToTokenUse(t *testing.T) {
	for _, message := range []string{
		"unknown command: session usage",
		"unknown subcommand: usage",
	} {
		t.Run(message, func(t *testing.T) {
			installFakeAgentsview(t, fmt.Sprintf(`#!/bin/sh
case "$*" in
  "session usage s --format json --no-sync")
    echo %q >&2
    exit 1
    ;;
  "token-use s")
    echo '{"session_id":"s","total_output_tokens":1000,"peak_context_tokens":2000}'
    exit 0
    ;;
esac
echo "unexpected args: $@" >&2
exit 99
`, message))

			usage, err := FetchForSession(t.Context(), "s")
			require.NoError(t, err)
			assert.Equal(t, &Usage{OutputTokens: 1000, PeakContextTokens: 2000}, usage)
		})
	}
}

func TestFetchForSessionDoesNotFallbackOnUsageFailure(t *testing.T) {
	for _, message := range []string{
		"usage query failed",
		"unknown flag: --format",
	} {
		t.Run(message, func(t *testing.T) {
			calls := filepath.Join(t.TempDir(), "calls")
			t.Setenv("AGENTSVIEW_TEST_CALLS", calls)
			installFakeAgentsview(t, fmt.Sprintf(`#!/bin/sh
printf '%%s\n' "$*" >> "$AGENTSVIEW_TEST_CALLS"
echo %q >&2
exit 1
`, message))

			usage, err := FetchForSession(t.Context(), "s")
			require.Error(t, err)
			assert.Nil(t, usage)
			assert.Contains(t, err.Error(), message)
			got, err := os.ReadFile(calls)
			require.NoError(t, err)
			assert.Equal(t, "session usage s --format json --no-sync\n", string(got))
		})
	}
}

func TestFetchForSessionExitCodesMeanNoUsage(t *testing.T) {
	// Exit 2 (not found) and 3 (no token/cost data) are not errors:
	// FetchForSession returns (nil, nil) for both.
	for _, code := range []int{2, 3} {
		t.Run(fmt.Sprintf("exit%d", code), func(t *testing.T) {
			installFakeAgentsview(t, fmt.Sprintf(`#!/bin/sh
if [ "$1" = "version" ]; then
  echo "agentsview v0.30.0 (commit abc, built 2026-05-23)"
  exit 0
fi
exit %d
`, code))

			usage, err := FetchForSession(t.Context(), "missing")
			require.NoError(t, err)
			assert.Nil(t, usage)
		})
	}
}

func TestFetchForSessionFallbackErrors(t *testing.T) {
	for _, command := range []string{"session usage s --format json", "token-use s"} {
		for _, result := range []struct {
			code   int
			stderr string
		}{
			{1, ""},
			{1, "database unavailable"},
			{2, ""},
			{3, ""},
			{42, "usage query failed"},
		} {
			t.Run(fmt.Sprintf("%s/exit%d/%s", command, result.code, result.stderr), func(t *testing.T) {
				unsupported := "unknown flag: --no-sync"
				if command == "token-use s" {
					unsupported = "unknown command: session usage"
				}
				installFakeAgentsview(t, fmt.Sprintf(`#!/bin/sh
case "$*" in
  "session usage s --format json --no-sync")
    echo %q >&2
    exit 1
    ;;
  %q)
    printf '%%s' %q >&2
    exit %d
    ;;
esac
echo "unexpected args: $@" >&2
exit 99
`, unsupported, command, result.stderr, result.code))

				usage, err := FetchForSession(t.Context(), "s")
				assert.Nil(t, usage)
				if result.code == 2 || result.code == 3 ||
					(command == "token-use s" && result.code == 1 && result.stderr == "") {
					require.NoError(t, err)
				} else {
					require.Error(t, err)
					assert.Contains(t, err.Error(), fmt.Sprintf("exit %d", result.code))
					assert.Contains(t, err.Error(), result.stderr)
				}
			})
		}
	}
}

func TestFetchForSessionSkipsMissingAgentsviewByDefault(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("PATH handling differs on Windows")
	}

	t.Setenv("PATH", t.TempDir())

	usage, err := FetchForSession(t.Context(), "s")

	require.NoError(t, err)
	assert.Nil(t, usage)
}

func TestFetchForSessionWithConfigRequiresAgentsviewWhenRequested(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("PATH handling differs on Windows")
	}

	t.Setenv("PATH", t.TempDir())

	usage, err := FetchForSessionWithConfig(
		t.Context(), "s", FetchConfig{RequireCLI: true},
	)

	require.Error(t, err)
	assert.Nil(t, usage)
	require.ErrorIs(t, err, ErrUsageProviderUnavailable)
	assert.Contains(t, err.Error(), "agentsview lookup")
}

// agentsview v0.39.0 moved the cost from a "cost_usd" float to a
// "cost": {"microdollars": N} envelope. Both shapes must decode, and a null
// cost_usd must never be read as a valid $0.
func TestUsageFromSessionPayloadCostShapes(t *testing.T) {
	tests := []struct {
		name      string
		body      string
		wantErr   string
		wantCost  bool
		wantUSD   float64
		wantNoUse bool
	}{
		{
			name:     "legacy cost_usd float",
			body:     `{"has_token_data":false,"cost_usd":0.42,"has_cost":true}`,
			wantCost: true,
			wantUSD:  0.42,
		},
		{
			name:     "microdollar envelope",
			body:     `{"has_token_data":false,"cost":{"microdollars":131767},"has_cost":true}`,
			wantCost: true,
			wantUSD:  0.131767,
		},
		{
			name: "null cost_usd falls back to microdollars",
			body: `{"has_token_data":false,"cost_usd":null,` +
				`"cost":{"microdollars":598641},"has_cost":true}`,
			wantCost: true,
			wantUSD:  0.598641,
		},
		{
			name: "both present prefers microdollar envelope",
			body: `{"has_token_data":false,"cost_usd":0.42,` +
				`"cost":{"microdollars":999999},"has_cost":true}`,
			wantCost: true,
			wantUSD:  0.999999,
		},
		{
			name:     "zero microdollars is a valid free run",
			body:     `{"has_token_data":false,"cost":{"microdollars":0},"has_cost":true}`,
			wantCost: true,
			wantUSD:  0,
		},
		{
			name:     "zero cost_usd is a valid free run",
			body:     `{"has_token_data":false,"cost_usd":0,"has_cost":true}`,
			wantCost: true,
			wantUSD:  0,
		},
		{
			name:    "has_cost with neither field is a schema error",
			body:    `{"has_token_data":false,"has_cost":true}`,
			wantErr: "missing cost",
		},
		{
			name: "null microdollars is not a valid zero",
			body: `{"has_token_data":false,"cost":{"microdollars":null},` +
				`"has_cost":true}`,
			wantErr: "missing cost",
		},
		{
			name:      "no cost and no tokens means no usage",
			body:      `{"has_token_data":false,"has_cost":false}`,
			wantNoUse: true,
		},
		{
			name: "zero token counts are data, not a schema error",
			body: `{"has_token_data":true,"total_output_tokens":0,` +
				`"peak_context_tokens":0,"has_cost":false}`,
			wantNoUse: true,
		},
		{
			name: "output without peak context keeps its cost",
			body: `{"has_token_data":true,"total_output_tokens":120,` +
				`"peak_context_tokens":0,"cost":{"microdollars":5000},"has_cost":true}`,
			wantCost: true,
			wantUSD:  0.005,
		},
		{
			name:    "token data without an input-side count is a schema error",
			body:    `{"has_token_data":true,"total_output_tokens":120,"has_cost":false}`,
			wantErr: "missing token counts",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var payload SessionUsagePayload
			require.NoError(t, json.Unmarshal([]byte(tt.body), &payload))

			usage, err := UsageFromSessionPayload(payload)
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Nil(t, usage)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)
			if tt.wantNoUse {
				assert.Nil(t, usage)
				return
			}
			require.NotNil(t, usage)
			assert.Equal(t, tt.wantCost, usage.HasCost)
			assert.InDelta(t, tt.wantUSD, usage.CostUSD, 1e-9)
		})
	}
}

func TestFetchForSessionCLIParsesMicrodollarCost(t *testing.T) {
	installFakeAgentsview(t, `#!/bin/sh
if [ "$1" = "session" ] && [ "$2" = "usage" ]; then
  echo '{"session_id":"s","agent":"codex","total_output_tokens":4762,"peak_context_tokens":70092,"has_token_data":true,"cost_usd":null,"cost":{"microdollars":598641},"has_cost":true,"cost_source":"computed"}'
  exit 0
fi
echo "unexpected args: $@" >&2
exit 99
`)

	usage, err := FetchForSession(t.Context(), "s")
	require.NoError(t, err)
	require.NotNil(t, usage)
	assert.Equal(t, int64(4762), usage.OutputTokens)
	assert.Equal(t, int64(70092), usage.PeakContextTokens)
	assert.True(t, usage.HasCost)
	assert.InDelta(t, 0.598641, usage.CostUSD, 1e-9)
}

// An unpriced session must not be recorded as a $0 review: dropping the cost
// flag keeps it out of the priced numerator instead of deflating the total.
func TestFetchForSessionCLIHasCostWithoutAmountDropsCost(t *testing.T) {
	installFakeAgentsview(t, `#!/bin/sh
if [ "$1" = "session" ] && [ "$2" = "usage" ]; then
  echo '{"session_id":"s","agent":"codex","total_output_tokens":300,"peak_context_tokens":5000,"has_token_data":true,"has_cost":true}'
  exit 0
fi
echo "unexpected args: $@" >&2
exit 99
`)

	usage, err := FetchForSession(t.Context(), "s")
	require.NoError(t, err)
	require.NotNil(t, usage)
	assert.Equal(t, int64(300), usage.OutputTokens)
	assert.False(t, usage.HasCost)
	assert.Zero(t, usage.CostUSD)
}

func TestFetchForSessionCLIHasCostWithoutAmountOrTokensMeansNoUsage(t *testing.T) {
	installFakeAgentsview(t, `#!/bin/sh
if [ "$1" = "session" ] && [ "$2" = "usage" ]; then
  echo '{"session_id":"s","agent":"codex","has_token_data":false,"has_cost":true}'
  exit 0
fi
echo "unexpected args: $@" >&2
exit 99
`)

	usage, err := FetchForSession(t.Context(), "s")
	require.NoError(t, err)
	assert.Nil(t, usage)
}

func TestToJSON(t *testing.T) {
	t.Run("nil", func(t *testing.T) {
		assert.Empty(t, ToJSON(nil))
	})

	t.Run("round trip", func(t *testing.T) {
		orig := &Usage{
			PeakContextTokens: 5000,
			OutputTokens:      300,
		}
		s := ToJSON(orig)
		got := ParseJSON(s)
		require.NotNil(t, got)
		assert.Equal(t, orig.PeakContextTokens, got.PeakContextTokens)
		assert.Equal(t, orig.OutputTokens, got.OutputTokens)
	})

	// A run priced at exactly $0 must persist the amount, not just the flag.
	// Dropping it would make a real free run byte-identical to the drifted
	// rows that recorded has_cost with no dollars.
	t.Run("explicit zero cost survives serialization", func(t *testing.T) {
		s := ToJSON(&Usage{OutputTokens: 300, CostUSD: 0, HasCost: true})
		assert.Contains(t, s, `"cost_usd":0`)
	})

	t.Run("round trip with cost", func(t *testing.T) {
		orig := &Usage{
			PeakContextTokens: 5000,
			OutputTokens:      300,
			CostUSD:           1.23,
			HasCost:           true,
		}
		got := ParseJSON(ToJSON(orig))
		require.NotNil(t, got)
		assert.True(t, got.HasCost)
		assert.InDelta(t, 1.23, got.CostUSD, 1e-9)
	})
}

// fetchInBackground runs the lookup in a goroutine so a regression fails the
// test instead of blocking it until the holder process exits.
func fetchInBackground(cfg FetchConfig) <-chan fetchResult {
	done := make(chan fetchResult, 1)
	go func() {
		usage, err := FetchForSessionWithConfig(context.Background(), "s", cfg)
		done <- fetchResult{usage: usage, err: err}
	}()
	return done
}

type fetchResult struct {
	usage *Usage
	err   error
}

func waitForFetch(t *testing.T, done <-chan fetchResult) fetchResult {
	t.Helper()
	var result fetchResult
	// Wall-clock wait: the fake agentsview subprocess and the background
	// process that holds its pipes for 30 seconds.
	require.Eventually(t, func() bool {
		select {
		case result = <-done:
			return true
		default:
			return false
		}
	}, 10*time.Second, 10*time.Millisecond,
		"usage lookup waited for a process that inherited its pipes")
	return result
}

func TestFetchForSessionTimeoutDoesNotWaitForInheritedPipes(t *testing.T) {
	installPipeHoldingAgentsview(t, false)

	result := waitForFetch(t, fetchInBackground(FetchConfig{Timeout: 2 * time.Second}))

	require.Error(t, result.err)
	assert.Nil(t, result.usage)
}

func TestFetchForSessionReturnsUsageWhenHelperKeepsPipesOpen(t *testing.T) {
	installPipeHoldingAgentsview(t, true)

	// Allow the real subprocess tree to start on loaded runners. WaitDelay
	// still bounds the inherited pipe wait after the launcher exits.
	result := waitForFetch(t, fetchInBackground(FetchConfig{}))

	require.NoError(t, result.err)
	require.NotNil(t, result.usage)
	assert.Equal(t, int64(42), result.usage.OutputTokens)
	assert.InDelta(t, 0.07, result.usage.CostUSD, 1e-9)
}

func TestLookupSessionUsageHTTPProviderFailureBoundary(t *testing.T) {
	for _, agentsview := range []bool{false, true} {
		for _, tc := range []struct {
			name      string
			status    int
			transport error
			outage    [2]bool // endpoint, AgentsView
		}{
			{name: "unauthorized", status: http.StatusUnauthorized, outage: [2]bool{true, true}},
			{name: "forbidden", status: http.StatusForbidden, outage: [2]bool{false, true}},
			{name: "rate limited", status: http.StatusTooManyRequests, outage: [2]bool{true, true}},
			{name: "bad gateway", status: http.StatusBadGateway, outage: [2]bool{true, true}},
			{name: "service unavailable", status: http.StatusServiceUnavailable, outage: [2]bool{true, true}},
			{name: "server error", status: http.StatusInternalServerError},
			{name: "gateway timeout", status: http.StatusGatewayTimeout},
			{name: "connection failure", transport: fmt.Errorf("connection refused"), outage: [2]bool{true, true}},
			{name: "dial timeout", transport: &net.OpError{Op: "dial", Net: "tcp", Err: context.DeadlineExceeded}, outage: [2]bool{true, true}},
			{name: "not found", status: http.StatusNotFound},
			{name: "ambiguous", status: http.StatusConflict},
			{name: "canceled", transport: context.Canceled},
			{name: "deadline", transport: context.DeadlineExceeded},
		} {
			t.Run(fmt.Sprintf("agentsview-%t/%s", agentsview, tc.name), func(t *testing.T) {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(tc.status)
				}))
				t.Cleanup(server.Close)
				cfg := FetchConfig{Endpoint: server.URL + "/{session_id}", Timeout: time.Second}
				if agentsview {
					cfg.Endpoint = ""
					cfg.AgentsViewURL = server.URL
				}
				if tc.transport != nil {
					cfg.Client = &http.Client{Transport: agentsViewRoundTripper(func(*http.Request) (*http.Response, error) {
						return nil, tc.transport
					})}
				}
				_, err := LookupSessionUsage(t.Context(), "session", cfg)
				mode := 0
				if agentsview {
					mode = 1
				}
				if tc.outage[mode] {
					require.ErrorIs(t, err, ErrUsageProviderOutage)
				} else {
					require.NotErrorIs(t, err, ErrUsageProviderOutage)
				}
			})
		}
	}
}

func TestLookupSessionUsageHTTPSeparatesUnindexedFromUnusedSessions(t *testing.T) {
	for _, tc := range []struct {
		name     string
		status   int
		body     string
		wantErr  error
		wantCost float64
	}{
		{name: "not indexed", status: http.StatusNotFound},
		{
			name:   "found without usage",
			status: http.StatusOK,
			body: `{"session_id":"codex:s","agent":"codex","total_output_tokens":0,` +
				`"peak_context_tokens":0,"has_token_data":false,"cost":{"microdollars":0},` +
				`"has_cost":false,"models":[],"unpriced_models":[],"breakdown_count":0,` +
				`"breakdown":[],"server_running":true}`,
			wantErr: ErrSessionWithoutUsage,
		},
		{
			name:   "found with zero token counts",
			status: http.StatusOK,
			body: `{"session_id":"s","total_output_tokens":0,"peak_context_tokens":0,` +
				`"has_token_data":true,"has_cost":false}`,
			wantErr: ErrSessionWithoutUsage,
		},
		{
			name:   "found with usage",
			status: http.StatusOK,
			body: `{"session_id":"s","total_output_tokens":40,"peak_context_tokens":900,` +
				`"has_token_data":true,"cost":{"microdollars":21000},"has_cost":true}`,
			wantCost: 0.021,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.body)
			}))
			t.Cleanup(server.Close)
			cfg := FetchConfig{Endpoint: server.URL + "/usage/{session_id}", Timeout: time.Second}

			usage, err := LookupSessionUsage(t.Context(), "s", cfg)
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				assert.Nil(t, usage)
				// The fetch wrapper keeps reporting a session without usage as nil.
				usage, err = FetchForSessionWithConfig(t.Context(), "s", cfg)
				require.NoError(t, err)
				assert.Nil(t, usage)
				return
			}
			require.NoError(t, err)
			if tc.wantCost == 0 {
				assert.Nil(t, usage)
				return
			}
			require.NotNil(t, usage)
			assert.InDelta(t, tc.wantCost, usage.CostUSD, 1e-9)
		})
	}
}

func TestLookupSessionUsageAgentsViewReportsSessionWithoutUsage(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/sessions/s/usage", r.URL.Path)
		fmt.Fprint(w, `{"session_id":"s","total_output_tokens":0,"peak_context_tokens":0,`+
			`"has_token_data":false,"has_cost":false}`)
	}))
	t.Cleanup(server.Close)

	usage, err := LookupSessionUsage(t.Context(), "s", FetchConfig{
		AgentsViewURL: server.URL, Timeout: time.Second,
	})

	require.ErrorIs(t, err, ErrSessionWithoutUsage)
	assert.Nil(t, usage)
}

func TestLookupSessionUsageCLISeparatesUnindexedFromUnusedSessions(t *testing.T) {
	for _, tc := range []struct {
		name    string
		script  string
		wantErr error
	}{
		{name: "session usage exit 2", script: `exit 2`},
		{name: "session usage exit 3", script: `exit 3`, wantErr: ErrSessionWithoutUsage},
		{
			name:    "session usage zero counts",
			script:  `echo '{"session_id":"s","total_output_tokens":0,"peak_context_tokens":0,"has_token_data":false,"has_cost":false}'`,
			wantErr: ErrSessionWithoutUsage,
		},
		{
			name: "token-use exit 2",
			script: `if [ "$1" = "token-use" ]; then exit 2; fi
echo "unknown command: session usage" >&2
exit 1`,
		},
		{
			name: "token-use exit 3",
			script: `if [ "$1" = "token-use" ]; then exit 3; fi
echo "unknown command: session usage" >&2
exit 1`,
			wantErr: ErrSessionWithoutUsage,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			installFakeAgentsview(t, "#!/bin/sh\n"+tc.script+"\n")

			usage, err := LookupSessionUsage(t.Context(), "s", FetchConfig{})
			assert.Nil(t, usage)
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestFetchForSessionsBatchFallbackClassification(t *testing.T) {
	for _, tc := range []struct {
		name         string
		script       string
		sessionIDs   []string
		timeout      time.Duration
		wantFallback bool
		wantCalls    int
		wantError    string
	}{
		{
			name:       "timeout",
			script:     `printf '%s\n' "$*" >> "$BATCH_CALLS"; while :; do :; done`,
			sessionIDs: []string{"slow", "healthy-1", "healthy-2", "healthy-3"},
			timeout:    time.Second,
			wantCalls:  1,
		},
		{
			name:         "unknown command",
			script:       `echo 'unknown command "usage-batch" for "agentsview session"' >&2; exit 64`,
			wantFallback: true,
		},
		{
			name:         "unknown no-sync flag",
			script:       `echo 'unknown flag: --no-sync' >&2; exit 64`,
			wantFallback: true,
		},
		{
			name:      "unrelated flag",
			script:    `echo 'unknown flag: --other' >&2; exit 1`,
			wantError: "unknown flag: --other",
		},
		{
			name:      "unknown command with exit 2",
			script:    `echo 'unknown command "usage-batch" for "agentsview session"' >&2; exit 2`,
			wantError: `unknown command "usage-batch"`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := filepath.Join(t.TempDir(), "calls")
			t.Setenv("BATCH_CALLS", calls)
			installFakeAgentsview(t, "#!/bin/sh\n"+tc.script+"\n")
			sessionIDs := tc.sessionIDs
			if sessionIDs == nil {
				sessionIDs = []string{"a", "b"}
			}
			timeout := tc.timeout
			if timeout == 0 {
				timeout = time.Second
			}
			results, err := FetchForSessionsWithConfig(t.Context(), sessionIDs, FetchConfig{Timeout: timeout})
			if tc.wantCalls > 0 {
				data, readErr := os.ReadFile(calls)
				require.NoError(t, readErr)
				lines := strings.Split(strings.TrimSpace(string(data)), "\n")
				assert.Len(t, lines, tc.wantCalls)
			}
			if tc.wantFallback {
				require.ErrorIs(t, err, ErrBatchUnsupported)
				assert.Nil(t, results)
				return
			}
			require.Error(t, err)
			require.NotErrorIs(t, err, ErrBatchUnsupported)
			if tc.wantError != "" {
				require.ErrorContains(t, err, tc.wantError)
			}
			assert.Nil(t, results)
		})
	}
}

func TestFetchForSessionsConfiguredHTTP(t *testing.T) {
	calls := filepath.Join(t.TempDir(), "calls")
	t.Setenv("BATCH_CALLS", calls)
	installFakeAgentsview(t, `#!/bin/sh
printf '%s\n' "$*" >> "$BATCH_CALLS"
`)
	for _, cfg := range []FetchConfig{
		{Endpoint: "https://example.com/{session_id}"},
		{AgentsViewURL: "https://agentsview.example.com"},
	} {
		results, err := FetchForSessionsWithConfig(t.Context(), []string{"a", "b"}, cfg)
		require.ErrorIs(t, err, ErrBatchUnsupported)
		assert.Nil(t, results)
	}
	_, err := os.Stat(calls)
	assert.ErrorIs(t, err, os.ErrNotExist)
}

func TestFetchForSessionsBatchMapsRequestedIDs(t *testing.T) {
	calls := filepath.Join(t.TempDir(), "calls")
	t.Setenv("BATCH_CALLS", calls)
	installFakeAgentsview(t, `#!/bin/sh
printf '%s\n' "$*" >> "$BATCH_CALLS"
echo '{"results":[{"requested_id":"b","exit_code":0,"usage":{"session_id":"resolved-b","cost_usd":0.23,"has_cost":true}},{"requested_id":"a","exit_code":0,"usage":{"cost_usd":0.11,"has_cost":true}},{"requested_id":"missing","exit_code":2},{"requested_id":"empty","exit_code":3},{"requested_id":"failed","exit_code":1,"error":"read failed"}]}'
`)
	results, err := FetchForSessionsWithConfig(
		t.Context(), []string{"a", "b", "a", "missing", "empty", "failed"},
		FetchConfig{Timeout: time.Second},
	)
	require.NoError(t, err)
	require.Len(t, results, 5)
	assert.InDelta(t, 0.11, results["a"].Usage.CostUSD, 1e-9)
	assert.InDelta(t, 0.23, results["b"].Usage.CostUSD, 1e-9)
	assert.Nil(t, results["missing"].Usage)
	require.ErrorIs(t, results["empty"].Err, ErrSessionWithoutUsage)
	require.ErrorContains(t, results["failed"].Err, "read failed")
	invocations, err := os.ReadFile(calls)
	require.NoError(t, err)
	assert.Equal(t, "session usage-batch a b missing empty failed --format json --no-sync\n", string(invocations))
}

func TestFetchForSessionsBatchRejectsMalformedOutput(t *testing.T) {
	for _, tc := range []struct {
		name   string
		output string
		want   string
	}{
		{
			name:   "omitted requested result",
			output: `{"results":[{"requested_id":"a","exit_code":2}]}`,
			want:   `omitted session "b"`,
		},
		{
			name:   "unexpected session",
			output: `{"results":[{"requested_id":"other","exit_code":2}]}`,
			want:   `unexpected session "other"`,
		},
		{
			name:   "duplicate session",
			output: `{"results":[{"requested_id":"a","exit_code":2},{"requested_id":"a","exit_code":2}]}`,
			want:   `duplicate session "a"`,
		},
		{
			name:   "success without usage",
			output: `{"results":[{"requested_id":"a","exit_code":0,"usage":null},{"requested_id":"b","exit_code":2}]}`,
			want:   `omitted usage for session "a"`,
		},
		{
			name:   "invalid JSON",
			output: `{`,
			want:   "parse agentsview batch output",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			installFakeAgentsview(t, "#!/bin/sh\necho '"+tc.output+"'\n")
			results, err := FetchForSessionsWithConfig(
				t.Context(), []string{"a", "b"}, FetchConfig{Timeout: time.Second},
			)
			require.ErrorContains(t, err, tc.want)
			assert.Nil(t, results)
		})
	}
}

func TestCostChanged(t *testing.T) {
	assert.True(t, CostChanged("", &Usage{HasCost: true, CostUSD: 0.1}))
	assert.True(t, CostChanged(`{"has_cost":true,"cost_usd":0.1}`, &Usage{HasCost: true, CostUSD: 0.2}))
	assert.False(t, CostChanged("", &Usage{InputTokens: 10}))
	assert.False(t, CostChanged(`{"has_cost":true,"cost_usd":0.1}`, &Usage{HasCost: true, CostUSD: 0.1}))
}
