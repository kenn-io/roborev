package launch

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/agent/agenttest"
)

type countingCloser struct {
	closed atomic.Int32
}

func (c *countingCloser) Close() error {
	c.closed.Add(1)
	return nil
}

func TestCloseOnContextDoneClosesOnCancel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		closer := &countingCloser{}
		stop := CloseOnContextDone(ctx, closer, nil)
		defer stop()

		cancel()
		synctest.Wait()

		require.Equal(t, int32(1), closer.closed.Load(), "expected closer to be closed after context cancellation")
	})
}

func TestCloseOnContextDoneStopPreventsClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		closer := &countingCloser{}
		stop := CloseOnContextDone(ctx, closer, nil)
		stop()
		cancel()
		synctest.Wait()

		require.Equal(t, int32(0), closer.closed.Load(), "closer should not be closed after stop()")
	})
}

func TestCloseOnContextDoneBackgroundIsNoop(t *testing.T) {
	closer := &countingCloser{}
	// The no-op branch needs a context whose Done channel is nil, which
	// t.Context() never has.
	stop := CloseOnContextDone(context.Background(), closer, nil) //nolint:usetesting // see above
	stop()

	require.Equal(t, int32(0), closer.closed.Load(), "background context should not close the closer")
}

func TestContextProcessError(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	tracker := &subprocessTracker{}
	tracker.canceledByContext.Store(true)

	require.NoError(t, contextProcessError(ctx, tracker, errors.New("agent failed"), nil), "real subprocess error should be preserved")
	require.ErrorIs(t, contextProcessError(ctx, tracker, exec.ErrWaitDelay, nil), context.Canceled, "expected context cancellation for wait delay")
	require.ErrorIs(t, contextProcessError(ctx, tracker, nil, fs.ErrClosed), context.Canceled, "expected context cancellation for closed pipe parse error")
	require.NoError(t, contextProcessError(ctx, tracker, errors.New("agent failed"), fs.ErrClosed), "real subprocess error should not be masked by closed pipe parse error")
	t.Run("supervisor-exit-143", func(t *testing.T) {
		agenttest.SkipIfWindows(t)
		err := exec.CommandContext(t.Context(), "sh", "-c", "exit 143").Run()
		require.ErrorIs(t, contextProcessError(ctx, tracker, err, nil), context.Canceled)
	})
}

func TestContextProcessErrorRunPathCancellation(t *testing.T) {
	agenttest.SkipIfWindows(t)

	prev := SubprocessWaitDelay
	SubprocessWaitDelay = 50 * time.Millisecond
	t.Cleanup(func() { SubprocessWaitDelay = prev })

	// Use a shell script (not a bare binary) to exercise the realistic
	// process tree: sh forks sleep as a child, so killing sh leaves an
	// orphan — matching what happens with real agent subprocesses.
	// The etxtbsy guard prevents Go 1.25's ETXTBSY probe from running
	// the full script in a second child process that is never killed.
	cmdPath := agenttest.WriteTempCommand(t, "#!/bin/sh\ncase \"$1\" in *etxtbsy*) exit 0;; esac\nsleep 5\n")
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond) //nolint:kennlint // deadlinetest: the deadline is the expected result; the script sleeps 5s, so only the context ends it
	defer cancel()

	cmd := exec.CommandContext(ctx, cmdPath)
	tracker := ConfigureSubprocess(t.Context(), cmd)

	err := cmd.Run()
	require.Error(t, err, "expected command cancellation")

	require.EqualError(t, contextProcessError(ctx, tracker, err, nil), context.DeadlineExceeded.Error(), "expected deadline exceeded")
}

func TestContextProcessErrorDoesNotMaskSignalExitAfterContextDone(t *testing.T) {
	agenttest.SkipIfWindows(t)

	ctx, cancel := context.WithCancel(t.Context())
	cmd := exec.CommandContext(ctx, "sh", "-c", "kill -KILL $$")
	tracker := ConfigureSubprocess(t.Context(), cmd)

	err := cmd.Run()
	require.Error(t, err, "expected signal exit")

	cancel()

	got := contextProcessError(ctx, tracker, err, nil)
	if got != nil {
		require.Equal(t, err, got, "signal exit should not be rewritten as context error")
	}
}

