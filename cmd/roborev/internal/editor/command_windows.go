package editor

import (
	"context"
	"os/exec"

	"golang.org/x/sys/windows"
)

func shellCommand(ctx context.Context, editor, path string) *exec.Cmd {
	// Environment values cannot contain NUL, the only parse error.
	args, _ := windows.DecomposeCommandLine(editor)
	return exec.CommandContext(ctx, args[0], append(args[1:], path)...)
}
