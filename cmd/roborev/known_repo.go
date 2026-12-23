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
	client := liveDoctorDaemon{ep: ep}
	abs, err := absoluteRepoPath(path)
	if err != nil {
		return "", err
	}
	main, _ := gitrepo.MainRoot(ctx, abs)
	checkout, _ := gitrepo.Root(ctx, abs)
	var tried []string
	for _, candidate := range []string{main, abs, path, checkout} {
		if candidate == "" || slices.Contains(tried, candidate) {
			continue
		}
		tried = append(tried, candidate)
		repo, err := client.RegisteredRepo(ctx, candidate)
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
