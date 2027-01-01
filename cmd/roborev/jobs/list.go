// Package jobs holds the commands that list, read, wait for and answer review jobs.
package jobs

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"
	gitrepo "go.kenn.io/kit/git/repo"

	"go.kenn.io/roborev/cmd/roborev/cli"
	"go.kenn.io/roborev/cmd/roborev/internal/texttable"
	"go.kenn.io/roborev/cmd/roborev/lifecycle"
	"go.kenn.io/roborev/cmd/roborev/session"
	"go.kenn.io/roborev/internal/git"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/pkg/client/generated"
)

func ListCmd() *cobra.Command {
	var (
		branch        string
		allBranches   bool
		repoPath      string
		limit         int
		status        repeatCountedString
		analysisType  string
		analysisFiles []string
		jsonOutput    bool
		closed        bool
		open          bool
		fixable       bool
	)

	cmd := &cobra.Command{
		Use:   "list",
		Short: "List review jobs",
		Long: `List review jobs with optional filtering.

By default, lists jobs for the current repo and branch.
Outside a git repository, lists jobs for repos under the current directory.
Read a job's stored prompt with roborev job show --prompt --job <id>.

Examples:
  roborev list                        # Jobs for current repo/branch
  roborev list --json                 # Output as JSON
  roborev list --branch main          # Jobs for main branch
  roborev list --all-branches         # Jobs across all branches
  roborev list --status done          # Only completed jobs
  roborev list --open                 # Only open (unresolved) reviews
  roborev list --closed               # Only closed reviews
  roborev list --fixable              # Open failing reviews that apply to this checkout
  roborev list --limit 5              # Show at most 5 jobs`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if branch != "" && allBranches {
				return cli.UsageError(cmd, fmt.Errorf("--branch and --all-branches are mutually exclusive"))
			}
			if status.count > 1 {
				return cli.UsageError(cmd, fmt.Errorf("--status accepts one status; pass it once"))
			}
			if status.count > 0 && !storage.JobStatus(status.value).Valid() {
				return cli.ValidationError(cmd, fmt.Errorf("unknown --status %q; use one of %s",
					status.value, strings.Join(storage.JobStatusNames(), ", ")))
			}

			ctx := cmd.Context()
			ep := lifecycle.GetDaemonEndpoint()
			if ep.IsRemote() && (repoPath != "" || len(analysisFiles) > 0) {
				return cli.UsageError(cmd, fmt.Errorf("remote list uses server repository grants; local path filters are unavailable"))
			}
			if ep.IsRemote() && fixable {
				return cli.UsageError(cmd, fmt.Errorf("--fixable compares reviews with this checkout; it is unavailable with a remote server"))
			}
			var roots cli.RepoRoots
			if fixable {
				var err error
				if roots, err = cli.CurrentRepoRoots(ctx); err != nil {
					return err
				}
				if !roots.InRepo {
					return cli.UsageError(cmd, fmt.Errorf("--fixable needs a git repository"))
				}
			}
			if err := lifecycle.EnsureDaemon(); err != nil {
				return fmt.Errorf("connect to daemon: %w", err)
			}
			// Local startup or restart may select a new daemon address.
			ep = lifecycle.GetDaemonEndpoint()

			// Auto-resolve repo from cwd when not specified.
			// Use worktree root for branch detection, main repo root for API queries
			// (daemon stores jobs under the main repo path).
			localRepoPath := repoPath
			if !ep.IsRemote() && (repoPath == "" || len(analysisFiles) > 0) {
				if root, err := gitrepo.Root(ctx, cmp.Or(repoPath, ".")); err == nil {
					localRepoPath = root
				}
			}
			if repoPath == "" && !ep.IsRemote() {
				if root, err := gitrepo.MainRoot(ctx, "."); err == nil {
					repoPath = root
				}
			} else if repoPath != "" {
				root, err := session.ResolveKnownRepo(cmd, ep, repoPath)
				if err != nil {
					return err
				}
				repoPath = root
			}
			// Auto-resolve branch from the target repo when not specified.
			if branch == "" && !allBranches && localRepoPath != "" {
				branch = gitrepo.CurrentBranch(ctx, localRepoPath)
			}

			// Workspace mode: not in a git repo and no --repo specified
			var repoPrefix string
			if repoPath == "" && localRepoPath == "" && !ep.IsRemote() {
				if abs, err := filepath.Abs("."); err == nil {
					repoPrefix = filepath.ToSlash(abs)
				}
			}

			// Build query URL
			params := generated.ListJobsQuery{OmitStats: new(generated.ListJobsQueryOmitStatsTrue), OmitPrompt: new(generated.ListJobsQueryOmitPromptTrue)}
			if repoPrefix != "" {
				params.RepoPrefix = new(repoPrefix)
			} else if repoPath != "" {
				params.Repo = []string{repoPath}
				if !cmd.Flags().Changed("repo") {
					params.SharedHistory = new(true)
				}
			}
			if branch != "" && (repoPrefix == "" || cmd.Flags().Changed("branch")) {
				params.Branch = new(branch)
				params.BranchIncludeEmpty = new(generated.ListJobsQueryBranchIncludeEmpty("true"))
			}
			if status.value != "" {
				params.Status = new(status.value)
			}
			if analysisType != "" {
				params.AnalysisType = new(analysisType)
			}
			if len(analysisFiles) > 0 {
				basePath := localRepoPath
				if basePath == "" {
					basePath = repoPath
				}
				params.AnalysisFile = make([]string, 0, len(analysisFiles))
				for _, file := range analysisFiles {
					params.AnalysisFile = append(params.AnalysisFile, cli.NormalizeRepoFile(basePath, file))
				}
			}
			if closed {
				params.Closed = new(generated.ListJobsQueryClosed("true"))
			} else if open {
				params.Closed = new(generated.ListJobsQueryClosed("false"))
			}
			params.Limit = new(int64(limit))
			timeout := 5 * time.Second
			if fixable {
				// filterFixable matches branches, because the server cannot
				// tell which branchless reviews belong to this checkout.
				params.Branch, params.BranchIncludeEmpty = nil, nil
				params.Status = new(string(storage.JobStatusDone))
				params.Closed = new(generated.ListJobsQueryClosedFalse)
				params.Limit = new(int64(0))
				timeout = 30 * time.Second
			}

			client := ep.APIClient(timeout)
			resp, err := client.ListJobsRaw(cmd.Context(), &generated.ListJobsRequestOptions{Query: &params})
			if err != nil {
				return fmt.Errorf("failed to connect to daemon (is it running?)")
			}
			jobsResp, err := session.DecodeDaemonResponse[struct {
				Jobs    []storage.ReviewJob `json:"jobs"`
				HasMore bool                `json:"has_more"`
			}](resp, "list jobs")
			if err != nil {
				return err
			}
			if fixable {
				jobsResp.Jobs, err = filterFixable(ctx, roots, jobsResp.Jobs, cmd.ErrOrStderr())
				if err != nil {
					return err
				}
			}

			if jsonOutput {
				enc := jsontext.NewEncoder(os.Stdout, jsontext.WithIndent("  "))
				if err := json.MarshalEncode(enc, jobsResp.Jobs); err != nil {
					return err
				}
				if jobsResp.HasMore {
					fmt.Fprintln(cmd.ErrOrStderr(), "hint: more jobs exist; raise --limit")
				}
				if len(jobsResp.Jobs) == 0 {
					listEmptyHint(ctx, cmd, params)
				}
				return nil
			}

			if len(jobsResp.Jobs) == 0 {
				fmt.Println("No jobs found.")
				listEmptyHint(ctx, cmd, params)
				return nil
			}

			w := texttable.NewWriter(os.Stdout)
			showFiles := false
			for _, j := range jobsResp.Jobs {
				if len(j.AnalysisFiles) > 0 {
					showFiles = true
					break
				}
			}
			if showFiles {
				fmt.Fprintf(w, "ID\tSHA\tRepo\tAgent\tStatus\tVerdict\tTime\tFiles\n")
			} else {
				fmt.Fprintf(w, "ID\tSHA\tRepo\tAgent\tStatus\tVerdict\tTime\n")
			}
			for _, j := range jobsResp.Jobs {
				elapsed := ""
				if j.StartedAt != nil {
					if j.FinishedAt != nil {
						elapsed = j.FinishedAt.Sub(*j.StartedAt).Round(time.Second).String()
					} else {
						elapsed = time.Since(*j.StartedAt).Round(time.Second).String() + "..."
					}
				}
				if showFiles {
					fmt.Fprintf(w, "%d\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
						j.ID, git.ShortRef(j.GitRef), j.RepoName, j.Agent, j.Status,
						pointerText(j.Verdict, "-"), elapsed, strings.Join(j.AnalysisFiles, ", "))
				} else {
					fmt.Fprintf(w, "%d\t%s\t%s\t%s\t%s\t%s\t%s\n",
						j.ID, git.ShortRef(j.GitRef), j.RepoName, j.Agent, j.Status,
						pointerText(j.Verdict, "-"), elapsed)
				}
			}
			w.Flush()

			if jobsResp.HasMore {
				fmt.Println("(more results available, use --limit to increase)")
			}

			return nil
		},
	}

	cmd.Flags().StringVar(&branch, "branch", "", "filter by branch (default: current branch)")
	cmd.Flags().BoolVar(&allBranches, "all-branches", false, "include jobs from all branches")
	cmd.Flags().StringVar(&repoPath, "repo", "", "filter by repo path (default: current repo)")
	cmd.Flags().IntVar(&limit, "limit", 50, "max number of jobs to return")
	cmd.Flags().Var(&status, "status", "filter by one status ("+strings.Join(storage.JobStatusNames(), ", ")+")")
	cmd.Flags().StringVar(&analysisType, "analysis-type", "", "filter by recorded analysis type")
	cmd.Flags().StringArrayVar(&analysisFiles, "file", nil, "filter by recorded repository-relative analysis file")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "output as JSON")
	cmd.Flags().BoolVar(&closed, "closed", false, "show only closed reviews")
	cmd.Flags().BoolVar(&open, "open", false, "show only open reviews")
	cmd.Flags().BoolVar(&open, "unaddressed", false, "show only open reviews")
	_ = cmd.Flags().MarkHidden("unaddressed")
	cmd.Flags().BoolVar(&fixable, "fixable", false, "show every open failing review or analysis that applies to this checkout")
	for _, other := range []string{"branch", "all-branches", "repo", "limit", "status", "closed"} {
		cmd.MarkFlagsMutuallyExclusive("fixable", other)
	}
	cmd.MarkFlagsMutuallyExclusive("closed", "open")
	cmd.MarkFlagsMutuallyExclusive("closed", "unaddressed")
	return cmd
}

