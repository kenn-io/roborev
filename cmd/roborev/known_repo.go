package main

import (
	"errors"
	"fmt"
	"path/filepath"

	"github.com/spf13/cobra"

	"go.kenn.io/roborev/internal/daemon"
	"go.kenn.io/roborev/internal/git"
	"go.kenn.io/roborev/internal/storage"
)

var errRepoNotFound = errors.New("repository not found")

func resolveKnownRepo(cmd *cobra.Command, ep daemon.DaemonEndpoint, path string) (string, error) {
	ctx := cmd.Context()
	lookup := func(candidate string) (string, error) {
		repo, err := (liveDoctorDaemon{ep: ep}).RegisteredRepo(ctx, candidate)
		if err != nil || repo == nil {
			return "", err
		}
		return repo.RootPath, nil
	}
	abs, err := absoluteRepoPath(path)
	if err != nil {
		return "", err
	}
	root, err := git.ResolveRepoFilter(ctx, abs, path, lookup)
	if err != nil || root != "" {
		return root, err
	}
	return "", withHint(invalidValue(fmt.Errorf("%w: %s", errRepoNotFound, path)), "run roborev repo list to see registered repositories")
}

func absoluteRepoPath(path string) (string, error) {
	if storage.IsWindowsAbsPath(path) && !filepath.IsAbs(path) {
		return path, nil
	}
	return filepath.Abs(path)
}
