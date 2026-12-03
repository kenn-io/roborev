package agent

import (
	"bytes"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSessionCaptureWriter_LongLineChunkingCost(t *testing.T) {
	const chunkSize, chunks = 4096, 16
	payload := bytes.Repeat([]byte("x"), chunkSize*chunks)
	w := NewSessionCaptureWriter(io.Discard, nil, nil)
	scanned := 0
	w.indexNewline = func(b []byte) int {
		scanned += len(b)
		return bytes.IndexByte(b, '\n')
	}
	for offset := 0; offset < len(payload); offset += chunkSize {
		_, _ = w.Write(payload[offset : offset+chunkSize])
	}
	require.Equal(t, payload, w.buf.Bytes())
	// Each byte is scanned once. Rescanning the unfinished line on every
	// chunk would scan about chunks/2 times as many.
	require.Equal(t, len(payload), scanned)
}

func TestSessionCaptureWriter_Chunking(t *testing.T) {
	const payload = "plain text\r\n\n{\"session_id\":\"session-123\"}\r\n{\"session_id\":\"session-456\"}\ntrailing"
	for chunkSize := 1; chunkSize <= len(payload); chunkSize++ {
		t.Run(fmt.Sprintf("chunk=%d", chunkSize), func(t *testing.T) {
			require := require.New(t)
			var dst bytes.Buffer
			var captured []string
			w := NewSessionCaptureWriter(&dst, func(sessionID string) {
				captured = append(captured, sessionID)
			}, nil)
			for offset := 0; offset < len(payload); offset += chunkSize {
				chunk := []byte(payload[offset:min(offset+chunkSize, len(payload))])
				n, err := w.Write(chunk)
				require.NoError(err)
				require.Equal(len(chunk), n)
			}
			w.Flush()
			require.Equal("session-123", w.SessionID())
			require.Equal([]string{"session-123"}, captured)
			require.Equal(payload, dst.String())
		})
	}
}

func TestSessionCaptureWriter_StopsBufferingAfterCapture(t *testing.T) {
	var dst bytes.Buffer
	var captured []string

	w := NewSessionCaptureWriter(&dst, func(sessionID string) {
		captured = append(captured, sessionID)
	}, nil)

	first := `{"type":"system","subtype":"init","session_id":"session-123"}` + "\n"
	_, err := w.Write([]byte(first))
	require.NoError(t, err)
	require.Equal(t, "session-123", w.SessionID())
	require.Equal(t, []string{"session-123"}, captured)
	require.Equal(t, 0, w.buf.Len())

	trailing := strings.Repeat("later output\n", 128)
	_, err = w.Write([]byte(trailing))
	require.NoError(t, err)
	require.Len(t, captured, 1, "callback fires only once")
	require.Equal(t, 0, w.buf.Len(), "buffer is not retained after capture")
	require.Equal(t, first+trailing, dst.String(), "destination receives full stream")
}

func TestSessionCaptureWriter_FlushCapturesPartialLine(t *testing.T) {
	var dst bytes.Buffer
	var captured string

	w := NewSessionCaptureWriter(&dst, func(sessionID string) {
		captured = sessionID
	}, nil)

	line := `{"type":"thread.started","thread_id":"thread-456"}`
	_, err := w.Write([]byte(line))
	require.NoError(t, err)
	require.Empty(t, w.SessionID(), "no newline yet, no capture")

	w.Flush()

	require.Equal(t, "thread-456", w.SessionID())
	require.Equal(t, "thread-456", captured)
}

func TestSessionCaptureWriter_NoSessionEvent(t *testing.T) {
	var dst bytes.Buffer
	w := NewSessionCaptureWriter(&dst, nil, nil)

	payload := "plain text output\nwith multiple lines\nbut no session\n"
	_, err := w.Write([]byte(payload))
	require.NoError(t, err)
	w.Flush()

	require.Empty(t, w.SessionID())
	require.Equal(t, payload, dst.String())
}
