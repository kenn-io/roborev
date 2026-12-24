package procutil

import (
	"context"
	"errors"
	"os/exec"

	"go.kenn.io/kit/pathenv"
)

// CommandContext retries a missing executable after refreshing PATH.
func CommandContext(ctx context.Context, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...)
	if errors.Is(cmd.Err, exec.ErrNotFound) {
		if _, err := pathenv.LookPath(name); err == nil {
			cmd = exec.CommandContext(ctx, name, args...)
		} else {
			cmd.Err = err
		}
	}
	return cmd
}
