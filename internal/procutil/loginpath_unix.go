//go:build !windows

package procutil

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

func loginShell() string { return loginShellFrom("/etc/passwd") }

func loginShellFrom(passwd string) string {
	s := os.Getenv("SHELL")
	if filepath.IsAbs(s) {
		if st, err := os.Stat(s); err == nil && !st.IsDir() && st.Mode()&0o111 != 0 {
			return s
		}
	}
	if b, err := os.ReadFile(passwd); err == nil {
		uid := strconv.Itoa(os.Getuid())
		for line := range strings.SplitSeq(string(b), "\n") {
			p := strings.Split(line, ":")
			if len(p) >= 7 && p[2] == uid && filepath.IsAbs(p[6]) {
				return p[6]
			}
		}
	}
	if runtime.GOOS == "darwin" {
		return darwinLoginShell()
	}
	return "/bin/sh"
}

// darwinLoginShell asks the account service for the user's shell, which
// /etc/passwd does not list on macOS.
func darwinLoginShell() string {
	if u, err := user.Current(); err == nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		out, err := exec.CommandContext(ctx, "dscl", ".", "-read", "/Users/"+u.Username, "UserShell").Output()
		if _, shell, ok := strings.Cut(string(out), "UserShell:"); err == nil && ok && filepath.IsAbs(strings.TrimSpace(shell)) {
			return strings.TrimSpace(shell)
		}
	}
	return "/bin/zsh"
}

// LoginShellPATH reads PATH from the user's interactive login shell.
func LoginShellPATH(ctx context.Context) (string, error) {
	return loginShellPATH(ctx, loginShell(), 5*time.Second)
}

func loginShellPATH(ctx context.Context, shell string, timeout time.Duration) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	expression := `printf '\n__ROBOREV_PATH_BEGIN__%s__ROBOREV_PATH_END__\n' "$PATH"`
	if filepath.Base(shell) == "fish" {
		expression = `printf '\n__ROBOREV_PATH_BEGIN__%s__ROBOREV_PATH_END__\n' (string join : -- $PATH)`
	}
	cmd := exec.CommandContext(ctx, shell, "-l", "-i", "-c", expression)
	cmd.WaitDelay = 250 * time.Millisecond
	out, err := outputIgnoringWaitDelay(cmd)
	if err != nil {
		return "", err
	}
	_, after, ok := strings.Cut(string(out), "__ROBOREV_PATH_BEGIN__")
	if !ok {
		return "", fmt.Errorf("login shell did not return PATH")
	}
	path, _, ok := strings.Cut(after, "__ROBOREV_PATH_END__")
	if !ok {
		return "", fmt.Errorf("login shell returned incomplete PATH")
	}
	return path, nil
}

// outputIgnoringWaitDelay treats ErrWaitDelay as success: the shell exited
// cleanly but a background child kept stdout open, and the output is complete.
func outputIgnoringWaitDelay(cmd *exec.Cmd) ([]byte, error) {
	out, err := cmd.Output()
	if errors.Is(err, exec.ErrWaitDelay) {
		err = nil
	}
	return out, err
}
