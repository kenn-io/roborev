package git

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// encodeUTF16LE encodes ASCII text as UTF-16LE with a BOM.
func encodeUTF16LE(s string) string {
	b := make([]byte, 2+len(s)*2)
	b[0], b[1] = 0xff, 0xfe
	for i := range len(s) {
		b[2+i*2] = s[i]
		b[2+i*2+1] = 0
	}
	return string(b)
}

// encodeUTF16BE encodes ASCII text as UTF-16BE with a BOM.
func encodeUTF16BE(s string) string {
	b := make([]byte, 2+len(s)*2)
	b[0], b[1] = 0xfe, 0xff
	for i := range len(s) {
		b[2+i*2] = 0
		b[2+i*2+1] = s[i]
	}
	return string(b)
}

// newTextconvTestRepo commits report.pdf and notes.txt, routes PDFs through a
// textconv driver that always fails and text files through one that simulates
// a decrypting converter ("DECRYPTED:..."), and returns the repo with the base
// commit SHA.
func newTextconvTestRepo(t *testing.T) (*TestRepo, string) {
	t.Helper()
	repo := NewTestRepo(t)
	repo.Run("config", "diff.fail.textconv", "false")
	repo.Run("config", "diff.conv.textconv", "sed s/^/DECRYPTED:/")
	repo.WriteFile(".gitattributes", "*.pdf diff=fail\n*.txt diff=conv\n")
	repo.WriteFile("report.pdf", "%PDF\x00v1")
	repo.WriteFile("notes.txt", "ciphertext-v1\n")
	repo.Run("add", "-A")
	repo.Run("commit", "-m", "base")
	return repo, repo.HeadSHA()
}

func TestReviewDiffsDisableTextconvDrivers(t *testing.T) {
	ctx := t.Context()
	repo, base := newTextconvTestRepo(t)
	repo.WriteFile("report.pdf", "%PDF\x00v2")
	repo.WriteFile("notes.txt", "ciphertext-v2\n")

	type result struct {
		diff string
		err  error
	}
	results := map[string]result{}
	diff, err := GetDirtyDiff(repo.Dir)
	results["dirty"] = result{diff, err}

	repo.Run("add", "-A")
	repo.Run("commit", "-m", "change report and notes")
	head := repo.HeadSHA()
	rangeRef := base + ".." + head

	diff, err = GetDiffCtx(ctx, repo.Dir, head)
	results["commit"] = result{diff, err}
	diff, err = GetRangeDiffCtx(ctx, repo.Dir, rangeRef)
	results["range"] = result{diff, err}

	for name, r := range results {
		t.Run(name, func(t *testing.T) {
			require.NoError(t, r.err)
			assert.Contains(t, r.diff, "Binary files a/report.pdf and b/report.pdf differ")
			assert.Contains(t, r.diff, "+ciphertext-v2")
			assert.NotContains(t, r.diff, "DECRYPTED:", "textconv driver must not run during review diffs")
		})
	}
}

func TestReviewDiffsDisableWorkingTextconvWithoutFailingDriver(t *testing.T) {
	ctx := t.Context()
	repo, base := newTextconvTestRepo(t)
	// Modify ONLY notes.txt (which uses a working textconv driver) without
	// touching report.pdf, so an exit-128 fallback could not mask textconv.
	repo.WriteFile("notes.txt", "ciphertext-v2\n")

	dirty, err := GetDirtyDiff(repo.Dir)
	require.NoError(t, err)
	assert.Contains(t, dirty, "+ciphertext-v2")
	assert.NotContains(t, dirty, "DECRYPTED:")

	repo.Run("add", "-A")
	repo.Run("commit", "-m", "change notes only")
	head := repo.HeadSHA()

	commit, err := GetDiffCtx(ctx, repo.Dir, head)
	require.NoError(t, err)
	assert.Contains(t, commit, "+ciphertext-v2")
	assert.NotContains(t, commit, "DECRYPTED:")

	rangeDiff, err := GetRangeDiffCtx(ctx, repo.Dir, base+".."+head)
	require.NoError(t, err)
	assert.Contains(t, rangeDiff, "+ciphertext-v2")
	assert.NotContains(t, rangeDiff, "DECRYPTED:")
}