func TestConfigureSubprocessEnvironment(t *testing.T) {
	agenttest.SkipIfWindows(t)

	dir := t.TempDir()
	for _, tt := range []struct {
		name, script, want string
		env                []string
		dir                string
	}{
		{name: "sets GIT_OPTIONAL_LOCKS=0", script: "echo $GIT_OPTIONAL_LOCKS", want: "0\n"},
		{name: "tells the user's Agent Hook to stay quiet", script: "echo $" + HookSuppressEnv, want: "1\n"},
		{
			name: "preserves existing env", script: "echo $MY_TEST_VAR:$GIT_OPTIONAL_LOCKS", want: "hello:0\n",
			env: append(os.Environ(), "MY_TEST_VAR=hello"),
		},
		{name: "preserves PWD matching cmd.Dir", script: "echo $PWD", want: dir + "\n", dir: dir},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cmd := exec.CommandContext(t.Context(), "sh", "-c", tt.script)
			cmd.Env = tt.env
			cmd.Dir = tt.dir
			ConfigureSubprocess(t.Context(), cmd)

			out, err := cmd.Output()
			require.NoError(t, err)
			require.Equal(t, tt.want, string(out))
		})
	}
}

func TestConfigureCapabilityProbePreservesRelativeCommandPath(t *testing.T) {
	agenttest.SkipIfWindows(t)

	repoDir := t.TempDir()
	binDir := filepath.Join(repoDir, "bin")
	require.NoError(t, os.Mkdir(binDir, 0o755))
	commandPath := filepath.Join(binDir, "codex")
	require.NoError(t, os.WriteFile(commandPath, []byte("#!/bin/sh\necho probe-ok\n"), 0o755))
	t.Chdir(repoDir)

	cmd := exec.CommandContext(t.Context(), "./bin/codex", "--help")
	ConfigureCapabilityProbe(t.Context(), cmd)

	out, err := cmd.Output()
	require.NoError(t, err)
	require.Equal(t, "probe-ok\n", string(out))
	require.Equal(t, os.TempDir(), cmd.Dir)
}

func TestConfigureSubprocessDoesNotMarkCanceledWhenProcessAlreadyExited(t *testing.T) {
	agenttest.SkipIfWindows(t)

	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, "sh", "-c", "exit 0")
	tracker := ConfigureSubprocess(t.Context(), cmd)

	require.NoError(t, cmd.Run())
	require.NotNil(t, cmd.Cancel, "expected wrapped cancel")

	if err := cmd.Cancel(); !errors.Is(err, os.ErrProcessDone) {
		require.ErrorIs(t, err, os.ErrProcessDone, "expected os.ErrProcessDone, got %v", err)
	}
	require.False(t, tracker.canceledByContext.Load(), "tracker should stay false when cancel runs after process exit")
}

// TestContextPipeCloseClassifiesSIGPIPEWithoutKill covers the reap-before-
// kill ordering: the context-driven pipe close SIGPIPEs the process and
// Wait reaps it before the watcher's kill runs, so the kill returns
// os.ErrProcessDone and canceledByContext stays false. The pipe-close
// marker (closedPipeOnContext) is what lets contextProcessError still
// classify the SIGPIPE death as context termination.
func TestContextPipeCloseClassifiesSIGPIPEWithoutKill(t *testing.T) {
	agenttest.SkipIfWindows(t)

	// A real SIGPIPE death: Wait returns an ExitError with
	// "signal: broken pipe", the same shape as an agent killed by the
	// context-driven pipe close.
	cmd := exec.CommandContext(t.Context(), "sh", "-c", "kill -PIPE $$")
	runErr := cmd.Run()
	require.Error(t, runErr)
	require.Contains(t, runErr.Error(), "signal: broken pipe")

	synctest.Test(t, func(t *testing.T) {
		tracker := &subprocessTracker{}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		closer := &countingCloser{}
		stop := CloseOnContextDone(ctx, closer, tracker)
		defer stop()
		synctest.Wait()
		require.True(t, tracker.closedPipeOnContext.Load(),
			"the context-driven close must record itself on the tracker")
		require.False(t, tracker.canceledByContext.Load(),
			"sanity: the kill-based marker never fired in this ordering")

		require.ErrorIs(t, contextProcessError(ctx, tracker, runErr, nil), context.Canceled,
			"SIGPIPE after a context-driven pipe close is context termination")
	})
}
