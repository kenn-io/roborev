package launch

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

	"go.kenn.io/roborev/internal/agent/agenttest"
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

func TestRunStreamingCLIPreservesOutputWhenParentExitsFirst(t *testing.T) {
	cmdPath, finishedFile := commandWithHeldStdout(t)
	result, err := RunStreamingCLI(t.Context(), StreamingCLISpec{
		Name:    "test",
		Command: cmdPath,
		Parse: func(r io.Reader, sw *SyncWriter) (string, error) {
			waitForStreamClose(t, r)
			data, readErr := io.ReadAll(r)
			return string(data), readErr
		},
	})
	require.NoError(t, err)
	require.NoError(t, result.WaitErr)
	require.NoError(t, result.ParseErr)
	assert.Equal(t, "complete\n", result.Result)
	assert.NoFileExists(t, finishedFile)
}

func TestRunBufferedCLIPreservesOutputWhenParentExitsFirst(t *testing.T) {
	cmdPath, finishedFile := commandWithHeldStdout(t)
	prev := SubprocessWaitDelay
	SubprocessWaitDelay = StreamingCLIWaitDelay
	t.Cleanup(func() { SubprocessWaitDelay = prev })
	result := RunBufferedCLI(t.Context(), BufferedCLISpec{Command: cmdPath})
	require.NoError(t, result.RunErr)
	assert.Equal(t, "complete\n", result.Stdout)
	assert.NoFileExists(t, finishedFile)
}

func commandWithHeldStdout(t *testing.T) (string, string) {
	t.Helper()
	agenttest.SkipIfWindows(t)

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

	cmdPath := agenttest.WriteTempCommand(t, fmt.Sprintf(`#!/bin/sh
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
	return cmdPath, finishedFile
}

// The parser reads only after the command has exited, so the runner must
// hold output that fills one pipe buffer and output much larger than one.
func TestRunStreamingCLIPreservesOutputWhenParserIsSlow(t *testing.T) {
	agenttest.SkipIfWindows(t)

	for _, size := range []int{65536, 2097152} {
		t.Run(fmt.Sprintf("%d bytes", size), func(t *testing.T) {
			cmdPath := agenttest.WriteTempCommand(t, fmt.Sprintf(`#!/bin/sh
case "$1" in *etxtbsy*) exit 0;; esac
dd if=/dev/zero bs=%d count=1 2>/dev/null
`, size))
			result, err := RunStreamingCLI(t.Context(), StreamingCLISpec{
				Name:    "test",
				Command: cmdPath,
				Parse: func(r io.Reader, sw *SyncWriter) (string, error) {
					waitForStreamClose(t, r)
					data, readErr := io.ReadAll(r)
					return string(data), readErr
				},
			})

			require.NoError(t, err)
			require.NoError(t, result.WaitErr)
			require.NoError(t, result.ParseErr)
			assert.Equal(t, string(make([]byte, size)), result.Result)
		})
	}
}

func TestRunStreamingCLIPreservesWaitErrWhenContextCancelsAfterParse(t *testing.T) {
	agenttest.SkipIfWindows(t)

	cmdPath := agenttest.WriteTempCommand(t, "#!/bin/sh\ncase \"$1\" in *etxtbsy*) exit 0;; esac\nprintf 'ok\\n'\nexit 1\n")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	result, err := RunStreamingCLI(ctx, StreamingCLISpec{
		Name:    "test",
		Command: cmdPath,
		Parse: func(r io.Reader, sw *SyncWriter) (string, error) {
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
