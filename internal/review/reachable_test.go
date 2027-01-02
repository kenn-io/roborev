package review

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

// reachableIDs returns the IDs of the jobs FilterReachableJobs keeps.
func reachableIDs(t *testing.T, repoDir, branchOverride string, jobs []storage.ReviewJob) []int64 {
	t.Helper()
	var ids []int64
	for _, j := range FilterReachableJobs(t.Context(), repoDir, branchOverride, jobs) {
		ids = append(ids, j.ID)
	}
	return ids
}

func TestFilterReachableJobs(t *testing.T) {
	repo := testutil.NewGitRepo(t)
	mainSHA := repo.CommitFile("a.txt", "a", "commit on main")

	// Detect the default branch name (may be "main" or "master")
	defaultBranch := strings.TrimSpace(repo.Run("rev-parse", "--abbrev-ref", "HEAD"))

	// Create a divergent branch with its own commit
	repo.Run("checkout", "-b", "other-branch")
	otherSHA := repo.CommitFile("b.txt", "b", "commit on other")
	repo.Run("checkout", defaultBranch)

	tests := []struct {
		name           string
		branchOverride string // non-empty for --list with --branch
		jobs           []storage.ReviewJob
		wantIDs        []int64
	}{
		{
			name:    "branchless compact included on current branch",
			jobs:    []storage.ReviewJob{{ID: 30, JobType: storage.JobTypeCompact, GitRef: "compact-fixture"}, {ID: 31, JobType: storage.JobTypeCompact, GitRef: "compact-other", Branch: "elsewhere"}},
			wantIDs: []int64{30},
		},
		{
			name:           "branch override excludes branchless compact",
			branchOverride: "other-branch",
			jobs:           []storage.ReviewJob{{ID: 30, JobType: storage.JobTypeCompact, GitRef: "compact-fixture"}},
			wantIDs:        nil,
		},
		{
			name:    "reachable commit with matching branch included",
			jobs:    []storage.ReviewJob{{ID: 1, GitRef: mainSHA, Branch: defaultBranch}},
			wantIDs: []int64{1},
		},
		{
			name:    "unreachable SHA different branch excluded",
			jobs:    []storage.ReviewJob{{ID: 2, GitRef: otherSHA, Branch: "other-branch"}},
			wantIDs: nil,
		},
		{
			name:    "unreachable SHA same branch included (rebase)",
			jobs:    []storage.ReviewJob{{ID: 2, GitRef: otherSHA, Branch: defaultBranch}},
			wantIDs: []int64{2},
		},
		{
			name:    "reachable SHA no branch included",
			jobs:    []storage.ReviewJob{{ID: 14, GitRef: mainSHA}},
			wantIDs: []int64{14},
		},
		{
			name:    "unreachable SHA no branch excluded",
			jobs:    []storage.ReviewJob{{ID: 2, GitRef: otherSHA}},
			wantIDs: nil,
		},
		{
			name: "mixed matching and non-matching branches",
			jobs: []storage.ReviewJob{
				{ID: 1, GitRef: mainSHA, Branch: defaultBranch},
				{ID: 2, GitRef: otherSHA, Branch: "other-branch"},
			},
			wantIDs: []int64{1},
		},
		{
			name:    "empty GitRef matching branch included",
			jobs:    []storage.ReviewJob{{ID: 3, GitRef: "", Branch: defaultBranch}},
			wantIDs: []int64{3},
		},
		{
			name:    "empty GitRef different branch excluded",
			jobs:    []storage.ReviewJob{{ID: 3, GitRef: "", Branch: "other-branch"}},
			wantIDs: nil,
		},
		{
			name:    "empty GitRef no branch included",
			jobs:    []storage.ReviewJob{{ID: 3, GitRef: ""}},
			wantIDs: []int64{3},
		},
		{
			name:    "dirty ref matching branch included",
			jobs:    []storage.ReviewJob{{ID: 4, GitRef: "dirty", Branch: defaultBranch}},
			wantIDs: []int64{4},
		},
		{
			name:    "dirty ref different branch excluded",
			jobs:    []storage.ReviewJob{{ID: 4, GitRef: "dirty", Branch: "other-branch"}},
			wantIDs: nil,
		},
		{
			name:    "dirty ref no branch included",
			jobs:    []storage.ReviewJob{{ID: 4, GitRef: "dirty"}},
			wantIDs: []int64{4},
		},
		{
			name:    "range ref matching branch included",
			jobs:    []storage.ReviewJob{{ID: 5, GitRef: otherSHA + ".." + mainSHA, Branch: defaultBranch}},
			wantIDs: []int64{5},
		},
		{
			name:    "range ref unreachable end different branch excluded",
			jobs:    []storage.ReviewJob{{ID: 5, GitRef: mainSHA + ".." + otherSHA, Branch: "other-branch"}},
			wantIDs: nil,
		},
		{
			name:    "range ref unreachable end same branch included (rebase)",
			jobs:    []storage.ReviewJob{{ID: 5, GitRef: mainSHA + ".." + otherSHA, Branch: defaultBranch}},
			wantIDs: []int64{5},
		},
		{
			name:    "range ref reachable end no branch included",
			jobs:    []storage.ReviewJob{{ID: 15, GitRef: otherSHA + ".." + mainSHA}},
			wantIDs: []int64{15},
		},
		{
			name:    "range ref unreachable end no branch excluded",
			jobs:    []storage.ReviewJob{{ID: 5, GitRef: "abc123..def456"}},
			wantIDs: nil,
		},
		{
			name:    "unknown SHA no branch excluded",
			jobs:    []storage.ReviewJob{{ID: 6, GitRef: "0000000000000000000000000000000000000000"}},
			wantIDs: nil,
		},
		{
			name:    "task ref matching branch included",
			jobs:    []storage.ReviewJob{{ID: 7, GitRef: "run", Branch: defaultBranch, JobType: storage.JobTypeTask}},
			wantIDs: []int64{7},
		},
		{
			name:    "task ref different branch excluded",
			jobs:    []storage.ReviewJob{{ID: 8, GitRef: "analyze", Branch: "other-branch", JobType: storage.JobTypeTask}},
			wantIDs: nil,
		},
		{
			name:    "task ref no branch excluded",
			jobs:    []storage.ReviewJob{{ID: 9, GitRef: "custom-label", JobType: storage.JobTypeTask}},
			wantIDs: nil,
		},
		{
			name:           "branch override includes matching dirty ref",
			branchOverride: "other-branch",
			jobs:           []storage.ReviewJob{{ID: 10, GitRef: "dirty", Branch: "other-branch"}},
			wantIDs:        []int64{10},
		},
		{
			name:           "branch override excludes non-matching dirty ref",
			branchOverride: "other-branch",
			jobs:           []storage.ReviewJob{{ID: 11, GitRef: "dirty", Branch: defaultBranch}},
			wantIDs:        nil,
		},
		{
			name:           "branch override includes matching SHA ref",
			branchOverride: "other-branch",
			jobs:           []storage.ReviewJob{{ID: 12, GitRef: otherSHA, Branch: "other-branch"}},
			wantIDs:        []int64{12},
		},
		{
			name:           "branch override excludes non-matching SHA ref",
			branchOverride: "other-branch",
			jobs:           []storage.ReviewJob{{ID: 13, GitRef: mainSHA, Branch: defaultBranch}},
			wantIDs:        nil,
		},
		{
			name:           "branch override excludes branchless current lineage ref",
			branchOverride: "other-branch",
			jobs:           []storage.ReviewJob{{ID: 16, GitRef: mainSHA}},
			wantIDs:        nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.wantIDs, reachableIDs(t, repo.Path(), tt.branchOverride, tt.jobs))
		})
	}
}