// repeatCountedString is a string flag that counts how often it was set, so a
// repeated single-value flag can be rejected instead of keeping the last value.
type repeatCountedString struct {
	value string
	count int
}

func (s *repeatCountedString) String() string { return s.value }
func (s *repeatCountedString) Type() string   { return "string" }
func (s *repeatCountedString) Set(v string) error {
	s.value = v
	s.count++
	return nil
}

func listEmptyHint(ctx context.Context, cmd *cobra.Command, params generated.ListJobsQuery) {
	switch {
	case params.RepoPrefix != nil:
		prefix := *params.RepoPrefix
		params.RepoPrefix, params.OmitStats = nil, nil
		params.IncludeTotals = new(generated.ListJobsQueryIncludeTotalsTrue)
		if _, stats := session.QueryHintJobs(ctx, params); stats.Total != nil && stats.RepoCount != nil && *stats.Total > 0 {
			fmt.Fprintf(cmd.ErrOrStderr(), "hint: no matching jobs for repos under %s; the daemon has %d matching jobs in %s; see roborev repo list, then roborev job list --repo <path> --all-branches\n", prefix, *stats.Total, cli.Plural(int(*stats.RepoCount), "repo"))
		}
	case params.Branch != nil && !cmd.Flags().Changed("branch"):
		branch := *params.Branch
		params.Branch, params.BranchIncludeEmpty = nil, nil
		if jobs, _ := session.QueryHintJobs(ctx, params); jobs > 0 {
			fmt.Fprintf(cmd.ErrOrStderr(), "hint: no matching jobs on branch %s; other branches have matching jobs; run again with --all-branches\n", branch)
		}
	}
}
