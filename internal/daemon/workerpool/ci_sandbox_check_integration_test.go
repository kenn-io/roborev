//go:build integration

package workerpool

import (
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/testutil"
)

// The check passes only on what a command printed inside the real sandbox, so
// a model that answers without running one fails it.
func TestCheckCIReviewSandboxIntegration(t *testing.T) {
	testutil.RequireSandboxIntegration(t)
	printed := regexp.MustCompile(`[A-Z2-7]{26}`)
	for _, tt := range []struct {
		name      string
		runs      bool
		wantError string
	}{
		{"Codex runs the command", true, ""},
		{"Codex answers without running it", false, `sandboxed Codex answered "guess"`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			login := t.TempDir()
			t.Setenv("CODEX_HOME", login)
			require.NoError(t, os.WriteFile(filepath.Join(login, "auth.json"), []byte(`{"tokens":{"access_token":"token"}}`), 0o600))
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				assert.NoError(t, err)
				contents := "guess"
				if tt.runs {
					contents = printed.FindString(string(body))
				}
				item := map[string]any{"type": "function_call", "id": "tool", "call_id": "tool", "name": "exec_command", "arguments": `{"cmd":"cat sandbox-check.txt","yield_time_ms":10000}`}
				if contents != "" {
					answer, err := json.Marshal(map[string]string{"contents": contents})
					assert.NoError(t, err)
					item = map[string]any{"type": "message", "role": "assistant", "id": "msg", "content": []any{map[string]any{"type": "output_text", "text": string(answer)}}}
				}
				w.Header().Set("Content-Type", "text/event-stream")
				for _, event := range []map[string]any{
					{"type": "response.created", "response": map[string]any{"id": "resp"}},
					{"type": "response.output_item.done", "item": item},
					{"type": "response.completed", "response": map[string]any{"id": "resp", "usage": map[string]any{"input_tokens": 1, "output_tokens": 1, "total_tokens": 2}}},
				} {
					encoded, err := json.Marshal(event)
					assert.NoError(t, err)
					_, err = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event["type"], encoded)
					assert.NoError(t, err)
				}
			}))
			t.Cleanup(server.Close)
			codex, err := agent.Get("codex")
			require.NoError(t, err)
			if command := os.Getenv("ROBOREV_TEST_CODEX_COMMAND"); command != "" {
				codex = codex.(*agent.CodexAgent).WithCommand(command)
			}
			logs := t.TempDir()

			got, err := checkCIReviewSandbox(t.Context(), codex, &agent.CodexSandbox{LogDir: logs, Upstream: server.URL})

			if tt.wantError != "" {
				require.ErrorContains(t, err, tt.wantError)
			} else {
				require.NoError(t, err)
				assert.Regexp(t, printed, got)
			}
			left, err := os.ReadDir(logs)
			require.NoError(t, err)
			assert.Empty(t, left, "the check leaves no session log")
		})
	}
}
