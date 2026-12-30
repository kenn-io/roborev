//go:build !linux && !darwin && !windows

package proctrack

import (
	"errors"
	"os/exec"
)

// errUnsupported reports a platform without process groups or a process table.
var errUnsupported = errors.New("process tracking is not supported on this platform")

const (
	supported         = false
	samplingSupported = false
)

type platformRoot struct{}

func (*platformRoot) start(*exec.Cmd) error              { return errUnsupported }
func (*platformRoot) kill(int) error                     { return errUnsupported }
func waitExit(int) error                                 { return errUnsupported }
func killIdentity(ident) error                           { return errUnsupported }
func readTable() (map[int]Proc, map[int]struct{}, error) { return nil, nil, errUnsupported }
func readProc(int) (Proc, error)                         { return Proc{}, errUnsupported }
