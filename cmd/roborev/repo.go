package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"
	gitrepo "go.kenn.io/kit/git/repo"

	"go.kenn.io/roborev/internal/config"
	roborevclient "go.kenn.io/roborev/pkg/client"
	"go.kenn.io/roborev/pkg/client/generated"
)

type repoIdentifier struct {
	identifier string
	byPath     bool
	pathCand   string
}

func isExplicitRepoPath(identifier string) bool {
	if filepath.IsAbs(identifier) {
		return true
	}
	slashed := filepath.ToSlash(identifier)
	return slashed == "." || slashed == ".." ||
		strings.HasPrefix(slashed, "./") ||
		strings.HasPrefix(slashed, "../")
}

// resolveRepoIdentifier classifies a repository argument as an explicit
// filesystem path, a bare display name, or a bare name that also names a local
// directory outside any enclosing git repository (a git repo root or a non-git
// directory).
//
// Explicit paths (".", "..", "./...", "../...", or absolute paths) always
// resolve to their enclosing git repository root (or absolute path if not in a
// git repo). Bare arguments never climb into an enclosing git repository, so a
// subdirectory or file in the current repo cannot shadow another tracked
// repository's name or silently target the enclosing repository.
func resolveRepoIdentifier(ctx context.Context, identifier string) repoIdentifier {
	if isExplicitRepoPath(identifier) {
		return repoIdentifier{
			identifier: resolvePathToGitRoot(ctx, identifier),
			byPath:     true,
		}
	}

	if pathCand, ok := bareLocalRepoPath(ctx, identifier); ok {
		return repoIdentifier{
			identifier: identifier,
			pathCand:   pathCand,
		}
	}

	return repoIdentifier{identifier: identifier}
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

func lookupRepo(ctx context.Context, api *roborevclient.Client, ref repoIdentifier) (*generated.GetRepoResponse, error) {
	if ref.pathCand == "" {
		return api.GetRepo(ctx, &generated.GetRepoRequestOptions{
			Query: &generated.GetRepoQuery{Identifier: ref.identifier, ByPath: new(ref.byPath)},
		})
	}

	byName, nameErr := api.GetRepo(ctx, &generated.GetRepoRequestOptions{
		Query: &generated.GetRepoQuery{Identifier: ref.identifier, ByPath: new(false)},
	})
	if nameErr != nil && !isRepoNotFound(nameErr) {
		return nil, nameErr
	}

	byPath, pathErr := api.GetRepo(ctx, &generated.GetRepoRequestOptions{
		Query: &generated.GetRepoQuery{Identifier: ref.pathCand, ByPath: new(true)},
	})
	if pathErr != nil && !isRepoNotFound(pathErr) {
		return nil, pathErr
	}

	switch {
	case nameErr == nil && pathErr == nil:
		if byName.Repo.ID == byPath.Repo.ID {
			return byName, nil
		}
		return nil, fmt.Errorf(
			"repository %q is ambiguous; matches both a name and a local repository path; use a repository path:\n  %s (name: %s)\n  %s (name: %s)",
			ref.identifier,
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

func isRepoNotFound(err error) bool {
	var status interface{ StatusCode() int }
	return errors.As(err, &status) && status.StatusCode() == http.StatusNotFound
}

// resolvePathToGitRoot resolves a filesystem path to its git repository root.
// If not in a git repo, returns the absolute path.
func resolvePathToGitRoot(ctx context.Context, path string) string {
	absPath, err := filepath.Abs(path)
	if err != nil {
		return path
	}

	repoRoot, err := gitrepo.Root(ctx, absPath)
	if err != nil {
		// Not a git repo or git error, fall back to absolute path
		return absPath
	}

	return repoRoot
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
				fmt.Fprintf(w, "%s\t%s\t%d\n", sanitizeSearchSingleLine(r.Name), sanitizeSearchSingleLine(r.RootPath), *r.ReviewCount)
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
Explicit paths (like ".", "./sub", or "/path/to/repo") resolve to the
enclosing git repository root.

Examples:
  roborev repo show my-project
  roborev repo show /path/to/project
  roborev repo show .
`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ref := resolveRepoIdentifier(cmd.Context(), args[0])

			api, err := repoAPIClient()
			if err != nil {
				return err
			}

			stats, err := lookupRepo(cmd.Context(), api, ref)
			if err != nil {
				return daemonRequestError("get repository", err)
			}

			// Remove this check once the oldest supported --server daemon provides review counts.
			if stats.ReviewCounts == nil {
				return fmt.Errorf("daemon did not return review counts; upgrade the daemon")
			}
			fmt.Printf("Repository: %s\n", sanitizeSearchSingleLine(stats.Repo.Name))
			fmt.Printf("Path:       %s\n", sanitizeSearchSingleLine(stats.Repo.RootPath))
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
  - The current database name
  - The repository path (explicit paths like ".", "./sub", or "/path/to/repo"
    resolve to the enclosing git repository root)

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
			ref := resolveRepoIdentifier(cmd.Context(), args[0])
			newName := args[1]

			if newName == "" {
				return fmt.Errorf("new name cannot be empty")
			}

			api, err := repoAPIClient()
			if err != nil {
				return err
			}

			identifier, byPath := ref.identifier, ref.byPath
			if ref.pathCand != "" {
				stats, err := lookupRepo(cmd.Context(), api, ref)
				if err != nil {
					return daemonRequestError("rename repo", err)
				}
				identifier, byPath = stats.Repo.RootPath, true
			}

			result, err := api.RenameRepo(cmd.Context(), &generated.RenameRepoRequestOptions{
				Body: &generated.RenameRepoBody{Identifier: identifier, Name: newName, ByPath: byPath},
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
					sanitizeSearchSingleLine(repo.RootPath), repo.RootPath)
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
  - The current (or stale) repository path (explicit paths like ".", "./sub",
    or "/path/to/repo" resolve to the enclosing git repository root)
The second argument is the new path. "." resolves to the current
directory's git repository root.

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
			ref := resolveRepoIdentifier(cmd.Context(), args[0])
			newPathArg := args[1]

			newPath, err := resolveMoveTargetPath(cmd.Context(), newPathArg)
			if err != nil {
				return err
			}

			api, err := repoAPIClient()
			if err != nil {
				return err
			}

			stats, err := lookupRepo(cmd.Context(), api, ref)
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

			fmt.Printf("Moved repository %q to %s\n", repo.Name, sanitizeSearchSingleLine(newPath))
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
// If the resolved path is inside a git repository, the repo root is returned.
func resolveMoveTargetPath(ctx context.Context, p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", fmt.Errorf("resolve path: %w", err)
	}
	if root, err := gitrepo.Root(ctx, abs); err == nil && root != "" {
		return filepath.ToSlash(root), nil
	}
	return filepath.ToSlash(abs), nil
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
Explicit paths (like ".", "./sub", or "/path/to/repo") resolve to the
enclosing git repository root.

Examples:
  roborev repo delete old-project
  roborev repo delete --cascade /path/to/deleted-project
  roborev repo delete --cascade --yes old-project
`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ref := resolveRepoIdentifier(cmd.Context(), args[0])

			api, err := repoAPIClient()
			if err != nil {
				return err
			}

			stats, err := lookupRepo(cmd.Context(), api, ref)
			if err != nil {
				return daemonRequestError("get repository", err)
			}
			repo := stats.Repo

			// Confirm deletion
			if !yes {
				fmt.Printf("Repository: %s (%s)\n", sanitizeSearchSingleLine(repo.Name), sanitizeSearchSingleLine(repo.RootPath))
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
Explicit paths (like ".", "./sub", or "/path/to/repo") resolve to the
enclosing git repository root.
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
			sourceRef := resolveRepoIdentifier(cmd.Context(), args[0])
			targetRef := resolveRepoIdentifier(cmd.Context(), args[1])

			api, err := repoAPIClient()
			if err != nil {
				return err
			}

			sourceStats, err := lookupRepo(cmd.Context(), api, sourceRef)
			if err != nil {
				return daemonRequestError("get source repository", err)
			}
			targetStats, err := lookupRepo(cmd.Context(), api, targetRef)
			if err != nil {
				return daemonRequestError("get target repository", err)
			}
			source, target := sourceStats.Repo, targetStats.Repo
			if source.ID == target.ID {
				return fmt.Errorf("source and target are the same repository")
			}

			// Confirm
			if !yes {
				fmt.Printf("Source: %s (%s) (%d jobs)\n", sanitizeSearchSingleLine(source.Name), sanitizeSearchSingleLine(source.RootPath), sourceStats.TotalJobs)
				fmt.Printf("Target: %s (%s)\n", sanitizeSearchSingleLine(target.Name), sanitizeSearchSingleLine(target.RootPath))
				fmt.Printf("\nThis will move %d jobs to %q (%s) and delete %q (%s).\n",
					sourceStats.TotalJobs, target.Name, sanitizeSearchSingleLine(target.RootPath), source.Name, sanitizeSearchSingleLine(source.RootPath))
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
