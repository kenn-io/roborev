package cistore

import (
	"os"
	"testing"

	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testenv"
	"go.kenn.io/roborev/internal/testutil/fastdb"
)

func TestMain(m *testing.M) {
	// SQLite reads the function registry without locking when opening connections.
	if err := storage.RegisterContentFunctions(); err != nil {
		panic(err)
	}
	fastdb.DisableSync()
	os.Exit(testenv.RunIsolatedMain(m))
}
