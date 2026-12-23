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
	abs, err := absoluteRepoPath(path)
	if err != nil {
		return "", err
	}
	repo, err := client.RegisteredRepo(ctx, abs)
	if err != nil {
		return "", err
	}
	checkout, rootErr := gitrepo.Root(ctx, abs)
	if rootErr == nil && (repo == nil || filepath.ToSlash(checkout) == repo.RootPath) {
		if main, err := gitrepo.MainRoot(ctx, checkout); err == nil && main != abs {
			registered, err := client.RegisteredRepo(ctx, main)
			if err != nil {
				return "", err
			}
			if registered != nil {
				return registered.RootPath, nil
			}
		}
	}
	// Synced identities can look like relative paths.
	if repo == nil && abs != path {
		repo, err = client.RegisteredRepo(ctx, path)
		if err != nil {
			return "", err
		}
	}
	if repo == nil {
		return "", withHint(invalidValue(fmt.Errorf("repository not found: %s", path)), "run roborev repo list to see registered repositories")
	}
	return repo.RootPath, nil
}

func absoluteRepoPath(path string) (string, error) {
	if storage.IsWindowsAbsPath(path) {
		return path, nil
	}
	return filepath.Abs(path)
}
