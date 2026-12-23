package main

import (
	"fmt"
	"slices"

	"github.com/spf13/cobra"
	gitrepo "go.kenn.io/kit/git/repo"
	"go.kenn.io/kit/pathresolve"

	"go.kenn.io/roborev/internal/daemon"
	"go.kenn.io/roborev/internal/storage"
)

func resolveKnownRepo(cmd *cobra.Command, ep daemon.DaemonEndpoint, path string) (string, error) {
	ctx := cmd.Context()
	abs, err := absoluteRepoPath(path)
	if err != nil {
		return "", err
	}
	main, _ := gitrepo.MainRoot(ctx, abs)
	checkout, _ := gitrepo.Root(ctx, abs)
	if _, err := lookupRepo(ctx, ep.APIClient(0), path, checkout); err != nil {
		return "", err
	}
	for _, candidate := range slices.Compact([]string{main, abs, path, checkout}) {
		if candidate == "" {
			continue
		}
		repo, err := (liveDoctorDaemon{ep: ep}).RegisteredRepo(ctx, candidate)
		if err != nil {
			return "", err
		}
		// Only an exact stored identity can match a relative path.
		if repo != nil && (candidate != path || path == abs || repo.RootPath == path) {
			return repo.RootPath, nil
		}
	}
	return "", withHint(invalidValue(fmt.Errorf("repository not found: %s", path)), "run roborev repo list to see registered repositories")
}

func absoluteRepoPath(path string) (string, error) {
	if storage.IsWindowsAbsPath(path) {
		return path, nil
	}
	return pathresolve.EvalSymlinksAllowMissing(path)
}
