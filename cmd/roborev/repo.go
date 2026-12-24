package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"
	gitrepo "go.kenn.io/kit/git/repo"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/git"
	roborevclient "go.kenn.io/roborev/pkg/client"
	"go.kenn.io/roborev/pkg/client/generated"
)

type repoIdentifier struct {
	arg, root, pathCand string
}

// bareLocalRepoPath returns a local path candidate for a bare argument when it
// names an existing directory that is either a git repository root itself or
// outside any git repository. Subdirectories inside an enclosing git repository
// return false so they cannot silently resolve to the enclosing repository.
func bareLocalRepoPath(ctx context.Context, identifier string) (string, bool) {
	info, err := os.Stat(identifier)
	if err != nil || !info.IsDir() {
		return "", false
	}

	absPath, err := filepath.Abs(identifier)
	if err != nil {
		return "", false
	}

	repoRoot, err := gitrepo.Root(ctx, absPath)
	if err != nil {
		return absPath, true
	}

	rootInfo, err := os.Stat(repoRoot)
	if err != nil || !os.SameFile(info, rootInfo) {
		return "", false
	}

	return repoRoot, true
}

func lookupBareRepo(ctx context.Context, api *roborevclient.Client, ref repoIdentifier) (*generated.GetRepoResponse, error) {
	byName, nameErr := api.GetRepo(ctx, &generated.GetRepoRequestOptions{
		Query: &generated.GetRepoQuery{Identifier: ref.arg, ByPath: new(false)},
	})
	if nameErr != nil && !daemonNotFound(nameErr) {
		return nil, nameErr
	}

	byPath, pathErr := api.GetRepo(ctx, &generated.GetRepoRequestOptions{
		Query: &generated.GetRepoQuery{Identifier: ref.pathCand, ByPath: new(true)},
	})
	if pathErr != nil && !daemonNotFound(pathErr) {
		return nil, pathErr
	}

	switch {
	case nameErr == nil && pathErr == nil:
		if byName.Repo.ID == byPath.Repo.ID {
			return byName, nil
		}
		return nil, fmt.Errorf(
			"repository %q is ambiguous; matches both a name and a local repository path; use a repository path:\n  %s (name: %s)\n  %s (name: %s)",
			ref.arg,
			byName.Repo.RootPath, byName.Repo.Name,
			byPath.Repo.RootPath, byPath.Repo.Name,
		)
	case nameErr == nil:
		return byName, nil
	case pathErr == nil:
		return byPath, nil
	default:
		return nil, nameErr
	}
}

func resolveRepoIdentifier(ctx context.Context, arg string) (repoIdentifier, error) {
	id := repoIdentifier{arg: arg, root: arg}
	if !isExplicitRepoPath(arg) {
		id.pathCand, _ = bareLocalRepoPath(ctx, arg)
		return id, nil
	}
	path, err := filepath.Abs(arg)
	if err != nil {
		return repoIdentifier{}, err
	}
	id.root = path
	root, err := gitrepo.Root(ctx, path)
	if err != nil {
		return id, nil // A stored checkout may no longer exist.
	}
	id.root = root
	if arg == "." {
		main, err := git.MainCheckoutRoot(ctx, path)
		if err != nil {
			return repoIdentifier{}, fmt.Errorf("resolve main checkout: %w", err)
		}
		id.root = main
	}
	return id, nil
}

func getManagedRepo(ctx context.Context, api *roborevclient.Client, id repoIdentifier) (*generated.GetRepoResponse, error) {
	if exact, err := lookupRepo(ctx, api, id); err != nil || exact != nil {
		return exact, err
	}
	return fetchManagedRepo(ctx, api, id.root)
}

func fetchManagedRepo(ctx context.Context, api *roborevclient.Client, identifier string) (*generated.GetRepoResponse, error) {
	return api.GetRepo(ctx, &generated.GetRepoRequestOptions{
		Query: &generated.GetRepoQuery{Identifier: identifier, ByPath: new(filepath.IsAbs(identifier))},
	})
}

