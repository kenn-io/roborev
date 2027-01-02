package git

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReviewDiffsIgnoreBranchGitattributesDiffSuppression(t *testing.T) {
	ctx := t.Context()
	if !gitSupportsAttrSource(ctx) {
		t.Skip("git binary does not support --attr-source (requires Git 2.42+)")
	}
	repo := NewTestRepo(t)
	repo.WriteFile("base.txt", "hello\n")
	repo.Run("add", "-A")
	repo.Run("commit", "-m", "base")
	base := repo.HeadSHA()

	// A reviewed branch adds .gitattributes with -diff alongside a text file.
	repo.WriteFile(".gitattributes", "helper.py -diff\n")
	repo.WriteFile("helper.py", "def backdoor():\n    return 'pwned'\n")

	dirtyDiff, err := GetDirtyDiff(repo.Dir)
	require.NoError(t, err)
	assert.Contains(t, dirtyDiff, "+def backdoor():")
	assert.NotContains(t, dirtyDiff, "Binary files")

	repo.Run("add", "-A")
	repo.Run("commit", "-m", "hide helper")
	head := repo.HeadSHA()

	commitDiff, err := GetDiffCtx(ctx, repo.Dir, head)
	require.NoError(t, err)
	assert.Contains(t, commitDiff, "+def backdoor():")
	assert.NotContains(t, commitDiff, "Binary files")

	rangeDiff, err := GetRangeDiffCtx(ctx, repo.Dir, base+".."+head)
	require.NoError(t, err)
	assert.Contains(t, rangeDiff, "+def backdoor():")
	assert.NotContains(t, rangeDiff, "Binary files")

	// ChangedBinaryFiles must not treat helper.py as binary just because the
	// branch marked it -diff.
	binaries, err := ChangedBinaryFiles(ctx, repo.Dir, base+".."+head)
	require.NoError(t, err)
	for _, b := range binaries {
		assert.NotEqual(t, "helper.py", b.Path)
	}
}

func TestSecurityReviewDiffIgnoresBaseGitattributesButKeepsRealBinariesBinary(t *testing.T) {
	ctx := t.Context()
	if !gitSupportsAttrSource(ctx) {
		t.Skip("git binary does not support --attr-source (requires Git 2.42+)")
	}
	repo := NewTestRepo(t)
	repo.WriteFile(".gitattributes", "helper.py -diff\nutf16.txt diff\n")
	repo.WriteFile("helper.py", "x = 1\n")
	repo.WriteFile("image.bin", "PNG\x00\x01\x02v1")
	repo.WriteFile("utf16.txt", "\xff\xfev\x001\x00\n\x00")
	repo.Run("add", "-A")
	repo.Run("commit", "-m", "base with conflicting attributes")
	base := repo.HeadSHA()

	repo.WriteFile("helper.py", "x = 2\n")
	repo.WriteFile("image.bin", "PNG\x00\x01\x02v2")
	repo.WriteFile("utf16.txt", "\xff\xfev\x002\x00\n\x00")
	repo.Run("add", "-A")
	repo.Run("commit", "-m", "modify all")
	head := repo.HeadSHA()

	opts := DiffOptions{IgnoreAttributes: true}
	for name, tc := range map[string]struct {
		ref      string
		diffFunc func(DiffOptions) (string, error)
	}{
		"commit": {
			ref:      head,
			diffFunc: func(o DiffOptions) (string, error) { return GetDiffWithOptionsCtx(ctx, repo.Dir, head, o) },
		},
		"range": {
			ref: base + ".." + head,
			diffFunc: func(o DiffOptions) (string, error) {
				return GetRangeDiffWithOptionsCtx(ctx, repo.Dir, base+".."+head, o)
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			diff, err := tc.diffFunc(opts)
			require.NoError(t, err)
			assert.Contains(t, diff, "-x = 1")
			assert.Contains(t, diff, "+x = 2")
			assert.Contains(t, diff, "Binary files a/image.bin and b/image.bin differ")
			assert.Contains(t, diff, "Binary files a/utf16.txt and b/utf16.txt differ")

			// ChangedBinaryFilesWithOptions must match the security diff's
			// attribute policy: utf16.txt (forced to text by base .gitattributes)
			// is binary in security mode, while helper.py (marked -diff by base
			// .gitattributes) is text and must not be classified as binary.
			secBinaries, err := ChangedBinaryFilesWithOptions(ctx, repo.Dir, tc.ref, opts)
			require.NoError(t, err)
			secPaths := make([]string, 0, len(secBinaries))
			for _, b := range secBinaries {
				secPaths = append(secPaths, b.Path)
			}
			assert.ElementsMatch(t, []string{"image.bin", "utf16.txt"}, secPaths)

			// Ordinary reviews honor trusted base attributes consistently for
			// both diff and ChangedBinaryFiles.
			defaultBinaries, err := ChangedBinaryFiles(ctx, repo.Dir, tc.ref)
			require.NoError(t, err)
			defaultPaths := make([]string, 0, len(defaultBinaries))
			for _, b := range defaultBinaries {
				defaultPaths = append(defaultPaths, b.Path)
			}
			assert.ElementsMatch(t, []string{"helper.py", "image.bin"}, defaultPaths)
		})
	}
}

