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

func TestReviewDiffsDecodeWorkingTreeEncodingUTF16(t *testing.T) {
	ctx := t.Context()
	repo := NewTestRepo(t)
	// Commit raw BOM-less UTF-16LE first, then commit .gitattributes with
	// working-tree-encoding=UTF-16LE in the base commit while keeping raw
	// UTF-16LE blobs in Git's object database.
	rawV1 := encodeUTF16LE("old wte\n")[2:]
	rawV2 := encodeUTF16LE("new wte\n")[2:]
	repo.WriteFile("data.u16", rawV1)
	repo.Run("add", "data.u16")
	repo.Run("commit", "-m", "raw utf16le without bom")

	repo.WriteFile("data.u16", rawV2)
	repo.Run("add", "data.u16")
	repo.Run("commit", "-m", "update raw utf16le")
	withoutAttrHead := repo.HeadSHA()

	// Without working-tree-encoding or BOM, raw BOM-less bytes stay binary.
	withoutAttr, err := GetDiffCtx(ctx, repo.Dir, withoutAttrHead)
	require.NoError(t, err)
	assert.Contains(t, withoutAttr, "Binary files a/data.u16 and b/data.u16 differ")

	// Uncommitted working-tree-encoding still applies to dirty diffs while
	// committed diffs stay isolated to base attributes.
	repo.WriteFile(".gitattributes", "*.u16 working-tree-encoding=UTF-16LE\n")
	repo.WriteFile("data.u16", encodeUTF16LE("dirty wte\n")[2:])
	dirtyWithAttr, err := GetDirtyDiff(repo.Dir)
	require.NoError(t, err)
	assert.Contains(t, dirtyWithAttr, "-new wte")
	assert.Contains(t, dirtyWithAttr, "+dirty wte")
	stillIsolated, err := GetDiffCtx(ctx, repo.Dir, withoutAttrHead)
	require.NoError(t, err)
	assert.Contains(t, stillIsolated, "Binary files a/data.u16 and b/data.u16 differ")
	repo.WriteFile("data.u16", rawV2)

	// Commit working-tree-encoding=UTF-16LE in the base commit, then commit a
	// raw BOM-less UTF-16LE blob update via update-index so both blobs stay raw
	// UTF-16LE in Git's object DB.
	repo.Run("add", ".gitattributes")
	repo.Run("commit", "-m", "add working-tree-encoding attribute")
	baseWithAttr := repo.HeadSHA()

	rawV3 := encodeUTF16LE("next wte\n")[2:]
	repo.WriteFile("data.u16", rawV3)
	blobOID := strings.TrimSpace(repo.Run("hash-object", "-w", "data.u16"))
	repo.Run("update-index", "--cacheinfo", "100644,"+blobOID+",data.u16")
	repo.Run("commit", "-m", "update raw utf16le with base working-tree-encoding")
	headWithAttr := repo.HeadSHA()

	for _, opts := range []DiffOptions{{}, DiffOptionsForReviewType("security")} {
		withAttr, err := GetRangeDiffWithOptionsCtx(ctx, repo.Dir, baseWithAttr+".."+headWithAttr, opts)
		require.NoError(t, err)
		assert.Contains(t, withAttr, "-new wte")
		assert.Contains(t, withAttr, "+next wte")
	}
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