func fetchEnclosingRepo(ctx context.Context, api *roborevclient.Client, root string) (*generated.GetRepoResponse, error) {
	enclosing, err := fetchManagedRepo(ctx, api, root)
	if daemonNotFound(err) {
		// A stored path can now be inside an unregistered worktree.
		if main, gitErr := git.MainCheckoutRoot(ctx, root); gitErr == nil && main != root {
			return fetchManagedRepo(ctx, api, main)
		}
	}
	return enclosing, err
}

// lookupRepo returns nil when the caller should use the resolved identifier.
// A retired checkout can become an ordinary subdirectory of another repository.
func lookupRepo(ctx context.Context, api *roborevclient.Client, id repoIdentifier) (*generated.GetRepoResponse, error) {
	if id.pathCand != "" {
		return lookupBareRepo(ctx, api, id)
	}
	arg, root := id.arg, id.root
	if !filepath.IsAbs(root) {
		return nil, nil
	}
	path, err := filepath.Abs(arg)
	if err != nil || path == root {
		return nil, err
	}
	exact, err := fetchManagedRepo(ctx, api, path)
	var checkout string
	if arg == "." {
		checkout, _ = gitrepo.Root(ctx, path)
		if daemonNotFound(err) && checkout != "" && checkout != path && checkout != root {
			path = checkout
			exact, err = fetchManagedRepo(ctx, api, path)
		}
	}
	if daemonNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if checkout != "" && checkout != path {
		root = checkout
	}
	enclosing, err := fetchEnclosingRepo(ctx, api, root)
	if daemonNotFound(err) {
		return exact, nil
	}
	if err != nil {
		return nil, err
	}
	if exact.Repo.ID == enclosing.Repo.ID {
		return exact, nil
	}
	if checkout == path {
		return nil, fmt.Errorf("worktree and main checkout have separate histories; pass the full path to select one: %s or %s", path, root)
	}
	return nil, nestedRepoError(exact, enclosing)
}

func nestedRepoError(exact, enclosing *generated.GetRepoResponse) error {
	return fmt.Errorf("%s is stored as repository %q, but Git now resolves it to repository %q at %s\n"+
		"To select %q, temporarily rename %s on disk and retry with that full path.\n"+
		"To select %q, pass %s",
		exact.Repo.RootPath, exact.Repo.Name, enclosing.Repo.Name, enclosing.Repo.RootPath,
		exact.Repo.Name, exact.Repo.RootPath,
		enclosing.Repo.Name, enclosing.Repo.RootPath)
}

func isExplicitRepoPath(path string) bool {
	path = filepath.ToSlash(path)
	return filepath.IsAbs(path) || path == "." || path == ".." ||
		strings.HasPrefix(path, "./") || strings.HasPrefix(path, "../")
}

// resolveRepoFlag resolves a --repo flag value to the main repo root.
// An empty or "." value resolves to the current directory's repo.
// Used by tui and review commands that accept --repo with NoOptDefVal=".".
func resolveRepoFlag(ctx context.Context, path string) (string, error) {
	if path == "" || path == "." {
		path = "."
	}
	root, err := gitrepo.MainRoot(ctx, path)
	if err != nil || root == "" {
		return "", fmt.Errorf("not inside a git repository")
	}
	return root, nil
}

// resolveBranchFlag resolves a --branch flag value to a branch name.
// "HEAD" (the NoOptDefVal) resolves to the current branch. Any other value
// is returned as-is. Used by tui and review commands that accept --branch
// with NoOptDefVal="HEAD".
func resolveBranchFlag(ctx context.Context, value, repoPath string) (string, error) {
	if value == "HEAD" {
		branch := gitrepo.CurrentBranch(ctx, repoPath)
		if branch == "" {
			return "", fmt.Errorf("could not detect current branch")
		}
		return branch, nil
	}
	return value, nil
}

func repoCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "repo",
		Short: "Manage repositories in the roborev database",
		Long: `Manage repositories tracked by roborev.

Subcommands:
  list    - List all repositories with their review counts
  show    - Show details about a specific repository
  rename  - Rename a repository's display name
  move    - Update a repository's root path (after directory rename)
  delete  - Remove a repository from tracking
  merge   - Merge reviews from one repository into another
`,
	}

	cmd.AddCommand(repoListCmd())
	cmd.AddCommand(repoShowCmd())
	cmd.AddCommand(repoRenameCmd())
	cmd.AddCommand(repoMoveCmd())
	cmd.AddCommand(repoDeleteCmd())
	cmd.AddCommand(repoMergeCmd())

	return cmd
}

func repoListCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List all repositories",
		Long: `List all repositories tracked by roborev with their review counts.

Shows the display name, path, and number of reviews for each repository.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			api, err := repoAPIClient()
			if err != nil {
				return err
			}

			result, err := api.ListRepos(cmd.Context(), &generated.ListReposRequestOptions{Query: &generated.ListReposQuery{ReviewCounts: new(true)}})
			if err != nil {
				return daemonRequestError("list repos", err)
			}

			repos := result.Repos
			var total int64
			if len(repos) == 0 {
				fmt.Println("No repositories found")
				return nil
			}
			for _, r := range repos {
				if r.ReviewCount == nil {
					return fmt.Errorf("daemon did not return review counts; upgrade the daemon")
				}
			}

			w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
			fmt.Fprintf(w, "NAME\tPATH\tREVIEWS\n")
			for _, r := range repos {
				fmt.Fprintf(w, "%s\t%s\t%d\n", r.Name, r.RootPath, *r.ReviewCount)
				total += *r.ReviewCount
			}
			w.Flush()

			fmt.Printf("\nTotal: %d repositories, %d reviews\n", len(repos), total)
			return nil
		},
	}
}

func repoShowCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "show <path-or-name>",
		Short: "Show details about a repository",
		Long: `Show detailed information about a repository including stats.

The argument can be either the repository path or its display name.
"." means the current repository's main checkout, even from a linked worktree.
If that worktree and the main checkout have separate entries, "." stops and asks for a full path.
If a linked worktree has no entry, its path or a path inside it shows the main checkout's history.
If a path is stored as one repository but is now inside another tracked one,
the command stops.

Examples:
  roborev repo show my-project
  roborev repo show /path/to/project
  roborev repo show .
`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := resolveRepoIdentifier(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			api, err := repoAPIClient()
			if err != nil {
				return err
			}

			stats, err := getManagedRepo(cmd.Context(), api, id)
			if daemonNotFound(err) && filepath.IsAbs(id.root) {
				if main, gitErr := git.MainCheckoutRoot(cmd.Context(), id.root); gitErr == nil && main != id.root {
					stats, err = fetchManagedRepo(cmd.Context(), api, main)
				}
			}
			if err != nil {
				return daemonRequestError("get repository", err)
			}

			// Remove this check once the oldest supported --server daemon provides review counts.
			if stats.ReviewCounts == nil {
				return fmt.Errorf("daemon did not return review counts; upgrade the daemon")
			}
			fmt.Printf("Repository: %s\n", stats.Repo.Name)
			fmt.Printf("Path:       %s\n", stats.Repo.RootPath)
			fmt.Printf("Created:    %s\n", stats.Repo.CreatedAt.Format("2006-01-02 15:04:05"))
			fmt.Println()
			fmt.Printf("Jobs:       %d total\n", stats.TotalJobs)
			if stats.QueuedJobs > 0 {
				fmt.Printf("  Queued:   %d\n", stats.QueuedJobs)
			}
			if stats.RunningJobs > 0 {
				fmt.Printf("  Running:  %d\n", stats.RunningJobs)
			}
			fmt.Printf("  Done:     %d\n", stats.CompletedJobs)
			if stats.FailedJobs > 0 {
				fmt.Printf("  Failed:   %d\n", stats.FailedJobs)
			}
			fmt.Println()
			fmt.Printf("Reviews:    %d total\n", stats.ClosedReviews+stats.OpenReviews)
			fmt.Printf("  Passed:      %d\n", stats.PassedReviews)
			fmt.Printf("  Failed:      %d\n", stats.FailedReviews)
			fmt.Printf("  Closed:      %d\n", stats.ClosedReviews)
			fmt.Printf("  Open:        %d\n", stats.OpenReviews)

			return nil
		},
	}
}

func repoRenameCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "rename <path-or-name> <new-name>",
		Short: "Rename a repository's display name",
		Long: `Rename a repository's display name in the roborev database.

