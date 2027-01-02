package postcommit

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/git"
	"go.kenn.io/roborev/internal/testutil"
)

// readState reads the batch state file, which must exist.
func readState(t *testing.T, repoDir string) BatchState {
	t.Helper()
	statePath, err := StatePath(repoDir)
	require.NoError(t, err)
	state, exists, err := LoadState(statePath)
	require.NoError(t, err)
	require.True(t, exists)
	return state
}

func TestAcquirePostCommitBatchLockWaitsForHolder(t *testing.T) {
	type result struct {
		unlock func() error
		err    error
	}

	repo := testutil.NewGitRepo(t)
	firstUnlock, err := AcquireLock(t.Context(), repo.Path())
	require.NoError(t, err)
	defer func() { _ = firstUnlock() }()

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	started := make(chan struct{})
	acquired := make(chan result, 1)
	go func() {
		close(started)
		unlock, lockErr := AcquireLock(ctx, repo.Path())
		acquired <- result{unlock: unlock, err: lockErr}
	}()
	<-started

	timer := time.NewTimer(50 * time.Millisecond) //nolint:kennlint // deadlinetest: shows the second acquire does not happen; the held batch lock keeps it blocked
	defer timer.Stop()
	var early result
	returnedEarly := false
	select {
	case early = <-acquired:
		returnedEarly = true
	case <-timer.C:
	}
	if early.unlock != nil {
		defer func() { _ = early.unlock() }()
	}
	require.False(t, returnedEarly)
	require.NoError(t, firstUnlock())

	second := <-acquired
	require.NoError(t, second.err)
	require.NotNil(t, second.unlock)
	require.NoError(t, second.unlock())
}

func TestAcquirePostCommitBatchLockTimesOutOnStuckHolder(t *testing.T) {
	repo := testutil.NewGitRepo(t)
	unlock, err := AcquireLock(t.Context(), repo.Path())
	require.NoError(t, err)
	defer func() { _ = unlock() }()
	old := LockTimeout
	LockTimeout = 50 * time.Millisecond
	t.Cleanup(func() { LockTimeout = old })

	// A stuck or suspended holder must not block later hooks (and with them
	// the user's commits) indefinitely: the waiter bails, its checkpoint
	// stays unchanged, and the next hook run retries the same range.
	second, err := AcquireLock(t.Context(), repo.Path())
	if second != nil {
		defer func() { _ = second() }()
	}
	require.ErrorIs(t, err, context.DeadlineExceeded)
}

func TestPostCommitBatchStateRoundTrip(t *testing.T) {
	repo := testutil.NewGitRepo(t)
	path, err := StatePath(repo.Path())
	require.NoError(t, err)
	want := BatchState{
		Version: StateVersion,
		Branches: map[string]BatchEntry{
			"feature/example": {Checkpoint: strings.Repeat("a", 40)},
		},
	}

	require.NoError(t, SaveState(path, want))
	got, exists, err := LoadState(path)

	require.NoError(t, err)
	assert.True(t, exists)
	assert.Equal(t, want, got)
	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	}
}

func TestPostCommitBatchStateReadsLegacyBareCheckpoints(t *testing.T) {
	repo := testutil.NewGitRepo(t)
	path, err := StatePath(repo.Path())
	require.NoError(t, err)
	sha := strings.Repeat("a", 40)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, fmt.Appendf(nil,
		`{"version":1,"branches":{"feature":%q}}`, sha), 0o600))

	state, exists, err := LoadState(path)

	require.NoError(t, err)
	require.True(t, exists)
	assert.Equal(t, BatchEntry{Checkpoint: sha}, state.Branches["feature"])
}

func TestPostCommitBatchStateIsSharedAcrossWorktrees(t *testing.T) {
	mainRepo := testutil.NewGitRepo(t)
	mainRepo.CommitFile("base.txt", "base", "base")
	worktreeDir := t.TempDir()
	mainRepo.Run("worktree", "add", worktreeDir, "-b", "worktree-branch")

	mainPath, err := StatePath(mainRepo.Path())
	require.NoError(t, err)
	worktreePath, err := StatePath(worktreeDir)
	require.NoError(t, err)
	assert.Equal(t, mainPath, worktreePath)

	require.NoError(t, SaveState(mainPath, BatchState{
		Version: StateVersion,
		Branches: map[string]BatchEntry{
			"main": {Checkpoint: mainRepo.HeadSHA()},
		},
	}))
	state, exists, err := LoadState(worktreePath)
	require.NoError(t, err)
	assert.True(t, exists)
	assert.Equal(t, mainRepo.HeadSHA(), state.Branches["main"].Checkpoint)
}

func TestPostCommitBatchStateKeepsBranchesSeparate(t *testing.T) {
	repo := testutil.NewGitRepo(t)
	base := repo.CommitFile("base.txt", "base", "base")
	repo.CheckoutNewBranch("feature-one")
	repo.CommitFile("one.txt", "one", "one")
	one := PlanBatch(t.Context(), repo.Path(), 5, false)
	assert.Equal(t, base, one.Checkpoint)

	repo.Run("checkout", "-b", "feature-two", base)
	repo.CommitFile("two.txt", "two", "two")
	two := PlanBatch(t.Context(), repo.Path(), 5, false)
	assert.Equal(t, base, two.Checkpoint)

	state := readState(t, repo.Path())
	assert.Equal(t, base, state.Branches["feature-one"].Checkpoint)
	assert.Equal(t, base, state.Branches["feature-two"].Checkpoint)
}

func TestPlanPostCommitBatchMigratesCheckpointAfterBranchRename(t *testing.T) {
	repo := testutil.NewGitRepo(t)
	base := repo.CommitFile("base.txt", "base", "base")
	repo.CheckoutNewBranch("old-name")
	repo.CommitFile("one.txt", "one", "one")
	first := PlanBatch(t.Context(), repo.Path(), 5, false)
	require.Equal(t, base, first.Checkpoint)

	repo.CommitFile("two.txt", "two", "two")
	second := PlanBatch(t.Context(), repo.Path(), 5, false)
	require.Equal(t, 2, second.Pending)
	repo.Run("branch", "-m", "new-name")
	head := repo.CommitFile("three.txt", "three", "three")

	renamed := PlanBatch(t.Context(), repo.Path(), 5, false)

	assert.False(t, renamed.Ready)
	assert.Equal(t, 3, renamed.Pending)
	assert.Equal(t, base, renamed.Checkpoint)
	assert.Equal(t, base+".."+head, renamed.AccumulatedRef())
	state := readState(t, repo.Path())
	assert.NotContains(t, state.Branches, "old-name")
	assert.Equal(t, base, state.Branches["new-name"].Checkpoint)
}

