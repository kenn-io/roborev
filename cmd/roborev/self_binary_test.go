package main

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	kittelemetry "go.kenn.io/kit/telemetry/posthog"

	"go.kenn.io/roborev/internal/version"
)

// Tests that need roborev as a separate process run a copy of this test binary.
// It already contains the whole program, so no test has to compile it. A copy
// named roborev* runs main instead of the tests. The version it reports can
// follow the executable's own content, because a service manager starts it
// without the test's environment.
const selfVersionMarker = "\x00roborev-test-version="

// runAsRoborev reports whether this process is such a copy, after running it.
func runAsRoborev() bool {
	exe, err := os.Executable()
	if err != nil {
		return false
	}
	if len(os.Args) > 1 && strings.HasPrefix(os.Args[1], "-test.") {
		return false // a test that runs one of its own tests in another process
	}
	name := strings.TrimSuffix(filepath.Base(exe), ".exe")
	if !strings.HasPrefix(name, "roborev") || strings.HasSuffix(name, ".test") {
		return false
	}
	kittelemetry.DisableProcess()
	if v := selfVersion(exe); v != "" {
		version.Version = v
	}
	main()
	return true
}

func selfVersion(exe string) string {
	file, err := os.Open(exe)
	if err != nil {
		return ""
	}
	defer file.Close()
	if _, err := file.Seek(-64, io.SeekEnd); err != nil {
		return ""
	}
	tail, err := io.ReadAll(file)
	if err != nil {
		return ""
	}
	_, v, _ := bytes.Cut(tail, []byte(selfVersionMarker))
	return string(v)
}

// writeRoborev writes a roborev executable that reports the given version, or
// the default one when version is empty, and returns its path.
func writeRoborev(t *testing.T, dir, name, version string) string {
	t.Helper()
	self, err := os.Executable()
	require.NoError(t, err)
	data, err := os.ReadFile(self)
	require.NoError(t, err)
	if version != "" {
		data = append(data, selfVersionMarker+version...)
	}
	path := filepath.Join(dir, name)
	if runtime.GOOS == "windows" && filepath.Ext(path) != ".exe" {
		path += ".exe"
	}
	require.NoError(t, os.WriteFile(path, data, 0o755))
	return path
}
