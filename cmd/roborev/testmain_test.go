package main

import (
	"os"
	"testing"

	"go.kenn.io/roborev/cmd/roborev/clitest"
	"go.kenn.io/roborev/internal/testenv"
)

// TestMain isolates the tests from the user's data directory and Git config.
func TestMain(m *testing.M) {
	if clitest.RunHelperProcess(newRootCmd) {
		return
	}
	os.Exit(testenv.RunIsolatedMain(m))
}
