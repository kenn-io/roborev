package setup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/spf13/cobra"
	gitrepo "go.kenn.io/kit/git/repo"

	"go.kenn.io/roborev/cmd/roborev/lifecycle"
	"go.kenn.io/roborev/internal/githook"
	"go.kenn.io/roborev/pkg/client/generated"
)

type repairHookOptions struct {
	Current    bool
	Registered bool
	GitDirOnly bool
	Binary     string
	out        io.Writer
}

func installHookRepairCmd() *cobra.Command {
	opts := repairHookOptions{out: os.Stdout}

	cmd := &cobra.Command{
		Use:   "repair",
		Args:  cobra.NoArgs,
		Short: "Repair existing roborev-managed git hooks",
		RunE: func(cmd *cobra.Command, args []string) error {
			if !opts.Registered {
				opts.Current = true
			}
			return repairHooks(cmd.Context(), opts)
		},
	}

	cmd.Flags().BoolVar(&opts.Registered, "registered", false, "repair hooks in all registered repositories")
	cmd.Flags().StringVar(&opts.Binary, "binary", "", "roborev binary path to bake into git hooks")
	// Used by automatic post-update repair; explicit repair keeps its opt-in
	// ability to modify user-managed hooks outside Git metadata.
	cmd.Flags().BoolVar(&opts.GitDirOnly, "git-dir-only", false, "repair only hooks inside Git metadata directories")
	_ = cmd.Flags().MarkHidden("git-dir-only")

	return cmd
}

func repairHooks(ctx context.Context, opts repairHookOptions) error {
	out := opts.out
	if out == nil {
		out = io.Discard
	}

	resolution, err := githook.ResolveRoborevPath(opts.Binary)
	if err != nil {
		return fmt.Errorf("resolve hook binary: %w", err)
	}
	if resolution.Notice != "" {
		fmt.Fprintln(out, resolution.Notice)
	}

	roots, err := hookRepairRoots(ctx, opts)
	if err != nil {
		return err
	}
	if len(roots) == 0 {
		fmt.Fprintln(out, "No repositories to repair")
		return nil
	}

	var reconciled int
	var warnings []error
	for _, root := range roots {
		if opts.GitDirOnly {
			insideGitDir, err := githook.HooksInsideGitDir(ctx, root)
			if err != nil || !insideGitDir {
				continue
			}
		}
		found, err := githook.RepairRepoHooks(ctx, root, resolution.Path, opts.GitDirOnly)
		if err != nil {
			warnings = append(warnings, fmt.Errorf("%s: %w", root, err))
			continue
		}
		if found {
			reconciled++
			if warning := githook.IgnoredHooksWarning(ctx, root); warning != "" {
				fmt.Fprintf(out, "%s: %s\n", root, warning)
			}
		}
	}

	for _, warning := range warnings {
		fmt.Fprintf(out, "Warning: failed to repair hooks for %v\n", warning)
	}
	if len(warnings) > 0 {
		return errors.Join(warnings...)
	}
	if reconciled == 0 {
		fmt.Fprintln(out, "No managed hooks found")
		return nil
	}
	fmt.Fprintf(out, "Repaired hooks in %d repo(s)\n", reconciled)
	return nil
}

func hookRepairRoots(ctx context.Context, opts repairHookOptions) ([]string, error) {
	seen := map[string]struct{}{}
	var roots []string
	add := func(root string) {
		if root == "" {
			return
		}
		clean := filepath.Clean(root)
		if _, ok := seen[clean]; ok {
			return
		}
		seen[clean] = struct{}{}
		roots = append(roots, clean)
	}

	if opts.Current {
		if root, err := gitrepo.Root(ctx, "."); err == nil {
			add(root)
		}
	}

	if opts.Registered {
		registered, err := registeredHookRepos(ctx)
		if err != nil {
			return nil, err
		}
		for _, root := range registered {
			add(root)
		}
	}

	return roots, nil
}

func registeredHookRepos(ctx context.Context) ([]string, error) {
	if err := lifecycle.EnsureDaemon(); err != nil {
		return nil, err
	}
	repos, err := lifecycle.GetDaemonEndpoint().APIClient(0).ListRepos(ctx, &generated.ListReposRequestOptions{})
	if err != nil {
		return nil, fmt.Errorf("list registered repositories: %w", err)
	}
	roots := make([]string, 0, len(repos.Repos))
	for _, repo := range repos.Repos {
		roots = append(roots, repo.RootPath)
	}
	return roots, nil
}
