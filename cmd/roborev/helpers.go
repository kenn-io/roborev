package main

import (
	"context"
	"errors"
	"fmt"
	"os"

	gitrepo "go.kenn.io/kit/git/repo"

	"go.kenn.io/roborev/internal/git"
	"go.kenn.io/roborev/internal/githook"
)

func shortRef(ref string) string {
	return git.ShortRef(ref)
}

// resolveReasoningWithFast returns the effective reasoning value, applying
// the --fast shorthand only when --reasoning wasn't explicitly set.
func resolveReasoningWithFast(reasoning string, fast bool, reasoningExplicitlySet bool) string {
	if fast && !reasoningExplicitlySet {
		return "fast"
	}
	return reasoning
}

// autoInstallHooks upgrades outdated hooks and installs
// companion hooks (e.g. post-rewrite and pre-push when post-commit
// exists). It does NOT install hooks from scratch so that
// explicit uninstall-hook is respected. Like daemon startup repair, automatic
// maintenance must leave working-tree and external shared hooks alone.
func autoInstallHooks(ctx context.Context, repoPath string) {
	insideGitDir, err := githook.HooksInsideGitDir(ctx, repoPath)
	if err != nil || !insideGitDir {
		return
	}
	hooksDir, err := gitrepo.HooksPath(ctx, repoPath)
	if err != nil {
		return
	}
	for _, name := range githook.HookNames {
		marker := githook.VersionMarker(name)
		if githook.NeedsUpgradeInDir(hooksDir, name, marker) ||
			githook.MissingInDir(hooksDir, name) {
			if err := githook.Install(hooksDir, name, false); err != nil {
				// Non-shell hooks are a persistent condition;
				// don't warn on every invocation.
				if !errors.Is(err, githook.ErrNonShellHook) {
					fmt.Fprintf(os.Stderr,
						"Warning: auto-install %s hook: %v\n",
						name, err)
				}
			}
		}
	}
}
