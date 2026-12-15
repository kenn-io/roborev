package procutil

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLoginShellPATHKeepsInheritedFirst(t *testing.T) {
	t.Setenv("PATH", `C:\inherited-first`)
	path, err := LoginShellPATH(t.Context())
	require.NoError(t, err)
	require.Equal(t, `C:\inherited-first`, filepath.SplitList(path)[0])
}