func TestPlanPostCommitBatchMigratesRenamedBranchWithoutReflog(t *testing.T) {
	repo := testutil.NewGitRepo(t)
	base := repo.CommitFile("base.txt", "base", "base")
	repo.CheckoutNewBranch("old-name")
	repo.CommitFile("one.txt", "one", "one")
	first := PlanBatch(t.Context(), repo.Path(), 5, false)
	require.Equal(t, base, first.Checkpoint)
	repo.Run("branch", "-m", "new-name")
	gitDir := repo.Run("rev-parse", "--absolute-git-dir")
	// Expired or pruned reflogs must not cost the renamed branch its pending
	// range: migration relies only on the orphaned entry's recorded range
	// lying on this branch's first-parent chain.
	require.NoError(t, os.RemoveAll(filepath.Join(gitDir, "logs")))
	head := repo.CommitFile("two.txt", "two", "two")

	renamed := PlanBatch(t.Context(), repo.Path(), 5, false)

	assert.Equal(t, base, renamed.Checkpoint)
	assert.Equal(t, 2, renamed.Pending)
	assert.Equal(t, base+".."+head, renamed.AccumulatedRef())
	state := readState(t, repo.Path())
	assert.NotContains(t, state.Branches, "old-name")
	assert.Equal(t, base, state.Branches["new-name"].Checkpoint)
}

func TestPlanPostCommitBatchMigratesAcrossConsecutiveRenames(t *testing.T) {
	repo := testutil.NewGitRepo(t)
	base := repo.CommitFile("base.txt", "base", "base")
	repo.CheckoutNewBranch("old")
	repo.CommitFile("one.txt", "one", "one")
	first := PlanBatch(t.Context(), repo.Path(), 5, false)
	require.Equal(t, base, first.Checkpoint)
	repo.Run("branch", "-m", "old", "middle")
	repo.Run("branch", "-m", "middle", "new")
	head := repo.CommitFile("two.txt", "two", "two")

	renamed := PlanBatch(t.Context(), repo.Path(), 5, false)

	assert.Equal(t, base, renamed.Checkpoint)
	assert.Equal(t, 2, renamed.Pending)
	assert.Equal(t, base+".."+head, renamed.AccumulatedRef())
	state := readState(t, repo.Path())
	assert.NotContains(t, state.Branches, "old")
	assert.NotContains(t, state.Branches, "middle")
	assert.Equal(t, base, state.Branches["new"].Checkpoint)
}

func TestPlanPostCommitBatchRecreatedSourceKeepsPendingRange(t *testing.T) {
	repo := testutil.NewGitRepo(t)
	base := repo.CommitFile("base.txt", "base", "base")
	repo.CheckoutNewBranch("old")
	repo.CommitFile("o1.txt", "o1", "o1")
	first := PlanBatch(t.Context(), repo.Path(), 5, false)
	require.Equal(t, base, first.Checkpoint)
	repo.Run("branch", "-m", "old", "new")

	// "old" is recreated and runs its hook before the renamed branch's first
	// run. Its recorded tip escaped to "new", so the pending range must be
	// handed off there while the recreated branch tracks only its own commit.
	repo.Run("checkout", "-b", "old", base)
	repo.CommitFile("r1.txt", "r1", "r1")
	recreated := PlanBatch(t.Context(), repo.Path(), 5, false)
	require.Equal(t, base, recreated.Checkpoint)
	require.Equal(t, 1, recreated.Pending)

	repo.Run("checkout", "new")
	head := repo.CommitFile("n1.txt", "n1", "n1")
	renamed := PlanBatch(t.Context(), repo.Path(), 5, false)

	assert := assert.New(t)
	assert.Equal(base, renamed.Checkpoint,
		"the renamed branch must inherit the handed-off pre-rename range")
	assert.Equal(2, renamed.Pending)
	assert.Equal(base+".."+head, renamed.AccumulatedRef())
	state := readState(t, repo.Path())
	assert.Equal(base, state.Branches["old"].Checkpoint,
		"the recreated branch keeps tracking its own commits")
	assert.Equal(base, state.Branches["new"].Checkpoint)
}

func TestPlanPostCommitBatchParentDoesNotStealRenamedBranchRange(t *testing.T) {
	repo := testutil.NewGitRepo(t)
	repo.CommitFile("base.txt", "base", "base")
	mainBranch := repo.Run("branch", "--show-current")
	baseTwo := repo.CommitFile("b2.txt", "b2", "b2")
	mainPlan := PlanBatch(t.Context(), repo.Path(), 5, false)
	require.True(t, mainPlan.Track)
	repo.CheckoutNewBranch("work")
	repo.CommitFile("x1.txt", "x1", "x1")
	workPlan := PlanBatch(t.Context(), repo.Path(), 5, false)
	require.Equal(t, baseTwo, workPlan.Checkpoint)
	repo.Run("branch", "-m", "work", "renamed")

	// The orphaned entry's checkpoint sits on the parent's chain too, but its
	// recorded tip does not: the pending commit belongs to the renamed
	// branch, and the parent adopting (and deleting) the entry would strand it.
	repo.Run("checkout", mainBranch)
	repo.CommitFile("m1.txt", "m1", "m1")
	parent := PlanBatch(t.Context(), repo.Path(), 5, false)
	require.Equal(t, mainPlan.Checkpoint, parent.Checkpoint)
	state := readState(t, repo.Path())
	require.Equal(t, baseTwo, state.Branches["work"].Checkpoint,
		"the parent must leave the renamed branch's pending range alone")

	repo.Run("checkout", "renamed")
	head := repo.CommitFile("y1.txt", "y1", "y1")
	renamed := PlanBatch(t.Context(), repo.Path(), 5, false)

	assert.Equal(t, baseTwo, renamed.Checkpoint)
	assert.Equal(t, 2, renamed.Pending)
	assert.Equal(t, baseTwo+".."+head, renamed.AccumulatedRef())
}

func TestPlanPostCommitBatchForkAtEarlierTipDoesNotEatLaterCommits(
	t *testing.T,
) {
	repo := testutil.NewGitRepo(t)
	base := repo.CommitFile("base.txt", "base", "base")
	repo.CheckoutNewBranch("work")
	wOne := repo.CommitFile("w1.txt", "w1", "w1")
	plan := PlanBatch(t.Context(), repo.Path(), 5, false)
	require.Equal(t, base, plan.Checkpoint)
	repo.CommitFile("w2.txt", "w2", "w2")
	plan = PlanBatch(t.Context(), repo.Path(), 5, false)
	require.Equal(t, 2, plan.Pending)
	wThree := repo.CommitFile("w3.txt", "w3", "w3")
	plan = PlanBatch(t.Context(), repo.Path(), 5, false)
	require.Equal(t, 3, plan.Pending)

	// A branch forked at an earlier pending commit sees the orphan's
	// checkpoint on its own chain after the rename, but the range's recorded
	// end is not. The fork must neither adopt nor delete the entry — doing
	// so would silently drop w2 and w3 from batch state.
	repo.Run("branch", "fork", wOne)
	repo.Run("branch", "-m", "work", "renamed")
	repo.Run("checkout", "fork")
	repo.CommitFile("f1.txt", "f1", "f1")
	fork := PlanBatch(t.Context(), repo.Path(), 5, false)

	assert := assert.New(t)
	assert.Equal(wOne, fork.Checkpoint)
	assert.Equal(1, fork.Pending)
	state := readState(t, repo.Path())
	assert.Equal(base, state.Branches["work"].Checkpoint)
	assert.Equal(wThree, state.Branches["work"].Tip,
		"the recorded tip must track every pending commit")

	repo.Run("checkout", "renamed")
	head := repo.CommitFile("r1.txt", "r1", "r1")
	renamed := PlanBatch(t.Context(), repo.Path(), 5, false)
	assert.Equal(base, renamed.Checkpoint)
	assert.Equal(4, renamed.Pending)
	assert.Equal(base+".."+head, renamed.AccumulatedRef())
}

