package fix

import (
	"context"
	"fmt"

	"github.com/spf13/cobra"
	gitrepo "go.kenn.io/kit/git/repo"

	"go.kenn.io/roborev/cmd/roborev/cli"
	"go.kenn.io/roborev/cmd/roborev/session"
	"go.kenn.io/roborev/pkg/client/generated"
)

func resolveCurrentBranchFilter(ctx context.Context, worktreeRoot, branch string, allBranches bool) string {
	if allBranches {
		return ""
	}
	if branch != "" {
		return branch
	}
	return gitrepo.CurrentBranch(ctx, worktreeRoot)
}

func printOutsideRepoHint(ctx context.Context, cmd *cobra.Command, roots cli.RepoRoots) {
	if roots.InRepo {
		return
	}
	_, stats := session.QueryHintJobs(ctx, generated.ListJobsQuery{
		IncludeTotals: new(generated.ListJobsQueryIncludeTotalsTrue),
		Status:        new("done"), Closed: new(generated.ListJobsQueryClosedFalse),
	})
	if stats.RepoCount != nil && *stats.RepoCount > 0 {
		fmt.Fprintf(cmd.ErrOrStderr(), "hint: no open jobs for repository path %s; the daemon has completed, unclosed jobs in %s; see roborev repo list, then roborev job list --repo <path> --all-branches\n", roots.MainRepoRoot, cli.Plural(int(*stats.RepoCount), "repo"))
	}
}
