package cipoll

import (
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/testutil"
)

func TestGitFetchUpdatesOriginWhenCheckoutTracksAnotherRemote(t *testing.T) {
	origin := testutil.NewGitRepo(t)
	origin.CommitFile("app.txt", "start\n", "initial")
	clone := filepath.Join(t.TempDir(), "clone")
	// The registered checkout's current branch follows a contributor's fork,
	// so a fetch that names no remote would update the fork, not origin.
	fork := testutil.NewGitRepo(t)
	forkHead := fork.CommitFile("fork.txt", "fork\n", "fork commit")
	for _, args := range [][]string{
		{"clone", "--quiet", origin.Path(), clone},
		{"-C", clone, "remote", "add", "fork", fork.Path()},
		{"-C", clone, "config", "branch.main.remote", "fork"},
		{"-C", clone, "config", "branch.main.merge", "refs/heads/main"},
	} {
		out, err := exec.CommandContext(t.Context(), "git", args...).CombinedOutput()
		require.NoError(t, err, "%s", out)
	}
	landed := origin.CommitFile("app.txt", "changed\n", "change")

	require.NoError(t, gitFetchCtx(t.Context(), clone, nil))
	got, err := gitText(t.Context(), clone, "rev-parse", "refs/remotes/origin/main")
	require.NoError(t, err)
	assert.Equal(t, landed, got, "the fetch updates origin")
	_, err = gitText(t.Context(), clone, "rev-parse", "--verify", "--quiet", "refs/remotes/fork/main")
	require.Error(t, err, "the fork %s is not fetched", forkHead)
}

func TestLandedCommitsWithShowSignature(t *testing.T) {
	repo := testutil.NewRepoWithShowSignature(t)
	cursor := repo.HeadSHA()
	repo.Run("commit", "--allow-empty", "-S", "-m", "signed")
	head := repo.HeadSHA()

	commits, onBranch, err := LandedCommits(t.Context(), repo.Root, cursor, head)
	require.NoError(t, err)
	require.True(t, onBranch)
	assert.Equal(t, []landedCommit{{sha: head, parent: cursor}}, commits)
}
