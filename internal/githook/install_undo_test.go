package githook

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/testutil"
)

func TestPrepareRepoInstall(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, repo *testutil.TestRepo)
		want  error
	}{
		{"default hooks", func(*testing.T, *testutil.TestRepo) {}, nil},
		{"shell hook", func(_ *testing.T, repo *testutil.TestRepo) {
			repo.WriteNamedHook("pre-push", "#!/bin/sh\necho mine\n")
		}, nil},
		{"non-shell companion hook", func(_ *testing.T, repo *testutil.TestRepo) {
			repo.WriteNamedHook("post-rewrite", "#!/usr/bin/env node\n")
		}, ErrNonShellHook},
		{"comment-only hook", func(_ *testing.T, repo *testutil.TestRepo) {
			repo.WriteNamedHook("post-commit", "# roborev\n")
		}, ErrNonShellHook},
		{"hooks folder in working tree", func(t *testing.T, repo *testutil.TestRepo) {
			require.NoError(t, os.Mkdir(filepath.Join(repo.Root, ".githooks"), 0o755))
			repo.Run("config", "core.hooksPath", ".githooks")
		}, ErrHooksOutsideGit},
		{"shared hooks folder", func(t *testing.T, repo *testutil.TestRepo) {
			repo.Run("config", "core.hooksPath", t.TempDir())
		}, ErrHooksOutsideGit},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo := testutil.NewTestRepo(t)
			tc.setup(t, repo)
			before, err := os.ReadDir(repo.HooksDir)
			require.NoError(t, err)
			err = PrepareRepoInstall(t.Context(), repo.Root)
			if tc.want == nil {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, tc.want)
			}
			after, err := os.ReadDir(repo.HooksDir)
			require.NoError(t, err)
			assert.Len(t, after, len(before))
		})
	}
}
