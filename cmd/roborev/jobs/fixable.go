package jobs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strings"

	gitrepo "go.kenn.io/kit/git/repo"

	"go.kenn.io/roborev/cmd/roborev/cli"
	"go.kenn.io/roborev/cmd/roborev/lifecycle"
	"go.kenn.io/roborev/internal/git"
	"go.kenn.io/roborev/internal/review"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/pkg/client/generated"
)

// filterFixable keeps the open failing reviews and analyses that apply to this
// checkout. It keeps failed panels without findings, so that the roborev-fix
// skill can say they need a rerun. It says how many default-branch reviews need
// a pull first.
func filterFixable(ctx context.Context, roots cli.RepoRoots, jobs []storage.ReviewJob, notices io.Writer) ([]storage.ReviewJob, error) {
	for i := range jobs {
		if jobs[i].Branch == "(none)" {
			jobs[i].Branch = ""
		}
	}
	jobs = review.FilterReachableJobs(ctx, roots.WorktreeRoot, "", review.FilterFixCandidates(jobs))
	jobs, skipped, err := dropOtherCloneJobsMissingHere(ctx, roots, jobs)
	if err != nil {
		return nil, err
	}
	if skipped > 0 {
		fmt.Fprintf(notices, "Skipped %d default-branch review(s) of commits not on your local default branch; check out and pull the default branch to include them.\n", skipped)
	}
	return jobs, nil
}

// dropOtherCloneJobsMissingHere removes other clones' reviews of commits this
// clone doesn't have, since shared history can include unfetched commits. This
// checkout's local reviews stay even when their commit is gone. The CI poller
// can fetch a default-branch commit before the local branch advances.
func dropOtherCloneJobsMissingHere(
	ctx context.Context, roots cli.RepoRoots, jobs []storage.ReviewJob,
) ([]storage.ReviewJob, int, error) {
	skipped := 0
	isLocal := localJobMatcher(ctx, roots.MainRepoRoot)
	branchPatchIDs := make(map[string]map[string]string)
	var checkErr error
	jobs = slices.DeleteFunc(jobs, func(job storage.ReviewJob) bool {
		if checkErr != nil {
			return false
		}
		if job.Source != storage.JobSourceCIBranch {
			local, err := isLocal(job)
			if err != nil || local {
				checkErr = err
				return false
			}
		}
		applies, err := otherCloneJobApplies(ctx, roots.WorktreeRoot, job, branchPatchIDs)
		checkErr = err
		if !applies && job.Source == storage.JobSourceCIBranch {
			skipped++
		}
		return !applies
	})
	// A canceled context fails every check, which would look like no jobs.
	return jobs, skipped, errors.Join(checkErr, ctx.Err())
}

// Only fetch the daemon's machine ID when a synced job has the same path.
func localJobMatcher(ctx context.Context, mainRoot string) func(storage.ReviewJob) (bool, error) {
	here := filepath.ToSlash(filepath.Clean(mainRoot))
	var status *generated.DaemonStatus
	return func(job storage.ReviewJob) (bool, error) {
		if filepath.ToSlash(filepath.Clean(job.RepoPath)) != here {
			return false, nil
		}
		if job.SourceMachineID == nil {
			return true, nil
		}
		if status == nil {
			var err error
			status, err = lifecycle.FetchDaemonStatus(ctx, lifecycle.GetDaemonEndpoint())
			if err != nil {
				return false, err
			}
		}
		return status.MachineID != nil && *status.MachineID == *job.SourceMachineID, nil
	}
}

// otherCloneJobApplies reports whether another clone's review applies here. A
// committed review that names a branch must be on that local branch; fetching
// its commit is not enough. When a clean rebase changed the commit SHA in one
// clone, a single-commit review with a recorded patch-id still applies if that
// patch-id is present on the matching local branch.
func otherCloneJobApplies(
	ctx context.Context,
	worktreeRoot string,
	job storage.ReviewJob,
	patchIDCache map[string]map[string]string,
) (bool, error) {
	ref := strings.TrimSpace(job.GitRef)
	isRange := false
	if _, end, ok := git.ParseRange(ref); ok {
		isRange = true
		ref = strings.TrimSpace(strings.TrimPrefix(end, ".")) // a..b or a...b
	}
	if job.JobType == storage.JobTypeCompact || !gitrepo.LooksLikeSHA(ref) {
		return false, nil
	}
	var target string
	if job.Branch != "" {
		var err error
		target, err = gitrepo.Resolve(ctx, worktreeRoot, "refs/heads/"+job.Branch)
		if err != nil {
			return false, nil
		}
	}
	if sha, err := git.ResolveCommitCtx(ctx, worktreeRoot, ref); err == nil {
		if job.Branch == "" {
			return true, nil
		}
		ok, err := gitrepo.IsAncestor(ctx, worktreeRoot, sha, target)
		if err != nil || ok {
			return ok, err
		}
	}
	if isRange || job.PatchID == "" || job.Source == storage.JobSourceReviewPrompt {
		return false, nil
	}
	return branchHasPatchID(ctx, worktreeRoot, job.Branch, target, job.PatchID, patchIDCache)
}

func branchHasPatchID(
	ctx context.Context,
	worktreeRoot, branch, targetSHA, patchID string,
	cache map[string]map[string]string,
) (bool, error) {
	cacheKey := "HEAD"
	if branch != "" {
		cacheKey = "refs/heads/" + branch
	}
	ids, cached := cache[cacheKey]
	if !cached {
		tip := targetSHA
		if tip == "" {
			var err error
			tip, err = gitrepo.Resolve(ctx, worktreeRoot, "HEAD")
			if err != nil {
				cache[cacheKey] = nil
				return false, nil
			}
		}
		revRange := tip
		if branch != "" {
			defaultBranch, err := gitrepo.DefaultBranch(ctx, worktreeRoot)
			if err != nil {
				cache[cacheKey] = nil
				return false, nil
			}
			if !git.IsOnBaseBranch(worktreeRoot, branch, defaultBranch) {
				mergeBase, err := git.BranchMergeBase(ctx, worktreeRoot, defaultBranch, tip)
				if err != nil || mergeBase == "" {
					cache[cacheKey] = nil
					return false, nil
				}
				revRange = mergeBase + ".." + tip
			}
		}
		computed, err := git.GetRangePatchIDs(ctx, worktreeRoot, revRange)
		if err != nil {
			if ctx.Err() != nil {
				return false, ctx.Err()
			}
			cache[cacheKey] = nil
			return false, nil
		}
		ids = computed
		cache[cacheKey] = ids
	}
	_, ok := ids[patchID]
	return ok, nil
}
