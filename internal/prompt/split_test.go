package prompt

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Splitting a real range prompt keeps every section outside the diff, and the
// two parts' diffs together are exactly the original diff.
func TestSplitDiffPromptPartitionsRangePromptByFile(t *testing.T) {
	r := newTestRepo(t)
	base := r.fastCommitFile("a.txt", "a\n", "initial")
	r.fastCommitFile("a.txt", "a changed\n", "Change a")
	r.fastCommitFile("b.txt", "b\n", "Add b")
	head := r.fastCommitFile("c.txt", strings.Repeat("c\n", 50), "Add c\n\nBody about ```diff fences.")

	text, err := NewBuilder(nil).ForRepo(r.dir, 0).
		WithPullRequest(PullRequest{Title: "Add files", Description: "Includes\n```diff\n+fake\n```\n"}).
		Build(base+".."+head, 0, "test", "review", "")
	require.NoError(t, err)

	parts, ok := SplitDiffPrompt(text)
	require.True(t, ok)
	assert := assert.New(t)

	diffOf := func(s string) string {
		open := strings.LastIndex(s, "\n"+diffFenceOpen)
		require.GreaterOrEqual(t, open, 0)
		body := s[open+1+len(diffFenceOpen):]
		return body[:strings.Index(body, "\n"+diffFenceClose)+1]
	}
	whole := diffOf(text)
	assert.Equal(whole, diffOf(parts[0])+diffOf(parts[1]), "the parts hold the whole diff once")
	assert.Contains(diffOf(parts[0]), "a.txt")
	assert.Contains(diffOf(parts[1]), "c.txt", "the largest file goes to the second part")

	for i, part := range parts {
		assert.Contains(part, "Add files", "part %d keeps the pull request", i)
		assert.Contains(part, "Body about", "part %d keeps the commit messages", i)
		assert.Contains(part, partNotePrefix, "part %d says it holds part of the change", i)
		withoutDiff := strings.Replace(part, diffOf(part), "", 1)
		note := withoutDiff[strings.Index(withoutDiff, partNotePrefix):]
		note = note[:strings.Index(note, partNoteSuffix)+len(partNoteSuffix)]
		assert.Equal(strings.Replace(text, whole, "", 1), strings.Replace(withoutDiff, note, "", 1),
			"part %d differs from the original only in its diff and note", i)
	}

	again, ok := SplitDiffPrompt(parts[0])
	require.True(t, ok, "a part with two files splits again")
	for _, part := range again {
		assert.Equal(1, strings.Count(part, partNotePrefix), "a repeated split replaces the note")
	}
	_, ok = SplitDiffPrompt(again[0])
	assert.False(ok, "a single file cannot be split")
}

func TestSplitDiffPromptWithoutDiff(t *testing.T) {
	_, ok := SplitDiffPrompt("Review this.\n\nNo diff here.\n")
	assert.False(t, ok)
	_, ok = SplitDiffPrompt("### Diff\n\n```diff\n```\n")
	assert.False(t, ok, "an empty diff cannot be split")
}

func TestSplitDiffPromptBalancesParts(t *testing.T) {
	file := func(name string, lines int) string {
		return "diff --git a/" + name + " b/" + name + "\n" + strings.Repeat("+x\n", lines)
	}
	text := "### Diff\n\n```diff\n" + file("a", 1) + file("b", 50) + file("c", 49) + "```\n"
	parts, ok := SplitDiffPrompt(text)
	require.True(t, ok)
	assert.Contains(t, parts[0], "b/b")
	assert.NotContains(t, parts[0], "b/c", "the cut lands nearest the middle, after the second file")
	assert.Contains(t, parts[1], "b/c")
}

func TestDiffPromptFiles(t *testing.T) {
	const prefix = "Example\n```diff\n--- a/example\n+++ b/example\n```\nReview\n```diff\n"
	const patch = `diff --git a/change b/change
--- a/change
+++ b/change
@@ -1 +1 @@
-old
+new
diff --git a/gone b/gone
deleted file mode 100644
--- a/gone
+++ /dev/null
@@ -1 +0,0 @@
-old
diff --git a/old b/new
similarity index 100%
rename from old
rename to new
diff --git a/image b/image
index 1234567..abcdef0 100644
Binary files a/image and b/image differ
diff --git "a/a\tb" "b/a\tb"
--- "a/a\tb"
+++ "b/a\tb"
@@ -1 +1 @@
-old
+new
`
	assert.Equal(t, []string{"change", "gone", "new", "image", "a\tb"}, DiffPromptFiles(prefix+patch+"```"))
	assert.Nil(t, DiffPromptFiles("No diff"))
}
