package session

import (
	"errors"

	"github.com/spf13/cobra"

	"go.kenn.io/roborev/cmd/roborev/cli"
	"go.kenn.io/roborev/cmd/roborev/lifecycle"
	"go.kenn.io/roborev/internal/daemonapi"
)

// Remote access is a separate read surface. Refuse foreground agent flows and
// lifecycle commands before they can interpret remote paths as local work.
func ValidateRemoteCommandFor(cmd *cobra.Command) error {
	if lifecycle.ServerAddr == "" {
		return nil
	}
	ep, err := daemonapi.ParseEndpoint(lifecycle.ServerAddr)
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