This changes the name stored in the database, which is shown in the TUI
and CLI output. It does NOT affect the filesystem or git repository.

NOTE: This is different from the display_name setting in .roborev.toml.
The database name defaults to the repository identity, or the directory name
when no identity is stored. Use this command to change it after the fact.

When to use rename vs move vs merge:
  - Use RENAME when you have ONE repo entry and want a different name
  - Use MOVE when you renamed/moved the directory on disk
  - Use MERGE when you have TWO repo entries that should be combined
    (e.g., after renaming a directory, you'll have both old and new entries)

The first argument can be either:
  - An explicit repository path, like "./sub" or "/path/to/repo".
    If a path is stored as one repository but is now inside another tracked one,
    the command stops.
  - The current database name
"." means the current repository's main checkout, even from a linked worktree.
If that worktree and the main checkout have separate entries, "." stops and asks for a full path.
Any other explicit path inside a checkout means that checkout's root.

Examples:
  # Give a friendlier name to the current directory's repo
  roborev repo rename . my-project

  # Rename by current database name
  roborev repo rename old-name new-name

  # Rename by path
  roborev repo rename /path/to/project better-name
`,
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			newName := args[1]

			if newName == "" {
				return fmt.Errorf("new name cannot be empty")
			}

			id, err := resolveRepoIdentifier(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			api, err := repoAPIClient()
			if err != nil {
				return err
			}

			identifier := id.root
			stats, err := lookupRepo(cmd.Context(), api, id)
			if err != nil {
				return daemonRequestError("get repository", err)
			}
			if stats != nil {
				identifier = stats.Repo.RootPath
			}
			result, err := api.RenameRepo(cmd.Context(), &generated.RenameRepoRequestOptions{
				Body: &generated.RenameRepoBody{Identifier: identifier, Name: newName, ByPath: filepath.IsAbs(identifier)},
			})
			if err != nil {
				return daemonRequestError("rename repo", err)
			}

			fmt.Printf("Renamed repository to %q\n", newName)

			// If the renamed repo's stored root_path no longer exists on disk,
			// hint the user about `repo move` so they know how to recover.
			repo := result.Repo
			if _, statErr := os.Stat(repo.RootPath); errors.Is(statErr, os.ErrNotExist) {
				fmt.Fprintf(os.Stderr,
					"\nNote: %s no longer exists on disk.\n"+
						"If the directory was moved, run:\n"+
						"  roborev repo move %q <new-path>\n",
					repo.RootPath, repo.RootPath)
			}
			return nil
		},
	}
}

func repoMoveCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "move <name-or-path> <new-path>",
		Short: "Update a repository's root path",
		Long: `Update the root_path stored for a repository in the roborev database.

Use this when a repository's directory has been renamed or moved on disk.
After moving, jobs continue to be associated with the same repo entry,
so reviews remain visible.

When to use move vs rename vs merge:
  - Use MOVE when the directory was renamed/moved on disk
  - Use RENAME to change the display name only
  - Use MERGE when you have TWO repo entries that should be combined

The first argument can be either:
  - The current database name
  - The current (or stale) repository path.
    If a path is stored as one repository but is now inside another tracked one,
    the command stops.
The second argument is the new path. It must be an existing directory inside a
Git checkout: this command does not move files. roborev stores the main
checkout's root, even if you pass a subdirectory or a linked worktree. If Git
can't find the main checkout from there, the command fails; pass the main
checkout's path instead. A worktree of a bare repository has no main checkout,
so roborev stores that worktree's root.

For either argument, "." means the current repository's main checkout.
If a linked worktree and the main checkout have separate entries, "." as the
first argument stops and asks for a full path.

Examples:
  # After 'mv old-project new-project', update the database from inside the new directory
  roborev repo move old-project .

  # Specify an explicit new path
  roborev repo move my-repo /Users/me/code/my-repo

  # Identify the source by its old (now stale) path
  roborev repo move /old/path /new/path
`,
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			newPathArg := args[1]

			newPath, err := resolveMoveTargetPath(cmd.Context(), newPathArg)
			if err != nil {
				return err
			}

			id, err := resolveRepoIdentifier(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			api, err := repoAPIClient()
			if err != nil {
				return err
			}

			stats, err := getManagedRepo(cmd.Context(), api, id)
			if err != nil {
				return daemonRequestError("get repository", err)
			}
			repo := stats.Repo

			// Recompute identity for the new location. For repos with a git remote
			// the identity stays stable; for local-only repos it changes to
			// local://<new-path>.
			newIdentity := config.ResolveRepoIdentity(newPath, nil)

			if _, err := api.MoveRepo(cmd.Context(), &generated.MoveRepoRequestOptions{
				Body: &generated.MoveRepoBody{RepoID: repo.ID, Path: newPath, Identity: newIdentity},
			}); err != nil {
				return daemonRequestError("move repo", err)
			}

			fmt.Printf("Moved repository %q to %s\n", repo.Name, newPath)
			return nil
		},
	}
}

// resolveMoveTargetPath resolves the second argument to roborev repo move.
// It accepts:
//   - "." or relative paths starting with ./ or ../
//   - absolute paths
//   - bare identifiers (treated as relative to cwd)
//
// Inside a git repository, return the main checkout.
func resolveMoveTargetPath(ctx context.Context, p string) (string, error) {
	if err := checkMoveDirectory(p); err != nil {
		return "", err
	}
	root, err := git.MainCheckoutRoot(ctx, p)
	if err == nil {
		err = checkMoveDirectory(root)
	}
	if err == nil {
		_, err = gitrepo.Root(ctx, root)
	}
	return filepath.ToSlash(root), err
}

func checkMoveDirectory(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("cannot use new repository path: %w", err)
	}
	if !info.IsDir() {
		return fmt.Errorf("new repository path %q is not a directory", path)
	}
	return nil
}

func repoDeleteCmd() *cobra.Command {
	var cascade bool
	var yes bool

	cmd := &cobra.Command{
		Use:   "delete <path-or-name>",
		Short: "Remove a repository from tracking",
		Long: `Remove a repository from the roborev database.

By default, this only removes the repository entry. Use --cascade to also
delete all associated jobs, reviews, and responses.

The argument can be either the repository path or its display name.
"." means the current repository's main checkout, even from a linked worktree.
If that worktree and the main checkout have separate entries, "." stops and asks for a full path.
Any other explicit path inside a checkout means that checkout's root.
If a path is stored as one repository but is now inside another tracked one,
the command stops.

Examples:
  roborev repo delete old-project
  roborev repo delete --cascade /path/to/deleted-project
  roborev repo delete --cascade --yes old-project
`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := resolveRepoIdentifier(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			api, err := repoAPIClient()
			if err != nil {
				return err
			}

			stats, err := getManagedRepo(cmd.Context(), api, id)
			if err != nil {
				return daemonRequestError("get repository", err)
			}
			repo := stats.Repo

			// Confirm deletion
			if !yes {
				fmt.Printf("Repository: %s (%s)\n", repo.Name, repo.RootPath)
				fmt.Printf("Jobs: %d\n", stats.TotalJobs)
				if cascade {
					fmt.Printf("\nThis will delete the repository AND all %d jobs/reviews.\n", stats.TotalJobs)
				} else if stats.TotalJobs > 0 {
					fmt.Printf("\nThis repository has %d jobs. Use --cascade to delete them too.\n", stats.TotalJobs)
					fmt.Println("Without --cascade, deletion will fail if jobs exist.")
				}
				fmt.Print("\nProceed? [y/N] ")
				var response string
				_, _ = fmt.Scanln(&response)
				if response != "y" && response != "Y" && response != "yes" {
					fmt.Println("Cancelled")
					return nil
				}
			}

			if _, err := api.DeleteRepo(cmd.Context(), &generated.DeleteRepoRequestOptions{
				Body: &generated.DeleteRepoBody{RepoID: repo.ID, Cascade: cascade},
			}); err != nil {
				return daemonRequestError("delete repo", err)
			}

			if cascade {
				fmt.Printf("Deleted repository %q and %d jobs\n", repo.Name, stats.TotalJobs)
			} else {
				fmt.Printf("Deleted repository %q\n", repo.Name)
			}
			return nil
		},
	}

	cmd.Flags().BoolVar(&cascade, "cascade", false, "also delete all jobs, reviews, and responses")
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "skip confirmation prompt")

	return cmd
}

func repoMergeCmd() *cobra.Command {
	var yes bool

	cmd := &cobra.Command{
		Use:   "merge <source> <target>",
		Short: "Merge reviews from one repository into another",
		Long: `Merge all reviews from one repository into another.

This MOVES all jobs/reviews from the source repo into the target repo,
then DELETES the source repo entry. The target repo's name is preserved.

Common use case - directory was renamed:
  When you rename a directory (e.g., "old-project" -> "new-project"),
  roborev creates a new repo entry for the new path. You end up with:
    - "old-project" (orphaned, path no longer exists, has old reviews)
    - "new-project" (active, has new reviews)

  Use merge to combine them:
    roborev repo merge old-project new-project

  Result: "new-project" now has all reviews from both entries.

When to use merge vs rename:
  - Use MERGE when you have TWO repo entries that should be combined
  - Use RENAME when you have ONE repo entry and just want a different name

Arguments can be either repository paths or database names.
"." means the current repository's main checkout, even from a linked worktree.
If that worktree and the main checkout have separate entries, "." stops and asks for a full path.
Any other explicit path inside a checkout means that checkout's root.
If a path is stored as one repository but is now inside another tracked one,
the command stops.
Use 'roborev repo list' to see all tracked repositories.

Examples:
  # After renaming directory from old-project to new-project
  roborev repo merge old-project new-project

  # Consolidate repos tracked under different paths (symlinks, etc.)
  roborev repo merge /old/path /current/path

  # Skip confirmation prompt
  roborev repo merge --yes old-name new-name
`,
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := resolveRepoIdentifier(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			targetID, err := resolveRepoIdentifier(cmd.Context(), args[1])
			if err != nil {
				return err
			}
			api, err := repoAPIClient()
			if err != nil {
				return err
			}

			sourceStats, err := getManagedRepo(cmd.Context(), api, id)
			if err != nil {
				return daemonRequestError("get source repository", err)
			}
			targetStats, err := getManagedRepo(cmd.Context(), api, targetID)
			if err != nil {
				return daemonRequestError("get target repository", err)
			}
			source, target := sourceStats.Repo, targetStats.Repo
			if source.ID == target.ID {
				return fmt.Errorf("source and target are the same repository")
			}

			// Confirm
			if !yes {
				fmt.Printf("Source: %s (%s) (%d jobs)\n", source.Name, source.RootPath, sourceStats.TotalJobs)
				fmt.Printf("Target: %s (%s)\n", target.Name, target.RootPath)
				fmt.Printf("\nThis will move %d jobs to %q (%s) and delete %q (%s).\n",
					sourceStats.TotalJobs, target.Name, target.RootPath, source.Name, source.RootPath)
				fmt.Print("\nProceed? [y/N] ")
				var response string
				_, _ = fmt.Scanln(&response)
				if response != "y" && response != "Y" && response != "yes" {
					fmt.Println("Cancelled")
					return nil
				}
			}

			result, err := api.MergeRepos(cmd.Context(), &generated.MergeReposRequestOptions{
				Body: &generated.MergeReposBody{SourceID: source.ID, TargetID: target.ID},
			})
			if err != nil {
				return daemonRequestError("merge repos", err)
			}

			fmt.Printf("Merged %d jobs from %q into %q\n", result.Moved, source.Name, target.Name)
			return nil
		},
	}

	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "skip confirmation prompt")

	return cmd
}

func repoAPIClient() (*roborevclient.Client, error) {
	if err := ensureDaemon(); err != nil {
		return nil, fmt.Errorf("connect to daemon: %w", err)
	}
	return getDaemonEndpoint().APIClient(0), nil
}
