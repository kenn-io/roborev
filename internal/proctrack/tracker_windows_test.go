package proctrack

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows"
)

// The test binary doubles as a program that starts a helper sharing its output,
// writes both PIDs to a file, and sleeps.
func TestMain(m *testing.M) {
	switch os.Getenv("PROCTRACK_HELPER") {
	case "":
		os.Exit(m.Run())
	case "program":
		exe, err := os.Executable()
		if err != nil {
			os.Exit(2)
		}
		// The helper outlives this process unless the scope stops it.
		helper := exec.CommandContext(context.Background(), exe)
		helper.Env = append(os.Environ(), "PROCTRACK_HELPER=sleep")
		helper.Stdout, helper.Stderr = os.Stdout, os.Stderr
		if err := helper.Start(); err != nil {
			os.Exit(2)
		}
		pidFile := os.Getenv("PROCTRACK_PIDFILE")
		pids := fmt.Sprintf("%d %d", os.Getpid(), helper.Process.Pid)
		if err := os.WriteFile(pidFile+".tmp", []byte(pids), 0o600); err != nil {
			os.Exit(2)
		}
		if err := os.Rename(pidFile+".tmp", pidFile); err != nil {
			os.Exit(2)
		}
	}
	time.Sleep(time.Minute)
	os.Exit(0)
}

// openProcess holds pid open, so a later check cannot see a reused PID.
func openProcess(t *testing.T, pid int) windows.Handle {
	t.Helper()
	handle, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_TERMINATE, false, uint32(pid))
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = windows.TerminateProcess(handle, 1)
		_ = windows.CloseHandle(handle)
	})
	return handle
}

func TestCancelStopsHelper(t *testing.T) {
	ctx, scope := New(t.Context(), 0)
	t.Cleanup(func() { assert.NoError(t, scope.Close()) })
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	exe, err := os.Executable()
	require.NoError(t, err)
	pidFile := filepath.Join(t.TempDir(), "pids")
	cmd := exec.CommandContext(ctx, exe)
	cmd.Env = append(os.Environ(), "PROCTRACK_HELPER=program", "PROCTRACK_PIDFILE="+pidFile)
	var out bytes.Buffer
	cmd.Stdout = &out
	// Without it, a surviving helper holds the output open until it exits.
	cmd.WaitDelay = 5 * time.Second
	proc, err := Start(ctx, cmd)
	require.NoError(t, err)

	var program, helper int
	// Wall clock: the PIDs come from a subprocess.
	require.Eventually(t, func() bool {
		data, err := os.ReadFile(pidFile)
		if err != nil {
			return false
		}
		_, err = fmt.Sscan(string(data), &program, &helper)
		return err == nil
	}, 30*time.Second, 10*time.Millisecond)
	handles := map[string]windows.Handle{
		"program": openProcess(t, program),
		"helper":  openProcess(t, helper),
	}

	cancel()
	require.Error(t, proc.Wait())

	for name, handle := range handles {
		state, err := windows.WaitForSingleObject(handle, 5000)
		require.NoError(t, err)
		assert.Equal(t, uint32(windows.WAIT_OBJECT_0), state, "%s still running", name)
	}
}
