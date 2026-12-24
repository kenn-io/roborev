package session

import (
	"errors"

	"github.com/spf13/cobra"

	"go.kenn.io/roborev/cmd/roborev/lifecycle"
	"go.kenn.io/roborev/internal/daemonapi"
)

// Remote access is a separate read surface. Refuse foreground agent flows and
// lifecycle commands before they can interpret remote paths as local work.
func ValidateRemoteCommandFor(cmd *cobra.Command) error {
	if parent := cmd.Parent(); parent != nil && parent.Name() == "completion" && parent.Parent() == cmd.Root() {
		return validateRemoteCommand("completion")
	}
	return validateRemoteCommand(cmd.Name())
}

func validateRemoteCommand(name string) error {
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
	switch name {
	case "list", "show", "wait", "stream", "help", "completion", "version":
		return nil
	}
	return errors.New("remote HTTPS supports job list, job show --job, job wait and job stream; other commands require a local daemon")
}
