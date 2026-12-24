package launch

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync"
	"time"

	"go.kenn.io/roborev/internal/proctrack"
	"go.kenn.io/roborev/internal/procutil"
)

// Give os/exec a short output-drain window, then close descriptors inherited
// by descendants so they cannot keep an exited agent's stream open.
const StreamingCLIWaitDelay = 250 * time.Millisecond

// streamingBuffer lets os/exec drain the process pipe without waiting for the
// parser. That keeps WaitDelay focused on descriptors held by descendants.
// Unread output can grow with agent bursts; parser speed must not turn valid
// output into an agent failure.
type streamingBuffer struct {
	mu     sync.Mutex
	ready  *sync.Cond
	buf    bytes.Buffer
	closed bool
}

func NewStreamingBuffer() *streamingBuffer {
	b := &streamingBuffer{}
	b.ready = sync.NewCond(&b.mu)
	return b
}

func (b *streamingBuffer) Read(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	for b.buf.Len() == 0 && !b.closed {
		b.ready.Wait()
	}
	if b.buf.Len() == 0 {
		return 0, io.EOF
	}
	return b.buf.Read(p)
}

func (b *streamingBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.closed {
		return 0, io.ErrClosedPipe
	}
	n, err := b.buf.Write(p)
	b.ready.Signal()
	return n, err
}

func (b *streamingBuffer) Close() error {
	b.mu.Lock()
	b.closed = true
	b.ready.Broadcast()
	b.mu.Unlock()
	return nil
}

type StreamingCLISpec struct {
	Name          string
	Command       string
	Args          []string
	Dir           string
	Env           []string
	Cancel        func() error
	Stdin         io.Reader
	Output        io.Writer
	StreamStderr  bool
	CaptureStdout bool
	DrainStdout   bool
	Parse         func(io.Reader, *SyncWriter) (string, error)
}

type StreamingCLIResult struct {
	Result   string
	ParseErr error
	WaitErr  error
	Stderr   string
	Stdout   string
}

func RunStreamingCLI(ctx context.Context, spec StreamingCLISpec) (StreamingCLIResult, error) {
	var result StreamingCLIResult

	cmd := procutil.CommandContext(ctx, spec.Command, spec.Args...)
	if spec.Cancel != nil {
		cmd.Cancel = spec.Cancel
	}
	cmd.Dir = spec.Dir
	if spec.Env != nil {
		cmd.Env = append([]string(nil), spec.Env...)
	}
	cmd.Stdin = spec.Stdin
	tracker := ConfigureSubprocess(ctx, cmd)
	cmd.WaitDelay = StreamingCLIWaitDelay

	sw := NewSyncWriter(spec.Output)

	var stderrBuf bytes.Buffer
	cmd.Stderr = &stderrBuf
	if spec.StreamStderr && sw != nil {
		cmd.Stderr = io.MultiWriter(&stderrBuf, sw)
	}

	stdout := NewStreamingBuffer()
	defer stdout.Close()
	cmd.Stdout = stdout

	stopClosingPipe := CloseOnContextDone(ctx, stdout, tracker)
	defer stopClosingPipe()

	var startOpts []proctrack.StartOption
	if spec.Cancel != nil {
		startOpts = append(startOpts, proctrack.WithStop(func() { _ = spec.Cancel() }))
	}
	proc, err := proctrack.Start(ctx, cmd, startOpts...)
	if err != nil {
		return result, fmt.Errorf("start %s: %w", spec.Name, err)
	}

	var waitErr error
	waitDone := make(chan struct{})
	go func() {
		waitErr = proc.Wait()
		_ = stdout.Close()
		close(waitDone)
	}()

	reader := io.Reader(stdout)
	var stdoutBuf bytes.Buffer
	if spec.CaptureStdout {
		reader = io.TeeReader(stdout, &stdoutBuf)
	}

	result.Result, result.ParseErr = spec.Parse(reader, sw)

	if spec.DrainStdout {
		if spec.CaptureStdout {
			_, _ = io.Copy(&stdoutBuf, stdout)
		} else {
			_, _ = io.Copy(io.Discard, stdout)
		}
	}

	<-waitDone
	result.WaitErr = waitErr
	result.Stderr = stderrBuf.String()
	result.Stdout = stdoutBuf.String()

	if ctxErr := contextProcessError(ctx, tracker, result.WaitErr, result.ParseErr); ctxErr != nil {
		return result, ctxErr
	}
	if result.WaitErr == nil {
		if ctxErr := contextProcessError(ctx, tracker, nil, result.ParseErr); ctxErr != nil {
			return result, ctxErr
		}
	}
	// A descendant-held descriptor is not an agent failure when the direct
	// process exited successfully and all available output was consumed.
	if successfulExitWithHeldPipe(cmd, result.WaitErr) {
		result.WaitErr = nil
	}

	return result, nil
}

func successfulExitWithHeldPipe(cmd *exec.Cmd, err error) bool {
	return errors.Is(err, exec.ErrWaitDelay) && cmd.ProcessState.Success()
}

func ParsePlainTextOutput(r io.Reader, sw *SyncWriter) (string, error) {
	var buf strings.Builder
	if sw == nil {
		_, err := io.Copy(&buf, r)
		return strings.TrimSpace(buf.String()), err
	}
	_, err := io.Copy(io.MultiWriter(&buf, sw), r)
	return strings.TrimSpace(buf.String()), err
}

type BufferedCLISpec struct {
	Command        string
	Args           []string
	Dir            string
	Env            []string
	Stdin          io.Reader
	Output         io.Writer
	StreamStdout   bool
	StreamStderr   bool
	SubprocessOpts []SubprocessOption
}

type bufferedCLIResult struct {
	Stdout string
	Stderr string
	RunErr error
	CtxErr error
}

func RunBufferedCLI(ctx context.Context, spec BufferedCLISpec) bufferedCLIResult {
	cmd := procutil.CommandContext(ctx, spec.Command, spec.Args...)
	cmd.Dir = spec.Dir
	if spec.Env != nil {
		cmd.Env = append([]string(nil), spec.Env...)
	}
	cmd.Stdin = spec.Stdin
	tracker := ConfigureSubprocess(ctx, cmd, spec.SubprocessOpts...)

	var stdoutBuf, stderrBuf bytes.Buffer
	cmd.Stdout = &stdoutBuf
	cmd.Stderr = &stderrBuf
	if sw := NewSyncWriter(spec.Output); sw != nil {
		if spec.StreamStdout {
			cmd.Stdout = io.MultiWriter(&stdoutBuf, sw)
		}
		if spec.StreamStderr {
			cmd.Stderr = io.MultiWriter(&stderrBuf, sw)
		}
	}

	runErr := proctrack.Run(ctx, cmd)
	var ctxErr error
	if runErr != nil {
		ctxErr = contextProcessError(ctx, tracker, runErr, nil)
		// A descendant can keep the output pipes open after a successful exit.
		if ctxErr == nil && successfulExitWithHeldPipe(cmd, runErr) {
			runErr = nil
		}
	}
	return bufferedCLIResult{
		Stdout: stdoutBuf.String(),
		Stderr: stderrBuf.String(),
		RunErr: runErr,
		CtxErr: ctxErr,
	}
}
