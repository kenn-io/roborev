package cli

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	gitrepo "go.kenn.io/kit/git/repo"
	"go.kenn.io/kit/pathresolve"

	"go.kenn.io/roborev/internal/config"
)

// Resolve checkout aliases only when the spelling falls outside the root.
// Stop at the first prefix inside the checkout. Later links belong to
// the repository, and later directories may no longer exist for old jobs.
func RepoRelativePath(root, path string) (string, error) {
	rel, err := filepath.Rel(root, path)
	if err == nil && filepath.IsLocal(rel) {
		return rel, nil
	}
	rootInfo, _ := os.Stat(root)
	prefix := filepath.VolumeName(path)
	rest := path[len(prefix):]
	for i := 1; i <= len(rest); i++ {
		if i < len(rest) && !os.IsPathSeparator(rest[i]) {
			continue
		}
		dir := prefix + rest[:i]
		info, statErr := os.Lstat(dir)
		if statErr != nil {
			break
		}
		if info.Mode()&os.ModeSymlink != 0 {
			target, err := pathresolve.EvalSymlinks(dir)
			if err != nil {
				break
			}
			if base, err := filepath.Rel(root, target); err == nil && filepath.IsLocal(base) {
				return RepoRelativePath(root, filepath.Join(target, rest[min(i+1, len(rest)):]))
			}
		} else if os.SameFile(rootInfo, info) {
			return filepath.Clean(rest[min(i+1, len(rest)):]), nil
		}
	}
	return rel, err
}

func IgnoredGlobalKeys(path string, cfg *config.Config) []string {
	hasDeprecatedAPIKeyEnv := false
	for _, w := range cfg.DeprecationWarnings() {
		if strings.Contains(w, "search.embeddings.api_key_env") {
			hasDeprecatedAPIKeyEnv = true
		}
	}
	unknown, err := config.UnknownGlobalKeys(path)
	if err != nil || len(unknown) == 0 {
		return nil
	}
	filtered := make([]string, 0, len(unknown))
	for _, key := range unknown {
		if hasDeprecatedAPIKeyEnv && key == "search.embeddings.api_key_env" {
			continue
		}
		filtered = append(filtered, key)
	}
	return filtered
}

func NormalizeRepoFile(repoRoot, file string) string {
	clean := filepath.Clean(file)
	if repoRoot != "" {
		path := file
		if !filepath.IsAbs(path) {
			path = filepath.Join(repoRoot, path)
		}
		if abs, err := filepath.Abs(path); err == nil {
			if rel, err := RepoRelativePath(repoRoot, abs); err == nil && rel != "." && filepath.IsLocal(rel) {
				clean = rel
			}
		}
	}
	return filepath.ToSlash(clean)
}

// RepoRoots captures the worktree root used for local git/file
// operations and the main repo root used for daemon/API queries.
type RepoRoots struct {
	InRepo       bool
	WorktreeRoot string
	MainRepoRoot string
}

// CurrentRepoRoots resolves repo roots from the current working
// directory. Outside a git repo, both roots fall back to the working
// directory so commands still work there.
func CurrentRepoRoots(ctx context.Context) (RepoRoots, error) {
	workDir, err := os.Getwd()
	if err != nil {
		return RepoRoots{}, fmt.Errorf("get working directory: %w", err)
	}

	roots := RepoRoots{
		WorktreeRoot: workDir,
		MainRepoRoot: workDir,
	}
	if root, err := gitrepo.Root(ctx, workDir); err == nil {
		roots.InRepo = true
		roots.WorktreeRoot = root
		roots.MainRepoRoot = root
	}
	if root, err := gitrepo.MainRoot(ctx, workDir); err == nil {
		roots.MainRepoRoot = root
	}

	return roots, nil
}
