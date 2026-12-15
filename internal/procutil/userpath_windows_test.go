package procutil

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestAppendPathDirsPreservesQuotedEntries(t *testing.T) {
	dir := `C:\tools;extra`
	path := `"C:\tools;extra";C:\other`

	got, added := AppendPathDirs(path, []string{dir})

	assert.Equal(t, path, got)
	assert.Equal(t, []string{dir, `C:\other`}, filepath.SplitList(got))
	assert.Empty(t, added)
}
