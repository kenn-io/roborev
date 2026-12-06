package agent

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestExtractSessionID(t *testing.T) {
	initCapture, err := os.ReadFile("testdata/antigravity-init-capture.jsonl")
	require.NoError(t, err)
	tests := []struct {
		name string
		line string
		want string
	}{
		{
			name: "claude init session_id",
			line: `{"type":"system","subtype":"init","session_id":"claude-session-123"}`,
			want: "claude-session-123",
		},
		{
			name: "camel sessionId",
			line: `{"type":"init","sessionId":"camel-session-456"}`,
			want: "camel-session-456",
		},
		{
			name: "pascal sessionID",
			line: `{"type":"text","sessionID":"pascal-session-999"}`,
			want: "pascal-session-999",
		},
		{
			name: "captured agy init conversation_id",
			line: string(initCapture),
			want: "b5f7c102-6dc1-4d94-8296-8ba54ef1d0f4",
		},
		{
			name: "pi session event id",
			line: `{"type":"session","id":"pi-session-321"}`,
			want: "pi-session-321",
		},
		{
			name: "omp forked session header keeps its own id",
			line: `{"type":"session","version":3,"id":"01a24c02-111e-73c0-a463-a87daba00603","cwd":"/tmp/b","parentSession":"01a24bdf-3180-7403-9b7a-2f9e4098e508"}`,
			want: "01a24c02-111e-73c0-a463-a87daba00603",
		},
		{
			name: "codex thread started",
			line: `{"type":"thread.started","thread_id":"thread-789"}`,
			want: "thread-789",
		},
		{
			name: "other thread id ignored",
			line: `{"type":"turn.started","thread_id":"thread-789"}`,
			want: "",
		},
		{
			name: "plain text ignored",
			line: "not json",
			want: "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, ExtractSessionID(tc.line))
		})
	}
}