func TestReviewDiffsDecodeUTF16WithoutRunningGitTextconv(t *testing.T) {
	ctx := t.Context()
	repo := NewTestRepo(t)
	// Configure textconv drivers that would leak markers or fail if executed;
	// roborev must never run them and must still decode UTF-16LE/BE directly.
	repo.Run("config", "diff.utf16.textconv", "sh -c 'echo RAN_GIT_TEXTCONV'")
	repo.Run("config", "diff.sops.textconv", "sed s/^/DECRYPTED:/")
	repo.Run("config", "diff.fail.textconv", "false")
	repo.WriteFile(".gitattributes", "*.u16le diff=utf16\n*.u16be diff=utf16\n*.enc diff=sops\n*.pdf diff=fail\n")
	repo.WriteFile("strings.u16le", encodeUTF16LE("hello le v1\n"))
	repo.WriteFile("big.u16be", encodeUTF16BE("hello be v1\n"))
	repo.WriteFile("secrets.enc", "ciphertext-v1\n")
	repo.WriteFile("report.pdf", "%PDF\x00v1")
	repo.Run("add", "-A")
	repo.Run("commit", "-m", "base")
	base := repo.HeadSHA()

	repo.WriteFile("strings.u16le", encodeUTF16LE("hello le v2\n"))
	repo.WriteFile("big.u16be", encodeUTF16BE("hello be v2\n"))
	repo.WriteFile("new.u16le", encodeUTF16LE("untracked utf16\n"))
	repo.WriteFile("secrets.enc", "ciphertext-v2\n")
	repo.WriteFile("report.pdf", "%PDF\x00v2")

	dirty, err := GetDirtyDiff(repo.Dir)
	require.NoError(t, err)
	assert.Contains(t, dirty, "-hello le v1")
	assert.Contains(t, dirty, "+hello le v2")
	assert.Contains(t, dirty, "-hello be v1")
	assert.Contains(t, dirty, "+hello be v2")
	assert.Contains(t, dirty, "+untracked utf16")
	assert.Contains(t, dirty, "+ciphertext-v2")
	assert.Contains(t, dirty, "Binary files a/report.pdf and b/report.pdf differ")
	assert.NotContains(t, dirty, "DECRYPTED:")
	assert.NotContains(t, dirty, "RAN_GIT_TEXTCONV")

	repo.Run("add", "-A")
	repo.Run("commit", "-m", "update utf16 and secrets")
	head := repo.HeadSHA()

	for name, diff := range map[string]string{
		"commit": func() string {
			d, err := GetDiffCtx(ctx, repo.Dir, head)
			require.NoError(t, err)
			return d
		}(),
		"range": func() string {
			d, err := GetRangeDiffCtx(ctx, repo.Dir, base+".."+head)
			require.NoError(t, err)
			return d
		}(),
	} {
		t.Run(name, func(t *testing.T) {
			assert.Contains(t, diff, "-hello le v1")
			assert.Contains(t, diff, "+hello le v2")
			assert.Contains(t, diff, "-hello be v1")
			assert.Contains(t, diff, "+hello be v2")
			assert.Contains(t, diff, "+untracked utf16")
			assert.Contains(t, diff, "+ciphertext-v2")
			assert.Contains(t, diff, "Binary files a/report.pdf and b/report.pdf differ")
			assert.NotContains(t, diff, "DECRYPTED:")
			assert.NotContains(t, diff, "RAN_GIT_TEXTCONV")
		})
	}
}

func TestReviewDiffsDecodeUTF16WhenDriverSetsBinaryFalse(t *testing.T) {
	ctx := t.Context()
	repo := NewTestRepo(t)
	// A diff driver with binary=false makes Git print raw text hunks filled
	// with NUL bytes instead of "Binary files ... differ". roborev must still
	// decode UTF-16 into clean UTF-8 hunks across dirty, commit, range, and
	// security diffs.
	repo.Run("config", "diff.u16.binary", "false")
	repo.Run("config", "diff.u16.textconv", "sh -c 'echo RAN_GIT_TEXTCONV'")
	repo.WriteFile(".gitattributes", "*.u16 diff=u16\n")
	repo.WriteFile("strings.u16", encodeUTF16LE("line one\nline two\n"))
	repo.Run("add", "-A")
	repo.Run("commit", "-m", "base")
	base := repo.HeadSHA()

	repo.WriteFile("strings.u16", encodeUTF16LE("line one\nline updated\n"))
	dirty, err := GetDirtyDiff(repo.Dir)
	require.NoError(t, err)

	repo.Run("add", "-A")
	repo.Run("commit", "-m", "update utf16 with binary=false")
	head := repo.HeadSHA()

	commitDiff, err := GetDiffCtx(ctx, repo.Dir, head)
	require.NoError(t, err)
	rangeDiff, err := GetRangeDiffCtx(ctx, repo.Dir, base+".."+head)
	require.NoError(t, err)
	secDiff, err := GetRangeDiffWithOptionsCtx(ctx, repo.Dir, base+".."+head, DiffOptionsForReviewType("security"))
	require.NoError(t, err)

	for name, diff := range map[string]string{
		"dirty":    dirty,
		"commit":   commitDiff,
		"range":    rangeDiff,
		"security": secDiff,
	} {
		t.Run(name, func(t *testing.T) {
			assert.Contains(t, diff, "-line two")
			assert.Contains(t, diff, "+line updated")
			assert.NotContains(t, diff, "\x00", "decoded UTF-16 diff must not contain raw NUL bytes")
			assert.NotContains(t, diff, "RAN_GIT_TEXTCONV")
		})
	}
}

