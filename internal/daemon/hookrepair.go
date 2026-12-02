package daemon

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"

	kitdaemon "go.kenn.io/kit/daemon"
	gitrepo "go.kenn.io/kit/git/repo"

	"go.kenn.io/roborev/internal/githook"
	"go.kenn.io/roborev/internal/storage"
)

// repairRegisteredHooks warns of lost post-commit hooks in registered repos
// and, when repair is true, reconciles managed hooks against the running binary.
// Upgrades performed by older updaters or
// outside `roborev update` (install scripts, manual downloads) leave hooks
// pointing at a stale binary; repairing at daemon startup self-heals them
// because the post-upgrade daemon always runs the new binary.
func repairRegisteredHooks(ctx context.Context, repos []storage.Repo, repair bool) {
	// A daemon run from `go run` or a test binary would bake an ephemeral
	// path into hooks; leave hooks alone in that case.
	exe, err := os.Executable()
	if err != nil {
		log.Printf("Warning: hook repair skipped: %v", err)
		return
	}
	if kitdaemon.IsEphemeralExecutable(exe) {
		return
	}
	resolution, err := githook.ResolveRoborevPath("")
	if err != nil {
		log.Printf("Warning: hook repair skipped: %v", err)
		return
	}
	for _, repo := range repos {
		if repair {
			repairRepoHooksAtStartup(ctx, repo.RootPath, resolution.Path)
		} else if warning := lostPostCommitWarning(ctx, repo.RootPath); warning != "" {
			log.Print(warning)
		}
	}
}

func lostPostCommitWarning(ctx context.Context, root string) string {
	hooksDir, err := gitrepo.HooksPath(ctx, root)
	if err == nil && githook.NotInstalledInDir(hooksDir, "post-commit") &&
		(githook.ManagedInDir(hooksDir, "post-rewrite") || githook.ManagedInDir(hooksDir, "pre-push")) {
		hookPath := filepath.Join(hooksDir, "post-commit")
		if _, err := os.Lstat(hookPath); os.IsNotExist(err) {
			return fmt.Sprintf("Warning: missing post-commit hook in %s -- commits are not queued for review when made; run 'roborev init' to install", root)
		}
		if _, err := os.Stat(hookPath); os.IsNotExist(err) {
			return fmt.Sprintf("Warning: post-commit hook in %s is a dangling symlink -- commits are not queued for review when made; restore the hook-manager target directory or repair the link, then run 'roborev init'", root)
		}
		return fmt.Sprintf("Warning: post-commit hook in %s has no RoboRev text; check hook-manager setup or run 'roborev init' and follow its instructions", root)
	}
	return ""
}

func repairRepoHooksAtStartup(ctx context.Context, root, binaryPath string) {
	insideGitDir, err := githook.HooksInsideGitDir(ctx, root)
	if err != nil {
		// Registered repo may have been deleted; nothing to repair.
		return
	}
	if warning := lostPostCommitWarning(ctx, root); warning != "" {
		log.Print(warning)
	}
	if !insideGitDir {
		// The hooks directory or a hook symlink points outside Git metadata,
		// or a symlink cannot be resolved. Leave user-managed files alone.
		for _, warning := range ReadOnlyHookWarnings(ctx, root, binaryPath) {
			log.Print(warning)
		}
		return
	}
	if _, err := githook.RepairRepoHooks(ctx, root, binaryPath); err != nil {
		log.Printf("Warning: failed to repair hooks in %s: %v", root, err)
	}
	if githook.Missing(ctx, root, "post-rewrite") {
		log.Printf("Warning: missing post-rewrite hook in %s -- run 'roborev init' to install", root)
	}
	if githook.Missing(ctx, root, "pre-push") {
		log.Printf("Warning: missing pre-push hook in %s -- run 'roborev init' to install", root)
	}
}

// ReadOnlyHookWarnings collects hook diagnostics without writing anything:
// outdated version markers, hooks baked with a binary other than binaryPath,
// and missing companion hooks. The daemon logs them for repos whose hooks
// directory it must not write; the doctor command reports them for the
// current repo.
func ReadOnlyHookWarnings(ctx context.Context, root, binaryPath string) []string {
	var warnings []string
	if githook.NeedsUpgrade(ctx, root, "post-commit", githook.PostCommitVersionMarker) {
		warnings = append(warnings,
			fmt.Sprintf("Warning: outdated post-commit hook in %s -- run 'roborev init' to upgrade", root))
	} else if githook.HookBinaryStale(ctx, root, "post-commit", binaryPath) {
		warnings = append(warnings,
			fmt.Sprintf("Warning: post-commit hook in %s points at a stale roborev binary -- run 'roborev init' to update it", root))
	}
	if githook.NeedsUpgrade(ctx, root, "post-rewrite", githook.PostRewriteVersionMarker) ||
		githook.Missing(ctx, root, "post-rewrite") {
		warnings = append(warnings,
			fmt.Sprintf("Warning: missing or outdated post-rewrite hook in %s -- run 'roborev init' to install", root))
	} else if githook.HookBinaryStale(ctx, root, "post-rewrite", binaryPath) {
		warnings = append(warnings,
			fmt.Sprintf("Warning: post-rewrite hook in %s points at a stale roborev binary -- run 'roborev init' to update it", root))
	}
	if githook.NeedsUpgrade(ctx, root, "pre-push", githook.PrePushVersionMarker) ||
		githook.Missing(ctx, root, "pre-push") {
		warnings = append(warnings,
			fmt.Sprintf("Warning: missing or outdated pre-push hook in %s -- run 'roborev init' to install", root))
	} else if githook.HookBinaryStale(ctx, root, "pre-push", binaryPath) {
		warnings = append(warnings,
			fmt.Sprintf("Warning: pre-push hook in %s points at a stale roborev binary -- run 'roborev init' to update it", root))
	}
	return warnings
}
