package git_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/git"
	"go.kenn.io/roborev/internal/testutil"
)

func TestSignedCommitsWithShowSignature(t *testing.T) {
	repo := testutil.NewRepoWithShowSignature(t)
	repo.Run("commit", "--allow-empty", "-S", "-m", "first")
	first := repo.HeadSHA()
	repo.Run("commit", "--allow-empty", "-S", "-m", "second")
	second := repo.HeadSHA()

	commits, err := git.GetRangeCommitsCtx(t.Context(), repo.Root, "HEAD~2..HEAD")
	require.NoError(t, err)
	assert.Equal(t, []string{first, second}, commits)
	parents, err := git.GetCommitParents(repo.Root, second)
	require.NoError(t, err)
	assert.Equal(t, []string{first}, parents)
}
