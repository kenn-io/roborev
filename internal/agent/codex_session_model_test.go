package agent

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCodexSessionModel(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	id := "12345678-1234-4234-8234-123456789abc"
	dir := filepath.Join(home, "sessions", "2026", "12", "19")
	require.NoError(t, os.MkdirAll(dir, 0o700))
	path := filepath.Join(dir, "rollout-2026-12-19-"+id+".jsonl")
	require.NoError(t, os.WriteFile(path, []byte(`{"type":"session_meta","payload":{"id":"`+id+`"}}
{"type":"turn_context","payload":{"model":"gpt-example"}}
`), 0o600))
	assert.Equal(t, "gpt-example", CodexSessionModel(id))
	assert.Empty(t, CodexSessionModel("../invalid"))
	require.NoError(t, os.WriteFile(path, []byte(`{"type":"session_meta","payload":{"id":"`+id+`"}}
{"type":"turn_context","payload":{"model":"first"}}
{"type":"turn_context","payload":{"model":"second"}}
`), 0o600))
	assert.Equal(t, "second", CodexSessionModel(id))
	duplicate := filepath.Join(dir, "rollout-duplicate-"+id+".jsonl")
	require.NoError(t, os.WriteFile(duplicate, []byte("{}\n"), 0o600))
	assert.Empty(t, CodexSessionModel(id))
	require.NoError(t, os.Remove(duplicate))
	require.NoError(t, os.WriteFile(path, []byte(`{"type":"session_meta","payload":{"id":"other"}}
{"type":"turn_context","payload":{"model":"wrong"}}
`), 0o600))
	assert.Empty(t, CodexSessionModel(id))
}
