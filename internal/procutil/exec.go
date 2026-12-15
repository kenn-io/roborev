package procutil

import (
	"context"
	"os/exec"

	"go.kenn.io/kit/pathenv"
)

// CommandContext refreshes PATH on a missing executable before constructing the command.
func CommandContext(ctx context.Context, name string, args ...string) *exec.Cmd {
	_, _ = pathenv.LookPath(name)
	return exec.CommandContext(ctx, name, args...)
}
