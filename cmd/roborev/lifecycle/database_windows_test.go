package lifecycle

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCheckDaemonDatabasePathMissingDrive(t *testing.T) {
	for drive := 'Z'; drive >= 'A'; drive-- {
		root := string(drive) + `:\`
		if _, err := os.Stat(root); os.IsNotExist(err) {
			err = CheckDaemonDatabasePath(filepath.Join(root, "missing", "reviews.db"))
			require.Error(t, err)
			return
		}
	}
	t.Skip("all drive letters are present")
}