func TestPlanPostCommitBatchDoesNotAdoptRecreatedRenameSource(t *testing.T) {
	repo := testutil.NewGitRepo(t)
	base := repo.CommitFile("base.txt", "base", "base")
	repo.CheckoutNewBranch("old")
	firstHead := repo.CommitFile("one.txt", "one", "one")
	first := PlanBatch(t.Context(), repo.Path(), 5, false)
	require.Equal(t, base, first.Checkpoint)
	repo.Run("branch", "-m", "old", "new")
	renamed := PlanBatch(t.Context(), repo.Path(), 5, false)
	require.Equal(t, base, renamed.Checkpoint)

	repo.Run("checkout", "-b", "old", firstHead)
	repo.CommitFile("recreated.txt", "recreated", "recreated")
	recreated := PlanBatch(t.Context(), repo.Path(), 5, false)
	require.Equal(t, firstHead, recreated.Checkpoint)
	repo.Run("checkout", "new")
	repo.Run("branch", "-D", "old")
	head := repo.CommitFile("two.txt", "two", "two")

	decision := PlanBatch(t.Context(), repo.Path(), 5, false)

	assert := assert.New(t)
	assert.Equal(base, decision.Checkpoint)
	assert.Equal(2, decision.Pending)
	assert.Equal(base+".."+head, decision.AccumulatedRef())
}

func TestPlanPostCommitBatchKeepsBranchAndHeadConsistentDuringCheckout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test uses a POSIX git wrapper")
	}
	repo := testutil.NewGitRepo(t)
	base := repo.CommitFile("base.txt", "base", "base")
	repo.CheckoutNewBranch("feature")
	featureHead := repo.CommitFile("feature.txt", "feature", "feature")
	initial := PlanBatch(t.Context(), repo.Path(), 5, false)
	require.Equal(t, base, initial.Checkpoint)
	repo.Run("checkout", "-b", "other", base)
	repo.CommitFile("other.txt", "other", "other")
	repo.Run("checkout", "feature")

	realGit, err := exec.LookPath("git")
	require.NoError(t, err)
	binDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "git"), []byte(`#!/bin/sh
if [ "$1" = "symbolic-ref" ] && [ "$2" = "HEAD" ]; then
  "$REAL_GIT" "$@"
  "$REAL_GIT" checkout other >/dev/null 2>&1
  exit
fi
exec "$REAL_GIT" "$@"
`), 0o755))
	t.Setenv("REAL_GIT", realGit)
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	decision := PlanBatch(t.Context(), repo.Path(), 5, false)

	assert := assert.New(t)
	assert.Equal("feature", decision.Branch)
	assert.Equal(featureHead, decision.Head)
	assert.Equal(base+".."+featureHead, decision.AccumulatedRef())
}

func TestPlanPostCommitBatchRecoversWhenBranchRecreationIsInconclusive(
	t *testing.T,
) {
	for _, tc := range []struct {
		name      string
		divergent bool
	}{
		{name: "related history"},
		{name: "divergent history", divergent: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := testutil.NewGitRepo(t)
			repo.CommitFile("base.txt", "base", "base")
			mainBranch := repo.Run("branch", "--show-current")
			repo.CheckoutNewBranch("feature")
			oldOne := repo.CommitFile("old-one.txt", "one", "old one")
			oldTwo := repo.CommitFile("old-two.txt", "two", "old two")
			repo.Run("update-ref", "--create-reflog", "-m", "rewind",
				"refs/heads/feature", oldOne, oldTwo)
			repo.Run("update-ref", "-m", "commit: old two",
				"refs/heads/feature", oldTwo, oldOne)
			initial := PlanBatch(t.Context(), repo.Path(), 5, false)
			require.Equal(t, oldOne, initial.Checkpoint)

			expectedCheckpoint := oldOne
			if tc.divergent {
				repo.Run("checkout", "--orphan", "replacement")
				newRoot := repo.CommitFile("new-root.txt", "root", "new root")
				expectedCheckpoint = newRoot + "^"
				repo.Run("branch", "-D", "feature")
				repo.Run("branch", "-m", "feature")
			} else {
				repo.Run("checkout", mainBranch)
				repo.Run("branch", "-D", "feature")
				repo.Run("checkout", "-b", "feature", oldTwo)
			}
			head := repo.CommitFile("new.txt", "new", "new")

			decision := PlanBatch(t.Context(), repo.Path(), 5, false)

			assert := assert.New(t)
			assert.Equal(expectedCheckpoint, decision.Checkpoint)
			assert.Equal(2, decision.Pending)
			assert.Equal(expectedCheckpoint+".."+head, decision.AccumulatedRef())
		})
	}
}

func TestPlanPostCommitBatchPreservesCheckpointAfterReflogPruning(t *testing.T) {
	repo := testutil.NewGitRepo(t)
	base := repo.CommitFile("base.txt", "base", "base")
	repo.CheckoutNewBranch("feature")
	one := repo.CommitFile("one.txt", "one", "one")
	repo.Run("update-ref", "--create-reflog", "-m", "rewind",
		"refs/heads/feature", base, one)
	repo.Run("update-ref", "-m", "restore",
		"refs/heads/feature", one, base)
	initial := PlanBatch(t.Context(), repo.Path(), 5, false)
	require.Equal(t, base, initial.Checkpoint)

	gitDir := repo.Run("rev-parse", "--absolute-git-dir")
	require.NoError(t, os.Remove(filepath.Join(
		gitDir, "logs", "refs", "heads", "feature",
	)))
	head := repo.CommitFile("two.txt", "two", "two")
	repo.Run("update-ref", "--create-reflog", "-m", "rewind",
		"refs/heads/feature", one, head)
	repo.Run("update-ref", "-m", "restore",
		"refs/heads/feature", head, one)
	decision := PlanBatch(t.Context(), repo.Path(), 5, false)

	assert.Equal(t, base, decision.Checkpoint)
	assert.Equal(t, 2, decision.Pending)
	assert.Equal(t, base+".."+head, decision.AccumulatedRef())
}

