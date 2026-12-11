package procutil

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestAppendPathDirsKeepsExistingEntriesFirst(t *testing.T) {
	root := t.TempDir()
	present := filepath.Join(root, "present")
	missing := filepath.Join(root, "missing")
	pathList := strings.Join([]string{"/usr/bin", present}, string(os.PathListSeparator))

	got, added := AppendPathDirs(pathList, []string{present, missing, missing})

	assert.Equal(t, []string{"/usr/bin", present, missing}, filepath.SplitList(got))
	assert.Equal(t, []string{missing}, added, "a folder created later is searched too")
}
