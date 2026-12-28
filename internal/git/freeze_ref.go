package git

import (
	"cmp"
	"context"
	"strings"
)

// FreezeRef resolves each end of a review ref, such as HEAD or
// X..HEAD, to a commit SHA. The prompt, the agent, and the check of finding
// locations then all see the same commits, even if HEAD moves during the
// review. An empty end of a range means HEAD, as it does for git.
func FreezeRef(ctx context.Context, repoPath, gitRef string) (string, error) {
	resolve := func(ref string) (string, error) {
		return ResolveCommitCtx(ctx, repoPath, cmp.Or(ref, "HEAD"))
	}
	start, end, isRange := strings.Cut(gitRef, "..")
	if !isRange {
		sha, err := resolve(gitRef)
		if err != nil {
			return "", err
		}
		if err := CheckSingleCommitReview(ctx, repoPath, sha); err != nil {
			return "", err
		}
		return sha, nil
	}
	separator := ".."
	if rest, ok := strings.CutPrefix(end, "."); ok {
		separator, end = "...", rest
	}
	start, err := ResolveRangeStart(ctx, repoPath, start, resolve)
	if err != nil {
		return "", err
	}
	end, err = resolve(end)
	if err != nil {
		return "", err
	}
	return start + separator + end, nil
}
