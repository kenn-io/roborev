package main

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTUIFiltersInLinkedWorktree(t *testing.T) {
	root, worktree, _, _ := setupRepoWithWorktree(t)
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
		cmd := tuiCmd()
		cmd.SetContext(t.Context())
		require.NoError(t, cmd.ParseFlags([]string{tc.repoFlag, tc.branchFlag}))
		repo, branch, err := resolveTUIFilters(cmd, cmd.Flag("repo").Value.String(), cmd.Flag("branch").Value.String())
		require.NoError(t, err)
		assert.Equal(t, root, repo)
		assert.Equal(t, tc.wantBranch, branch)
	}
}