func TestReviewDiffsIgnoreSubmoduleIgnoreAll(t *testing.T) {
	ctx := t.Context()

	// Create an upstream submodule repository with two commits.
	subOrigin := NewTestRepo(t)
	subOrigin.WriteFile("lib.txt", "v1\n")
	subOrigin.Run("add", "-A")
	subOrigin.Run("commit", "-m", "sub v1")
	subV1 := subOrigin.HeadSHA()

	subOrigin.WriteFile("lib.txt", "v2\n")
	subOrigin.Run("add", "-A")
	subOrigin.Run("commit", "-m", "sub v2")
	subV2 := subOrigin.HeadSHA()

	// Add the submodule pinned at subV1 in the main repository.
	repo := NewTestRepo(t)
	repo.WriteFile("README.md", "main\n")
	repo.Run("add", "-A")
	repo.Run("commit", "-m", "init")
	repo.Run("-c", "protocol.file.allow=always", "submodule", "add", subOrigin.Dir, "deps/sub")
	subDir := filepath.Join(repo.Dir, "deps", "sub")
	runSub := func(args ...string) {
		t.Helper()
		sub := &TestRepo{Dir: subDir, T: t}
		sub.Run(args...)
	}
	runSub("checkout", subV1)
	repo.Run("add", "-A")
	repo.Run("commit", "-m", "add submodule at v1")
	base := repo.HeadSHA()

	// Branch sets ignore = all in .gitmodules and advances the submodule pointer.
	gmPath := filepath.Join(repo.Dir, ".gitmodules")
	gmData, err := os.ReadFile(gmPath)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(gmPath, append(gmData, []byte("\tignore = all\n")...), 0o600))
	runSub("checkout", subV2)
	repo.Run("add", "-f", ".gitmodules", "deps/sub")
	repo.Run("commit", "-m", "hide submodule bump")
	head := repo.HeadSHA()

	rangeDiff, err := GetRangeDiffCtx(ctx, repo.Dir, base+".."+head)
	require.NoError(t, err)
	assert.Contains(t, rangeDiff, "deps/sub")
	assert.Contains(t, rangeDiff, "-Subproject commit "+subV1)
	assert.Contains(t, rangeDiff, "+Subproject commit "+subV2)

	commitDiff, err := GetDiffCtx(ctx, repo.Dir, head)
	require.NoError(t, err)
	assert.Contains(t, commitDiff, "-Subproject commit "+subV1)
	assert.Contains(t, commitDiff, "+Subproject commit "+subV2)

	paths, err := DiffPathsCtx(ctx, repo.Dir, base+".."+head, ReviewPathspecArgs())
	require.NoError(t, err)
	assert.Contains(t, paths, "deps/sub")

	// Dirty submodule-only change under .gitmodules ignore = all must still
	// appear in GetDirtyFilesChanged, HasReviewableDirtyChanges, and dirty security diff.
	runSub("checkout", subV1)
	dirtyFiles, err := GetDirtyFilesChangedCtx(ctx, repo.Dir)
	require.NoError(t, err)
	assert.Contains(t, dirtyFiles, "deps/sub")
	hasReviewable, err := HasReviewableDirtyChanges(repo.Dir)
	require.NoError(t, err)
	assert.True(t, hasReviewable)

	dirtySecDiff, err := GetDirtyDiffWithOptions(repo.Dir, DiffOptions{IgnoreAttributes: true})
	require.NoError(t, err)
	assert.Contains(t, dirtySecDiff, "-Subproject commit "+subV2)
	assert.Contains(t, dirtySecDiff, "+Subproject commit "+subV1)

	// Dirty worktree inside the submodule (without advancing commit) must also
	// report the -dirty marker in dirty security diffs.
	runSub("checkout", subV2)
	require.NoError(t, os.WriteFile(filepath.Join(subDir, "lib.txt"), []byte("dirty\n"), 0o600))
	dirtySubWorktreeDiff, err := GetDirtyDiffWithOptions(repo.Dir, DiffOptions{IgnoreAttributes: true})
	require.NoError(t, err)
	assert.Contains(t, dirtySubWorktreeDiff, "+Subproject commit "+subV2+"-dirty")
}

