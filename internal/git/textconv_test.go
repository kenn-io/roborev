package git

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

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
