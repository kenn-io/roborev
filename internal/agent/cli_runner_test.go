package agent

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// waitForStreamClose holds the parser until the runner closes stdout, which
// happens only after cmd.Wait returns and any WaitDelay has run.
func waitForStreamClose(t *testing.T, r io.Reader) {
	t.Helper()
	stream, ok := r.(*streamingBuffer)
	require.True(t, ok, "parser reader is %T, want *streamingBuffer", r)
	stream.mu.Lock()
	for !stream.closed {
		stream.ready.Wait()
	}
	stream.mu.Unlock()
}

func TestStreamingRedactionAcrossWrites(t *testing.T) {
	var output strings.Builder
	writer := newRedactingWriter(&output, []string{"fixture-secret", `quoted"secret`})
	for _, part := range []string{"start fixt", "ure-", "secret and quoted", `\"sec`, "ret end"} {
		_, err := writer.Write([]byte(part))
		require.NoError(t, err)
	}
	require.NoError(t, writer.Close())
	assert.Equal(t, "start [REDACTED] and [REDACTED] end", output.String())
}

func TestRunStreamingCLIPreservesOutputWhenParentExitsFirst(t *testing.T) {
	skipIfWindows(t)

	dir := t.TempDir()
	pidFile := filepath.Join(dir, "descendant.pid")
	finishedFile := filepath.Join(dir, "descendant.done")
	t.Cleanup(func() {
		data, err := os.ReadFile(pidFile)
		if err != nil {
			return
		}
		if pid, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil {
			if proc, err := os.FindProcess(pid); err == nil {
				_ = proc.Kill()
			}
		}
	})

	cmdPath := writeTempCommand(t, fmt.Sprintf(`#!/bin/sh
case "$1" in *etxtbsy*) exit 0;; esac
(
	sleep 30 &
	child=$!
	printf '%%s\n' "$child" > %q
	if wait "$child"; then
		: > %q
	fi
) &
while [ ! -s %q ]; do sleep 0.01; done
printf 'complete\n'
exit 0
`, pidFile, finishedFile, pidFile))
	result, err := runStreamingCLI(t.Context(), streamingCLISpec{
		Name:    "test",
		Command: cmdPath,
		Parse: func(r io.Reader, sw *syncWriter) (string, error) {
			waitForStreamClose(t, r)
			data, readErr := io.ReadAll(r)
			return string(data), readErr
		},
	})

	require.NoError(t, err)
	require.NoError(t, result.WaitErr)
	require.NoError(t, result.ParseErr)
	assert.Equal(t, "complete\n", result.Result)
	assert.NoFileExists(t, finishedFile,
		"runner waited for a descendant-held stdout pipe")
}

func TestRunStreamingCLIPreservesOutputWhenParserIsSlow(t *testing.T) {
	skipIfWindows(t)

	cmdPath := writeTempCommand(t, `#!/bin/sh
case "$1" in *etxtbsy*) exit 0;; esac
dd if=/dev/zero bs=65536 count=1 2>/dev/null
`)
	result, err := runStreamingCLI(t.Context(), streamingCLISpec{
		Name:    "test",
		Command: cmdPath,
		Parse: func(r io.Reader, sw *syncWriter) (string, error) {
			waitForStreamClose(t, r)
			data, readErr := io.ReadAll(r)
			return string(data), readErr
		},
	})

	require.NoError(t, err)
	require.NoError(t, result.WaitErr)
	require.NoError(t, result.ParseErr)
	resultLen := len(result.Result)
	assert.Equal(t, 65536, resultLen)
}

func TestRunStreamingCLIPreservesLargeOutputBurst(t *testing.T) {
	skipIfWindows(t)

	cmdPath := writeTempCommand(t, `#!/bin/sh
case "$1" in *etxtbsy*) exit 0;; esac
dd if=/dev/zero bs=2097152 count=1 2>/dev/null
`)
	result, err := runStreamingCLI(t.Context(), streamingCLISpec{
		Name:    "test",
		Command: cmdPath,
		Parse: func(r io.Reader, sw *syncWriter) (string, error) {
			waitForStreamClose(t, r)
			data, readErr := io.ReadAll(r)
			return string(data), readErr
		},
	})

	require.NoError(t, err)
	require.NoError(t, result.WaitErr)
	require.NoError(t, result.ParseErr)
	assert.Equal(t, string(make([]byte, 2097152)), result.Result)
}

func TestRunStreamingCLIPreservesWaitErrWhenContextCancelsAfterParse(t *testing.T) {
	skipIfWindows(t)

	cmdPath := writeTempCommand(t, "#!/bin/sh\ncase \"$1\" in *etxtbsy*) exit 0;; esac\nprintf 'ok\\n'\nexit 1\n")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	result, err := runStreamingCLI(ctx, streamingCLISpec{
		Name:    "test",
		Command: cmdPath,
		Parse: func(r io.Reader, sw *syncWriter) (string, error) {
			data, readErr := io.ReadAll(r)
			require.NoError(t, readErr)
			cancel()
			return string(data), fs.ErrClosed
		},
	})

	require.NoError(t, err)
	require.Error(t, result.WaitErr)
	assert.Equal(t, "ok\n", result.Result)
	require.ErrorIs(t, result.ParseErr, fs.ErrClosed)
	assert.Contains(t, result.WaitErr.Error(), "exit status 1")
}
