package review

import (
	"context"
	"slices"
	"strings"

	gitrepo "go.kenn.io/kit/git/repo"

	"go.kenn.io/roborev/internal/git"
	"go.kenn.io/roborev/internal/storage"
)

// FilterReachableJobs returns only those jobs relevant to the current worktree.
// When branchOverride is set, it matches only jobs recorded on that branch.
// In the default current-branch path, it keeps jobs whose stored Branch matches
// the current branch, branchless dirty/compact/empty jobs, and any committed
// review (or analysis with a recorded commit SHA) whose commit belongs to the
// current branch lineage — so reviews remain discoverable after a branch rename,
// fast-forward merge, or child branch.
func FilterReachableJobs(
	ctx context.Context,
	worktreeRoot, branchOverride string,
	jobs []storage.ReviewJob,
) []storage.ReviewJob {
	return FilterReachableJobsWithCompactRefs(ctx, worktreeRoot, branchOverride, jobs, nil)
}

// FilterReachableJobsWithCompactRefs behaves like FilterReachableJobs and also
// checks compactRefs (the reviewed refs of a compact review's original source
// jobs) so branch-scoped compact reviews stay discoverable after a branch
// rename, fast-forward merge, child branch, or detached HEAD.
func FilterReachableJobsWithCompactRefs(
	ctx context.Context,
	worktreeRoot, branchOverride string,
	jobs []storage.ReviewJob,
	compactRefs map[int64][]string,
) []storage.ReviewJob {
	matchBranch := branchOverride
	if matchBranch == "" {
		matchBranch = gitrepo.CurrentBranch(ctx, worktreeRoot)
	}
	allowCurrentLineage := branchOverride == "" && matchBranch != ""
	var lineageMatcher *git.BranchLineageMatcher
	lineageMatcherLoaded := false
	lineageMatches := func(ref string) bool {
		if !lineageMatcherLoaded {
			lineageMatcherLoaded = true
			lineageMatcher, _ = git.NewBranchLineageMatcherCtx(ctx, worktreeRoot, matchBranch, "HEAD")
			refs := make([]string, 0, len(jobs))
			for _, j := range jobs {
				if j.GitRef != "" {
					refs = append(refs, j.GitRef)
				}
				if j.AnalysisCommitSHA != "" {
					refs = append(refs, j.AnalysisCommitSHA)
				}
				refs = append(refs, compactRefs[j.ID]...)
			}
			if lineageMatcher != nil && lineageMatcher.ResolveRefs(ctx, refs) != nil {
				lineageMatcher = nil
			}
		}
		return lineageMatcher != nil && lineageMatcher.Matches(ref)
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
		if allowCurrentLineage {
			if strings.TrimSpace(j.Branch) == "" {
				if branchlessJobMatchesCurrentLineage(j, lineageMatches) {
					filtered = append(filtered, j)
					continue
				}
			} else if jobMatchesCurrentLineage(j, compactRefs[j.ID], lineageMatches) {
				filtered = append(filtered, j)
				continue
			}
		}
		if len(detachedRefs) > 0 && jobMatchesDetachedRef(ctx, worktreeRoot, detachedRefs, j, compactRefs[j.ID]) {
			filtered = append(filtered, j)
		}
	}
	return filtered
}

// branchMatch returns true when a job's branch matches the target.
// Both must be known and equal. Commit-lineage matching is handled separately
// for the default current-branch path.
func branchMatch(matchBranch, jobBranch string) bool {
	if matchBranch == "" || jobBranch == "" {
		return false
	}
	return jobBranch == matchBranch
}

func rangeEndRef(ref string) string {
	ref = strings.TrimSpace(ref)
	if _, end, ok := git.ParseRange(ref); ok {
		ref = strings.TrimSpace(strings.TrimPrefix(end, "."))
	}
	return ref
}

func branchlessJobMatchesCurrentLineage(job storage.ReviewJob, lineageMatches func(string) bool) bool {
	if strings.TrimSpace(job.Branch) != "" {
		return false
	}
	if job.JobType == storage.JobTypeCompact {
		return true
	}
	if job.JobType == storage.JobTypeTask {
		sha := strings.TrimSpace(job.AnalysisCommitSHA)
		return sha != "" && lineageMatches != nil && lineageMatches(sha)
	}
	ref := strings.TrimSpace(job.GitRef)
	if ref == "" || ref == "dirty" {
		return true
	}
	ref = rangeEndRef(ref)
	if ref == "" {
		return false
	}
	return lineageMatches != nil && lineageMatches(ref)
}

func jobMatchesCurrentLineage(job storage.ReviewJob, sourceRefs []string, lineageMatches func(string) bool) bool {
	if lineageMatches == nil {
		return false
	}
	if job.JobType == storage.JobTypeCompact {
		return slices.ContainsFunc(sourceRefs, func(ref string) bool {
			end := rangeEndRef(ref)
			return end != "" && lineageMatches(end)
		})
	}
	if job.JobType == storage.JobTypeTask {
		sha := strings.TrimSpace(job.AnalysisCommitSHA)
		return sha != "" && lineageMatches(sha)
	}
	ref := strings.TrimSpace(job.GitRef)
	if ref == "" || ref == "dirty" {
		return false
	}
	ref = rangeEndRef(ref)
	return ref != "" && lineageMatches(ref)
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

func jobMatchesDetachedRef(ctx context.Context, worktreeRoot string, refs map[string]struct{}, job storage.ReviewJob, sourceRefs []string) bool {
	matchesRef := func(ref string) bool {
		ref = strings.TrimSpace(ref)
		if ref == "" || ref == "dirty" {
			return false
		}
		ref = rangeEndRef(ref)
		if ref == "" {
			return false
		}
		sha, err := gitrepo.Resolve(ctx, worktreeRoot, ref)
		if err != nil {
			return false
		}
		_, ok := refs[sha]
		return ok
	}
	if job.JobType == storage.JobTypeCompact {
		if strings.TrimSpace(job.Branch) == "" {
			return true
		}
		return slices.ContainsFunc(sourceRefs, matchesRef)
	}
	if job.JobType == storage.JobTypeTask {
		return matchesRef(job.AnalysisCommitSHA)
	}
	return matchesRef(job.GitRef)
}
