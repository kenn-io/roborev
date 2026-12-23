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
	main, _ := gitrepo.MainRoot(ctx, abs)
	// Synced identities can look like relative paths.
	paths := []string{abs}
	if main != "" && main != abs {
		paths = []string{main, abs}
	}
	if path != abs {
		paths = append(paths, path)
	}
	for _, candidate := range paths {
		repo, err := client.RegisteredRepo(ctx, candidate)
		if err != nil {
			return "", err
		}
		if repo != nil {
			return repo.RootPath, nil
		}
	}
	return "", withHint(invalidValue(fmt.Errorf("repository not found: %s", path)), "run roborev repo list to see registered repositories")
}

func absoluteRepoPath(path string) (string, error) {
	if storage.IsWindowsAbsPath(path) {
		return path, nil
	}
	return filepath.Abs(path)
}