func TestReviewDiffsUTF16EncodingOnlyChangeWithBinaryFalse(t *testing.T) {
	ctx := t.Context()
	repo := NewTestRepo(t)
	// When only the byte order or BOM changes under a binary=false driver,
	// both sides decode to the same text. roborev must replace the raw
	// NUL-containing hunk with a short readable notice rather than falling back
	// to raw UTF-16 bytes.
	repo.Run("config", "diff.u16.binary", "false")
	repo.WriteFile(".gitattributes", "*.u16 diff=u16\n")
	repo.WriteFile("strings.u16", encodeUTF16LE("same text\n"))
	repo.Run("add", "-A")
	repo.Run("commit", "-m", "base utf16le")
	base := repo.HeadSHA()

	repo.WriteFile("strings.u16", encodeUTF16BE("same text\n"))
	dirty, err := GetDirtyDiff(repo.Dir)
	require.NoError(t, err)

	repo.Run("add", "-A")
	repo.Run("commit", "-m", "switch to utf16be with same text")
	head := repo.HeadSHA()

	commitDiff, err := GetDiffCtx(ctx, repo.Dir, head)
	require.NoError(t, err)
	rangeDiff, err := GetRangeDiffCtx(ctx, repo.Dir, base+".."+head)
	require.NoError(t, err)

	for name, diff := range map[string]string{
		"dirty":  dirty,
		"commit": commitDiff,
		"range":  rangeDiff,
	} {
		t.Run(name, func(t *testing.T) {
			assert.Contains(t, diff, "Encoding or BOM changed")
			assert.NotContains(t, diff, "\x00", "encoding-only change must not leak raw NUL bytes")
		})
	}
}

func TestReviewDiffsWorkingTreeEncodingDoesNotGarbleCommittedUTF8(t *testing.T) {
	ctx := t.Context()
	repo := NewTestRepo(t)
	// Git's clean filter stores working-tree-encoding files as UTF-8 in the
	// object database. Even when -diff forces Git to emit "Binary files ...
	// differ" for committed UTF-8 blobs, roborev must NOT reinterpret those
	// committed UTF-8 bytes as UTF-16.
	repo.WriteFile(".gitattributes", "*.u16 working-tree-encoding=UTF-16LE -diff\n")
	repo.Run("add", ".gitattributes")
	repo.Run("commit", "-m", "add gitattributes")

	// Even-length ASCII content ("oldval!\n" -> 8 bytes in UTF-8) would decode
	// as valid CJK code units if mistakenly fed through UTF-16LE decoding.
	repo.WriteFile("tracked.u16", encodeUTF16LE("oldval!\n")[2:])
	repo.Run("add", "tracked.u16")
	repo.Run("commit", "-m", "add tracked working-tree-encoding file")
	base := repo.HeadSHA()

	repo.WriteFile("tracked.u16", encodeUTF16LE("newval!\n")[2:])
	repo.Run("add", "tracked.u16")
	repo.Run("commit", "-m", "update tracked working-tree-encoding file")
	head := repo.HeadSHA()

	for name, diff := range map[string]string{
		"commit": func() string {
			d, err := GetDiffCtx(ctx, repo.Dir, head)
			require.NoError(t, err)
			return d
		}(),
		"range": func() string {
			d, err := GetRangeDiffCtx(ctx, repo.Dir, base+".."+head)
			require.NoError(t, err)
			return d
		}(),
	} {
		t.Run(name, func(t *testing.T) {
			assert.Contains(t, diff, "Binary files a/tracked.u16 and b/tracked.u16 differ")
			assert.NotContains(t, diff, "@@ ", "committed UTF-8 blob must not be decoded as UTF-16")
		})
	}

	if gitSupportsAttrSource(ctx) {
		// Security reviews ignore -diff (via --attr-source, Git 2.42+) so Git
		// renders the stored UTF-8 text cleanly.
		secDiff, err := GetRangeDiffWithOptionsCtx(ctx, repo.Dir, base+".."+head, DiffOptionsForReviewType("security"))
		require.NoError(t, err)
		assert.Contains(t, secDiff, "-oldval!")
		assert.Contains(t, secDiff, "+newval!")
	}

	// An untracked BOM-less UTF-16LE file read straight from the working tree
	// still decodes via working-tree-encoding in a dirty diff.
	repo.WriteFile("untracked.u16", encodeUTF16LE("worktree utf16\n")[2:])
	dirty, err := GetDirtyDiff(repo.Dir)
	require.NoError(t, err)
	assert.Contains(t, dirty, "+worktree utf16")
	assert.NotContains(t, dirty, "\x00")
}

