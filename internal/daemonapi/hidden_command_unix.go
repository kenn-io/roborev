//go:build !windows

package daemonapi

import (
	"context"
	"os/exec"

	"go.kenn.io/roborev/internal/procutil"
)

// HiddenCommand returns procutil.CommandContext(ctx, name, arg...). Console windows are a
// Windows-only concern.
func HiddenCommand(ctx context.Context, name string, arg ...string) *exec.Cmd {
	return procutil.CommandContext(ctx, name, arg...)
}
