package clitest

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"
	kittelemetry "go.kenn.io/kit/telemetry/posthog"
)

// RunHelperProcess reports whether a test started this process to stand in for
// another program: roborev itself with the given root command, a coding agent,
// or a command that records its arguments. It has then done that work. Call it
// first in TestMain. Otherwise it turns telemetry off for the tests.
func RunHelperProcess(newRoot func() *cobra.Command) bool {
	if path := os.Getenv("ROBOREV_FAKE_ARGS"); path != "" {
		exe, err := os.Executable()
		if err == nil {
			// macOS reports the path as called, and its temp directory is a link.
			exe, err = filepath.EvalSymlinks(exe)
		}
		if err == nil {
			err = os.WriteFile(path, []byte(strings.Join(append([]string{exe}, os.Args[1:]...), "\n")), 0o644)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return true
	}
	if RunAsRoborev(newRoot) {
		return true
	}
	if os.Getenv("ROBOREV_TEST_FAKE_CLAUDE") == "1" {
		fmt.Println("Scope: User config\nStatus: Connected")
		return true
	}
	if os.Getenv("ROBOREV_TEST_FAKE_CODEX") == "1" {
		os.Exit(fakeCodexAppServer())
	}
	if addr := os.Getenv("ROBOREV_TEST_DETACHED_CWD_ADDR"); addr != "" {
		os.Exit(reportDetachedWorkingDir(addr))
	}
	if os.Getenv("ROBOREV_TEST_DAEMON_TELEMETRY") != "1" {
		kittelemetry.DisableProcess()
	}
	return false
}

func reportDetachedWorkingDir(addr string) int {
	wd, err := os.Getwd()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	// Helper subprocess runs directly from TestMain without a caller context.
	dialer := net.Dialer{Timeout: 5 * time.Second}
	conn, err := dialer.DialContext(context.Background(), "tcp", addr)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer conn.Close()
	if _, err := fmt.Fprintln(conn, wd); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	// Hold the process alive until the parent closes the connection after
	// verifying that its original directory can be removed.
	_, _ = io.Copy(io.Discard, conn)
	return 0
}
