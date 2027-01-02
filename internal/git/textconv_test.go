package git

import (
	"os/exec"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// encodeUTF16LE encodes ASCII text as UTF-16LE with a BOM.
func encodeUTF16LE(s string) string {
	b := make([]byte, 2+len(s)*2)
	b[0], b[1] = 0xff, 0xfe
	for i := 0; i < len(s); i++ {
		b[2+i*2] = s[i]
		b[2+i*2+1] = 0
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

func TestReviewDiffsKeepSafeUTF16TextconvWhileBlockingUnsafeDrivers(t *testing.T) {
	if _, err := exec.LookPath("iconv"); err != nil {
		t.Skip("iconv not available in PATH")
	}
	ctx := t.Context()
	repo := NewTestRepo(t)
	repo.Run("config", "diff.utf16.textconv", "iconv -f utf-16 -t utf-8")
	repo.Run("config", "diff.sops.textconv", "sed s/^/DECRYPTED:/")
	repo.Run("config", "diff.fail.textconv", "false")
	repo.WriteFile(".gitattributes", "*.u16 diff=utf16\n*.enc diff=sops\n*.pdf diff=fail\n")
	repo.WriteFile("strings.u16", encodeUTF16LE("hello utf16\n"))
	repo.WriteFile("secrets.enc", "ciphertext-v1\n")
	repo.WriteFile("report.pdf", "%PDF\x00v1")
	repo.Run("add", "-A")
	repo.Run("commit", "-m", "base")
	base := repo.HeadSHA()

	repo.WriteFile("strings.u16", encodeUTF16LE("hello utf16 v2\n"))
	repo.WriteFile("new.u16", encodeUTF16LE("untracked utf16\n"))
	repo.WriteFile("secrets.enc", "ciphertext-v2\n")
	repo.WriteFile("report.pdf", "%PDF\x00v2")

	dirty, err := GetDirtyDiff(repo.Dir)
	require.NoError(t, err)
	assert.Contains(t, dirty, "-hello utf16")
	assert.Contains(t, dirty, "+hello utf16 v2")
	assert.Contains(t, dirty, "+untracked utf16")
	assert.Contains(t, dirty, "+ciphertext-v2")
	assert.Contains(t, dirty, "Binary files a/report.pdf and b/report.pdf differ")
	assert.NotContains(t, dirty, "DECRYPTED:")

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
			assert.Contains(t, diff, "-hello utf16")
			assert.Contains(t, diff, "+hello utf16 v2")
			assert.Contains(t, diff, "+untracked utf16")
			assert.Contains(t, diff, "+ciphertext-v2")
			assert.Contains(t, diff, "Binary files a/report.pdf and b/report.pdf differ")
			assert.NotContains(t, diff, "DECRYPTED:")
		})
	}
}

func TestReviewDiffsKeepSafeTextconvOnlyRepoAndFallBackOnInvalidInput(t *testing.T) {
	if _, err := exec.LookPath("iconv"); err != nil {
		t.Skip("iconv not available in PATH")
	}
	ctx := t.Context()
	repo := NewTestRepo(t)
	repo.Run("config", "diff.utf16.textconv", "iconv -f utf-16 -t utf-8")
	repo.WriteFile(".gitattributes", "*.u16 diff=utf16\n")
	repo.WriteFile("valid.u16", encodeUTF16LE("old line\n"))
	repo.Run("add", "-A")
	repo.Run("commit", "-m", "base")
	base := repo.HeadSHA()

	repo.WriteFile("valid.u16", encodeUTF16LE("new line\n"))
	repo.Run("add", "-A")
	repo.Run("commit", "-m", "update valid utf16")
	head := repo.HeadSHA()

	commitDiff, err := GetDiffCtx(ctx, repo.Dir, head)
	require.NoError(t, err)
	assert.Contains(t, commitDiff, "-old line")
	assert.Contains(t, commitDiff, "+new line")

	rangeDiff, err := GetRangeDiffCtx(ctx, repo.Dir, base+".."+head)
	require.NoError(t, err)
	assert.Contains(t, rangeDiff, "-old line")
	assert.Contains(t, rangeDiff, "+new line")

	// Corrupt UTF-16 bytes make iconv exit non-zero (git exit 128); the
	// fallback must retry with --no-textconv instead of failing the review.
	repo.WriteFile("bad.u16", "\x00\xd8\x00")
	repo.Run("add", "-A")
	repo.Run("commit", "-m", "add invalid utf16")
	badHead := repo.HeadSHA()

	badDiff, err := GetDiffCtx(ctx, repo.Dir, badHead)
	require.NoError(t, err)
	assert.Contains(t, badDiff, "Binary files /dev/null and b/bad.u16 differ")
}

func TestIsSafeTextconvCommand(t *testing.T) {
	for _, safe := range []string{
		"iconv -f utf-16 -t utf-8",
		"/usr/bin/iconv -f UTF-16LE -t UTF-8 -c",
		`"/usr/bin/iconv" --from-code=utf-16 --to-code=utf-8`,
		`"C:/Git/usr/bin/iconv.exe" -f utf-16 -t utf-8`,
		`'C:\Git\usr\bin\iconv.exe' -f utf-16 -t utf-8`,
		"iconv -futf-16 -tutf-8 --",
		"uconv -f utf-16 -t utf-8",
		"nkf -w",
		"nkf --ic=UTF-16 --oc=UTF-8",
	} {
		assert.True(t, isSafeTextconvCommand(safe), "expected safe: %q", safe)
	}

	for _, unsafe := range []string{
		"",
		"sops -d",
		"git-crypt smudge",
		"gpg --decrypt",
		"sed s/^/DECRYPTED:/",
		"false",
		"cat",
		"sh -c 'iconv -f utf-16 -t utf-8'",
		"iconv -f utf-16 -t utf-8; sops -d",
		"iconv -f utf-16 -t utf-8 | cat",
		"iconv -f utf-16 -t utf-8 $(id)",
		`iconv -f "$ENC" -t utf-8`,
		"iconv -f utf-16 -t utf-8 -o /tmp/out",
		"iconv -f utf-16 -t utf-8 /etc/passwd",
		"nkf --overwrite -w",
		"nkf -O -w",
	} {
		assert.False(t, isSafeTextconvCommand(unsafe), "expected unsafe: %q", unsafe)
	}
}
