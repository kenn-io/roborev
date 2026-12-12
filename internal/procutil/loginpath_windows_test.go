package procutil

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows/registry"
)

func TestUserRegistryPATH(t *testing.T) {
	name := `Software\roborev-test-` + filepath.Base(t.TempDir())
	key, _, err := registry.CreateKey(registry.CURRENT_USER, name, registry.ALL_ACCESS)
	require.NoError(t, err)
	t.Cleanup(func() {
		key.Close()
		registry.DeleteKey(registry.CURRENT_USER, name)
	})
	path, err := userRegistryPATH(key)
	require.NoError(t, err)
	require.Empty(t, path)

	t.Setenv("ROBOREV_TEST_PATH_ROOT", t.TempDir())
	require.NoError(t, key.SetExpandStringValue("Path", `%ROBOREV_TEST_PATH_ROOT%\tools`))
	path, err = userRegistryPATH(key)
	require.NoError(t, err)
	require.Equal(t, filepath.Join(os.Getenv("ROBOREV_TEST_PATH_ROOT"), "tools"), path)

	require.NoError(t, key.SetStringValue("Path", `C:\custom\bin`))
	path, err = userRegistryPATH(key)
	require.NoError(t, err)
	require.Equal(t, `C:\custom\bin`, path)
}
