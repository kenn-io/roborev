package main

import (
	"fmt"
	"path/filepath"

	"github.com/spf13/cobra"
	"go.kenn.io/kit/pathresolve"

	"go.kenn.io/roborev/internal/daemon"
	"go.kenn.io/roborev/internal/git"
	"go.kenn.io/roborev/internal/storage"
)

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
	root, err := git.ResolveRepoFilter(ctx, abs, path == ".", lookup)
	if err != nil || root != "" {
		return root, err
	}
	if path != abs {
		if stored, err := lookup(path); err != nil || stored == path {
			return stored, err
		}
	}
	return "", withHint(invalidValue(fmt.Errorf("repository not found: %s", path)), "run roborev repo list to see registered repositories")
}

func absoluteRepoPath(path string) (string, error) {
	if storage.IsWindowsAbsPath(path) && !filepath.IsAbs(path) {
		return path, nil
	}
	return pathresolve.EvalSymlinksAllowMissing(path)
}
