package githook

import (
	"context"
	"errors"
	"fmt"
	"os"

	gitrepo "go.kenn.io/kit/git/repo"
)

// AutoInstall upgrades outdated hooks and installs
// companion hooks (e.g. post-rewrite and pre-push when post-commit
// exists). It does NOT install hooks from scratch so that
// explicit uninstall-hook is respected. Like daemon startup repair, automatic
// maintenance must leave working-tree and external shared hooks alone.
func AutoInstall(ctx context.Context, repoPath string) {
	insideGitDir, err := HooksInsideGitDir(ctx, repoPath)
	if err != nil || !insideGitDir {
		return
	}
	hooksDir, err := gitrepo.HooksPath(ctx, repoPath)
	if err != nil {
		return
	}
	for _, name := range HookNames {
		marker := VersionMarker(name)
		if NeedsUpgradeInDir(hooksDir, name, marker) ||
			MissingInDir(hooksDir, name) {
			if err := InstallWithOptions(hooksDir, name, InstallOptions{KeepWorking: true}); err != nil {
				// Non-shell hooks are a persistent condition;
				// don't warn on every invocation.
				if !errors.Is(err, ErrNonShellHook) {
					fmt.Fprintf(os.Stderr,
						"Warning: auto-install %s hook: %v\n",
						name, err)
				}
			}
		}
	}
}
