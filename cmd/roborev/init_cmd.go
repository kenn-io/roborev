package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/spf13/cobra"
	gitrepo "go.kenn.io/kit/git/repo"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon"
	"go.kenn.io/roborev/internal/git"
	"go.kenn.io/roborev/internal/githook"
)

func initCmd() *cobra.Command {
	var agent string
	var noDaemon bool
	var hookBinary string

	cmd := &cobra.Command{
		Use:   "init",
		Args:  cobra.NoArgs,
		Short: "Initialize roborev in current repository",
		Long: `Initialize roborev with a single command:
  - Creates ~/.roborev/ global config directory
  - Creates .roborev.toml in repo (if --agent specified)
  - Installs Git hooks
  - Starts the daemon (unless --no-daemon)`,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()

			// 1. Ensure we're in a git repo
			root, err := gitrepo.Root(ctx, ".")
			if err != nil {
				if unavailable := git.GitUnavailable(ctx, err); unavailable != nil {
					return withHint(unavailable, "then run 'roborev init' again")
				}
				return withHint(invalidValue(fmt.Errorf("not a git repository - run this from inside a git repo")), "run 'git init' first, or change into an existing repository")
			}

			fmt.Println("Initializing roborev...")

			// 2. Create config directory and default config
			configDir := config.DataDir()
			if err := os.MkdirAll(configDir, 0o755); err != nil {
				return fmt.Errorf("create config dir: %w", err)
			}

			configPath := config.GlobalConfigPath()
			if _, err := os.Stat(configPath); os.IsNotExist(err) {
				cfg := config.DefaultConfig()
				if agent != "" {
					cfg.DefaultAgent = agent
				}
				if err := config.WriteDefaultGlobalConfigTo(configPath, cfg); err != nil {
					return fmt.Errorf("save config: %w", err)
				}
				fmt.Printf("  Created config at %s\n", configPath)
			} else {
				fmt.Printf("  Config already exists at %s\n", configPath)
			}

			// 3. Create per-repo config if agent specified
			repoConfigPath := filepath.Join(root, ".roborev.toml")
			if agent != "" {
				if _, err := os.Stat(repoConfigPath); os.IsNotExist(err) {
					repoConfig := &config.RepoConfig{Agent: agent}
					if err := config.SaveRepoConfigTo(repoConfigPath, repoConfig); err != nil {
						return fmt.Errorf("create repo config: %w", err)
					}
					fmt.Printf("  Created %s\n", repoConfigPath)
				} else if err == nil {
					fmt.Println("  .roborev.toml already exists, so --agent didn't change it")
					fmt.Printf("  To set this repo's default agent, set agent = '%s' in .roborev.toml, above any [section]\n", agent)
					fmt.Println("  Workflow settings in .roborev.toml, like review_agent, override that default")
				}
			}

			// 4. Ensure the repo-local snapshot directory stays untracked.
			if err := ensureSnapshotDirIgnored(root); err != nil {
				return fmt.Errorf("ensure snapshot dir gitignored: %w", err)
			}

			// 5. Install hooks
			if err := gitrepo.EnsureAbsoluteHooksPath(ctx, root); err != nil {
				return fmt.Errorf("normalize hooks path: %w", err)
			}
			hooksDir, err := githook.HooksDir(ctx, root)
			if err != nil {
				return fmt.Errorf("get hooks path: %w", err)
			}
			if err := os.MkdirAll(hooksDir, 0o755); err != nil {
				return fmt.Errorf("create hooks directory: %w", err)
			}
			binaryResolution, err := githook.ResolveRoborevPath(hookBinary)
			if err != nil {
				return fmt.Errorf("resolve hook binary: %w", err)
			}
			if binaryResolution.Notice != "" {
				fmt.Printf("  %s\n", binaryResolution.Notice)
			}
			if err := githook.InstallAllWithOptions(hooksDir, githook.InstallOptions{
				BinaryPath: binaryResolution.Path,
			}); err != nil {
				if githook.HasRealErrors(err) {
					return fmt.Errorf("install hooks: %w", err)
				}
				fmt.Printf("  Warning: %v\n", err)
			}

			warning := githook.IgnoredHooksWarning(ctx, root)
			if warning != "" {
				fmt.Println("  " + strings.ReplaceAll(warning, "\n", "\n  "))
			}

			// 6. Start daemon (or just register if --no-daemon)
			var registered daemon.RegisterRepoResponse
			if !noDaemon {
				if err = ensureDaemon(); err == nil {
					fmt.Println("  Daemon is running")
				}
			}
			if err == nil {
				registered, err = registerRepo(root)
				if err != nil {
					err = fmt.Errorf("failed to register repo: %w", err)
				} else if noDaemon {
					fmt.Println("  Repo registered with running daemon")
				} else {
					fmt.Println("  Repo registered")
				}
			}

			if err != nil {
				printInitWarning(err, noDaemon)
			}

			// 7. Success message
			fmt.Println()
			if err != nil {
				fmt.Println("Setup incomplete: repo was not registered with the daemon.")
				fmt.Println("Fix the problem above, then run the same 'roborev init' command again.")
			} else if registered.ReviewAgentProblem != "" && registered.ReviewAgent != "" {
				fmt.Printf("Not reviewing yet: the review agent (%s) can't run.\n", registered.ReviewAgent)
				fmt.Println("Run 'roborev doctor' to see why.")
			} else if registered.ReviewAgentProblem != "" {
				fmt.Printf("Not reviewing yet: %s\n", registered.ReviewAgentProblem)
				fmt.Println("Run 'roborev doctor' to see why.")
			} else if warning != "" {
				fmt.Println("Reviews may not run: Git uses another hooks directory. See the warning above.")
			} else if !githook.HookActive(ctx, root, "post-commit") {
				if githook.NotInstalled(ctx, root, "post-commit") {
					fmt.Println("Not reviewing yet: your post-commit hook isn't a shell script, so roborev couldn't add itself.")
					fmt.Println("Make the hook run 'roborev post-commit'.")
				} else {
					fmt.Println("Not reviewing yet: Git can't run your post-commit hook.")
					if dir, err := gitrepo.HooksPath(ctx, root); err == nil && runtime.GOOS != "windows" {
						fmt.Printf("Make the hook readable and executable (chmod +rx): %s\n", filepath.Join(dir, "post-commit"))
					}
				}
			} else {
				printReady(ctx, root)
			}
			fmt.Println()
			fmt.Println("Commands:")
			fmt.Println("  roborev agent setup - connect coding agents")
			fmt.Println("  roborev status      - view queue and daemon status")
			fmt.Println("  roborev show HEAD   - view review for a commit")
			fmt.Println("  roborev tui         - interactive terminal UI")

			return nil
		},
	}

	cmd.Flags().StringVar(&agent, "agent", "", "default agent (codex, claude-code, gemini, copilot, opencode, cursor, kiro, kilo, droid, pi, grok, muse, omp)")
	cmd.Flags().BoolVar(&noDaemon, "no-daemon", false, "skip auto-starting daemon (useful with systemd/launchd)")
	cmd.Flags().StringVar(&hookBinary, "binary", "", "roborev binary path to bake into git hooks (for version-manager shims)")
	registerAgentCompletion(cmd)

	cmd.AddCommand(ghActionCmd())

	return cmd
}

