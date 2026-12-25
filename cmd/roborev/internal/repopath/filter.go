package repopath

import (
	"context"
	"path/filepath"

	"go.kenn.io/roborev/internal/git"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/pkg/client/generated"
)

// Filter resolves a history filter using the daemon's stored checkout paths.
func Filter(ctx context.Context, path string, registered func(context.Context, string) (*generated.Repo, error)) (string, error) {
	lookup := func(candidate string) (string, error) {
		repo, err := registered(ctx, candidate)
		if err != nil || repo == nil {
			return "", err
		}
		return repo.RootPath, nil
	}
	abs, err := absoluteRepoPath(path)
	if err != nil {
		return "", err
	}
	return git.ResolveRepoFilter(ctx, abs, path, lookup)
}

func absoluteRepoPath(path string) (string, error) {
	if storage.IsWindowsAbsPath(path) && !filepath.IsAbs(path) {
		return path, nil
	}
	return checkedAbs(path, false)
}
