package daemon

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"

	kitdaemon "go.kenn.io/kit/daemon"

	"go.kenn.io/roborev/internal/githook"
	"go.kenn.io/roborev/internal/storage"
)

// repairRegisteredHooks reconciles roborev-managed git hooks in registered
// repos against the running binary. Upgrades performed by older updaters or
// outside `roborev update` (install scripts, manual downloads) leave hooks
// pointing at a stale binary; repairing at daemon startup self-heals them
// because the post-upgrade daemon always runs the new binary.
func repairRegisteredHooks(ctx context.Context, repos []storage.Repo) {
	binary, err := daemonHookBinary()
	if errors.Is(err, errEphemeralDaemon) {
		return
	}
	if err != nil {
		log.Printf("Warning: hook repair skipped: %v", err)
		return
	}
	for _, repo := range repos {
		repairRepoHooksAtStartup(ctx, repo.RootPath, binary)
	}
}

var errEphemeralDaemon = errors.New("this daemon runs from a temporary build, so it can't write Git hooks")

// daemonHookBinary returns the roborev path the daemon bakes into hooks. A
// daemon run from `go run` or a test binary would bake an ephemeral path, so
// it returns errEphemeralDaemon instead.
func daemonHookBinary() (string, error) {
	if exe, err := os.Executable(); err != nil || kitdaemon.IsEphemeralExecutable(exe) {
		return "", errEphemeralDaemon
	}
	resolution, err := githook.ResolveRoborevPath("")
	if err != nil {
		return "", err
	}
	return resolution.Path, nil
}

func repairRepoHooksAtStartup(ctx context.Context, root, binaryPath string) {
	insideGitDir, err := githook.HooksInsideGitDir(ctx, root)
	if err != nil {
		// Registered repo may have been deleted; nothing to repair.
		return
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