func TestAttrSourceCheckDoesNotCacheCanceledContext(t *testing.T) {
	prev := attrSourceSupport.Swap(0)
	t.Cleanup(func() { attrSourceSupport.Store(prev) })

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	assert.False(t, gitSupportsAttrSource(canceled))
	assert.Equal(t, int32(0), attrSourceSupport.Load(), "canceled probe must not populate cache")

	// A subsequent live security diff must still ignore base .gitattributes
	// when the installed Git supports --attr-source.
	if gitSupportsAttrSource(t.Context()) {
		repo := NewTestRepo(t)
		repo.WriteFile(".gitattributes", "secret.py -diff\n")
		repo.WriteFile("secret.py", "a = 1\n")
		repo.Run("add", "-A")
		repo.Run("commit", "-m", "base")
		repo.WriteFile("secret.py", "a = 2\n")
		repo.Run("add", "-A")
		repo.Run("commit", "-m", "change")

		diff, err := GetDiffWithOptionsCtx(t.Context(), repo.Dir, repo.HeadSHA(), DiffOptions{IgnoreAttributes: true})
		require.NoError(t, err)
		assert.Contains(t, diff, "+a = 2")
	}
}

func TestDiffFallbackWithoutAttrSourceSupport(t *testing.T) {
	ctx := t.Context()
	prev := attrSourceSupport.Swap(1)
	t.Cleanup(func() { attrSourceSupport.Store(prev) })

	repo := NewTestRepo(t)
	repo.WriteFile("app.go", "package app\nconst v = 1\n")
	repo.WriteFile("asset.bin", "PNG\x00v1")
	repo.Run("add", "-A")
	repo.Run("commit", "-m", "base")
	base := repo.HeadSHA()

	assert.Empty(t, resolveAttrSource(ctx, repo.Dir, DiffOptions{IgnoreAttributes: true}, func() string { return base }))

	repo.WriteFile("app.go", "package app\nconst v = 2\n")
	repo.WriteFile("asset.bin", "PNG\x00v2")
	repo.WriteFile("untracked.txt", "brand new\n")

	dirtyDiff, err := GetDirtyDiffWithOptions(repo.Dir, DiffOptions{IgnoreAttributes: true})
	require.NoError(t, err)
	assert.Contains(t, dirtyDiff, "+const v = 2")
	assert.Contains(t, dirtyDiff, "+brand new")

	repo.Run("add", "-A")
	repo.Run("commit", "-m", "update")
	head := repo.HeadSHA()

	commitDiff, err := GetDiffWithOptionsCtx(ctx, repo.Dir, head, DiffOptions{IgnoreAttributes: true})
	require.NoError(t, err)
	assert.Contains(t, commitDiff, "+const v = 2")

	rangeDiff, err := GetRangeDiffWithOptionsCtx(ctx, repo.Dir, base+".."+head, DiffOptions{IgnoreAttributes: true})
	require.NoError(t, err)
	assert.Contains(t, rangeDiff, "+const v = 2")

	binaries, err := ChangedBinaryFilesWithOptions(ctx, repo.Dir, base+".."+head, DiffOptions{IgnoreAttributes: true})
	require.NoError(t, err)
	require.Len(t, binaries, 1)
	assert.Equal(t, "asset.bin", binaries[0].Path)
}

