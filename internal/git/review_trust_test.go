package git

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReviewDiffsIgnoreBranchGitattributesDiffSuppression(t *testing.T) {
	ctx := t.Context()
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
	repo := NewTestRepo(t)
	repo.WriteFile(".gitattributes", "helper.py -diff\n")
	repo.WriteFile("helper.py", "x = 1\n")
	repo.WriteFile("image.bin", "PNG\x00\x01\x02v1")
	repo.Run("add", "-A")
	repo.Run("commit", "-m", "base with -diff")
	base := repo.HeadSHA()

	repo.WriteFile("helper.py", "x = 2\n")
	repo.WriteFile("image.bin", "PNG\x00\x01\x02v2")
	repo.Run("add", "-A")
	repo.Run("commit", "-m", "modify both")
	head := repo.HeadSHA()

	opts := DiffOptions{IgnoreAttributes: true}
	for name, fn := range map[string]func() (string, error){
		"commit": func() (string, error) { return GetDiffWithOptionsCtx(ctx, repo.Dir, head, opts) },
		"range":  func() (string, error) { return GetRangeDiffWithOptionsCtx(ctx, repo.Dir, base+".."+head, opts) },
	} {
		t.Run(name, func(t *testing.T) {
			diff, err := fn()
			require.NoError(t, err)
			assert.Contains(t, diff, "-x = 1")
			assert.Contains(t, diff, "+x = 2")
			assert.Contains(t, diff, "Binary files a/image.bin and b/image.bin differ")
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
	// appear in GetDirtyFilesChanged and HasReviewableDirtyChanges.
	runSub("checkout", subV1)
	dirtyFiles, err := GetDirtyFilesChangedCtx(ctx, repo.Dir)
	require.NoError(t, err)
	assert.Contains(t, dirtyFiles, "deps/sub")
	hasReviewable, err := HasReviewableDirtyChanges(repo.Dir)
	require.NoError(t, err)
	assert.True(t, hasReviewable)
}

func TestAttrSourceCheckDoesNotCacheCanceledContext(t *testing.T) {
	prev := attrSourceSupport.Swap(0)
	t.Cleanup(func() { attrSourceSupport.Store(prev) })

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	assert.False(t, gitSupportsAttrSource(canceled))
	assert.Equal(t, int32(0), attrSourceSupport.Load(), "canceled probe must not populate cache")

	// A subsequent live security diff must still ignore base .gitattributes.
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
	assert.Contains(t, diff, "+x = 2", "-diff attribute must still be ignored for security reviews")
	assert.NotContains(t, diff, "crlf.txt", "unchanged CRLF file must not show as rewritten")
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
