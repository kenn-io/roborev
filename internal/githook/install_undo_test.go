package githook

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gitrepo "go.kenn.io/kit/git/repo"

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
			require.NoError(t, os.WriteFile(filepath.Join(repo.Root, ".githooks", "post-commit"), []byte("existing hook\n"), 0o750))
			repo.Run("config", "core.hooksPath", ".githooks")
		}, ErrHooksOutsideGit},
		{"shared hooks folder", func(t *testing.T, repo *testutil.TestRepo) {
			hooks := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(hooks, "post-commit"), []byte("existing hook\n"), 0o750))
			repo.Run("config", "core.hooksPath", hooks)
		}, ErrHooksOutsideGit},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo := testutil.NewTestRepo(t)
			tc.setup(t, repo)
			configuredHooks, err := gitrepo.HooksPath(t.Context(), repo.Root)
			require.NoError(t, err)
			before := installHookFiles(t, repo.HooksDir)
			configuredBefore := installHookFiles(t, configuredHooks)
			err = PrepareRepoInstall(t.Context(), repo.Root)
			if tc.want == nil {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, tc.want)
			}
			assert.Equal(t, before, installHookFiles(t, repo.HooksDir))
			assert.Equal(t, configuredBefore, installHookFiles(t, configuredHooks))
		})
	}
}

func installHookFiles(t *testing.T, dir string) map[string]string {
	t.Helper()
	files := make(map[string]string)
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	info, err := os.Stat(dir)
	require.NoError(t, err)
	files[dir] = info.Mode().String()
	for _, entry := range entries {
		path := filepath.Join(dir, entry.Name())
		info, err := os.Lstat(path)
		require.NoError(t, err)
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		files[path] = info.Mode().String() + "\n" + string(data)
	}
	return files
}
