package git

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCommittedDiffIgnoresBranchGitattributes(t *testing.T) {
	if !gitSupportsAttrSource(t.Context()) {
		t.Skip("git binary lacks --attr-source (requires Git 2.42+)")
	}
	repo := NewTestRepo(t)
	repo.CommitFile("app.py", "safe = True\n", "base")
	base := repo.HeadSHA()

	repo.WriteFile(".gitattributes", "* -diff\n")
	repo.WriteFile("app.py", "safe = False\n")
	repo.Run("add", ".gitattributes", "app.py")
	repo.Run("commit", "-m", "hide change with -diff")
	head := repo.HeadSHA()

	for _, tc := range []struct {
		name string
		get  func() (string, error)
	}{
		{"single commit", func() (string, error) { return GetDiffCtx(t.Context(), repo.Dir, head) }},
		{"two-dot range", func() (string, error) { return GetRangeDiffCtx(t.Context(), repo.Dir, base+".."+head) }},
		{"three-dot range", func() (string, error) { return GetRangeDiffCtx(t.Context(), repo.Dir, base+"..."+head) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			diff, err := tc.get()
			require.NoError(t, err)
			assert.Contains(t, diff, "+safe = False")
			assert.NotContains(t, diff, "Binary files a/app.py")
		})
	}
}

func TestSecurityReviewDiffAndBinaryFilesIgnoreBaseGitattributes(t *testing.T) {
	if !gitSupportsAttrSource(t.Context()) {
		t.Skip("git binary lacks --attr-source (requires Git 2.42+)")
	}
	repo := NewTestRepo(t)
	rawV1 := "\x00\x01\x02\x03raw-v1\x00"
	rawV2 := "\x00\x01\x02\x03raw-v2\x00"
	utf16V1 := "\xff\xfeh\x00i\x00\n\x00"
	utf16V2 := "\xff\xfeb\x00y\x00e\x00\n\x00"
	repo.WriteFile(".gitattributes", "helper.py -diff\nraw.bin diff\n")
	repo.WriteFile("helper.py", "safe = True\n")
	repo.WriteFile("raw.bin", rawV1)
	repo.WriteFile("utf16.txt", utf16V1)
	repo.Run("add", "-A")
	repo.Run("commit", "-m", "base")
	base := repo.HeadSHA()

	repo.WriteFile("helper.py", "safe = False\n")
	repo.WriteFile("raw.bin", rawV2)
	repo.WriteFile("utf16.txt", utf16V2)
	repo.Run("add", "-A")
	repo.Run("commit", "-m", "modify all")
	head := repo.HeadSHA()

	secOpts := DiffOptionsForReviewType("security")
	for _, ref := range []string{head, base + ".." + head} {
		var (
			defaultDiff, secDiff string
			err                  error
		)
		if IsRange(ref) {
			defaultDiff, err = GetRangeDiffWithOptionsCtx(t.Context(), repo.Dir, ref, DiffOptions{})
			require.NoError(t, err)
			secDiff, err = GetRangeDiffWithOptionsCtx(t.Context(), repo.Dir, ref, secOpts)
			require.NoError(t, err)
		} else {
			defaultDiff, err = GetDiffWithOptionsCtx(t.Context(), repo.Dir, ref, DiffOptions{})
			require.NoError(t, err)
			secDiff, err = GetDiffWithOptionsCtx(t.Context(), repo.Dir, ref, secOpts)
			require.NoError(t, err)
		}

		// Default review honors base .gitattributes (helper.py binary, raw.bin
		// text) while ordinary UTF-16 files decode inline.
		assert.Contains(t, defaultDiff, "Binary files a/helper.py")
		assert.NotContains(t, defaultDiff, "+safe = False")
		assert.Contains(t, defaultDiff, "-hi")
		assert.Contains(t, defaultDiff, "+bye")
		defaultBins, err := ChangedBinaryFilesWithOptions(t.Context(), repo.Dir, ref, DiffOptions{})
		require.NoError(t, err)
		require.Len(t, defaultBins, 1, ref)
		assert.Equal(t, "helper.py", defaultBins[0].Path)

		// Security review ignores base .gitattributes: helper.py shows inline,
		// raw.bin is binary in both the diff and ChangedBinaryFiles, and
		// ordinary UTF-16 files still decode inline rather than becoming binary.
		assert.Contains(t, secDiff, "+safe = False")
		assert.Contains(t, secDiff, "Binary files a/raw.bin")
		assert.Contains(t, secDiff, "-hi")
		assert.Contains(t, secDiff, "+bye")
		assert.NotContains(t, secDiff, "Binary files a/utf16.txt")
		secBins, err := ChangedBinaryFilesWithOptions(t.Context(), repo.Dir, ref, secOpts)
		require.NoError(t, err)
		require.Len(t, secBins, 1, ref)
		assert.Equal(t, "raw.bin", secBins[0].Path)
		blob, err := ReadBlob(t.Context(), repo.Dir, secBins[0].OID)
		require.NoError(t, err)
		assert.Equal(t, rawV2, string(blob))
	}
}