func TestPlanPostCommitBatchReconcilesRenameOntoStaleBranchName(t *testing.T) {
	repo := testutil.NewGitRepo(t)
	base := repo.CommitFile("base.txt", "base", "base")
	repo.CheckoutNewBranch("work")
	wOne := repo.CommitFile("w1.txt", "w1", "w1")
	head := repo.CommitFile("w2.txt", "w2", "w2")
	repo.Run("checkout", "-b", "side", wOne)
	stale := repo.CommitFile("s1.txt", "s1", "s1")
	repo.Run("checkout", "work")
	statePath, err := StatePath(repo.Path())
	require.NoError(t, err)
	// "feature" once existed, accumulated state, and was deleted; its stale
	// off-chain checkpoint would make merge-base recovery drain from w1,
	// permanently skipping base..w1 pending under the renamed branch.
	require.NoError(t, SaveState(statePath, BatchState{
		Version: StateVersion,
		Branches: map[string]BatchEntry{
			"work": {Checkpoint: base}, "feature": {Checkpoint: stale},
		},
	}))
	repo.Run("branch", "-m", "work", "feature")

	decision := PlanBatch(t.Context(), repo.Path(), 5, false)

	assert := assert.New(t)
	assert.Equal(base, decision.Checkpoint,
		"rename evidence must override the stale reused-name checkpoint")
	assert.Equal(2, decision.Pending)
	assert.Equal(base+".."+head, decision.AccumulatedRef())
	state, exists, err := LoadState(statePath)
	require.NoError(t, err)
	require.True(t, exists)
	assert.NotContains(state.Branches, "work")
	assert.Equal(base, state.Branches["feature"].Checkpoint)
}

func TestPlanPostCommitBatchReconcilesOnChainCheckpointAfterRename(t *testing.T) {
	repo := testutil.NewGitRepo(t)
	base := repo.CommitFile("base.txt", "base", "base")
	repo.CheckoutNewBranch("work")
	repo.CommitFile("w1.txt", "w1", "w1")
	stale := repo.CommitFile("w2.txt", "w2", "w2")
	statePath, err := StatePath(repo.Path())
	require.NoError(t, err)
	require.NoError(t, SaveState(statePath, BatchState{
		Version: StateVersion,
		Branches: map[string]BatchEntry{
			"work": {Checkpoint: base}, "feature": {Checkpoint: stale},
		},
	}))
	repo.Run("branch", "-m", "work", "feature")
	head := repo.CommitFile("w3.txt", "w3", "w3")

	decision := PlanBatch(t.Context(), repo.Path(), 5, false)

	assert := assert.New(t)
	assert.Equal(base, decision.Checkpoint)
	assert.Equal(3, decision.Pending)
	assert.Equal(base+".."+head, decision.AccumulatedRef())
	state, exists, err := LoadState(statePath)
	require.NoError(t, err)
	require.True(t, exists)
	assert.NotContains(state.Branches, "work")
	assert.Equal(base, state.Branches["feature"].Checkpoint)
}

func TestPlanPostCommitBatchAdoptsOrphanedOnChainCheckpoint(t *testing.T) {
	repo := testutil.NewGitRepo(t)
	base := repo.CommitFile("base.txt", "base", "base")
	repo.CheckoutNewBranch("feature")
	repo.CommitFile("one.txt", "one", "one")
	head := repo.CommitFile("two.txt", "two", "two")
	statePath, err := StatePath(repo.Path())
	require.NoError(t, err)
	// A gone branch's entry lingers with a checkpoint on feature's
	// first-parent chain: commits that were counted as pending but never
	// reviewed. Adopting it costs at most a redundant review; discarding it
	// could skip those commits.
	require.NoError(t, SaveState(statePath, BatchState{
		Version: StateVersion,
		Branches: map[string]BatchEntry{
			"deleted-branch": {Checkpoint: base},
		},
	}))

	decision := PlanBatch(t.Context(), repo.Path(), 5, false)

	assert := assert.New(t)
	assert.Equal(base, decision.Checkpoint,
		"orphaned on-chain checkpoints must be adopted, not discarded")
	assert.Equal(2, decision.Pending)
	assert.Equal(base+".."+head, decision.AccumulatedRef())
	state, exists, err := LoadState(statePath)
	require.NoError(t, err)
	require.True(t, exists)
	assert.NotContains(state.Branches, "deleted-branch")
	assert.Equal(base, state.Branches["feature"].Checkpoint)
}

func TestPlanPostCommitBatchPrunesSquashMergedBranch(t *testing.T) {
	repo := testutil.NewGitRepo(t)
	base := repo.CommitFile("base.txt", "base", "base")
	repo.CheckoutNewBranch("topic")
	repo.CommitFile("one.txt", "one", "one")
	require.Equal(t, 1, PlanBatch(t.Context(), repo.Path(), 3, false).Pending)

	repo.Run("checkout", "-b", "target", base)
	repo.Run("merge", "--squash", "topic")
	repo.Run("commit", "-m", "squash topic")
	repo.Run("branch", "-D", "topic")
	PlanBatch(t.Context(), repo.Path(), 3, false)

	state := readState(t, repo.Path())
	assert.NotContains(t, state.Branches, "topic")
	assert.Contains(t, state.Branches, "target")
}

func TestPlanPostCommitBatchKeepsTipInDetachedWorktree(t *testing.T) {
	repo := testutil.NewGitRepo(t)
	base := repo.CommitFile("base.txt", "base", "base")
	repo.CheckoutNewBranch("topic")
	tip := repo.CommitFile("one.txt", "one", "one")
	require.Equal(t, 1, PlanBatch(t.Context(), repo.Path(), 3, false).Pending)

	repo.Run("worktree", "add", "--detach", t.TempDir(), tip)
	repo.Run("checkout", "-b", "target", base)
	repo.Run("branch", "-D", "topic")
	repo.CommitFile("other.txt", "other", "other")
	PlanBatch(t.Context(), repo.Path(), 3, false)

	state := readState(t, repo.Path())
	assert.Equal(t, BatchEntry{Checkpoint: base, Tip: tip}, state.Branches["topic"])
}

func TestPlanPostCommitBatchKeepsTipHeldThroughMerge(t *testing.T) {
	repo := testutil.NewGitRepo(t)
	base := repo.CommitFile("base.txt", "base", "base")
	repo.CheckoutNewBranch("topic")
	tip := repo.CommitFile("one.txt", "one", "one")
	require.Equal(t, 1, PlanBatch(t.Context(), repo.Path(), 3, false).Pending)

	repo.Run("checkout", "-b", "target", base)
	repo.Run("merge", "--no-ff", "-m", "merge topic", "topic")
	repo.Run("branch", "-d", "topic")
	PlanBatch(t.Context(), repo.Path(), 3, false)

	state := readState(t, repo.Path())
	assert.Equal(t, BatchEntry{Checkpoint: base, Tip: tip}, state.Branches["topic"])
}

