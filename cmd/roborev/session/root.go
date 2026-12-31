// Package session is a command's conversation with the daemon: the root flags
// that choose it, requests, job polling and usage reporting.
package session

import (
	"github.com/spf13/cobra"

	"go.kenn.io/roborev/cmd/roborev/cli"
	"go.kenn.io/roborev/cmd/roborev/lifecycle"
)

// FromSkill is the hidden --from-skill flag of the bundled agent skills.
var FromSkill bool

// NewRoot returns the root command with its persistent flags and the
// checks that run before every command, but without subcommands.
func NewRoot() *cobra.Command {
	rootCmd := &cobra.Command{
		Use:           "roborev",
		Short:         "Automatic code review for git commits",
		SilenceUsage:  true,
		SilenceErrors: true,
		Long:          "roborev automatically reviews git commits using AI agents (Codex, Claude Code, Gemini, Copilot, OpenCode, Cursor, Kiro, Pi)",
		PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
			if err := lifecycle.ValidateServerFlag(); err != nil {
				if cli.IsHook(cmd) {
					return err
				}
				return cli.ValidationError(cmd, err)
			}
			if err := ValidateRemoteCommandFor(cmd); err != nil {
				if cli.IsHook(cmd) {
					return err
				}
				return cli.UsageError(cmd, err)
			}
			// Runtime failures are rendered centrally without a usage block.
			cmd.SilenceUsage = true
			ArmUse(cmd)
			return nil
		},
	}

	rootCmd.PersistentFlags().StringVar(&lifecycle.ServerAddr, "server", "", "daemon address (loopback, unix://, or explicit remote HTTPS base URL)")
	rootCmd.PersistentFlags().BoolVarP(&cli.Verbose, "verbose", "v", false, "verbose output")
	rootCmd.PersistentFlags().BoolVar(&FromSkill, "from-skill", false, "set by bundled agent skills; the command is not counted as an app open")
	_ = rootCmd.PersistentFlags().MarkHidden("from-skill")
	return rootCmd
}

// Run executes a root command as the roborev binary does and returns its exit
// status. Usage reports still in flight get a bounded wait.
func Run(root *cobra.Command, args []string) int {
	SnapshotCLIConsent()
	code := cli.Execute(root, args)
	WaitCLIUse()
	return code
}
