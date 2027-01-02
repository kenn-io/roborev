//go:build integration

package agent

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/sandbox"
	"go.kenn.io/roborev/internal/testutil"
)

func TestCodexSandboxIntegration(t *testing.T) {
	testutil.RequireSandboxIntegration(t)
	codex, err := exec.LookPath("codex")
	require.NoError(t, err)
	codex, err = filepath.EvalSymlinks(codex)
	require.NoError(t, err)

	work, secrets := t.TempDir(), t.TempDir()
	repo, gitDir := filepath.Join(work, "repo"), filepath.Join(t.TempDir(), "repo.git")
	testutil.InitSeparateGitRepo(t, repo, gitDir)
	t.Setenv("CODEX_HOME", secrets)
	require.NoError(t, os.WriteFile(filepath.Join(secrets, "auth.json"), []byte(`{"tokens":{"access_token":"sandbox-test-token"}}`), 0o600))

	logs := t.TempDir()
	probe := fmt.Sprintf("#!/bin/bash\n[[ \"$CODEX_HOME\" == %q/.codex-home-* && -d \"$CODEX_HOME\" ]] && echo OK codex-home\n", repo)
	tmp := filepath.Join(repo, "tmp")

	var key atomic.Value
	key.Store("sandbox-test-token")
	var unauthorized atomic.Int32
	var cancelling atomic.Bool
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if cancelling.Load() {
			files, err := filepath.Glob(filepath.Join(tmp, ".nono-*"))
			assert.NoError(t, err)
			assert.NotEmpty(t, files, "nono must create temporary files before cancellation")
			cancel()
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+key.Load().(string) {
			unauthorized.Add(1)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.Method != http.MethodPost || r.URL.Path != "/responses" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		var request struct {
			Input []struct {
				Type   string `json:"type"`
				Output string `json:"output"`
			} `json:"input"`
			Tools []struct {
				Type string `json:"type"`
			} `json:"tools"`
		}
		if err := json.UnmarshalRead(r.Body, &request); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		send := func(event string, data any) {
			encoded, err := json.Marshal(data)
			assert.NoError(t, err) //nolint:testifylint // Runs in the HTTP server goroutine.
			_, err = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, encoded)
			assert.NoError(t, err)
		}
		send("response.created", map[string]any{"type": "response.created", "response": map[string]any{"id": "resp_test"}})
		var outputs []string
		for _, input := range request.Input {
			if strings.HasSuffix(input.Type, "_call_output") {
				outputs = append(outputs, input.Output)
			}
		}
		if len(outputs) == 0 {
			// Simulate a host login refresh before the next model request.
			if !assert.NoError(t, os.WriteFile(filepath.Join(secrets, "auth.json"), []byte(`{"tokens":{"access_token":"sandbox-refreshed-token"}}`), 0o600)) {
				return
			}
			key.Store("sandbox-refreshed-token")
		}
		for _, tool := range request.Tools {
			assert.NotEqual(t, "web_search", tool.Type)
		}
		item := map[string]any{"type": "function_call", "id": "tool_test", "call_id": "tool_test", "name": "exec_command", "arguments": `{"cmd":"bash probe.sh","yield_time_ms":10000}`}
		if len(outputs) > 0 {
			final, err := json.Marshal(map[string]string{"probe": strings.Join(outputs, "\n")})
			assert.NoError(t, err)
			item = map[string]any{"type": "message", "role": "assistant", "id": "msg_test", "content": []any{map[string]any{"type": "output_text", "text": string(final)}}}
		}
		send("response.output_item.done", map[string]any{"type": "response.output_item.done", "item": item})
		send("response.completed", map[string]any{"type": "response.completed", "response": map[string]any{"id": "resp_test", "usage": map[string]int{"input_tokens": 1, "output_tokens": 1, "total_tokens": 2}}})
	}))
	defer server.Close()
	require.NoError(t, os.WriteFile(filepath.Join(repo, "probe.sh"), []byte(probe), 0o700))
	require.NoError(t, os.Mkdir(tmp, 0o700))

	readPaths := []string{gitDir, filepath.Dir(filepath.Dir(codex))}
	path := "/usr/bin:/bin"
	if _, err := exec.LookPath("node"); err == nil {
		runtime, err := exec.CommandContext(t.Context(), "node", "-p", "process.execPath").Output()
		require.NoError(t, err)
		nodeDir := filepath.Dir(strings.TrimSpace(string(runtime)))
		readPaths = append(readPaths, nodeDir)
		path = nodeDir + ":" + path
	}
	job := sandbox.Job{
		WorkDir: repo, ReadPaths: readPaths,
		MemoryMax: 8 << 30,
		Env:       []string{"PATH=" + path, "HOME=" + t.TempDir(), "TMPDIR=" + tmp},
	}
	a := NewCodexAgent(codex).WithSandbox(&CodexSandbox{Job: job, Upstream: server.URL, LogDir: logs, Label: "job"})
	a.IgnoreUserConfig = true
	a.ConfigOverrides = []string{`web_search="live"`, `model_provider="wrong-provider"`, `model_providers.roborev-route.base_url="http://127.0.0.1:1"`}
	a.Model = "test-model"
	var stream bytes.Buffer
	result, err := a.ReviewWithSchema(t.Context(), repo, "HEAD", "Run the supplied probe.", jsontext.Value(`{"type":"object","properties":{"probe":{"type":"string"}},"required":["probe"],"additionalProperties":false}`), &stream)
	require.NoError(t, err, "%s", stream.String())
	assert.Contains(t, string(result), "OK codex-home")
	rollouts := func() []string {
		t.Helper()
		files, err := filepath.Glob(filepath.Join(logs, "job", ".codex-run-v1-*", "sessions", "*", "*", "*", "rollout-*.jsonl"))
		require.NoError(t, err)
		for _, file := range files {
			data, err := os.ReadFile(file)
			require.NoError(t, err)
			assert.NotEmpty(t, data)
		}
		return files
	}
	assert.Len(t, rollouts(), 1)
	kept, err := filepath.Glob(filepath.Join(logs, "job", ".codex-run-v1-*", "*"))
	require.NoError(t, err)
	assert.Len(t, kept, 2, "only the sessions and their label are kept: %v", kept)
	assert.Zero(t, unauthorized.Load())
	t.Run("filed by date", func(t *testing.T) {
		dated := t.TempDir()
		b := a.WithSandbox(&CodexSandbox{Job: job, Upstream: server.URL, LogDir: dated})
		_, err := b.Review(t.Context(), repo, "HEAD", "Run the supplied probe.", nil)
		require.NoError(t, err)
		files, err := filepath.Glob(filepath.Join(dated, "*", "*", "*", "*"))
		require.NoError(t, err)
		require.Len(t, files, 1)
		assert.Regexp(t, `/\d{4}/\d{2}/\d{2}/rollout-.*\.jsonl$`, filepath.ToSlash(files[0]))
		data, err := os.ReadFile(files[0])
		require.NoError(t, err)
		assert.Contains(t, string(data), "session_meta")
	})
	t.Run("cancellation", func(t *testing.T) {
		cancelling.Store(true)
		_, err := a.Review(ctx, repo, "HEAD", "review", nil)
		require.ErrorIs(t, err, context.Canceled)
		assert.Len(t, rollouts(), 2)
		files, err := filepath.Glob(filepath.Join(tmp, ".nono-*"))
		require.NoError(t, err)
		assert.Empty(t, files, "nono left temporary files after cancellation")
	})
}
