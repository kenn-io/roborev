package main

import (
	"fmt"
	"path/filepath"

	"github.com/spf13/cobra"

	gitrepo "go.kenn.io/kit/git/repo"
	"go.kenn.io/roborev/internal/daemon"
	"go.kenn.io/roborev/internal/storage"
)

func resolveKnownRepo(cmd *cobra.Command, ep daemon.DaemonEndpoint, path string) (string, error) {
	ctx := cmd.Context()
	client := liveDoctorDaemon{ep: ep}
	repo, err := client.RegisteredRepo(ctx, path)
	if err != nil {
		return "", err
	}
	checkout, rootErr := gitrepo.Root(ctx, path)
	// Keep exact stored directories unless the directory is itself a checkout.
	if repo != nil && repo.RootPath == filepath.ToSlash(path) && (rootErr != nil || filepath.ToSlash(checkout) != repo.RootPath) {
		return repo.RootPath, nil
	}
	// Resolve relative paths in the CLI's working directory, not the daemon's.
	root := checkout
	if rootErr == nil {
		root, rootErr = gitrepo.MainRoot(ctx, checkout)
	}
	if rootErr != nil {
		// Registered history remains available after a checkout is removed.
		root = path
		if !storage.IsWindowsAbsPath(path) {
			root, err = filepath.Abs(path)
			if err != nil {
				return "", err
			}
		}
	}
	if root != path {
		repo, err = client.RegisteredRepo(ctx, root)
	}
	if err != nil {
		return "", err
	}
	if repo == nil {
		return "", withHint(invalidValue(fmt.Errorf("repository not found: %s", path)), "run roborev repo list to see registered repositories")
	}
	return repo.RootPath, nil
}
