package clitest

import (
	"bytes"
	"errors"
	"io"
	"os"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/cmd/roborev/cli"
	"go.kenn.io/roborev/cmd/roborev/session"
)

// NOTE: Tests in this package mutate package-level variables (ServerAddr,
// PollStartInterval, PollMaxInterval) and environment variables (ROBOREV_DATA_DIR).
// Do not use t.Parallel() in this package as it will cause race conditions.

func CaptureStdout(t *testing.T, fn func()) string {
	t.Helper()

	origStdout := os.Stdout
	reader, writer, err := os.Pipe()
	require.NoError(t, err, "pipe stdout: %v")

	os.Stdout = writer
	defer func() { os.Stdout = origStdout }()
	defer reader.Close()
	defer writer.Close()

	outCh := make(chan string, 1)
	go func() {
		var buf bytes.Buffer
		if _, err := io.Copy(&buf, reader); err != nil {
			outCh <- ""
			return
		}
		outCh <- buf.String()
	}()

	fn()

	writer.Close()
	os.Stdout = origStdout
	output := <-outCh
	return output
}

func SetupIsolatedDataDir(t *testing.T) string {
	t.Helper()
	tmpDir := t.TempDir()
	t.Setenv("ROBOREV_DATA_DIR", tmpDir)
	return tmpDir
}

func CommandExitCode(err error) int {
	if exitErr, ok := errors.AsType[*cli.ExitError](err); ok {
		return exitErr.Code
	}
	return 1
}

func CaptureOutput(t *testing.T, fn func() error) string {
	t.Helper()
	// A regular file lets synchronous writers finish regardless of output size.
	f, err := os.CreateTemp(t.TempDir(), "stdout-*")
	require.NoError(t, err)
	old := os.Stdout
	os.Stdout = f

	defer func() {
		os.Stdout = old
		assert.NoError(t, f.Close())
	}()

	_ = fn()
	os.Stdout = old

	_, err = f.Seek(0, io.SeekStart)
	require.NoError(t, err)
	out, err := io.ReadAll(f)
	require.NoError(t, err)
	return string(out)
}

// CaptureStdoutStderr swaps both process streams, since CaptureStdout swaps stdout only.
func CaptureStdoutStderr(t *testing.T, fn func()) (string, string) {
	t.Helper()
	origOut, origErr := os.Stdout, os.Stderr
	outR, outW, err := os.Pipe()
	require.NoError(t, err)
	errR, errW, err := os.Pipe()
	require.NoError(t, err)
	read := func(r *os.File) <-chan string {
		ch := make(chan string, 1)
		go func() {
			var buf bytes.Buffer
			_, _ = io.Copy(&buf, r)
			ch <- buf.String()
		}()
		return ch
	}
	outCh, errCh := read(outR), read(errR)
	os.Stdout, os.Stderr = outW, errW
	defer func() {
		os.Stdout, os.Stderr = origOut, origErr
		_ = outR.Close()
		_ = errR.Close()
	}()
	fn()
	os.Stdout, os.Stderr = origOut, origErr
	_ = outW.Close()
	_ = errW.Close()
	return <-outCh, <-errCh
}

type CLIRun struct {
	Stdout string
	Stderr string
	Err    error
}

// NewRoot returns the root command with the flags, checks and error handling
// of the roborev binary, and only the given commands.
func NewRoot(commands ...*cobra.Command) *cobra.Command {
	root := session.NewRoot()
	root.AddCommand(commands...)
	cli.ConfigureErrors(root)
	return root
}

// RunCLI runs a root command the way main() does, applying the bounded exit wait after Execute.
func RunCLI(t *testing.T, root *cobra.Command, args ...string) CLIRun {
	t.Helper()
	var outBuf, errBuf bytes.Buffer
	root.SetOut(&outBuf)
	root.SetErr(&errBuf)
	root.SetArgs(args)
	var run CLIRun
	stdout, stderr := CaptureStdoutStderr(t, func() {
		run.Err = root.Execute()
		session.WaitCLIUse()
	})
	run.Stdout = stdout + outBuf.String()
	run.Stderr = stderr + errBuf.String()
	return run
}

func RunForStdout(t *testing.T, cmd *cobra.Command, args ...string) string {
	t.Helper()
	cmd.SetArgs(args)
	var err error
	out, stderr := CaptureStdoutStderr(t, func() { err = cmd.ExecuteContext(t.Context()) })
	require.NoError(t, err)
	assert.Empty(t, stderr)
	return out
}

// RequireExitCode asserts err is an *ExitError with the expected code.
func RequireExitCode(t *testing.T, err error, code int) {
	t.Helper()
	require.Error(t, err)
	var exitErr *cli.ExitError
	require.ErrorAs(t, err, &exitErr)
	assert.Equal(t, exitErr.Code, code)
}

type StreamOutputFunc func([]byte) (int, error)

func (f StreamOutputFunc) Write(p []byte) (int, error) { return f(p) }

func SetStdin(t *testing.T, data string) {
	t.Helper()
	input, err := os.CreateTemp(t.TempDir(), "stdin")
	require.NoError(t, err)
	t.Cleanup(func() { _ = input.Close() })
	_, err = input.WriteString(data)
	require.NoError(t, err)
	_, err = input.Seek(0, 0)
	require.NoError(t, err)
	original := os.Stdin
	os.Stdin = input
	t.Cleanup(func() { os.Stdin = original })
}
