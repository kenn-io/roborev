package procutil

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/pathenv"
)

func TestLoginShellPATHKeepsInheritedFirst(t *testing.T) {
	t.Setenv("PATH", `C:\inherited-first`)
	path, err := LoginShellPATH(t.Context())
	require.NoError(t, err)
	require.Equal(t, `C:\inherited-first`, filepath.SplitList(path)[0])
}

func TestLoginShellPATHRefreshesSystemPath(t *testing.T) {
	t.Setenv("PATH", `C:\inherited-first`)
	require.NoError(t, pathenv.RefreshPath())
	want := filepath.SplitList(os.Getenv("PATH"))
	require.Greater(t, len(want), 1, "Windows environment must supply a PATH entry")
	require.NoError(t, os.Setenv("PATH", want[0]))

	path, err := LoginShellPATH(t.Context())
	require.NoError(t, err)
	require.Equal(t, want, filepath.SplitList(path))
}