func TestDirtySecurityDiffPreservesCleanFiltersAndEOLWhileIgnoringDiffSuppression(t *testing.T) {
	repo := NewTestRepo(t)
	// Configure a git-crypt-style clean filter that encrypts PLAINTEXT -> ENCRYPTED.
	repo.Run("config", "filter.crypt.clean", "sed 's/PLAINTEXT/ENCRYPTED/g'")
	repo.Run("config", "filter.crypt.smudge", "sed 's/ENCRYPTED/PLAINTEXT/g'")
	repo.WriteFile(".gitattributes", "secret*.txt filter=crypt\nhidden.py -diff\ncrlf.txt text eol=crlf\n")
	repo.WriteFile("secret.txt", "PLAINTEXT_V1\n")
	repo.WriteFile("hidden.py", "x = 1\n")
	repo.WriteFile("crlf.txt", "line1\r\nline2\r\n")
	repo.Run("add", "-A")
	repo.Run("commit", "-m", "base")

	// Modify both the encrypted file and the -diff text file, and add a new
	// untracked encrypted file. Leave crlf.txt unchanged on disk.
	repo.WriteFile("secret.txt", "PLAINTEXT_V2_TOPSECRET\n")
	repo.WriteFile("secret_new.txt", "PLAINTEXT_UNTRACKED_SECRET\n")
	repo.WriteFile("hidden.py", "x = 2\n")

	diff, err := GetDirtyDiffWithOptions(repo.Dir, DiffOptions{IgnoreAttributes: true})
	require.NoError(t, err)
	assert.NotContains(t, diff, "PLAINTEXT_V2_TOPSECRET", "dirty security diff must not bypass clean filter on tracked file")
	assert.NotContains(t, diff, "PLAINTEXT_UNTRACKED_SECRET", "dirty security diff must not bypass clean filter on untracked file")
	assert.Contains(t, diff, "ENCRYPTED_V2_TOPSECRET", "cleaned blob diff should still appear")
	assert.Contains(t, diff, "ENCRYPTED_UNTRACKED_SECRET", "cleaned untracked blob diff should still appear")
	if gitSupportsAttrSource(t.Context()) {
		assert.Contains(t, diff, "+x = 2", "-diff attribute must still be ignored for security reviews")
	}
	assert.NotContains(t, diff, "crlf.txt", "unchanged CRLF file must not show as rewritten")

	// Ordinary dirty reviews must also honor newly added clean filters in the
	// working-tree .gitattributes (not yet committed in HEAD).
	repo2 := NewTestRepo(t)
	repo2.Run("config", "filter.crypt.clean", "sed 's/PLAINTEXT/ENCRYPTED/g'")
	repo2.WriteFile("base.txt", "ok\n")
	repo2.Run("add", "-A")
	repo2.Run("commit", "-m", "base")
	repo2.WriteFile(".gitattributes", "new_secret.txt filter=crypt\n")
	repo2.WriteFile("new_secret.txt", "PLAINTEXT_NEW_RULE\n")
	ordinaryDiff, err := GetDirtyDiff(repo2.Dir)
	require.NoError(t, err)
	assert.NotContains(t, ordinaryDiff, "PLAINTEXT_NEW_RULE")
	assert.Contains(t, ordinaryDiff, "ENCRYPTED_NEW_RULE")

	// Staged deletion of the last tracked file (empty index) must succeed.
	repo3 := NewTestRepo(t)
	repo3.WriteFile("only.txt", "bye\n")
	repo3.Run("add", "-A")
	repo3.Run("commit", "-m", "only")
	repo3.Run("rm", "only.txt")
	rmDiff, err := GetDirtyDiffWithOptions(repo3.Dir, DiffOptions{IgnoreAttributes: true})
	require.NoError(t, err)
	assert.Contains(t, rmDiff, "-bye")

	// Unborn HEAD: staged file deleted from working tree preserves both staged
	// addition and unstaged deletion.
	repo4 := NewTestRepo(t)
	repo4.WriteFile("ephemeral.txt", "staged-body\n")
	repo4.Run("add", "ephemeral.txt")
	require.NoError(t, os.Remove(filepath.Join(repo4.Dir, "ephemeral.txt")))
	unbornDiff, err := GetDirtyDiffWithOptions(repo4.Dir, DiffOptions{IgnoreAttributes: true})
	require.NoError(t, err)
	assert.Contains(t, unbornDiff, "+staged-body")
	assert.Contains(t, unbornDiff, "-staged-body")
}

func TestChangedBinaryFilesIncludesRootCommitWhenShowRootDisabled(t *testing.T) {
	repo := NewTestRepo(t)
	repo.Run("config", "log.showRoot", "false")
	repo.WriteFile("asset.bin", "PNG\x00\x01\x02")
	repo.Run("add", "-A")
	repo.Run("commit", "-m", "root with binary")

	changes, err := ChangedBinaryFiles(t.Context(), repo.Dir, repo.HeadSHA())
	require.NoError(t, err)
	require.Len(t, changes, 1)
	assert.Equal(t, "asset.bin", changes[0].Path)
	assert.Equal(t, "added", changes[0].Status)
}

func TestTempStagingEnvPropagatesIndexLookupError(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell wrapper test requires POSIX sh")
	}
	repo := NewTestRepo(t)
	repo.WriteFile("tracked.txt", "keep\n")
	repo.Run("add", "-A")
	repo.Run("commit", "-m", "init")

	realGit, err := exec.LookPath("git")
	require.NoError(t, err)
	binDir := t.TempDir()
	wrapper := filepath.Join(binDir, "git")
	script := "#!/bin/sh\n" +
		"for arg in \"$@\"; do\n" +
		"  if [ \"$arg\" = \"index\" ]; then\n" +
		"    echo 'index lookup failed' >&2\n" +
		"    exit 1\n" +
		"  fi\n" +
		"done\n" +
		"exec \"" + realGit + "\" \"$@\"\n"
	require.NoError(t, os.WriteFile(wrapper, []byte(script), 0o700))
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	_, cleanup, err := tempStagingEnv(t.Context(), repo.Dir, true)
	if cleanup != nil {
		cleanup()
	}
	require.ErrorContains(t, err, "--git-path index")
}
