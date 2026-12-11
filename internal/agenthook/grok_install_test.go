package agenthook

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRunInstallGrokUsesDedicatedHookConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "roborev.json")
	unmarked := "/opt/roborev agent-hook run --agent grok"
	unowned := "/opt/user-hook agent-hook run --agent grok"
	fixture, err := json.Marshal(map[string]any{
		"hooks": map[string]any{"Stop": []any{map[string]any{
			"hooks": []any{
				map[string]any{"type": "command", "command": unmarked},
				map[string]any{"type": "command", "command": unowned},
			},
		}}},
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, fixture, 0o600))
	opts := InstallOptions{
		Agent: "grok", Command: unmarked,
		ConfigPath: path, Timeout: 10 * time.Second,
	}
	var first, second bytes.Buffer

	require.NoError(t, RunInstall(opts, &first))
	require.NoError(t, RunInstall(opts, &second))

	assert.Contains(t, first.String(), "installed Grok Build agent hooks")
	assert.Contains(t, second.String(), "Grok Build agent hooks already installed")
	body, err := os.ReadFile(path)
	require.NoError(t, err)
	var root map[string]any
	require.NoError(t, json.Unmarshal(body, &root))
	hooks := root["hooks"].(map[string]any)
	assert.Len(t, hooks, 3)
	assert.Contains(t, string(body), GrokShellMatcher)
	assert.Contains(t, string(body), agentHookMarker)
	assert.Contains(t, string(body), unmarked)
	assert.Contains(t, string(body), unowned)
	installed := 0
	for _, rawEntries := range hooks {
		for _, rawEntry := range rawEntries.([]any) {
			for _, rawHandler := range rawEntry.(map[string]any)["hooks"].([]any) {
				command := rawHandler.(map[string]any)["command"].(string)
				if strings.Contains(command, agentHookMarker) {
					installed++
				}
			}
		}
	}
	assert.Equal(t, 3, installed)
}

func TestRunDumpGrokDoesNotWriteSource(t *testing.T) {
	path := filepath.Join(t.TempDir(), "roborev.json")
	source := []byte(`{"custom":"preserved"}`)
	require.NoError(t, os.WriteFile(path, source, 0o600))
	var stdout bytes.Buffer

	err := RunDump(InstallOptions{
		Agent: "grok", Command: "/opt/roborev agent-hook run --agent grok",
		ConfigPath: path, Timeout: 10 * time.Second,
	}, &stdout)

	require.NoError(t, err)
	assert.Contains(t, stdout.String(), `"custom": "preserved"`)
	assert.Contains(t, stdout.String(), "agent-hook run --agent grok")
	unchanged, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, source, unchanged)
}

// installedTimeouts reads each registered hook's timeout in seconds by event
// from a planned hook document, for handlers carrying the roborev marker.
func installedTimeouts(t *testing.T, data []byte) map[string]float64 {
	t.Helper()
	var doc map[string]any
	require.NoError(t, json.Unmarshal(data, &doc))
	events, ok := doc["hooks"].(map[string]any)
	require.True(t, ok)
	out := map[string]float64{}
	for event, rawEntries := range events {
		for _, rawEntry := range rawEntries.([]any) {
			for _, rawHandler := range rawEntry.(map[string]any)["hooks"].([]any) {
				handler := rawHandler.(map[string]any)
				if strings.Contains(handler["command"].(string), agentHookMarker) {
					out[event], _ = handler["timeout"].(float64)
				}
			}
		}
	}
	return out
}

func TestGrokStopHookTimeout(t *testing.T) {
	base := InstallOptions{
		Agent: "grok", Executable: "/opt/bin/roborev",
		ConfigPath: filepath.Join(t.TempDir(), "hooks.json"),
	}

	withDefault := base
	withDefault.Timeout, withDefault.StopTimeout = 10*time.Second, StopHookTimeout
	planned, err := planGrokInstall(withDefault)
	require.NoError(t, err)
	timeouts := installedTimeouts(t, planned.Data)
	assert.InDelta(t, StopHookTimeout.Seconds(), timeouts["Stop"], 0.001)
	assert.InDelta(t, 10, timeouts["PreToolUse"], 0.001)
	assert.InDelta(t, 10, timeouts["PostToolUse"], 0.001)

	explicit := base
	explicit.Timeout = 5 * time.Second
	planned, err = planGrokInstall(explicit)
	require.NoError(t, err)
	for event, seconds := range installedTimeouts(t, planned.Data) {
		assert.InDelta(t, 5, seconds, 0.001, event)
	}
}