func TestChangedBinaryFilesMatchesEditedRenamesWithBaseGitattributes(t *testing.T) {
	if !gitSupportsAttrSource(t.Context()) {
		t.Skip("git binary lacks --attr-source (requires Git 2.42+)")
	}
	repo := NewTestRepo(t)
	repo.WriteFile(".gitattributes", "old.txt -diff\n")
	repo.WriteFile("old.txt", "line1\nline2\nline3\nline4\nline5\n")
	repo.WriteFile("text.txt", "alpha\nbeta\ngamma\ndelta\n")
	repo.WriteFile("a.bin", "\x00\x01\x02\x03\x04\x05\x06\x07\x08\x09\x0a\x0b\x0c\x0d\x0e\x0f")
	repo.Run("add", "-A")
	repo.Run("commit", "-m", "base")
	base := repo.HeadSHA()

	repo.Run("mv", "old.txt", "new.txt")
	repo.WriteFile("new.txt", "line1\nline2\nline3\nline4\nline5\nbackdoor = True\n")
	repo.Run("mv", "text.txt", "text2.txt")
	repo.WriteFile("text2.txt", "alpha\nbeta\ngamma\ndelta\nepsilon\n")
	repo.Run("mv", "a.bin", "b.bin")
	repo.WriteFile("b.bin", "\x00\x01\x02\x03\x04\x05\x06\x07\x08\x09\x0a\x0b\x0c\x0d\x0e\xff")
	repo.Run("add", "-A")
	repo.Run("commit", "-m", "edited renames")
	head := repo.HeadSHA()

	secOpts := DiffOptionsForReviewType("security")
	for _, ref := range []string{head, base + ".." + head} {
		// Default review: git pairs old.txt -> new.txt and marks it binary via
		// base's "old.txt -diff"; ChangedBinaryFiles must report new.txt too so
		// binary evidence preserves its contents.
		var defaultDiff string
		var err error
		if IsRange(ref) {
			defaultDiff, err = GetRangeDiffCtx(t.Context(), repo.Dir, ref)
		} else {
			defaultDiff, err = GetDiffCtx(t.Context(), repo.Dir, ref)
		}
		require.NoError(t, err)
		assert.Contains(t, defaultDiff, "Binary files a/old.txt and b/new.txt differ")

		defaultBins, err := ChangedBinaryFilesWithOptions(t.Context(), repo.Dir, ref, DiffOptions{})
		require.NoError(t, err)
		byPath := map[string]BinaryChange{}
		for _, c := range defaultBins {
			byPath[c.Path] = c
		}
		require.Contains(t, byPath, "new.txt", ref)
		require.Contains(t, byPath, "b.bin", ref)
		assert.NotContains(t, byPath, "text2.txt", ref)
		data, err := ReadBlob(t.Context(), repo.Dir, byPath["new.txt"].OID)
		require.NoError(t, err)
		assert.Contains(t, string(data), "backdoor = True")

		// Security review: ignores base .gitattributes, so old.txt -> new.txt
		// renders as text and only b.bin is reported as binary.
		secBins, err := ChangedBinaryFilesWithOptions(t.Context(), repo.Dir, ref, secOpts)
		require.NoError(t, err)
		require.Len(t, secBins, 1, ref)
		assert.Equal(t, "b.bin", secBins[0].Path)
	}
}

