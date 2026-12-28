package main

import (
	"fmt"

	"github.com/spf13/cobra"

	"go.kenn.io/roborev/cmd/roborev/data"
	"go.kenn.io/roborev/cmd/roborev/lifecycle"
	"go.kenn.io/roborev/cmd/roborev/tui"
	"go.kenn.io/roborev/internal/daemonapi"
)

func tuiCmd() *cobra.Command {
	var addr string
	var repoFilter string
	var branchFilter string
	var controlSocket string
	var noQuit bool

	cmd := &cobra.Command{
		Use:   "tui",
		Short: "Interactive terminal UI for monitoring reviews",
		Long: `Interactive terminal UI for monitoring reviews.

Use --repo and --branch flags to launch the TUI pre-filtered, useful for
side-by-side working when you want to focus on a specific repo or branch.
When set via flags, the filter is locked and cannot be changed in the TUI.

Without a value, --repo resolves to the current repo and --branch resolves
to the current branch. Use = syntax for explicit values:
  roborev tui --repo                  # current repo
  roborev tui --repo=/path/to/repo    # explicit repo path
  roborev tui --branch                # current branch
  roborev tui --branch=feature-x      # explicit branch name
  roborev tui --repo --branch         # current repo + branch`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if addr != "" {
				ep, err := daemonapi.ParseEndpoint(addr)
				if err != nil {
					return err
				}
				if ep.IsRemote() {
					return fmt.Errorf("remote TUI is unavailable; use list and show --job")
				}
			}
			if err := lifecycle.EnsureDaemon(); err != nil {
				return fmt.Errorf("daemon error: %w", err)
			}

			var ep daemonapi.DaemonEndpoint
			if addr == "" {
				ep = lifecycle.GetDaemonEndpoint()
			} else {
				var err error
				ep, err = daemonapi.ParseEndpoint(addr)
				if err != nil {
					return fmt.Errorf("--addr: %w", err)
				}
			}

			if ep.IsRemote() {
				return fmt.Errorf("remote TUI is unavailable; use list and show --job")
			}

			repo, branch, err := resolveTUIFilters(cmd, repoFilter, branchFilter)
			if err != nil {
				return err
			}

			return tui.Run(cmd.Context(), tui.Config{
				Endpoint:      ep,
				RepoFilter:    repo,
				BranchFilter:  branch,
				ControlSocket: controlSocket,
				NoQuit:        noQuit,
			})
		},
	}

	cmd.Flags().StringVar(
		&addr, "addr", "",
		"daemon address (default: auto-detect)",
	)
	cmd.Flags().StringVar(
		&repoFilter, "repo", "",
		"lock filter to a repo (default: current repo)",
	)
	cmd.Flag("repo").NoOptDefVal = "."
	cmd.Flags().StringVar(
		&branchFilter, "branch", "",
		"lock filter to a branch (default: current branch)",
	)
	cmd.Flag("branch").NoOptDefVal = "HEAD"
	cmd.Flags().StringVar(
		&controlSocket, "control-socket", "",
		"Unix socket path for external control (default: auto)",
	)
	cmd.Flags().BoolVar(
		&noQuit, "no-quit", false,
		"suppress keyboard quit (for managed TUI instances)",
	)

	return cmd
}

func resolveTUIFilters(cmd *cobra.Command, repoFilter, branchFilter string) (string, string, error) {
	flags := cmd.Flags()
	var repo, branch string
	var err error
	if flags.Changed("repo") {
		repo, err = data.ResolveRepoFlag(cmd.Context(), repoFilter)
		if err != nil {
			return "", "", fmt.Errorf("--repo: %w", err)
		}
	}
	if flags.Changed("branch") {
		branch, err = data.ResolveBranchFlag(cmd.Context(), branchFilter, repoFilter)
		if err != nil {
			return "", "", fmt.Errorf("--branch: %w", err)
		}
	}
	return repo, branch, nil
}