func TestPlanPostCommitBatchPrunesGarbageCollectedTip(t *testing.T) {
	repo := testutil.NewGitRepo(t)
	base := repo.CommitFile("base.txt", "base", "base")
	repo.CheckoutNewBranch("topic")
	tip := repo.CommitFile("one.txt", "one", "one")
	require.Equal(t, 1, PlanBatch(t.Context(), repo.Path(), 3, false).Pending)

	repo.Run("checkout", "-b", "target", base)
	repo.Run("branch", "-D", "topic")
	repo.Run("reflog", "expire", "--expire=now", "--all")
	repo.Run("prune", "--expire=now")
	_, err := git.ResolveSHACtx(t.Context(), repo.Path(), tip+"^{commit}")
	require.Error(t, err)

	repo.CommitFile("two.txt", "two", "two")
	PlanBatch(t.Context(), repo.Path(), 3, false)

	state := readState(t, repo.Path())
	assert.NotContains(t, state.Branches, "topic")
	assert.Contains(t, state.Branches, "target")
}

func TestPlanPostCommitBatchKeepsOffChainOrphanForItsOwnHistory(t *testing.T) {
	repo := testutil.NewGitRepo(t)
	base := repo.CommitFile("base.txt", "base", "base")
	repo.CheckoutNewBranch("side")
	sideTip := repo.CommitFile("side.txt", "side", "side")
	repo.Run("checkout", "-b", "feature", base)
	repo.CommitFile("one.txt", "one", "one")
	statePath, err := StatePath(repo.Path())
	require.NoError(t, err)
	// "gone" tracked side history; its checkpoint is not on feature's
	// first-parent chain, so feature must neither adopt nor delete it — a
	// branch on that history may still cover it later.
	require.NoError(t, SaveState(statePath, BatchState{
		Version: StateVersion,
		Branches: map[string]BatchEntry{
			"gone": {Checkpoint: sideTip},
		},
	}))

	decision := PlanBatch(t.Context(), repo.Path(), 5, false)

	assert.Equal(t, base, decision.Checkpoint,
		"feature must seed at HEAD^1 and leave the off-chain orphan alone")
	assert.Equal(t, 1, decision.Pending)
	state, exists, err := LoadState(statePath)
	require.NoError(t, err)
	require.True(t, exists)
	assert.Equal(t, sideTip, state.Branches["gone"].Checkpoint)
	assert.Equal(t, base, state.Branches["feature"].Checkpoint)
}

func TestPlanPostCommitBatchTracksWindows(t *testing.T) {
	repo := testutil.NewGitRepo(t)
	base := repo.CommitFile("base.txt", "base", "base")
	repo.CheckoutNewBranch("feature")
	repo.CommitFile("one.txt", "one", "one")

	decision := PlanBatch(t.Context(), repo.Path(), 5, false)
	assert.False(t, decision.Ready)
	assert.Equal(t, 1, decision.Pending)
	assert.Equal(t, base, decision.Checkpoint)

	for i := 2; i <= 4; i++ {
		repo.CommitFile(
			filepath.Join("commits", string(rune('0'+i))+".txt"),
			"change", "change",
		)
		decision = PlanBatch(t.Context(), repo.Path(), 5, false)
		assert.False(t, decision.Ready)
		assert.Equal(t, i, decision.Pending)
	}

	headFive := repo.CommitFile("five.txt", "five", "five")
	decision = PlanBatch(t.Context(), repo.Path(), 5, false)
	assert.True(t, decision.Ready)
	assert.Equal(t, 5, decision.Pending)
	assert.Equal(t, base+".."+headFive, decision.AccumulatedRef())
	require.NoError(t, AdvanceBatch(t.Context(), repo.Path(), decision))

	repo.CommitFile("six.txt", "six", "six")
	next := PlanBatch(t.Context(), repo.Path(), 5, false)
	assert.False(t, next.Ready)
	assert.Equal(t, 1, next.Pending)
	assert.Equal(t, headFive, next.Checkpoint)
}

func TestPlanPostCommitBatchDisabledPreservesImmediateReview(t *testing.T) {
	repo := testutil.NewGitRepo(t)
	repo.CommitFile("base.txt", "base", "base")

	decision := PlanBatch(t.Context(), repo.Path(), 1, false)

	assert.False(t, decision.Enabled)
	assert.False(t, decision.Track)
	assert.True(t, decision.Ready)
	assert.Equal(t, "HEAD", decision.AccumulatedRef())
	path, err := StatePath(repo.Path())
	require.NoError(t, err)
	_, err = os.Stat(path)
	assert.ErrorIs(t, err, os.ErrNotExist)
}

func TestPlanPostCommitBatchDisabledClearsExistingStateAfterDrain(t *testing.T) {
	repo := testutil.NewGitRepo(t)
	repo.CommitFile("base.txt", "base", "base")
	repo.CheckoutNewBranch("feature")
	repo.CommitFile("one.txt", "one", "one")
	first := PlanBatch(t.Context(), repo.Path(), 5, false)
	require.True(t, first.Track)
	head := repo.CommitFile("two.txt", "two", "two")

	disabled := PlanBatch(t.Context(), repo.Path(), 1, false)
	require.True(t, disabled.Ready)
	assert.True(t, disabled.Enabled)
	assert.True(t, disabled.Track)
	assert.Equal(t, first.Checkpoint+".."+head, disabled.AccumulatedRef())
	require.NoError(t, AdvanceBatch(t.Context(), repo.Path(), disabled))

	state := readState(t, repo.Path())
	assert.NotContains(t, state.Branches, "feature")
}

func TestPlanPostCommitBatchDisabledDrainsOffChainCheckpoint(t *testing.T) {
	repo := testutil.NewGitRepo(t)
	base := repo.CommitFile("base.txt", "base", "base")
	repo.CheckoutNewBranch("feature")
	head := repo.CommitFile("feature.txt", "feature", "feature")
	first := PlanBatch(t.Context(), repo.Path(), 5, false)
	require.True(t, first.Track)
	repo.Run("checkout", "-b", "side", base)
	side := repo.CommitFile("side.txt", "side", "side")
	repo.Run("checkout", "feature")
	state := readState(t, repo.Path())
	state.Branches["feature"] = BatchEntry{Checkpoint: side}
	require.NoError(t, SaveState(first.statePath, state))

	disabled := PlanBatch(t.Context(), repo.Path(), 1, false)

	assert.True(t, disabled.Ready)
	assert.True(t, disabled.Enabled)
	assert.Equal(t, base+".."+head, disabled.AccumulatedRef())
	require.NoError(t, AdvanceBatch(t.Context(), repo.Path(), disabled))
	state = readState(t, repo.Path())
	assert.NotContains(t, state.Branches, "feature")
}

