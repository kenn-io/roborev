//go:build !windows

package lifecycle

import (
	"context"

	kitdaemon "go.kenn.io/kit/daemon"
)

func StartDetachedDaemon(ctx context.Context, opts DetachedDaemonOptions) error {
	return kitdaemon.StartDetached(ctx, kitdaemon.StartDetachedOptions{
		Executable:      opts.Executable,
		Args:            opts.Args,
		Dir:             opts.Dir,
		Env:             opts.Env,
		Stdout:          opts.Stdout,
		Stderr:          opts.Stderr,
		RefuseEphemeral: opts.RefuseEphemeral,
		Exited:          opts.Exited,
	})
}
