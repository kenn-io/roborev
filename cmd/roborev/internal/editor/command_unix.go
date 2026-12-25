//go:build !windows

package editor

import (
	"context"
	"os/exec"
)

func shellCommand(ctx context.Context, editor, path string) *exec.Cmd {
	// Keep the draft path out of the shell command.
	return exec.CommandContext(ctx, "sh", "-c", editor+` "$@"`, editor, path)
}
