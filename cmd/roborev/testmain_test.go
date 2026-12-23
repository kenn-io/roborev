package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	kittelemetry "go.kenn.io/kit/telemetry/posthog"

	"go.kenn.io/roborev/internal/testenv"
)

// TestMain isolates the entire test package from the real ~/.roborev directory
// and disables external I/O in tests that call newTuiModel by passing
// WithExternalIODisabled(). This prevents the 200+ tests from spawning
// git subprocesses and exhausting macOS CI runner resources. It also disables
// kit PostHog telemetry except in the dedicated telemetry test process.
func TestMain(m *testing.M) {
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
		os.Exit(0)
	}
	if runAsRoborev() {
		return
	}
	if os.Getenv("ROBOREV_TEST_FAKE_CLAUDE") == "1" {
		fmt.Println("Scope: User config\nStatus: Connected")
		os.Exit(0)
	}
	if os.Getenv("ROBOREV_TEST_FAKE_CODEX") == "1" {
		os.Exit(fakeCodexAppServer())
	}
	if mode := os.Getenv("ROBOREV_TEST_CODEX_FIX_GOAL"); mode != "" {
		if err := fakeCodexFixGoal(mode); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	if addr := os.Getenv("ROBOREV_TEST_DETACHED_CWD_ADDR"); addr != "" {
		os.Exit(reportDetachedWorkingDir(addr))
	}
	if os.Getenv("ROBOREV_TEST_DAEMON_TELEMETRY") != "1" {
		kittelemetry.DisableProcess()
	}
	os.Exit(testenv.RunIsolatedMain(m))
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