func TestPlanPostCommitBatchDisabledPreservesUnreadableCheckpoint(t *testing.T) {
	repo := testutil.NewGitRepo(t)
	repo.CommitFile("base.txt", "base", "base")
	repo.CheckoutNewBranch("feature")
	repo.CommitFile("feature.txt", "feature", "feature")
	statePath, err := StatePath(repo.Path())
	require.NoError(t, err)
	badCheckpoint := strings.Repeat("f", 40)
	require.NoError(t, SaveState(statePath, BatchState{
		Version: StateVersion,
		Branches: map[string]BatchEntry{
			"feature": {Checkpoint: badCheckpoint},
		},
	}))

	disabled := PlanBatch(t.Context(), repo.Path(), 1, false)

	assert.True(t, disabled.Ready)
	assert.False(t, disabled.Enabled)
	assert.True(t, disabled.PreserveCheckpoint)
	require.NoError(t, AdvanceBatch(t.Context(), repo.Path(), disabled))
	state, exists, err := LoadState(statePath)
	require.NoError(t, err)
	require.True(t, exists)
	assert.Equal(t, badCheckpoint, state.Branches["feature"].Checkpoint)
}

func TestPlanPostCommitBatchRootCommitFailsOpen(t *testing.T) {
	repo := testutil.NewGitRepo(t)
	head := repo.CommitFile("root.txt", "root", "root")

	decision := PlanBatch(t.Context(), repo.Path(), 5, false)

	assert.True(t, decision.Enabled)
	assert.True(t, decision.Ready)
	assert.NotEmpty(t, decision.Reason)
	require.NoError(t, AdvanceBatch(t.Context(), repo.Path(), decision))
	state := readState(t, repo.Path())
	branch := repo.Run("branch", "--show-current")
	assert.Equal(t, head, state.Branches[branch].Checkpoint)
}

func TestPlanPostCommitBatchCorruptStateFailsOpen(t *testing.T) {
	repo := testutil.NewGitRepo(t)
	repo.CommitFile("base.txt", "base", "base")
	path, err := StatePath(repo.Path())
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, []byte("not json\n"), 0o600))

	decision := PlanBatch(t.Context(), repo.Path(), 5, false)

	assert.True(t, decision.Ready)
	assert.Contains(t, decision.Reason, "state")
	require.NoError(t, AdvanceBatch(t.Context(), repo.Path(), decision))
	state, exists, err := LoadState(path)
	require.NoError(t, err)
	require.True(t, exists)
	assert.Equal(t, decision.Head, state.Branches[decision.Branch].Checkpoint)
}

func TestPlanPostCommitBatchRecoversOffChainCheckpoint(t *testing.T) {
	repo := testutil.NewGitRepo(t)
	base := repo.CommitFile("base.txt", "base", "base")
	repo.CheckoutNewBranch("feature")
	head := repo.CommitFile("feature.txt", "feature", "feature")
	decision := PlanBatch(t.Context(), repo.Path(), 5, false)

	repo.Run("checkout", "-b", "side", base)
	side := repo.CommitFile("side.txt", "side", "side")
	repo.Run("checkout", "feature")
	state := readState(t, repo.Path())
	state.Branches["feature"] = BatchEntry{Checkpoint: side}
	require.NoError(t, SaveState(decision.statePath, state))

	rewritten := PlanBatch(t.Context(), repo.Path(), 5, false)

	assert.True(t, rewritten.Ready)
	assert.False(t, rewritten.PreserveCheckpoint)
	assert.Equal(t, base+".."+head, rewritten.AccumulatedRef())
	assert.Contains(t, rewritten.Reason, "first-parent")
}

func TestPlanPostCommitBatchRecoversUnrelatedHistoryFromEmptyTree(t *testing.T) {
	repo := testutil.NewGitRepo(t)
	base := repo.CommitFile("base.txt", "base", "base")
	repo.CheckoutNewBranch("feature")
	repo.CommitFile("old.txt", "old", "old")
	initial := PlanBatch(t.Context(), repo.Path(), 5, false)
	require.Equal(t, base, initial.Checkpoint)

	repo.Run("checkout", "--orphan", "rewritten")
	root := repo.CommitFile("new-root.txt", "root", "new root")
	head := repo.CommitFile("new-head.txt", "head", "new head")
	repo.Run("branch", "-D", "feature")
	repo.Run("branch", "-m", "feature")

	decision := PlanBatch(t.Context(), repo.Path(), 5, false)

	assert := assert.New(t)
	assert.True(decision.Ready)
	assert.False(decision.PreserveCheckpoint)
	assert.Equal(2, decision.Pending)
	assert.Equal(root+"^", decision.Checkpoint)
	assert.Equal(root+"^.."+head, decision.AccumulatedRef())
	require.NoError(t, AdvanceBatch(t.Context(), repo.Path(), decision))
	state := readState(t, repo.Path())
	assert.Equal(head, state.Branches["feature"].Checkpoint)
}

func TestPlanStoredPostCommitBatchCorruptStateFailsOpen(t *testing.T) {
	repo := testutil.NewGitRepo(t)
	repo.CommitFile("base.txt", "base", "base")
	repo.CheckoutNewBranch("feature")
	head := repo.CommitFile("feature.txt", "feature", "feature")
	statePath, err := StatePath(repo.Path())
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Dir(statePath), 0o700))
	require.NoError(t, os.WriteFile(statePath, []byte("not json\n"), 0o600))

	decision := PlanStoredBatch(
		t.Context(), repo.Path(), 5, "feature", "",
	)

	assert := assert.New(t)
	assert.True(decision.Ready)
	assert.Equal("feature", decision.Branch)
	assert.Equal(head, decision.Head)
	assert.Equal(head, decision.AccumulatedRef())
	assert.Contains(decision.Reason, "state")
	require.NoError(t, AdvanceBatch(t.Context(), repo.Path(), decision))
	state, exists, err := LoadState(statePath)
	require.NoError(t, err)
	require.True(t, exists)
	assert.Equal(head, state.Branches["feature"].Checkpoint)
}

func TestPlanStoredPostCommitBatchRecoversOffChainCheckpoint(t *testing.T) {
	repo := testutil.NewGitRepo(t)
	base := repo.CommitFile("base.txt", "base", "base")
	repo.CheckoutNewBranch("feature")
	head := repo.CommitFile("feature.txt", "feature", "feature")
	repo.Run("checkout", "-b", "side", base)
	side := repo.CommitFile("side.txt", "side", "side")
	statePath, err := StatePath(repo.Path())
	require.NoError(t, err)
	require.NoError(t, SaveState(statePath, BatchState{
		Version: StateVersion,
		Branches: map[string]BatchEntry{
			"feature": {Checkpoint: side}, "side": {Checkpoint: base},
		},
	}))

	decision := PlanStoredBatch(
		t.Context(), repo.Path(), 5, "feature", "",
	)

	assert := assert.New(t)
	assert.True(decision.Ready)
	assert.False(decision.PreserveCheckpoint)
	assert.Equal(base+".."+head, decision.AccumulatedRef())
	assert.Contains(decision.Reason, "first-parent")
	require.NoError(t, AdvanceBatch(t.Context(), repo.Path(), decision))
	state, exists, err := LoadState(statePath)
	require.NoError(t, err)
	require.True(t, exists)
	assert.Equal(head, state.Branches["feature"].Checkpoint)
	assert.Equal(base, state.Branches["side"].Checkpoint)
}

