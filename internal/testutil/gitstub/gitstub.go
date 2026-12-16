// Package gitstub provides a Git executable for failure tests.
package gitstub

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// Failing exits as Apple's Git shim does when its developer tools are absent.
const Failing = "#!/bin/sh\nexit 1\n"

// Set puts a shell script named git first on PATH.
func Set(t *testing.T, script string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell script stub")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
}
