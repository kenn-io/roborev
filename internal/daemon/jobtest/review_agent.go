package jobtest

import (
	"os"
	"path/filepath"
	"runtime"
)

// InstallStubReviewAgent puts a codex stub on PATH so servers built with the
// default config report a runnable review agent, as on a machine with codex
// installed. Tests about agent availability set PATH themselves.
func InstallStubReviewAgent() func() {
	dir, err := os.MkdirTemp("", "roborev-daemon-test-agents-")
	if err != nil {
		panic(err)
	}
	codex, script := filepath.Join(dir, "codex"), "#!/bin/sh\nexit 1\n"
	if runtime.GOOS == "windows" {
		codex, script = codex+".cmd", "@echo off\r\nexit /b 1\r\n"
	}
	if err := os.WriteFile(codex, []byte(script), 0o755); err != nil {
		panic(err)
	}
	os.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return func() { _ = os.RemoveAll(dir) }
}