func TestPlanStoredPostCommitBatchInvalidCheckpointFailsOpen(t *testing.T) {
	repo := testutil.NewGitRepo(t)
	repo.CommitFile("base.txt", "base", "base")
	repo.CheckoutNewBranch("feature")
	head := repo.CommitFile("feature.txt", "feature", "feature")
	statePath, err := StatePath(repo.Path())
	require.NoError(t, err)
	require.NoError(t, SaveState(statePath, BatchState{
		Version: StateVersion,
		Branches: map[string]BatchEntry{
			"feature": {Checkpoint: strings.Repeat("f", 40)},
		},
	}))

	decision := PlanStoredBatch(
		t.Context(), repo.Path(), 5, "feature", "",
	)

	assert := assert.New(t)
	assert.True(decision.Ready)
	assert.True(decision.PreserveCheckpoint)
	assert.Equal(head, decision.AccumulatedRef())
	assert.Contains(decision.Reason, "count")
	require.NoError(t, AdvanceBatch(t.Context(), repo.Path(), decision))
	state, exists, err := LoadState(statePath)
	require.NoError(t, err)
	require.True(t, exists)
	assert.Equal(strings.Repeat("f", 40), state.Branches["feature"].Checkpoint)
}

func TestAdvancePostCommitBatchRepairPreservesOtherBranches(t *testing.T) {
	repo := testutil.NewGitRepo(t)
	base := repo.CommitFile("base.txt", "base", "base")
	repo.CheckoutNewBranch("feature-one")
	repo.CommitFile("one.txt", "one", "one")
	one := PlanBatch(t.Context(), repo.Path(), 5, false)

	repo.Run("checkout", "-b", "feature-two", base)
	repo.CommitFile("two.txt", "two", "two")
	two := PlanBatch(t.Context(), repo.Path(), 5, false)

	repo.Run("checkout", "-b", "side", base)
	side := repo.CommitFile("side.txt", "side", "side")
	repo.Run("checkout", "feature-one")
	state := readState(t, repo.Path())
	state.Branches["feature-one"] = BatchEntry{Checkpoint: side}
	require.NoError(t, SaveState(one.statePath, state))

	repair := PlanBatch(t.Context(), repo.Path(), 5, false)
	require.NotEmpty(t, repair.Reason)
	require.NoError(t, AdvanceBatch(t.Context(), repo.Path(), repair))

	state = readState(t, repo.Path())
	assert.Equal(t, repair.Head, state.Branches["feature-one"].Checkpoint)
	assert.Equal(t, two.Checkpoint, state.Branches["feature-two"].Checkpoint)
}

func TestOutageRetryAfterRebaseExcludesDefaultBranchCommits(t *testing.T) {
	repo := testutil.NewGitRepo(t)
	ctx := t.Context()
	repo.CommitFile("base.txt", "base\n", "base")
	repo.CheckoutNewBranch("feat")
	c1 := repo.CommitFile("feat1.txt", "one\n", "feat 1")

	// Daemon outage records c1 as pending on feat with checkpoint=base.
	recorded, err := RememberFailed(ctx, repo.Path(), "feat", c1)
	require.NoError(t, err)
	require.True(t, recorded)

	// Meanwhile main gets three commits from other developers.
	repo.Run("checkout", "main")
	repo.CommitFile("m1.txt", "m1\n", "main 1")
	repo.CommitFile("m2.txt", "m2\n", "main 2")
	m3 := repo.CommitFile("m3.txt", "m3\n", "main 3")

	// Rebase feat onto main (without remap running) and make one more commit.
	repo.Run("checkout", "feat")
	repo.Run("rebase", "main")
	c2 := repo.CommitFile("feat2.txt", "two\n", "feat 2")

	// Per-commit mode drain must review only feat's two commits (m3..c2),
	// not main's three commits.
	decision := PlanBatch(ctx, repo.Path(), 0, false)
	assert := assert.New(t)
	assert.True(decision.Enabled)
	assert.True(decision.Ready)
	assert.Equal(m3, decision.Checkpoint)
	assert.Equal(c2, decision.Head)
	assert.Equal(2, decision.Pending)
	assert.Equal(m3+".."+c2, decision.AccumulatedRef())
}

func TestResetBranchHandsOffSharedPrefixToSecondBranch(t *testing.T) {
	repo := testutil.NewGitRepo(t)
	ctx := t.Context()
	mainBase := repo.CommitFile("base.txt", "base\n", "base")

	// 1. On branch one, make commit A (waiting for batch of 5).
	repo.CheckoutNewBranch("one")
	commitA := repo.CommitFile("a.txt", "a\n", "commit A")
	decA := PlanBatch(ctx, repo.Path(), 5, false)
	require.False(t, decA.Ready)
	require.Equal(t, mainBase, decA.Checkpoint)

	// 2. Branch two from A and commit X on it.
	repo.CheckoutNewBranch("two")
	commitX := repo.CommitFile("x.txt", "x\n", "commit X")
	decX := PlanBatch(ctx, repo.Path(), 5, false)
	require.False(t, decX.Ready)
	require.Equal(t, commitA, decX.Checkpoint)

	// 3. Back on one, make commit B (not on two).
	repo.Run("checkout", "one")
	repo.CommitFile("b.txt", "b\n", "commit B")
	decB := PlanBatch(ctx, repo.Path(), 5, false)
	require.False(t, decB.Ready)

	// 4. Reset one back to main and make commit C.
	repo.Run("reset", "--hard", "main")
	repo.CommitFile("c.txt", "c\n", "commit C")
	PlanBatch(ctx, repo.Path(), 5, false)

	// 5. Branch two must now cover commit A as well as X when pushed.
	twoFlush := PlanStoredBatch(ctx, repo.Path(), 5, "two", commitX)
	assert := assert.New(t)
	assert.Equal(mainBase, twoFlush.Checkpoint)
	assert.Equal(commitX, twoFlush.Head)
	assert.Equal(2, twoFlush.Pending)
	assert.Equal(mainBase+".."+commitX, twoFlush.AccumulatedRef())
}

