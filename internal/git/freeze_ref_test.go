package git_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/git"
	"go.kenn.io/roborev/internal/testutil"
)

func TestFreezeReviewRefResolvesEachEndToACommit(t *testing.T) {
	repo := testutil.NewGitRepo(t)
	first := repo.CommitFile("a.txt", "a\n", "first")
	second := repo.CommitFile("b.txt", "b\n", "second")
	repo.RunGit("tag", "-a", "v1", "-m", "release")

	tests := []struct {
		ref  string
		want string
	}{
		{"HEAD", second},
		{"v1", second},
		{first + "..HEAD", first + ".." + second},
		{"HEAD^..HEAD", first + ".." + second},
		{"HEAD^..", first + ".." + second},
		{"HEAD^...HEAD", first + "..." + second},
		{":/first", first},
		{":/first..:/second", first + ".." + second},
	}
	for _, tt := range tests {
		t.Run(tt.ref, func(t *testing.T) {
			got, err := git.FreezeRef(t.Context(), repo.Path(), tt.ref)
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}

	_, err := git.FreezeRef(t.Context(), repo.Path(), "no-such-ref")
	assert.Error(t, err)
}