func TestFilterReachableJobsDetachedHead(t *testing.T) {
	repo := testutil.NewGitRepo(t)
	baseSHA := repo.CommitFile("a.txt", "a", "initial")
	defaultBranch := strings.TrimSpace(
		repo.Run("rev-parse", "--abbrev-ref", "HEAD"),
	)

	repo.Run("checkout", "--detach", baseSHA)
	parentSHA := repo.CommitFile("b.txt", "b", "detached parent")
	headSHA := repo.CommitFile("c.txt", "c", "detached head")

	tests := []struct {
		name    string
		jobs    []storage.ReviewJob
		wantIDs []int64
	}{
		{
			name:    "detached head includes branchless compact",
			jobs:    []storage.ReviewJob{{ID: 30, JobType: storage.JobTypeCompact, GitRef: "compact-fixture"}},
			wantIDs: []int64{30},
		},
		{
			name: "detached head includes commits back to first branch commit",
			jobs: []storage.ReviewJob{
				{ID: 1, GitRef: headSHA},
				{ID: 2, GitRef: parentSHA},
				{ID: 3, GitRef: baseSHA, Branch: defaultBranch},
			},
			wantIDs: []int64{1, 2, 3},
		},
		{
			name:    "detached head includes range ending in detached commit",
			jobs:    []storage.ReviewJob{{ID: 4, GitRef: baseSHA + "..HEAD"}},
			wantIDs: []int64{4},
		},
		{
			name: "dirty refs stay excluded on detached HEAD",
			jobs: []storage.ReviewJob{
				{ID: 5, GitRef: "dirty", Branch: "some-branch"},
				{ID: 6, GitRef: "dirty"},
			},
			wantIDs: nil,
		},
		{
			name:    "unrelated refs are excluded on detached HEAD",
			jobs:    []storage.ReviewJob{{ID: 7, GitRef: "does-not-resolve"}},
			wantIDs: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.wantIDs, reachableIDs(t, repo.Path(), "", tt.jobs))
		})
	}
}

