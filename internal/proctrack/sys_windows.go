package proctrack

import (
	"errors"
	"fmt"
	"os/exec"

	"go.kenn.io/kit/processtree"
	"golang.org/x/sys/windows"
)

// errUnsupported reports the process table Windows memory sampling would need.
var errUnsupported = errors.New("process memory tracking is not supported on Windows")

const supported = true

// start starts the root in its own Job Object.
func (r *root) start(cmd *exec.Cmd) error {
	tree, err := processtree.New(cmd)
	if err != nil {
		return err
	}
	if err := tree.Start(); err != nil {
		_ = tree.Close()
		return err
	}
	r.tree = tree
	return nil
}

// kill stops whatever is still in the root's Job Object. It may be called again.
func (r *root) kill() error { return r.tree.Close() }

// waitExit blocks until pid has exited. The caller's unreaped command keeps a
// handle open, so the PID cannot name another process.
func waitExit(pid int) error {
	handle, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pid))
	if err != nil {
		return fmt.Errorf("open process %d: %w", pid, err)
	}
	defer func() { _ = windows.CloseHandle(handle) }()
	if _, err := windows.WaitForSingleObject(handle, windows.INFINITE); err != nil {
		return fmt.Errorf("wait for process %d: %w", pid, err)
	}
	return nil
}

func killIdentity(ident) error                           { return errUnsupported }
func readTable() (map[int]Proc, map[int]struct{}, error) { return nil, nil, errUnsupported }
func readProc(int) (Proc, error)                         { return Proc{}, errUnsupported }
