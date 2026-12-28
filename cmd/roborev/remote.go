package main

import (
	"errors"

	"github.com/spf13/cobra"

	"go.kenn.io/roborev/cmd/roborev/cli"
	"go.kenn.io/roborev/internal/requestsigning"
)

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
