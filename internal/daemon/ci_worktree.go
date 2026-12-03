package daemon

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	gitworktree "go.kenn.io/kit/git/worktree"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/procutil"
)

// The CI names and on-disk markers are also used by opt-in local exact
// checkouts, so both paths share startup recovery without a layout migration.
const (
	ciWorktreeDirName    = "ci-worktrees"
	ciWorktreePrefix     = "roborev-ci-"
	ciWorktreeRepoMarker = "roborev-ci-parent"
)

var (
	// ciWorktreeGitOpTimeout bounds each git worktree remove/prune subprocess
	// during background stale-worktree cleanup so a stalled repo cannot hang
	// cleanup or daemon shutdown.
	ciWorktreeGitOpTimeout  = 30 * time.Second
	removeStaleCIWorktreeFn = removeStaleCIWorktree
)

func ciWorktreeParentDir() string {
	return filepath.Join(config.DataDir(), ciWorktreeDirName)
}

// ciWorktreeRepoDir returns the parent directory for a CI worktree, grouped
// by the owning repository (<dataDir>/ci-worktrees/<repo>). Nesting the
// generated worktree under a repo-named component lets downstream tooling
// attribute the review session to the repository instead of the worktree's
// generated leaf name. Falls back to the flat parent when repoPath has no
// usable basename.
func ciWorktreeRepoDir(repoPath string) string {
	parent := ciWorktreeParentDir()
	slug := filepath.Base(strings.TrimSpace(repoPath))
	if slug == "" || slug == "." || slug == string(filepath.Separator) {
		return parent
	}
	return filepath.Join(parent, slug)
}

func writeCIWorktreeMarker(worktreeDir, repoPath string) error {
	repoPath = strings.TrimSpace(repoPath)
	if repoPath == "" {
		return errors.New("repo path must not be empty")
	}
	markerPath, err := ciWorktreeMarkerPath(worktreeDir)
	if err != nil {
		return err
	}
	return os.WriteFile(
		markerPath,
		[]byte(canonicalPath(repoPath)+"\n"),
		0o600,
	)
}

func readCIWorktreeMarker(worktreeDir string) (string, error) {
	markerPath, err := ciWorktreeMarkerPath(worktreeDir)
	if err != nil {
		return "", err
	}
	data, err := os.ReadFile(markerPath)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(data)), nil
}

func ciWorktreeMarkerPath(worktreeDir string) (string, error) {
	gitDir, err := linkedWorktreeGitDir(worktreeDir)
	if err != nil {
		return "", err
	}
	return filepath.Join(gitDir, ciWorktreeRepoMarker), nil
}

func linkedWorktreeGitDir(worktreeDir string) (string, error) {
	data, err := os.ReadFile(filepath.Join(worktreeDir, ".git"))
	if err != nil {
		return "", err
	}
	line := strings.TrimSpace(string(data))
	const prefix = "gitdir:"
	if !strings.HasPrefix(line, prefix) {
		return "", fmt.Errorf("worktree %s has unsupported .git file", worktreeDir)
	}
	gitDir := strings.TrimSpace(strings.TrimPrefix(line, prefix))
	if gitDir == "" {
		return "", fmt.Errorf("worktree %s has empty gitdir", worktreeDir)
	}
	if !filepath.IsAbs(gitDir) {
		gitDir = filepath.Join(worktreeDir, gitDir)
	}
	return filepath.Clean(gitDir), nil
}

func repoPathFromLinkedWorktree(worktreeDir string) (string, error) {
	gitDir, err := linkedWorktreeGitDir(worktreeDir)
	if err != nil {
		return "", err
	}
	commonGitDir := filepath.Dir(filepath.Dir(gitDir))
	if filepath.Base(commonGitDir) != ".git" {
		return "", fmt.Errorf("worktree %s has unsupported common git dir %s", worktreeDir, commonGitDir)
	}
	return filepath.Dir(commonGitDir), nil
}

func cleanupStaleCIWorktrees(ctx context.Context) error {
	dirs, err := staleCIWorktreeDirs(ciWorktreeParentDir())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("read CI worktree parent: %w", err)
	}
	return cleanupStaleCIWorktreeDirs(ctx, dirs)
}

