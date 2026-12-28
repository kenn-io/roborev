package main

import (
	"errors"
	"fmt"

	"github.com/spf13/cobra"

	"go.kenn.io/roborev/cmd/roborev/cli"
	"go.kenn.io/roborev/cmd/roborev/internal/repopath"
	"go.kenn.io/roborev/internal/daemon"
)

var errRepoNotFound = errors.New("repository not found")

func resolveKnownRepo(cmd *cobra.Command, ep daemon.DaemonEndpoint, path string) (string, error) {
	root, err := repopath.Filter(cmd.Context(), path, (liveDoctorDaemon{ep: ep}).RegisteredRepo)
	if err != nil || root != "" {
		return root, err
	}
	return "", cli.WithHint(cli.InvalidValue(fmt.Errorf("%w: %s", errRepoNotFound, path)), "run roborev repo list to see registered repositories")
}