func TestRenameAndRebaseBatchInBothOrders(t *testing.T) {
	for _, tc := range []struct {
		name        string
		renameFirst bool
	}{
		{name: "rename then rebase", renameFirst: true},
		{name: "rebase then rename", renameFirst: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := testutil.NewGitRepo(t)
			ctx := t.Context()
			repo.CommitFile("base.txt", "base\n", "base")
			repo.CheckoutNewBranch("a")
			c1 := repo.CommitFile("one.txt", "one\n", "one")
			require.False(t, PlanBatch(ctx, repo.Path(), 3, false).Ready)
			c2 := repo.CommitFile("two.txt", "two\n", "two")
			require.False(t, PlanBatch(ctx, repo.Path(), 3, false).Ready)

			repo.Run("checkout", "main")
			m1 := repo.CommitFile("main2.txt", "main2\n", "advance main")
			repo.Run("checkout", "a")

			if tc.renameFirst {
				repo.Run("branch", "-m", "a", "b")
			}
			repo.Run("rebase", "main")
			newC2 := repo.HeadSHA()
			newC1 := repo.Run("rev-parse", "HEAD~1")
			pairs := [][2]string{{c1, newC1}, {c2, newC2}}
			clean := map[string]bool{newC1: true, newC2: true}
			reconciled, err := ReconcileRebase(ctx, repo.Path(), pairs, clean, nil, true)
			require.NoError(t, err)
			require.True(t, reconciled.Reconciled)
			assert.Equal(t, m1, reconciled.Checkpoint)
			assert.Equal(t, 2, reconciled.Pending)

			if !tc.renameFirst {
				repo.Run("branch", "-m", "a", "b")
			}
			c3 := repo.CommitFile("three.txt", "three\n", "three")
			dec := PlanBatch(ctx, repo.Path(), 3, false)
			assert := assert.New(t)
			assert.True(dec.Ready)
			assert.Equal("b", dec.Branch)
			assert.Equal(m1, dec.Checkpoint)
			assert.Equal(3, dec.Pending)
			assert.Equal(m1+".."+c3, dec.AccumulatedRef())
		})
	}
}

func TestReconcileRebasePreservesReorderedPendingCommits(t *testing.T) {
	repo := testutil.NewGitRepo(t)
	ctx := t.Context()
	base := repo.CommitFile("base.txt", "base\n", "base")
	repo.CheckoutNewBranch("feat")
	cp := repo.CommitFile("cp.txt", "cp\n", "reviewed checkpoint")
	// Record cp as already reviewed (Checkpoint == Tip == cp), then add pending A and B.
	statePath, err := StatePath(repo.Path())
	require.NoError(t, err)
	require.NoError(t, SaveState(statePath, BatchState{
		Version:  StateVersion,
		Branches: map[string]BatchEntry{"feat": {Checkpoint: cp, Tip: cp}},
	}))

	oldA := repo.CommitFile("a.txt", "a\n", "pending A")
	require.False(t, PlanBatch(ctx, repo.Path(), 5, false).Ready)
	oldB := repo.CommitFile("b.txt", "b\n", "pending B")
	require.False(t, PlanBatch(ctx, repo.Path(), 5, false).Ready)

	// Reorder commits so B' moves BEFORE CP' and A' follows CP': base -> B' -> CP' -> A'.
	repo.Run("checkout", "-B", "feat", base)
	newB := repo.CommitFile("b.txt", "b\n", "pending B")
	newCP := repo.CommitFile("cp.txt", "cp\n", "reviewed checkpoint")
	newA := repo.CommitFile("a.txt", "a\n", "pending A")

	pairs := [][2]string{{cp, newCP}, {oldA, newA}, {oldB, newB}}
	clean := map[string]bool{newCP: true, newA: true, newB: true}
	reconciled, err := ReconcileRebase(ctx, repo.Path(), pairs, clean, nil, true)
	require.NoError(t, err)
	assert := assert.New(t)
	assert.True(reconciled.Reconciled)
	assert.Equal(base, reconciled.Checkpoint)
	assert.Equal(3, reconciled.Pending)
}

func TestReconcileRebaseDoesNotAdoptSiblingOrphanOnSharedCheckpoint(t *testing.T) {
	repo := testutil.NewGitRepo(t)
	ctx := t.Context()
	base := repo.CommitFile("base.txt", "base\n", "base")

	// Branch "orphan-old" had pending commits from base, then was deleted while
	// its commits are still held by another ref.
	repo.CheckoutNewBranch("orphan-old")
	repo.CommitFile("x1.txt", "x1\n", "x1")
	require.False(t, PlanBatch(ctx, repo.Path(), 5, false).Ready)
	x2 := repo.CommitFile("x2.txt", "x2\n", "x2")
	require.False(t, PlanBatch(ctx, repo.Path(), 5, false).Ready)
	repo.Run("branch", "holder", x2)
	repo.Run("checkout", "main")
	repo.Run("branch", "-D", "orphan-old")

	// Sibling branch "feature" starts from base, commits y1, and rebases both base and y1.
	repo.CheckoutNewBranch("feature")
	y1 := repo.CommitFile("y1.txt", "y1\n", "y1")
	require.False(t, PlanBatch(ctx, repo.Path(), 5, false).Ready)

	repo.Run("checkout", "-B", "feature", base)
	newBase := repo.CommitFile("base2.txt", "base2\n", "rewritten base")
	newY1 := repo.CommitFile("y1.txt", "y1\n", "y1")

	pairs := [][2]string{{base, newBase}, {y1, newY1}}
	clean := map[string]bool{newBase: true, newY1: true}
	reconciled, err := ReconcileRebase(ctx, repo.Path(), pairs, clean, nil, true)
	require.NoError(t, err)
	require.True(t, reconciled.Reconciled)

	// The sibling orphan entry must remain intact (not adopted or deleted).
	statePath, err := StatePath(repo.Path())
	require.NoError(t, err)
	state, exists, err := LoadState(statePath)
	require.NoError(t, err)
	require.True(t, exists)
	orphan, stillPresent := state.Branches["orphan-old"]
	assert.True(t, stillPresent, "sibling orphan entry must not be deleted when its pending commits were not rebased")
	assert.Equal(t, x2, orphan.Tip)
}

func TestReconcileRebaseReportsUncoveredCommitsOnDetachedAndRootRewrite(t *testing.T) {
	t.Run("detached HEAD", func(t *testing.T) {
		repo := testutil.NewGitRepo(t)
		ctx := t.Context()
		base := repo.CommitFile("base.txt", "base\n", "base")
		repo.Run("checkout", "--detach", base)
		c1 := repo.CommitFile("c1.txt", "c1\n", "c1")

		res, err := ReconcileRebase(ctx, repo.Path(), [][2]string{{base, c1}}, map[string]bool{}, []string{c1}, true)
		require.NoError(t, err)
		assert.False(t, res.Reconciled)
		assert.Equal(t, []string{c1}, res.UncoveredCommits)
	})

	t.Run("root commit rewrite", func(t *testing.T) {
		repo := testutil.NewGitRepo(t)
		ctx := t.Context()
		oldRoot := repo.CommitFile("root.txt", "v1\n", "root")
		repo.Run("commit", "--amend", "-m", "rewritten root")
		newRoot := repo.HeadSHA()

		res, err := ReconcileRebase(ctx, repo.Path(), [][2]string{{oldRoot, newRoot}}, map[string]bool{}, []string{newRoot}, true)
		require.NoError(t, err)
		assert.False(t, res.Reconciled)
		assert.Equal(t, []string{newRoot}, res.UncoveredCommits)
	})
}