func TestDecodeUTF16(t *testing.T) {
	got, ok := decodeUTF16([]byte(encodeUTF16LE("hello\n")), "")
	require.True(t, ok)
	assert.Equal(t, "hello\n", got)

	got, ok = decodeUTF16([]byte(encodeUTF16BE("world\n")), "")
	require.True(t, ok)
	assert.Equal(t, "world\n", got)

	got, ok = decodeUTF16([]byte(encodeUTF16LE("bomless\n")[2:]), "UTF-16LE")
	require.True(t, ok)
	assert.Equal(t, "bomless\n", got)

	got, ok = decodeUTF16([]byte(encodeUTF16BE("bomless\n")[2:]), "UTF-16BE")
	require.True(t, ok)
	assert.Equal(t, "bomless\n", got)

	// Reject UTF-32LE BOM, odd length, embedded NUL rune, and plain binary.
	_, ok = decodeUTF16([]byte{0xff, 0xfe, 0x00, 0x00, 'a', 0, 0, 0}, "")
	assert.False(t, ok)
	_, ok = decodeUTF16([]byte{0xff, 0xfe, 'a'}, "")
	assert.False(t, ok)
	_, ok = decodeUTF16([]byte{0xff, 0xfe, 'a', 0, 0, 0}, "")
	assert.False(t, ok)
	_, ok = decodeUTF16([]byte("%PDF\x00v1"), "")
	assert.False(t, ok)
}

func TestChangedBinaryFilesKeepsUTF16OnCleanMerge(t *testing.T) {
	ctx := t.Context()
	repo := NewTestRepo(t)
	repo.WriteFile("README.md", "base\n")
	repo.Run("add", "-A")
	repo.Run("commit", "-m", "base")
	defaultBranch := strings.TrimSpace(repo.Run("branch", "--show-current"))

	// Add a UTF-16LE script on a side branch.
	repo.Run("checkout", "-b", "feature")
	repo.WriteFile("deploy.ps1", encodeUTF16LE("Write-Output 'hello'\n"))
	repo.Run("add", "-A")
	repo.Run("commit", "-m", "add utf16 script")
	featureCommit := repo.HeadSHA()

	// Advance default branch without conflict, then perform a clean merge.
	repo.Run("checkout", defaultBranch)
	repo.WriteFile("other.txt", "main change\n")
	repo.Run("add", "-A")
	repo.Run("commit", "-m", "main change")
	repo.Run("merge", "--no-ff", "feature", "-m", "merge feature")
	mergeCommit := repo.HeadSHA()

	// On the non-merge feature commit, GetDiffWithOptionsCtx renders the
	// decoded UTF-16 text inline, so ChangedBinaryFiles omits it.
	featureDiff, err := GetDiffWithOptionsCtx(ctx, repo.Dir, featureCommit, DiffOptions{})
	require.NoError(t, err)
	assert.Contains(t, featureDiff, "+Write-Output 'hello'")
	featureBins, err := ChangedBinaryFilesWithOptions(ctx, repo.Dir, featureCommit, DiffOptions{})
	require.NoError(t, err)
	assert.Empty(t, featureBins)

	// On the clean merge commit, GetDiffWithOptionsCtx emits no diff for
	// deploy.ps1, so ChangedBinaryFiles must keep it as binary evidence.
	mergeDiff, err := GetDiffWithOptionsCtx(ctx, repo.Dir, mergeCommit, DiffOptions{})
	require.NoError(t, err)
	assert.Empty(t, strings.TrimSpace(mergeDiff))
	mergeBins, err := ChangedBinaryFilesWithOptions(ctx, repo.Dir, mergeCommit, DiffOptions{})
	require.NoError(t, err)
	require.Len(t, mergeBins, 1)
	assert.Equal(t, "deploy.ps1", mergeBins[0].Path)
	assert.Equal(t, "added", mergeBins[0].Status)
}