func TestFilterReachableJobsDetachedMergeHead(t *testing.T) {
	repo := testutil.NewGitRepo(t)
	baseSHA := repo.CommitFile("base.txt", "base", "base")

	repo.Run("checkout", "-b", "feature-side")
	featureSHA := repo.CommitFile("feature.txt", "feature", "feature")

	repo.Run("checkout", "--detach", baseSHA)
	repo.Run("merge", "--no-ff", "feature-side", "-m", "detached merge")

	jobs := []storage.ReviewJob{
		{ID: 1, GitRef: featureSHA},
		{ID: 2, GitRef: baseSHA + ".." + featureSHA},
	}
	assert.Equal(t, []int64{1, 2}, reachableIDs(t, repo.Path(), "", jobs))
}

// TestFilterReachableJobsFeatureBranch verifies that on a feature
// branch, jobs from other branches are excluded even though their
// SHAs are reachable from HEAD. Branchless concrete refs are included only
// when they are outside trunk history.
func TestFilterReachableJobsFeatureBranch(t *testing.T) {
	repo := testutil.NewGitRepo(t)
	baseSHA := repo.CommitFile("base.txt", "base", "base commit")

	defaultBranch := strings.TrimSpace(
		repo.Run("rev-parse", "--abbrev-ref", "HEAD"),
	)

	mainOnlySHA := repo.CommitFile(
		"main-only.txt", "m", "main-only commit",
	)

	repo.Run("checkout", "-b", "feature-x")
	featureSHA := repo.CommitFile(
		"feature.txt", "f", "feature commit",
	)

	tests := []struct {
		name    string
		jobs    []storage.ReviewJob
		wantIDs []int64
	}{
		{
			name:    "feature branch commit included",
			jobs:    []storage.ReviewJob{{ID: 1, GitRef: featureSHA, Branch: "feature-x"}},
			wantIDs: []int64{1},
		},
		{
			name:    "base branch commit with base branch excluded",
			jobs:    []storage.ReviewJob{{ID: 2, GitRef: mainOnlySHA, Branch: defaultBranch}},
			wantIDs: nil,
		},
		{
			name:    "base branch commit with no branch excluded",
			jobs:    []storage.ReviewJob{{ID: 3, GitRef: baseSHA}},
			wantIDs: nil,
		},
		{
			name:    "feature branch commit with no branch included",
			jobs:    []storage.ReviewJob{{ID: 5, GitRef: featureSHA}},
			wantIDs: []int64{5},
		},
		{
			name:    "base branch commit matching branch included",
			jobs:    []storage.ReviewJob{{ID: 4, GitRef: mainOnlySHA, Branch: "feature-x"}},
			wantIDs: []int64{4},
		},
		{
			name: "mixed: matching and branchless survive",
			jobs: []storage.ReviewJob{
				{ID: 10, GitRef: featureSHA, Branch: "feature-x"},
				{ID: 20, GitRef: mainOnlySHA, Branch: defaultBranch},
				{ID: 30, GitRef: baseSHA, Branch: "other"},
			},
			wantIDs: []int64{10},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.wantIDs, reachableIDs(t, repo.Path(), "", tt.jobs))
		})
	}
}