// printReady prints init's success line. git am runs post-applypatch rather than
// post-commit, so only promise every commit when both hooks run roborev.
func printReady(ctx context.Context, root string) {
	if githook.HookActive(ctx, root, "post-applypatch") {
		fmt.Println("Ready! Every commit will now be automatically reviewed.")
		return
	}
	fmt.Println("Ready, but commits made by 'git am' won't be reviewed.")
	fmt.Println("Make your post-applypatch hook run 'roborev post-commit'.")
}

func ensureSnapshotDirIgnored(root string) error {
	snapshotDir, err := config.ResolveSnapshotDir(root)
	if err != nil {
		return err
	}
	if err := git.ValidateRepoLocalPathNoSymlinks(root, snapshotDir); err != nil {
		return err
	}
	if err := git.EnsureNoTrackedFilesUnder(root, snapshotDir); err != nil {
		return err
	}
	pattern, probe, err := git.IgnorePatternForDir(root, snapshotDir)
	if err != nil {
		return err
	}
	// Respect broader existing rules, e.g. .roborev/ or var/, before appending
	// roborev's explicit snapshot directory entry.
	ignored, err := git.CheckIgnoreNoIndex(root, probe)
	if err != nil {
		return err
	}
	if ignored {
		return nil
	}
	return git.AppendIgnorePatternFile(filepath.Join(root, ".gitignore"), pattern)
}

func printInitWarning(err error, noDaemon bool) {
	if errors.Is(err, daemon.ErrClientConfig) {
		err = withHint(err, clientConfigHint())
	} else if noDaemon && (isTransportError(err) || errors.Is(err, ErrDaemonNotRunning)) {
		fmt.Println("  Daemon not running (use 'roborev daemon start' or systemctl)")
		return
	}
	fmt.Printf("  Warning: %v\n", err)
	if exit, ok := errors.AsType[*exitError](err); ok && exit.hint != "" {
		fmt.Printf("  Hint: %s\n", exit.hint)
	}
}
