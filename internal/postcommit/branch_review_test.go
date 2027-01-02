package postcommit

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gitrepo "go.kenn.io/kit/git/repo"

	"go.kenn.io/roborev/internal/testutil"
)

// tryBranchReview exercises BranchReviewRange against the current
// checkout, the shape production used before batching pinned the planned
// branch and head.
func tryBranchReview(
	ctx context.Context, root, baseBranchOverride string,
) (string, bool) {
	current := gitrepo.CurrentBranch(ctx, root)
	return BranchReviewRange(
		ctx, root, baseBranchOverride, "HEAD", current,
	)
}

func TestTryBranchReview(t *testing.T) {
	t.Run("returns false when no config", func(t *testing.T) {
		repo := testutil.NewGitRepo(t)

		_, ok := tryBranchReview(t.Context(), repo.Path(), "")
		assert.False(t, ok)
	})

	t.Run("returns false when config is commit", func(t *testing.T) {
		repo := testutil.NewGitRepo(t)
		repo.WriteFile(".roborev.toml", `post_commit_review = "commit"`)

		_, ok := tryBranchReview(t.Context(), repo.Path(), "")
		assert.False(t, ok)
	})

	t.Run("returns merge-base range when config is branch", func(t *testing.T) {
		repo := testutil.NewGitRepo(t)
		mainSHA := repo.CommitFile("file.txt", "content", "initial")
		repo.CheckoutNewBranch("feature")
		repo.CommitFile("feature.txt", "feature", "feature commit")
		repo.WriteFile(".roborev.toml", `post_commit_review = "branch"`)

		ref, ok := tryBranchReview(t.Context(), repo.Path(), "")
		require.True(t, ok, "expected true with branch config")

		assert.Contains(t, ref, mainSHA)
		assert.True(t, strings.HasSuffix(ref, "..HEAD"))
	})

	t.Run("covers multiple commits on feature branch", func(t *testing.T) {
		repo := testutil.NewGitRepo(t)
		mainSHA := repo.CommitFile("file.txt", "content", "initial")
		repo.CheckoutNewBranch("feature")
		repo.CommitFile("a.txt", "a", "first feature commit")
		repo.CommitFile("b.txt", "b", "second feature commit")
		repo.CommitFile("c.txt", "c", "third feature commit")
		repo.WriteFile(".roborev.toml", `post_commit_review = "branch"`)

		ref, ok := tryBranchReview(t.Context(), repo.Path(), "")
		require.True(t, ok, "expected true")

		want := mainSHA + "..HEAD"
		assert.Equal(t, want, ref)
	})

	t.Run("returns false on base branch", func(t *testing.T) {
		repo := testutil.NewGitRepo(t)
		repo.CommitFile("file.txt", "content", "initial")
		repo.WriteFile(".roborev.toml", `post_commit_review = "branch"`)

		_, ok := tryBranchReview(t.Context(), repo.Path(), "")
		assert.False(t, ok)
	})

	t.Run("uses baseBranch override", func(t *testing.T) {
		repo := testutil.NewGitRepo(t)
		repo.Run("symbolic-ref", "HEAD", "refs/heads/develop")
		repo.CommitFile("file.txt", "content", "initial")
		repo.Run("tag", "develop")
		developSHA := repo.CommitFile("file.txt", "updated", "update develop")
		repo.CheckoutNewBranch("feature")
		repo.CommitFile("feature.txt", "feature", "feature commit")
		repo.WriteFile(".roborev.toml", `post_commit_review = "branch"`)

		ref, ok := tryBranchReview(t.Context(), repo.Path(), "develop")
		require.True(t, ok, "expected true with baseBranch override")

		want := developSHA + "..HEAD"
		assert.Equal(t, want, ref)
	})

	t.Run("uses branch base before url upstream", func(t *testing.T) {
		repo := testutil.NewGitRepo(t)
		mainSHA := repo.CommitFile("file.txt", "content", "initial")
		repo.CheckoutNewBranch("feature")
		repo.SetBranchConfig("feature", "remote", "https://example.com/fork.git")
		repo.SetBranchConfig("feature", "merge", "refs/heads/feature")
		repo.SetBranchConfig("feature", "base", "main")
		repo.CommitFile("feature.txt", "feature", "feature commit")
		repo.WriteFile(".roborev.toml", `post_commit_review = "branch"`)

		ref, ok := tryBranchReview(t.Context(), repo.Path(), "")
		require.True(t, ok, "expected branch base config to enable branch review")
		assert.Equal(t, mainSHA+"..HEAD", ref)
	})

	t.Run("uses pushed branch config with immutable head", func(t *testing.T) {
		repo := testutil.NewGitRepo(t)
		repo.CommitFile("main.txt", "main", "main")
		repo.CheckoutNewBranch("develop")
		developHead := repo.CommitFile("develop.txt", "develop", "develop")
		repo.CheckoutNewBranch("feature")
		pushedHead := repo.CommitFile("feature.txt", "feature", "feature")
		repo.SetBranchConfig("feature", "base", "develop")
		repo.Run("checkout", "main")
		repo.WriteFile(".roborev.toml", `post_commit_review = "branch"`)

		ref, ok := BranchReviewRange(
			t.Context(), repo.Path(), "", pushedHead, "feature",
		)

		require.True(t, ok)
		assert.Equal(t, developHead+".."+pushedHead, ref)
	})

	t.Run("returns false on detached HEAD", func(t *testing.T) {
		repo := testutil.NewGitRepo(t)
		sha := repo.CommitFile("file.txt", "content", "initial")
		repo.Run("checkout", "--detach", sha)
		repo.WriteFile(".roborev.toml", `post_commit_review = "branch"`)

		_, ok := tryBranchReview(t.Context(), repo.Path(), "")
		assert.False(t, ok)
	})

	t.Run("allows feature branch tracking its own remote counterpart", func(t *testing.T) {
		// Regression: using @{upstream} as base for a feature tracking
		// origin/feature would skip already-pushed feature commits, which
		// contradicts "--branch reviews all commits since trunk". With
		// UpstreamIsTrunk gating, origin/feature (not trunk-named) is
		// rejected and the review falls back to the repository's default
		// branch for the merge base.
		repo := testutil.NewGitRepo(t)
		mainSHA := repo.CommitFile("file.txt", "content", "initial")
		repo.AddRemote("origin", "/dev/null")
		repo.SetRef("refs/remotes/origin/main", mainSHA)
		repo.SetRemoteHead("origin", "main")
		repo.CheckoutNewBranch("feature")
		firstFeatureSHA := repo.CommitFile("first.txt", "first", "first feature commit")
		repo.SetRef("refs/remotes/origin/feature", firstFeatureSHA)
		repo.SetBranchConfig("feature", "remote", "origin")
		repo.SetBranchConfig("feature", "merge", "refs/heads/feature")
		repo.CommitFile("second.txt", "second", "unpushed commit")
		repo.WriteFile(".roborev.toml", `post_commit_review = "branch"`)

		ref, ok := tryBranchReview(t.Context(), repo.Path(), "")
		require.True(t, ok, "feature tracking origin/feature with unpushed commits must still enqueue a review")
		// Merge-base range runs from origin/main (trunk), covering BOTH the
		// pushed and unpushed feature commits — the documented --branch
		// semantic. Using @{u}=origin/feature would have skipped the pushed
		// one.
		assert.Equal(t, mainSHA+"..HEAD", ref)
	})

	t.Run("skips when upstream is configured but unresolvable", func(t *testing.T) {
		// Regression: when @{upstream} is configured but the remote-tracking
		// ref has not been fetched, tryBranchReview must skip rather than
		// silently fall back to origin/main or local main — that fallback
		// would enqueue a review against the wrong commit range in fork
		// workflows.
		repo := testutil.NewGitRepo(t)
		repo.CommitFile("file.txt", "content", "initial")
		repo.CheckoutNewBranch("feature")
		repo.CommitFile("feature.txt", "feature", "feature commit")
		// Configure tracking against an upstream that never resolves locally.
		repo.SetBranchConfig("feature", "remote", "upstream")
		repo.SetBranchConfig("feature", "merge", "refs/heads/main")
		repo.WriteFile(".roborev.toml", `post_commit_review = "branch"`)

		ref, ok := tryBranchReview(t.Context(), repo.Path(), "")
		assert.False(t, ok, "must skip when upstream is configured but missing")
		assert.Empty(t, ref)
	})

	t.Run("blocks local main tracking non-origin upstream", func(t *testing.T) {
		// Regression: LocalBranchName only stripped "origin/", so
		// current="main" vs base="upstream/main" missed the guardrail
		// and produced a branch review on the base branch itself.
		repo := testutil.NewGitRepo(t)
		mainSHA := repo.CommitFile("file.txt", "content", "initial")
		repo.AddRemote("upstream", "/dev/null")
		repo.SetRef("refs/remotes/upstream/main", mainSHA)
		repo.SetBranchConfig("main", "remote", "upstream")
		repo.SetBranchConfig("main", "merge", "refs/heads/main")
		repo.WriteFile(".roborev.toml", `post_commit_review = "branch"`)

		_, ok := tryBranchReview(t.Context(), repo.Path(), "")
		assert.False(t, ok, "local main tracking upstream/main must be treated as base branch")
	})

	t.Run("uses origin counterpart when local base is stale ancestor", func(t *testing.T) {
		// Mirrors the rebase-onto-origin/main scenario for the post-commit
		// hook path (tryBranchReview): branch.<feature>.base = main with a
		// stale local main must resolve to origin/main, not the rewound
		// pointer, so the hook enqueues only the real branch commits.
		repo := testutil.NewGitRepo(t)
		staleMainSHA := repo.CommitFile("base.txt", "base", "initial")
		freshOriginSHA := repo.CommitFile("trunk.txt", "t", "trunk advance")
		repo.SetRef("refs/heads/main", staleMainSHA)
		repo.AddRemote("origin", "/dev/null")
		repo.SetRef("refs/remotes/origin/main", freshOriginSHA)
		repo.CheckoutNewBranch("feature", freshOriginSHA)
		repo.CommitFile("feature.txt", "f", "feature commit")
		repo.SetBranchConfig("feature", "base", "main")
		repo.WriteFile(".roborev.toml", `post_commit_review = "branch"`)

		ref, ok := tryBranchReview(t.Context(), repo.Path(), "")
		require.True(t, ok, "expected branch review with stale local main")
		assert.Equal(t, freshOriginSHA+"..HEAD", ref,
			"range must start at origin/main, not stale local main")
	})

	t.Run("prefers branch upstream over default branch", func(t *testing.T) {
		// Reproduces the "single commit past upstream" bug: when the default
		// branch (e.g., origin/main) lags behind the tip the branch actually
		// diverged from (e.g., upstream/main), the review must use the
		// upstream tracking ref, not the default branch, so already-merged
		// commits are not re-reviewed.
		repo := testutil.NewGitRepo(t)
		staleOriginSHA := repo.CommitFile("file.txt", "u1", "upstream c1")
		repo.CommitFile("file.txt", "u1\nu2", "upstream c2")
		upstreamSHA := repo.CommitFile("file.txt", "u1\nu2\nu3", "upstream c3")
		repo.AddRemote("upstream", "/dev/null")
		repo.SetRef("refs/remotes/upstream/main", upstreamSHA)

		// Simulate origin lagging behind upstream by 2 commits.
		repo.AddRemote("origin", "/dev/null")
		repo.SetRef("refs/remotes/origin/main", staleOriginSHA)
		repo.SetRemoteHead("origin", "main")

		repo.CheckoutNewBranch("feature", upstreamSHA)
		repo.SetBranchConfig("feature", "remote", "upstream")
		repo.SetBranchConfig("feature", "merge", "refs/heads/main")
		repo.CommitFile("feature.txt", "only-new-commit", "feature commit")
		repo.WriteFile(".roborev.toml", `post_commit_review = "branch"`)

		ref, ok := tryBranchReview(t.Context(), repo.Path(), "")
		require.True(t, ok, "expected branch review to run")

		want := upstreamSHA + "..HEAD"
		assert.Equal(t, want, ref,
			"review must compare against upstream/main, not origin/main")
	})
}
