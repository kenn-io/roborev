package review

import (
	"context"
	"strings"

	gitrepo "go.kenn.io/kit/git/repo"

	"go.kenn.io/roborev/internal/git"
	"go.kenn.io/roborev/internal/storage"
)

// FilterReachableJobs returns only those jobs relevant to the current worktree
// by matching the job's stored Branch field against the current (or overridden)
// branch. In the default current-branch path, branchless jobs are also included
// when they are dirty or their reviewed ref belongs to the current branch
// lineage, matching the agent hook's commit-scoped actionable-review check.
// Branchless compact results are a broader exception the hook does not share:
// they belong to the whole repository, so they are included on any branch and
// on a detached HEAD.
// branchOverride is the explicit --branch value for non-mutating flows (e.g.
// --list). Mutating flows (fix, --batch) pass "" so that the current branch is
// auto-detected. Callers that want all branches (--all-branches) skip this
// function entirely.
func FilterReachableJobs(
	ctx context.Context,
	worktreeRoot, branchOverride string,
	jobs []storage.ReviewJob,
) []storage.ReviewJob {
	matchBranch := branchOverride
	if matchBranch == "" {
		matchBranch = gitrepo.CurrentBranch(ctx, worktreeRoot)
	}
	allowBranchlessLineage := branchOverride == "" && matchBranch != ""
	var lineageMatcher *git.BranchLineageMatcher
	lineageMatcherLoaded := false
	lineageMatches := func(ref string) bool {
		if !lineageMatcherLoaded {
			lineageMatcherLoaded = true
			lineageMatcher, _ = git.NewBranchLineageMatcherCtx(ctx, worktreeRoot, matchBranch, "HEAD")
			refs := make([]string, 0, len(jobs))
			for _, j := range jobs {
				refs = append(refs, j.GitRef)
			}
			if lineageMatcher != nil && lineageMatcher.ResolveRefs(ctx, refs) != nil {
				lineageMatcher = nil
			}
		}
		return lineageMatcher != nil && lineageMatcher.Matches(ref)
	}
	var lineagePatchIDs map[string]string
	lineagePatchIDsLoaded := false
	patchIDMatches := func(patchID string) bool {
		if patchID == "" {
			return false
		}
		if !lineagePatchIDsLoaded {
			lineagePatchIDsLoaded = true
			// Fail closed when the default branch or merge-base cannot be
			// determined, matching NewBranchLineageMatcherCtx so inherited
			// trunk commits never leak onto a feature branch.
			defaultBranch, err := gitrepo.DefaultBranch(ctx, worktreeRoot)
			if err != nil {
				return false
			}
			revRange := "HEAD"
			if !git.IsOnBaseBranch(worktreeRoot, matchBranch, defaultBranch) {
				mergeBase, err := git.BranchMergeBase(ctx, worktreeRoot, defaultBranch, "HEAD")
				if err != nil || mergeBase == "" {
					return false
				}
				revRange = mergeBase + "..HEAD"
			}
			lineagePatchIDs, _ = git.GetRangePatchIDs(ctx, worktreeRoot, revRange)
		}
		_, ok := lineagePatchIDs[patchID]
		return ok
	}
	var detachedRefs map[string]struct{}
	if matchBranch == "" {
		detachedRefs = detachedHeadReviewRefs(ctx, worktreeRoot)
	}
	var filtered []storage.ReviewJob
	for _, j := range jobs {
		if branchMatch(matchBranch, j.Branch) {
			filtered = append(filtered, j)
			continue
		}
		if allowBranchlessLineage && branchlessJobMatchesCurrentLineage(j, lineageMatches, patchIDMatches) {
			filtered = append(filtered, j)
			continue
		}
		if len(detachedRefs) > 0 && jobMatchesDetachedRef(ctx, worktreeRoot, detachedRefs, j) {
			filtered = append(filtered, j)
		}
	}
	return filtered
}

// branchMatch returns true when a job's branch matches the target.
// Both must be known and equal. Branchless lineage matching is handled
// separately for the default current-branch path.
func branchMatch(matchBranch, jobBranch string) bool {
	if matchBranch == "" || jobBranch == "" {
		return false
	}
	return jobBranch == matchBranch
}

func branchlessJobMatchesCurrentLineage(job storage.ReviewJob, lineageMatches func(string) bool, patchIDMatches func(string) bool) bool {
	if strings.TrimSpace(job.Branch) != "" {
		return false
	}
	if job.JobType == storage.JobTypeCompact {
		return true
	}
	ref := strings.TrimSpace(job.GitRef)
	if ref == "" || ref == "dirty" {
		return true
	}
	isRange := false
	if _, end, ok := git.ParseRange(ref); ok {
		isRange = true
		ref = strings.TrimSpace(end)
	}
	if ref == "" {
		return false
	}
	if lineageMatches != nil && lineageMatches(ref) {
		return true
	}
	if job.Source == storage.JobSourceReviewPrompt {
		return false
	}
	return !isRange && patchIDMatches != nil && patchIDMatches(job.PatchID)
}

func detachedHeadReviewRefs(ctx context.Context, worktreeRoot string) map[string]struct{} {
	head, err := gitrepo.Resolve(ctx, worktreeRoot, "HEAD")
	if err != nil {
		return nil
	}

	refs := make(map[string]struct{})
	seen := make(map[string]struct{})
	stack := []string{head}
	for len(stack) > 0 {
		sha := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if _, ok := seen[sha]; ok {
			continue
		}
		seen[sha] = struct{}{}
		refs[sha] = struct{}{}
		if git.GetBranchName(worktreeRoot, sha) != "" {
			continue
		}
		parents, err := git.GetCommitParents(worktreeRoot, sha)
		if err == nil {
			stack = append(stack, parents...)
		}
	}
	return refs
}

func jobMatchesDetachedRef(ctx context.Context, worktreeRoot string, refs map[string]struct{}, job storage.ReviewJob) bool {
	if job.JobType == storage.JobTypeCompact && job.Branch == "" {
		return true
	}
	if job.GitRef == "" || job.GitRef == "dirty" {
		return false
	}
	ref := job.GitRef
	if _, end, ok := git.ParseRange(ref); ok {
		ref = end
	}
	sha, err := gitrepo.Resolve(ctx, worktreeRoot, ref)
	if err != nil {
		return false
	}
	_, ok := refs[sha]
	return ok
}
