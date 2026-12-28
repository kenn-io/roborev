package proctrack

import (
	"errors"
	"fmt"
	"os"
	"os/exec"

	"go.kenn.io/kit/processtree"
)

// errUnsupported reports the process table Windows memory sampling would need.
var errUnsupported = errors.New("process memory tracking is not supported on Windows")

const (
	supported         = true
	samplingSupported = false
)

type platformRoot struct {
	tree *processtree.Tree // the root's Job Object
}

// start starts the root in its own Job Object.
func (r *platformRoot) start(cmd *exec.Cmd) error {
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
func (r *platformRoot) kill(int) error { return r.tree.Close() }

// waitExit blocks until pid has exited. The caller's unreaped command keeps a
// handle open, so the PID cannot name another process.
func waitExit(pid int) error {
	proc, err := os.FindProcess(pid)
	if err != nil {
		return fmt.Errorf("open process %d: %w", pid, err)
	}
	if _, err := proc.Wait(); err != nil {
		return fmt.Errorf("wait for process %d: %w", pid, err)
	}
	return nil
}

func killIdentity(ident) error                           { return errUnsupported }
func readTable() (map[int]Proc, map[int]struct{}, error) { return nil, nil, errUnsupported }
func readProc(int) (Proc, error)                         { return Proc{}, errUnsupported }
