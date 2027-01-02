//go:build linux || darwin

package proctrack

import (
	"errors"
	"os/exec"
	"runtime"
	"syscall"
)

const (
	supported         = true
	samplingSupported = true
)

type platformRoot struct{}

// start starts the root in its own process group.
func (*platformRoot) start(cmd *exec.Cmd) error {
	setProcessGroup(cmd)
	return cmd.Start()
}

// kill stops the root's process group.
func (*platformRoot) kill(pid int) error { return killGroup(pid) }

func setProcessGroup(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
	cmd.SysProcAttr.Pgid = 0
}

// killGroup is a variable so tests can record which groups are signaled.
var killGroup = func(pgid int) error {
	err := syscall.Kill(-pgid, syscall.SIGKILL)
	if errors.Is(err, syscall.ESRCH) {
		return nil
	}
	// macOS reports EPERM when only the exited group leader is left.
	if runtime.GOOS == "darwin" && errors.Is(err, syscall.EPERM) {
		return nil
	}
	return err
}
