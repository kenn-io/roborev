package postcommit

import (
	"context"

	gitrepo "go.kenn.io/kit/git/repo"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/git"
)

// BranchReviewRange checks the repo config for
// post_commit_review = "branch". When set, it returns a merge-base..head
// range ref for the named branch. Returns ("", false) silently on any
// error — hooks must never block commits.
func BranchReviewRange(
	ctx context.Context,
	root, baseBranchOverride, headRef, branchName string,
) (string, bool) {
	mode := config.ResolvePostCommitReview(root)
	if mode != "branch" {
		return "", false
	}

	base := baseBranchOverride
	configRef := "refs/heads/" + branchName
	if base == "" {
		base = git.GetBranchBase(root, configRef)
	}
	if base == "" {
		// Prefer the branch's upstream tracking ref only when it resolves to
		// trunk. Hooks must never block commits, but any GetUpstream failure
		// (missing ref, corrupt config, subprocess error) means we cannot
		// confidently pick a base — skip instead of falling back.
		upstream, err := git.GetUpstream(root, configRef)
		if err != nil {
			return "", false
		}
		if upstream != "" && git.UpstreamIsTrunk(root, configRef) {
			base = upstream
		}
	}
	if base == "" {
		var err error
		base, err = gitrepo.DefaultBranch(ctx, root)
		if err != nil {
			return "", false
		}
	}

	// Don't branch-review in detached HEAD or on the base branch
	if branchName == "" || git.IsOnBaseBranch(root, branchName, base) {
		return "", false
	}

	mergeBase, err := git.BranchMergeBase(ctx, root, base, headRef)
	if err != nil {
		return "", false
	}

	rangeRef := mergeBase + ".." + headRef
	commits, err := git.GetRangeCommitsCtx(ctx, root, rangeRef)
	if err != nil || len(commits) == 0 {
		return "", false
	}

	return rangeRef, true
}
