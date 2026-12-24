package main_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cli "go.kenn.io/roborev/cmd/roborev"
)

func TestTUIFiltersInLinkedWorktree(t *testing.T) {
	root, worktree, _, _ := cli.SetupRepoWithWorktree(t)
	t.Chdir(worktree)

	for _, tc := range []struct {
		repoFlag, branchFlag, wantBranch string
	}{
		{"--repo", "--branch", "wt-branch"},
		{"--repo=" + worktree, "--branch", "wt-branch"},
		{"--repo=./", "--branch", "wt-branch"},
		{"--repo=", "--branch", "wt-branch"},
		{"--repo=" + root, "--branch", "main"},
		{"--repo", "--branch=feature", "feature"},
	} {
		cmd := cli.TUICmd()
		cmd.SetContext(t.Context())
		require.NoError(t, cmd.ParseFlags([]string{tc.repoFlag, tc.branchFlag}))
		repo, branch, err := cli.ResolveTUIFilters(cmd, cmd.Flag("repo").Value.String(), cmd.Flag("branch").Value.String())
		require.NoError(t, err)
		assert.Equal(t, root, repo)
		assert.Equal(t, tc.wantBranch, branch)
	}
}
