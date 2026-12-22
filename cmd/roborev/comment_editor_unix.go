//go:build !windows

package main

import (
	"context"
	"os/exec"
)

func editorCommand(ctx context.Context, editor, path string) *exec.Cmd {
	// Keep the draft path out of the shell command.
	return exec.CommandContext(ctx, "sh", "-c", editor+` "$@"`, editor, path)
}