func TestFilterReachableJobsAcrossBranchRenameAndLineage(t *testing.T) {
	repo := testutil.NewGitRepo(t)
	baseSHA := repo.CommitFile("base.txt", "base", "base commit")
	defaultBranch := strings.TrimSpace(repo.Run("rev-parse", "--abbrev-ref", "HEAD"))

	repo.Run("checkout", "-b", "other")
	otherSHA := repo.CommitFile("other.txt", "o", "other commit")

	repo.Run("checkout", "-b", "topic", baseSHA)
	topicFirst := repo.CommitFile("topic1.txt", "t1", "topic first")
	topicSecond := repo.CommitFile("topic2.txt", "t2", "topic second")
	repo.Run("branch", "-m", "topic", "feature/parser")

	jobs := []storage.ReviewJob{
		{ID: 1, GitRef: topicFirst, Branch: "topic"},
		{ID: 2, GitRef: baseSHA + ".." + topicSecond, Branch: "topic"},
		{ID: 3, GitRef: baseSHA + "..." + topicSecond, Branch: "topic"},
		{ID: 4, GitRef: "security", Branch: "topic", JobType: storage.JobTypeTask, AnalysisCommitSHA: topicSecond},
		{ID: 5, GitRef: "dirty", Branch: "topic"},
		{ID: 6, GitRef: "", Branch: "topic"},
		{ID: 7, GitRef: "custom-label", Branch: "topic", JobType: storage.JobTypeTask},
		{ID: 8, GitRef: baseSHA, Branch: defaultBranch},
		{ID: 9, GitRef: otherSHA, Branch: "other"},
	}

	assert.Equal(t, []int64{1, 2, 3, 4}, reachableIDs(t, repo.Path(), "", jobs),
		"renamed branch keeps concrete commit, range, and analyzed-commit jobs from its lineage")
	assert.Equal(t, []int64{1, 2, 3, 4, 5, 6, 7}, reachableIDs(t, repo.Path(), "topic", jobs),
		"explicit branch override still matches strictly by recorded branch")

	// Child branch inherits commits from the parent branch outside trunk.
	repo.Run("checkout", "-b", "feature/parser-child")
	childSHA := repo.CommitFile("child.txt", "c", "child commit")
	childJobs := append(append([]storage.ReviewJob(nil), jobs...), storage.ReviewJob{ID: 10, GitRef: childSHA, Branch: "feature/parser-child"})
	assert.Equal(t, []int64{1, 2, 3, 4, 10}, reachableIDs(t, repo.Path(), "", childJobs))

	// Fast-forward merging to default branch keeps commits recorded on the feature branch.
	repo.Run("checkout", defaultBranch)
	repo.Run("merge", "--ff-only", "feature/parser")
	assert.Equal(t, []int64{1, 2, 3, 4, 8}, reachableIDs(t, repo.Path(), "", jobs))
}

