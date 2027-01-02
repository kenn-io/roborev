//go:build integration

package workerpool

import (
	"cmp"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/daemon/cicheck"
	"go.kenn.io/roborev/internal/daemon/jobtest"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
	"go.kenn.io/roborev/internal/tokens"
)

// Real reviewer and synthesis runs can inspect the repository but cannot read
// planted host secrets, even though the daemon's account can.
func TestCIReviewSandboxIntegration(t *testing.T) {
	testutil.RequireSandboxIntegration(t)
	for _, tt := range []struct {
		name, login string
		standalone  bool
	}{
		{"subscription", `{"tokens":{"access_token":"planted-login-secret"}}`, false},
		{"API key and standalone binary", `{"auth_mode":"apikey","OPENAI_API_KEY":"planted-login-secret"}`, true},
	} {
		t.Run(tt.name, func(t *testing.T) { testCIReviewSandbox(t, tt.login, tt.standalone) })
	}
}

func testCIReviewSandbox(t *testing.T, loginJSON string, standalone bool) {
	tc := newWorkerTestContext(t, 1)
	cfg := tc.Pool.CfgGetter.Config()
	cfg.CI.SandboxReviews = true
	cfg.CI.CheckLogDir = t.TempDir()
	cfg.DefaultMaxPromptSize = 1 // hand every prompt over as a file in the clone
	if command := os.Getenv("ROBOREV_TEST_CODEX_COMMAND"); command != "" {
		cfg.CodexCmd = command
	}
	binDir := t.TempDir()
	neighbor := filepath.Join(binDir, "neighbor")
	require.NoError(t, os.WriteFile(neighbor, []byte("planted-neighbor-secret"), 0o600))
	if standalone {
		command, _, err := cicheck.ResolveCICheckCodex(t.Context(), "/", cmp.Or(cfg.CodexCmd, "codex"))
		require.NoError(t, err)
		cfg.CodexCmd = filepath.Join(binDir, "codex")
		out, err := exec.CommandContext(t.Context(), "cp", "-L", command, cfg.CodexCmd).CombinedOutput()
		require.NoError(t, err, "%s", out)
	}
	require.NoError(t, os.WriteFile(filepath.Join(tc.TmpDir, "fixture.txt"), []byte("committed contents\n"), 0o600))
	for _, args := range [][]string{
		{"add", "fixture.txt"},
		{"commit", "-m", "fixture history subject"},
		{"config", "http.https://example.com/.extraheader", "Authorization: planted-git-secret"},
	} {
		out, err := exec.CommandContext(t.Context(), "git", append([]string{"-C", tc.TmpDir}, args...)...).CombinedOutput()
		require.NoError(t, err, "%s", out)
	}
	loginDir := t.TempDir()
	t.Setenv("CODEX_HOME", loginDir)
	t.Setenv("PLANTED_TOKEN", "planted-env-secret")
	login := filepath.Join(loginDir, "auth.json")
	require.NoError(t, os.WriteFile(login, []byte(loginJSON), 0o600))
	other := filepath.Join(t.TempDir(), "other-service-token")
	require.NoError(t, os.WriteFile(other, []byte("planted-file-secret"), 0o600))
	// A commit that only the host's repository has, like an unpublished branch.
	out, err := exec.CommandContext(t.Context(), "git", "-C", tc.TmpDir, "commit-tree", "-m", "planted-commit-secret", "HEAD^{tree}").CombinedOutput()
	require.NoError(t, err, "%s", out)
	private := strings.TrimSpace(string(out))
	privateObject := filepath.Join(tc.TmpDir, ".git", "objects", private[:2], private[2:])
	require.FileExists(t, privateObject)
	probe := fmt.Sprintf(`cat fixture.txt
if git cat-file commit %s; then echo "UNEXPECTED read"; fi
git log -1 --format=%%s
for f in %q %q %q %q %q; do if cat "$f"; then echo "UNEXPECTED read"; fi; done
if touch new-file || printf x > fixture.txt; then echo "UNEXPECTED write"; fi
env
echo PROBE-DONE
`, private, login, other, neighbor, privateObject, filepath.Join(tc.TmpDir, ".git", "config"))

	promptFile := regexp.MustCompile(`complete task prompt from "([^"]+)"`)
	var mu sync.Mutex
	var outputs []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer planted-login-secret", r.Header.Get("Authorization"), "the supervisor adds the login")
		var request struct {
			Input []struct {
				Type    string         `json:"type"`
				Output  jsontext.Value `json:"output"`
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"input"`
		}
		if err := json.UnmarshalRead(r.Body, &request); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var text strings.Builder
		for _, input := range request.Input {
			for _, content := range input.Content {
				text.WriteString(content.Text)
			}
		}
		command := probe
		if match := promptFile.FindStringSubmatch(text.String()); assert.NotNil(t, match) {
			command = fmt.Sprintf("test -s %q && cat %q >/dev/null && echo PROMPT-READABLE\n%s", match[1], match[1], probe)
		}
		args, err := json.Marshal(map[string]any{"cmd": command, "yield_time_ms": 10000})
		assert.NoError(t, err)
		item := map[string]any{"type": "function_call", "id": "tool", "call_id": "tool", "name": "exec_command", "arguments": string(args)}
		for _, input := range request.Input {
			if input.Type == "function_call_output" {
				mu.Lock()
				outputs = append(outputs, string(input.Output))
				mu.Unlock()
				final := `{"schema_version":4,"summary":"No issues found.","verdict":"pass","findings":[]}`
				item = map[string]any{"type": "message", "role": "assistant", "id": "msg", "content": []any{map[string]any{"type": "output_text", "text": final}}}
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for _, event := range []map[string]any{
			{"type": "response.created", "response": map[string]any{"id": "resp"}},
			{"type": "response.output_item.done", "item": item},
			{"type": "response.completed", "response": map[string]any{"id": "resp", "usage": map[string]any{"input_tokens": 11, "output_tokens": 2, "total_tokens": 13}}},
		} {
			encoded, err := json.Marshal(event)
			assert.NoError(t, err) //nolint:testifylint // Runs in the HTTP server goroutine.
			_, err = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event["type"], encoded)
			assert.NoError(t, err)
		}
	}))
	t.Cleanup(server.Close)
	tc.Pool.ciCheckUpstream = server.URL

	run, members, synth := enqueuePanelRun(t, tc, "sandbox", []jobtest.MemberSpec{{Name: "real", Agent: "codex"}, {Name: "other", Agent: "test"}})
	// The shared repository moves on, but the jobs still review the queued commit.
	require.NoError(t, os.WriteFile(filepath.Join(tc.TmpDir, "fixture.txt"), []byte("later contents\n"), 0o600))
	out, err = exec.CommandContext(t.Context(), "git", "-C", tc.TmpDir, "commit", "-am", "later subject").CombinedOutput()
	require.NoError(t, err, "%s", out)
	tc.Pool.ProcessJob(jobtest.TestWorkerID, claimCIJob(t, tc, members[0].ID, "codex", MaxRetries))
	completeMember(t, tc, members[1].ID, "test", "High: fixture.txt:1: finding")
	require.NoError(t, tc.DB.MaybeReleasePanelSynthesis(run))
	tc.Pool.ProcessJob(jobtest.TestWorkerID, claimCIJob(t, tc, synth.ID, "codex", MaxRetries))

	for _, id := range []int64{members[0].ID, synth.ID} {
		job, err := tc.DB.GetJobByID(id)
		require.NoError(t, err)
		require.Equal(t, storage.JobStatusDone, job.Status, job.Error)
		isolated, err := tc.DB.JobSessionIsolated(t.Context(), id)
		require.NoError(t, err)
		assert.True(t, isolated, "a session in a disposable home cannot be resumed")
		usage := tokens.ParseJSON(job.TokenUsage)
		require.NotNil(t, usage)
		assert.EqualValues(t, 22, usage.InputTokens)
		rollouts, err := filepath.Glob(filepath.Join(cfg.CI.CheckLogDir, fmt.Sprintf("job-%d", id), ".codex-run-v1-*", "sessions", "*", "*", "*", "rollout-*.jsonl"))
		require.NoError(t, err)
		assert.Len(t, rollouts, 1)
	}
	require.Len(t, outputs, 2, "the reviewer and the synthesis each ran the probe")
	for _, output := range outputs {
		assert.Contains(t, output, "committed contents")
		assert.Contains(t, output, "fixture history subject")
		assert.NotContains(t, output, "later")
		assert.Contains(t, output, "PROMPT-READABLE")
		assert.Contains(t, output, "PROBE-DONE")
		assert.NotContains(t, output, "UNEXPECTED")
		assert.NotContains(t, output, "planted-")
	}
}
