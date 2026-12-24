package main

import (
	"errors"

	"github.com/spf13/cobra"

	"go.kenn.io/roborev/cmd/roborev/cli"
	"go.kenn.io/roborev/cmd/roborev/lifecycle"
	"go.kenn.io/roborev/internal/daemon"
	"go.kenn.io/roborev/internal/requestsigning"
)

// Remote access is a separate read surface. Refuse foreground agent flows and
// lifecycle commands before they can interpret remote paths as local work.
func validateRemoteCommandFor(cmd *cobra.Command) error {
	if lifecycle.ServerAddr == "" {
		return nil
	}
	ep, err := daemon.ParseEndpoint(lifecycle.ServerAddr)
	if err != nil {
		return err
	}
	if !ep.IsRemote() {
		return nil
	}
	if parent := cmd.Parent(); parent != nil && parent.CommandPath() == "roborev completion" {
		return nil
	}
	// Grouped job commands share their stable paths with the hidden top-level commands.
	switch cli.StableCommandPath(cmd) {
	case "roborev list", "roborev show", "roborev wait", "roborev stream", "roborev help", "roborev completion", "roborev version":
		return nil
	}
	return errors.New("remote HTTPS supports job list, job show --job, job wait and job stream; other commands require a local daemon")
}

func signingInitCmd() *cobra.Command {
	var secretFile string
	cmd := &cobra.Command{Use: "signing-init", Short: "Create a private signing key file for a remote reader", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		if secretFile == "" {
			return cli.UsageError(cmd, errors.New("--secret-file is required"))
		}
		if err := requestsigning.GenerateKey(secretFile); err != nil {
			return err
		}
		cmd.Println("Created a private signing key. Configure a new key ID and explicit history grants before enabling the remote listener.")
		return nil
	}}
	cmd.Flags().StringVar(&secretFile, "secret-file", "", "new private secret file (secret is never printed)")
	_ = cmd.MarkFlagRequired("secret-file")
	return cmd
}