func TestResolveCompactSourceRefsAndReachability(t *testing.T) {
	assert.Equal(t, []int64{10, 20, 30}, CompactOriginalJobIDs("Verified and consolidated 3 open reviews from branch topic.\nOriginal jobs: 10, 20, 10, 30\n\n---\n\n"))
	assert.Nil(t, CompactOriginalJobIDs("No source list here"))

	repo := testutil.NewGitRepo(t)
	baseSHA := repo.CommitFile("base.txt", "base", "base")
	defaultBranch := strings.TrimSpace(repo.Run("rev-parse", "--abbrev-ref", "HEAD"))
	repo.Run("checkout", "-b", "other")
	otherSHA := repo.CommitFile("other.txt", "other", "other")
	repo.Run("checkout", "-b", "topic", baseSHA)
	topicSHA := repo.CommitFile("topic.txt", "topic", "topic")
	repo.Run("branch", "-m", "topic", "feature/parser")

	jobs := []storage.ReviewJob{
		{
			ID: 100, JobType: storage.JobTypeCompact, Branch: "topic", GitRef: "compact-topic",
			OutputPrefix: "Verified and consolidated 1 open review from branch topic.\nOriginal jobs: 10\n",
		},
		{
			ID: 101, JobType: storage.JobTypeCompact, Branch: "topic", GitRef: "compact-nested",
			OutputPrefix: "Verified and consolidated 1 open review from branch topic.\nOriginal jobs: 11\n",
		},
		{
			ID: 102, JobType: storage.JobTypeCompact, Branch: "other", GitRef: "compact-other",
			OutputPrefix: "Verified and consolidated 1 open review from branch other.\nOriginal jobs: 12\n",
		},
		{
			ID: 103, JobType: storage.JobTypeCompact, Branch: defaultBranch, GitRef: "compact-main",
			OutputPrefix: "Verified and consolidated 1 open review from branch main.\nOriginal jobs: 13\n",
		},
		{
			ID: 104, JobType: storage.JobTypeCompact, Branch: "topic", GitRef: "compact-cycle",
			OutputPrefix: "Verified and consolidated 1 open review from branch topic.\nOriginal jobs: 14\n",
		},
		{
			ID: 105, JobType: storage.JobTypeCompact, Branch: "feature/parser", GitRef: "compact-current",
			OutputPrefix: "Verified and consolidated 1 open review from branch feature/parser.\nOriginal jobs: 99\n",
		},
	}

	store := map[int64]storage.ReviewJob{
		10: {ID: 10, JobType: storage.JobTypeReview, Branch: "topic", GitRef: topicSHA},
		11: {
			ID: 11, JobType: storage.JobTypeCompact, Branch: "topic", GitRef: "compact-inner",
			OutputPrefix: "Original jobs: 15\n",
		},
		12: {ID: 12, JobType: storage.JobTypeReview, Branch: "other", GitRef: otherSHA},
		13: {ID: 13, JobType: storage.JobTypeReview, Branch: defaultBranch, GitRef: baseSHA},
		14: {
			ID: 14, JobType: storage.JobTypeCompact, Branch: "topic", GitRef: "compact-self",
			OutputPrefix: "Original jobs: 14\n",
		},
		15: {ID: 15, JobType: storage.JobTypeTask, Branch: "topic", GitRef: "security", AnalysisCommitSHA: topicSHA},
	}
	var requested []int64
	fetch := func(_ context.Context, ids []int64) (map[int64]storage.ReviewJob, error) {
		requested = append(requested, ids...)
		out := make(map[int64]storage.ReviewJob, len(ids))
		for _, id := range ids {
			if j, ok := store[id]; ok {
				out[id] = j
			}
		}
		return out, nil
	}

	compactRefs, err := ResolveCompactSourceRefs(t.Context(), jobs, "feature/parser", fetch)
	require.NoError(t, err)
	assert.NotContains(t, requested, int64(99), "compact jobs already on currentBranch skip batch lookups")
	assert.Equal(t, []string{topicSHA}, compactRefs[100])
	assert.Equal(t, []string{topicSHA}, compactRefs[101])
	assert.NotContains(t, compactRefs, int64(104), "self-referencing compact jobs terminate without refs")

	got := FilterReachableJobsWithCompactRefs(t.Context(), repo.Path(), "", jobs, compactRefs)
	var ids []int64
	for _, j := range got {
		ids = append(ids, j.ID)
	}
	assert.Equal(t, []int64{100, 101, 105}, ids)

	// Detached HEAD at topicSHA also resolves branch-scoped compact reviews.
	repo.Run("checkout", "--detach", topicSHA)
	detachedRefs, err := ResolveCompactSourceRefs(t.Context(), jobs, "", fetch)
	require.NoError(t, err)
	gotDetached := FilterReachableJobsWithCompactRefs(t.Context(), repo.Path(), "", jobs, detachedRefs)
	var detachedIDs []int64
	for _, j := range gotDetached {
		detachedIDs = append(detachedIDs, j.ID)
	}
	assert.Equal(t, []int64{100, 101}, detachedIDs)
}