func TestDiffIgnoresSubmoduleIgnoreAll(t *testing.T) {
	sub := NewTestRepo(t)
	sub.CommitFile("lib.txt", "v1\n", "sub v1")

	repo := NewTestRepo(t)
	repo.CommitFile("main.txt", "init\n", "init")
	repo.Run("-c", "protocol.file.allow=always", "submodule", "add", sub.Dir, "deps/sub")
	gitmodulesPath := filepath.Join(repo.Dir, ".gitmodules")
	gmBytes, err := os.ReadFile(gitmodulesPath)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(gitmodulesPath, append(gmBytes, []byte("\tignore = all\n")...), 0o644))
	repo.Run("add", ".gitmodules")
	repo.Run("commit", "-m", "add ignored submodule")
	base := repo.HeadSHA()

	// Advance the submodule and commit the gitlink update.
	sub.CommitFile("lib.txt", "v2\n", "sub v2")
	repo.Run("-C", filepath.Join(repo.Dir, "deps/sub"), "fetch", "origin")
	repo.Run("-C", filepath.Join(repo.Dir, "deps/sub"), "checkout", sub.HeadSHA())
	repo.Run("update-index", "--cacheinfo", "160000,"+sub.HeadSHA()+",deps/sub")
	repo.Run("commit", "-m", "bump submodule")
	head := repo.HeadSHA()

	diff, err := GetDiffCtx(t.Context(), repo.Dir, head)
	require.NoError(t, err)
	assert.Contains(t, diff, "Subproject commit "+sub.HeadSHA())

	rangeDiff, err := GetRangeDiffCtx(t.Context(), repo.Dir, base+".."+head)
	require.NoError(t, err)
	assert.Contains(t, rangeDiff, "Subproject commit "+sub.HeadSHA())

	paths, err := DiffPathsCtx(t.Context(), repo.Dir, base+".."+head, []string{"."})
	require.NoError(t, err)
	assert.Contains(t, paths, "deps/sub")

	changed, err := GetRangeFilesChangedCtx(t.Context(), repo.Dir, base+".."+head)
	require.NoError(t, err)
	assert.Contains(t, changed, "deps/sub")
}

func TestDiffFallbackWithoutAttrSourceSupport(t *testing.T) {
	prev := attrSourceSupport.Swap(1)
	t.Cleanup(func() { attrSourceSupport.Store(prev) })

	repo := NewTestRepo(t)
	repo.CommitFile("app.py", "safe = True\n", "base")
	base := repo.HeadSHA()
	repo.CommitFile("app.py", "safe = False\n", "edit")
	head := repo.HeadSHA()

	diff, err := GetDiffWithOptionsCtx(t.Context(), repo.Dir, head, DiffOptionsForReviewType("security"))
	require.NoError(t, err)
	assert.Contains(t, diff, "+safe = False")

	rangeDiff, err := GetRangeDiffWithOptionsCtx(t.Context(), repo.Dir, base+".."+head, DiffOptionsForReviewType("security"))
	require.NoError(t, err)
	assert.Contains(t, rangeDiff, "+safe = False")

	bins, err := ChangedBinaryFilesWithOptions(t.Context(), repo.Dir, head, DiffOptionsForReviewType("security"))
	require.NoError(t, err)
	assert.Empty(t, bins)
}