func cleanupStaleCIWorktreeDirs(ctx context.Context, dirs []string) error {
	var errs []error
	for _, dir := range dirs {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := removeStaleCIWorktreeFn(ctx, dir); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// staleCIWorktreeDirs returns candidate CI worktree directories under
// parentDir. It handles the current repo-nested layout
// (<parent>/<repo>/roborev-ci-*) and the legacy flat layout
// (<parent>/roborev-ci-*) that older daemons produced, so a transition
// across the layout change still cleans up pre-existing worktrees.
//
// A top-level roborev-ci-* entry is only treated as a legacy flat worktree
// when it is an actual linked worktree. A repository whose own basename
// starts with the worktree prefix produces a repo-named parent that also
// matches the prefix; classifying that parent as a flat worktree would
// delete it (and the worktrees nested inside it) wholesale without first
// closing or pruning them. Such a parent is recursed into like any other
// repo directory instead.
func staleCIWorktreeDirs(parentDir string) ([]string, error) {
	entries, err := os.ReadDir(parentDir)
	if err != nil {
		return nil, err
	}
	var dirs []string
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		dirPath := filepath.Join(parentDir, entry.Name())
		hasPrefix := strings.HasPrefix(entry.Name(), ciWorktreePrefix)
		// Legacy flat worktree: a real linked worktree directly under parent.
		if hasPrefix && isLinkedWorktree(dirPath) {
			dirs = append(dirs, dirPath)
			continue
		}
		// Repo-named parent (current layout): collect nested worktrees so each
		// is closed and pruned individually rather than removed wholesale.
		if nested := nestedCIWorktreeDirs(dirPath); len(nested) > 0 {
			dirs = append(dirs, nested...)
			continue
		}
		// Orphaned flat dir left by an older daemon: remove directly.
		if hasPrefix {
			dirs = append(dirs, dirPath)
		}
	}
	return dirs, nil
}

// nestedCIWorktreeDirs returns the roborev-ci-* worktree directories nested
// directly beneath repoDir, or nil if repoDir cannot be read or holds none.
func nestedCIWorktreeDirs(repoDir string) []string {
	entries, err := os.ReadDir(repoDir)
	if err != nil {
		return nil
	}
	var dirs []string
	for _, entry := range entries {
		if entry.IsDir() && strings.HasPrefix(entry.Name(), ciWorktreePrefix) {
			dirs = append(dirs, filepath.Join(repoDir, entry.Name()))
		}
	}
	return dirs
}

// isLinkedWorktree reports whether dir is a git linked worktree, i.e. it
// contains a .git file pointing at a gitdir rather than being a plain
// directory such as a repo-named worktree parent.
func isLinkedWorktree(dir string) bool {
	_, err := linkedWorktreeGitDir(dir)
	return err == nil
}

func removeStaleCIWorktree(ctx context.Context, worktreeDir string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := makeCICheckRootsWritable(ctx, worktreeDir); err != nil {
		return fmt.Errorf("restore CI worktree permissions: %w", err)
	}
	repoPath, err := readCIWorktreeMarker(worktreeDir)
	if err != nil || repoPath == "" {
		repoPath, err = repoPathFromLinkedWorktree(worktreeDir)
		if err != nil || repoPath == "" {
			return removeCIWorktreeDir(worktreeDir)
		}
	}
	if _, err := os.Stat(repoPath); err != nil {
		return removeCIWorktreeDir(worktreeDir)
	}

	unlock := lockGitMetadata(repoPath)
	defer unlock()

	wt := &gitworktree.Worktree{Dir: worktreeDir, Repo: repoPath}
	closeCtx, cancelClose := context.WithTimeout(ctx, ciWorktreeGitOpTimeout)
	closeErr := wt.Close(closeCtx)
	cancelClose()
	if err := ctx.Err(); err != nil {
		return err
	}
	pruneCtx, cancelPrune := context.WithTimeout(ctx, ciWorktreeGitOpTimeout)
	pruneErr := pruneGitWorktrees(pruneCtx, repoPath)
	cancelPrune()
	if err := ctx.Err(); err != nil {
		return err
	}
	if closeErr != nil {
		if _, statErr := os.Stat(worktreeDir); statErr == nil {
			return fmt.Errorf("remove stale CI worktree %s: %w", worktreeDir, closeErr)
		}
	}
	if pruneErr != nil {
		return fmt.Errorf("prune stale CI worktree metadata for %s: %w", repoPath, pruneErr)
	}
	return nil
}

// Only checker roots contain caches and scratch files that need permission repair.
func makeCICheckRootsWritable(ctx context.Context, worktreeDir string) error {
	entries, err := os.ReadDir(worktreeDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		if entry.IsDir() && strings.HasPrefix(entry.Name(), "roborev-ci-check-") {
			if err := makeCIWorktreeWritable(ctx, filepath.Join(worktreeDir, entry.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}

// PR tests and Go caches can leave read-only directories. Restore owner access
// before removal, without following symlinks into files outside the worktree.
func makeCIWorktreeWritable(ctx context.Context, dir string) error {
	return filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if !entry.IsDir() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if info.Mode().Perm()&0o700 != 0o700 {
			return os.Chmod(path, info.Mode().Perm()|0o700)
		}
		return nil
	})
}

func removeCIWorktreeDir(worktreeDir string) error {
	if err := os.RemoveAll(worktreeDir); err != nil {
		return fmt.Errorf("remove stale CI worktree directory %s: %w", worktreeDir, err)
	}
	return nil
}

func pruneGitWorktrees(ctx context.Context, repoPath string) error {
	cmd := exec.CommandContext(ctx, "git", "-C", repoPath, "worktree", "prune")
	procutil.HideConsole(cmd)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("%w: %s", err, string(out))
	}
	return nil
}
