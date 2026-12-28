package prompt

import (
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTextSavedByWindows(t *testing.T) {
	const want = "Keep café.\n"
	saved := map[string]string{
		"utf8 with mark":  "\xef\xbb\xbfKeep café.\n",
		"utf16 with mark": "\xff\xfeK\x00e\x00e\x00p\x00 \x00c\x00a\x00f\x00\xe9\x00.\x00\n\x00",
		"windows-1252":    "Keep caf\xe9.\n",
	}
	for name, content := range saved {
		t.Run(name, func(t *testing.T) {
			t.Run("piped task", func(t *testing.T) {
				r, w, err := os.Pipe()
				require.NoError(t, err)
				defer r.Close()
				_, err = io.WriteString(w, content)
				require.NoError(t, err)
				require.NoError(t, w.Close())

				task, err := ReadRunTask(t.Context(), nil, r)
				require.NoError(t, err)
				assert.Equal(t, want, task)
			})
			t.Run("REVIEW.md in working tree", func(t *testing.T) {
				r := newTestRepoWithBranch(t, "develop")
				r.fastCommitFile("README.md", "init\n", "initial")
				require.NoError(t, os.WriteFile(filepath.Join(r.dir, "REVIEW.md"), []byte(content), 0o644))

				assert.Equal(t, want, LoadGuidelines(t.Context(), r.dir))
			})
			t.Run("REVIEW.md at a git ref", func(t *testing.T) {
				r := newTestRepoWithBranch(t, "main")
				r.fastCommitFile("REVIEW.md", content, "add review policy")

				assert.Equal(t, want, reviewMDFromRef(t.Context(), r.dir, "HEAD"))
			})
		})
	}
}
