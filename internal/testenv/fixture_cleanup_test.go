package testenv

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRunIsolatedMainRemovesSharedFixtures(t *testing.T) {
	for _, tc := range []struct {
		name      string
		suiteCode int
	}{{"passing suite", 0}, {"failing suite", 3}} {
		t.Run(tc.name, func(t *testing.T) {
			restoreProcessState(t)
			dir := filepath.Join(t.TempDir(), "fixture")
			file := filepath.Join(dir, "template.db")
			code := runIsolatedMain(func() int {
				require.NoError(t, os.Mkdir(dir, 0o700))
				RemoveAfterMain(dir)
				require.NoError(t, os.WriteFile(file, []byte("data"), 0o600))
				assert.FileExists(t, file, "fixture must survive until the suite ends")
				return tc.suiteCode
			})
			assert.Equal(t, tc.suiteCode, code)
			assert.NoDirExists(t, dir)
		})
	}
}
