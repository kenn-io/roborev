package storage

import (
	"os"
	"testing"

	"go.kenn.io/roborev/internal/testenv"
	"go.kenn.io/roborev/internal/testutil/fastdb"
)

func TestMain(m *testing.M) {
	fastdb.DisableSync()
	os.Exit(testenv.RunIsolatedMain(m))
}
