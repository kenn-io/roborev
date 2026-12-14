package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestJobListFilterValidation(t *testing.T) {
	var requests atomic.Int32
	daemonFromHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		jobs := []map[string]any{}
		if status := r.URL.Query().Get("status"); status != "" {
			jobs = append(jobs, map[string]any{"id": 1, "status": status})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"jobs": jobs})
	}))

	for _, tc := range []struct {
		name string
		args []string
		code int
		kind string
	}{
		{"comma separated", []string{"--status", "queued,running"}, 4, "validation"},
		{"repeated", []string{"--status", "queued", "--status", "running"}, 2, "usage"},
		{"unknown", []string{"--status", "pending"}, 4, "validation"},
		{"empty", []string{"--status="}, 4, "validation"},
		{"positional", []string{"queued"}, 2, "usage"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := requests.Load()
			root := newRootCmd()
			var stderr strings.Builder
			root.SetErr(&stderr)
			args := append([]string{"job", "list", "--json", "--all-branches"}, tc.args...)
			stdout := captureStdout(t, func() { assert.Equal(t, tc.code, executeCLI(root, args)) })
			assert.Empty(t, stdout)
			var envelope struct {
				Error struct {
					Code     string `json:"code"`
					Message  string `json:"message"`
					Hint     string `json:"hint"`
					ExitCode int    `json:"exit_code"`
				} `json:"error"`
			}
			require.NoError(t, json.Unmarshal([]byte(stderr.String()), &envelope))
			assert.Equal(t, tc.kind, envelope.Error.Code)
			assert.Equal(t, tc.code, envelope.Error.ExitCode)
			assert.NotEmpty(t, envelope.Error.Message)
			assert.NotEmpty(t, envelope.Error.Hint)
			assert.Equal(t, before, requests.Load())
		})
	}

	for _, status := range []string{"queued", "running", "done", "failed", "canceled", "applied", "rebased", "skipped"} {
		t.Run(status, func(t *testing.T) {
			root := newRootCmd()
			var stderr strings.Builder
			root.SetErr(&stderr)
			stdout := captureStdout(t, func() {
				assert.Equal(t, 0, executeCLI(root, []string{"job", "list", "--status", status, "--json", "--all-branches"}))
			})
			assert.Contains(t, stdout, `"status": "`+status+`"`)
			assert.Empty(t, stderr.String())
		})
	}
}

func TestJobListStatusHelp(t *testing.T) {
	root := newRootCmd()
	var output strings.Builder
	root.SetOut(&output)
	assert.Equal(t, 0, executeCLI(root, []string{"job", "list", "--help"}))
	for _, status := range []string{"queued", "running", "done", "failed", "canceled", "applied", "rebased", "skipped"} {
		assert.Contains(t, output.String(), status)
	}
}
